package shard

// 跨分片事务的常驻补偿。
//
// 为什么必须有：原来的实现只在 Open 时重放一次 #tx| 协调记录。
// 运行期某个分片写失败（磁盘满、分片被临时挡住）时，协调记录留在库里，
// 但**没有任何东西会再重试它**——直到下次重启。这期间：
//   - 这一批只生效了一半；
//   - 读者读到半个事务（比如转账只扣了款）；
//   - 客户端重试如果没带幂等 token，会再写一份。
//
// 这里的做法（与 CockroachDB 的 intent resolution 同一个思路）：
//  1. 协调记录有明确状态：pending（待补完）/ applied（已补完、等清理）；
//  2. 后台常驻 txPump 反复把 pending 记录重放到底（分片级幂等，重复执行不重复生效）；
//  3. 只要存在 pending 记录，读路径就被挡住（最多等 5s，超时返回 tx_pending），
//     宁可让读失败，也不让读看到一个「只写了一半」的库。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// ErrTxPending 表示有跨分片事务还没补完，读被临时挡住。
// 与「返回半个事务的数据」相比，明确失败是唯一诚实的选择。
var ErrTxPending = errors.New("shard: a cross-shard transaction is still pending; reads are blocked until it is resolved")

// txWaitLimit 是单个读请求愿意等待补偿完成的上限。
// 补偿通常在几十毫秒内完成（一次分片写）；超过这个时间说明分片真的写不进去，
// 此时继续等只会把请求堆死在连接上。
// 变量而不是常量：测试需要把等待压到毫秒级才能快速验证「超时报错」。
var txWaitLimit = 5 * time.Second

// txIDFromToken 从客户端幂等 token 派生协调记录 id。
//
// 为什么不用纳秒时间戳：客户端超时重试时，如果协调记录 id 每次都不同，
// 就会产生两条独立的记录、两轮重放，最后靠分片级幂等去重——能对，但每次重试都多写一遍。
// 用 token 派生之后，同一个 token 永远指向同一条记录，重试是真正的幂等。
func txIDFromToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// setPending 记录「当前有几条待补完的跨片事务」。>0 时读路径会被挡住。
func (s *Shards) setPending(n int64) {
	s.pending.Store(n)
	if n == 0 {
		s.pendSeq.Add(1) // 单调递增的完成序号，供等待者判断「是否真的清空过」
	}
}

// awaitTx 等所有待补完的跨片事务落地。
// 无 pending 时零成本（一次 atomic load）。
func (s *Shards) awaitTx() error {
	if s.pending.Load() == 0 {
		return nil
	}
	deadline := time.Now().Add(txWaitLimit)
	for {
		if s.pending.Load() == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrTxPending
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// startPump 启动后台补偿。Open 成功后调用，Close 时停。
func (s *Shards) startPump() {
	s.pumpStop = make(chan struct{})
	s.pumpWG.Add(1)
	go s.pump()
}

func (s *Shards) stopPump() {
	if s.pumpStop == nil {
		return
	}
	close(s.pumpStop)
	s.pumpWG.Wait()
	s.pumpStop = nil
}

// pump 常驻重放：有活干就快重试，没活干就低频扫一遍。
func (s *Shards) pump() {
	defer s.pumpWG.Done()
	delay := 500 * time.Millisecond
	for {
		select {
		case <-s.pumpStop:
			return
		case <-time.After(delay):
		}
		n, err := s.drainTx()
		switch {
		case err != nil:
			// 分片还是写不进去：退避，别把 CPU 烧在「重试-失败」上。
			delay *= 2
			if delay > 10*time.Second {
				delay = 10 * time.Second
			}
		case n > 0:
			delay = 50 * time.Millisecond // 还有记录，尽快把这一轮补完
		default:
			delay = 2 * time.Second
		}
	}
}

// drainTx 重放全部待补完的协调记录，返回还剩多少条。
//
// 持写屏障：补偿本身也是一次跨片提交，读者不能在它写的中间看进来。
// 记录在补完后先写客户端幂等结果、再删协调记录——顺序反了会让重试的客户端
// 找不到幂等结果，从而重新执行一遍（虽然分片级幂等仍能兜住，但会多一轮写）。
func (s *Shards) drainTx() (int, error) {
	s.barrier.Lock()
	defer s.barrier.Unlock()

	kv, err := s.engines[0].InternalScan(txPrefix, 1000)
	if err != nil {
		return 0, err
	}
	if len(kv) == 0 {
		s.setPending(0)
		return 0, nil
	}
	for i, p := range kv {
		var rec txRecord
		if err := json.Unmarshal(p.Value, &rec); err != nil {
			// 记录本身坏了：删掉并跳过，否则它会永远卡在补偿队列最前面。
			_, _ = s.engines[0].InternalDelete(p.Key)
			continue
		}
		if rec.ID == "" {
			rec.ID = p.Key[len(txPrefix):]
		}
		ts, applied, err := s.applyTxRecord(rec)
		if err != nil {
			// 这一条补不完，后面的也先停下：跨片事务之间没有顺序依赖，
			// 但分片整体写不进去时继续试只会放大失败。
			s.setPending(int64(len(kv) - i))
			return len(kv) - i, err
		}
		if err := s.putTxIdem(rec.Token, ts, applied); err != nil {
			s.setPending(int64(len(kv) - i))
			return len(kv) - i, err
		}
		if _, err := s.engines[0].InternalDelete(p.Key); err != nil {
			s.setPending(int64(len(kv) - i))
			return len(kv) - i, err
		}
	}
	s.setPending(0)
	return 0, nil
}

// TxPending 返回当前待补完的跨片事务数，供 /v2/ready 与指标展示。
func (s *Shards) TxPending() int64 { return s.pending.Load() }
