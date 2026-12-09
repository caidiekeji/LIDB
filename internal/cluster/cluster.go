// Package cluster 只做一件事：在 N 个 lidb 节点之间选出唯一的写入者，
// 并把「谁在当前任期内是主」这件事讲清楚（term + leader），让写请求有地方可以栅栏。
//
// 为什么不做日志复制：数据复制已经有一条独立的路（/v2/changes 增量拉取、cmd/replica 重放、
// 以及多主场景下的 /v2/merge 推送）。把复制塞进选主协议里，就得连快照传输、追赶、
// 成员变更一起做完，那是另一个项目的工作量。这里只保证：
//
//  1. 同一任期最多一个主（Raft 式：任期递增 + 每任期一票 + 过半数）；
//  2. 主的写请求带任期栅栏（Epoch），旧主在发现更高任期后立刻退位，它的写被 409 拒绝；
//  3. 网络分区时可能出现双主（少数派一侧的主在租约耗尽前仍然自认为是主），
//     这是「不做日志复制」的必然代价——所以下游必须按 (ts, origin) 做 LWW 收敛，
//     见 engine.MergeChange。有共识不等于有线性一致，两者不能混着宣传。
//
// 明确的边界：
//   - 不是 Raft 实现：没有日志、没有 commit index、没有成员变更（peers 是静态配置）；
//   - 不做租约读：follower 的读不保证不落后（要强一致读请读主，或带上 X-Arc-Ts 自行校验）；
//   - 集群内互访用共享密钥（-cluster-token），不复用数据面的 API Key：
//     数据面的 key 是有 scope 的业务凭据，不该同时具备投票权。
package cluster

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Role 是节点当前角色。字符串形式直接进 JSON，便于运维看。
const (
	RoleFollower  = "follower"
	RoleCandidate = "candidate"
	RoleLeader    = "leader"
	RoleSolo      = "solo" // 没配 peers：单节点永远是主，不跑选举
)

// Config 是单个节点的集群配置。
type Config struct {
	// NodeID 是本节点标识，必须与 peers 里的 key 一致（否则投票对不上）。
	NodeID string
	// Peers 是其它节点的 ID → 基础 URL（如 http://10.0.0.2:18081），不含自己。
	Peers map[string]string
	// Token 是集群内互访的共享密钥（与数据面 API Key 分开）。
	Token string
	// ElectionTimeout 是心跳超时：超过它没收到主的心跳就开始竞选。默认 2s。
	ElectionTimeout time.Duration
	// HeartbeatInterval 是主发心跳的间隔。默认 300ms。
	HeartbeatInterval time.Duration
	// LeaseTimeout 是「多久拿不到多数派 ack 就必须下台」。默认 2×ElectionTimeout。
	// 判据是「别人的认可」，不是本节点自己的 role：一个被网络隔离的主
	// 自认为主毫无意义，多数派那边早就选出新主了。
	LeaseTimeout time.Duration
	// Client 可选，测试里可以注入带超时的 client。
	Client *http.Client
	// Now 可选，测试里注入假时钟（当前实现只用它做超时判断，接口保持简单）。
	Now func() time.Time
	// StatePath 是选举状态（term, votedFor）的落盘位置，通常是 <data dir>/raft.state。
	// 配了 Peers 时必须给：投票是「回 RPC 前落盘」的同步操作，没有落盘位置的
	// 选举在多节点下不安全（重启后同任期可二次投票 → 双主）。
	StatePath string
}

// Status 是 /v2/cluster/status 的响应体。
type Status struct {
	Node          string    `json:"node"`
	Role          string    `json:"role"`
	Term          uint64    `json:"term"`
	Leader        string    `json:"leader"`
	Peers         int       `json:"peers"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	Elections     uint64    `json:"elections"`
	StepDowns     uint64    `json:"step_downs"`
	// LastQuorum 是最近一次确认多数派在线的时刻；LeaseLost 是因失联下台的次数。
	// 主节点如果一直「自认为主」，这两个字段是唯一能从外部看出问题的证据。
	LastQuorum time.Time `json:"last_quorum"`
	LeaseLost  uint64    `json:"lease_lost"`
	LeaseErr   string    `json:"lease_error,omitempty"`
}

// Coordinator 维持本节点的任期、投票与主身份。
type Coordinator struct {
	cfg    Config
	client *http.Client
	now    func() time.Time
	peers  []peer

	mu            sync.Mutex
	term          uint64
	votedFor      string
	leader        string
	role          string
	lastHeartbeat time.Time
	// electJitter 是这一轮选举超时的随机附加量，只在该轮计时开始时抽一次。
	// 每个 tick 重抽会让「超时」退化成「timeout + 多次取最小值」，
	// 两个同时启动的节点几乎必然在同一刻超时，双节点集群永远选不出主。
	electJitter time.Duration
	// electionDeadline 是「下一次可以发起竞选的时刻」。
	// 不能复用 lastHeartbeat 来算：lastHeartbeat 的语义是「最近一次收到主的心跳」，
	// 预投票的接受条件要看它（真的没主的消息才该换人）；而竞选计时是另一回事。
	// 早先两者共用一个字段，导致一个刚超时的节点把自己算成「刚收到心跳」，
	// 于是拒绝别人的预投票——残存两个节点互相拒绝，主崩了再也选不出新主。
	electionDeadline time.Time
	elections        uint64
	stepDowns        uint64
	electing         bool
	// lastQuorumAt 是「最近一次拿到多数派 ack」的时刻。主靠它自证：
	// 超过租约还没拿到多数派（比如与全部同伴失联），必须自己下台。
	// 只看「我是不是 role=leader」是不够的——role 是自我声明，不是别人的认可。
	lastQuorumAt time.Time
	// leaseLost 统计因失去多数派而下台的次数（与「看到更高任期下台」分开计）。
	leaseLost uint64
	// leaseErr 记录最近一次失去多数派的原因/时刻，供 status 展示。
	leaseErr string
	// statePath 为空表示单节点（无 peers）：不需要投票，也就不需要落盘。
	statePath string
	// stateErr 是最近一次选举状态落盘失败的原因。投票被拒时运维要知道
	// 「是磁盘写不进去」还是「已经有别人拿到票」，两者处置完全不同。
	stateErr string

	stopOnce sync.Once
	stop     chan struct{}
	wg       sync.WaitGroup
}

type peer struct {
	id  string
	url string
}

var (
	// ErrNotLeader 是写栅栏的拒绝原因。
	ErrNotLeader = errors.New("cluster: not the leader")
	// ErrNoToken 表示集群互访密钥没配置，集群端点不对外提供。
	ErrNoToken = errors.New("cluster: token not configured")
)

// New 校验配置并构造协调器，此时还没开始跑选举（要显式 Start）。
func New(cfg Config) (*Coordinator, error) {
	if cfg.NodeID == "" {
		return nil, fmt.Errorf("cluster: node id required")
	}
	if strings.ContainsAny(cfg.NodeID, "|\n\r\x00 ") {
		return nil, fmt.Errorf("cluster: bad node id %q", cfg.NodeID)
	}
	for id, u := range cfg.Peers {
		if id == cfg.NodeID {
			return nil, fmt.Errorf("cluster: peers must not contain self (%s)", id)
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return nil, fmt.Errorf("cluster: peer %s url must be absolute, got %q", id, u)
		}
		if strings.HasSuffix(u, "/") {
			cfg.Peers[id] = strings.TrimRight(u, "/")
		}
	}
	if cfg.ElectionTimeout <= 0 {
		cfg.ElectionTimeout = 2 * time.Second
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 300 * time.Millisecond
	}
	if cfg.HeartbeatInterval >= cfg.ElectionTimeout {
		return nil, fmt.Errorf("cluster: heartbeat interval (%s) must be well below election timeout (%s)",
			cfg.HeartbeatInterval, cfg.ElectionTimeout)
	}
	c := &Coordinator{cfg: cfg, client: cfg.Client, now: cfg.Now, stop: make(chan struct{})}
	if c.client == nil {
		// 投票/心跳请求的超时不能取 ElectionTimeout/2：机器负载高时（CI 并行跑测试、
		// 生产上一次压实抖动）150ms 很容易超时，票丢了就白选一轮，两节点会被反复打断。
		// 下限给到 1s，绝大多数环境下都不会真的等满。
		to := cfg.ElectionTimeout
		if to < time.Second {
			to = time.Second
		}
		c.client = &http.Client{Timeout: to}
	}
	if c.now == nil {
		c.now = time.Now
	}
	ids := make([]string, 0, len(cfg.Peers))
	for id := range cfg.Peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c.peers = append(c.peers, peer{id: id, url: cfg.Peers[id]})
	}
	c.role = RoleFollower
	c.lastHeartbeat = c.now()
	c.resetElectionTimerLocked()
	if len(c.peers) == 0 {
		// 单节点：没有可竞争的对手，直接就是主，省掉一次无意义的选举等待。
		// 这样 -node 单机部署的写路径不会因为「还没选出来」被拒绝。
		c.role = RoleLeader
		c.leader = cfg.NodeID
		c.term = 1
		return c, nil
	}

	// 多节点：term / votedFor 必须从磁盘恢复。只 load 不 save：首次启动没有文件是正常的。
	if cfg.StatePath == "" {
		return nil, ErrNoStatePath
	}
	st, err := loadState(cfg.StatePath)
	if err != nil {
		return nil, err
	}
	c.statePath = cfg.StatePath
	c.term = st.Term
	c.votedFor = st.VotedFor
	return c, nil
}

// Start 启动选举/心跳循环。
func (c *Coordinator) Start() {
	if c.cfg.NodeID == "" || len(c.peers) == 0 {
		return
	}
	c.wg.Add(1)
	go c.loop()
}

// Stop 停掉循环；可重复调用。
func (c *Coordinator) Stop() {
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()
}

// Node 返回本节点 ID。
func (c *Coordinator) Node() string { return c.cfg.NodeID }

// Token 返回集群互访密钥（空表示集群端点未启用）。
func (c *Coordinator) Token() string { return c.cfg.Token }

// IsLeader 是写栅栏的判断点。
func (c *Coordinator) IsLeader() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.role == RoleLeader
}

// Leader 返回当前已知的主与任期；未知时主为空串。
func (c *Coordinator) Leader() (string, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leader, c.term
}

// Term 返回当前任期（即写栅栏用的 epoch）。
func (c *Coordinator) Term() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.term
}

// Status 返回一份快照，供 /v2/cluster/status 直接输出。
func (c *Coordinator) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{
		Node:          c.cfg.NodeID,
		Role:          c.role,
		Term:          c.term,
		Leader:        c.leader,
		Peers:         len(c.peers),
		LastHeartbeat: c.lastHeartbeat,
		Elections:     c.elections,
		StepDowns:     c.stepDowns,
		LastQuorum:    c.lastQuorumAt,
		LeaseLost:     c.leaseLost,
		LeaseErr:      c.leaseErr,
	}
}

// CheckToken 校验集群互访密钥。用常量时间比较，避免把密钥长度/前缀泄漏成时序差。
func (c *Coordinator) CheckToken(tok string) bool {
	if c.cfg.Token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(c.cfg.Token)) == 1
}

// HandleVote 处理一张投票请求（POST /v2/cluster/vote）。
// 返回是否授予，以及本节点当前的任期（客户端据此判断自己是否过时）。
//
// 落盘失败一律不授票：投出去的票是「不能再改的承诺」，写不进去就不能给。
func (c *Coordinator) HandleVote(term uint64, candidate string, pre bool) (bool, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pre {
		// 预投票：不改任何状态（不落盘、不推进 term、不改 votedFor）。
		// 目的只有一个——让候选人在**真正竞选之前**知道「拿不拿得到多数」。
		// 没有它，一个被网络隔离的节点每次超时都会 term++，网络恢复后它那个
		// 更高的 term 会把健康的主打下去，然后自己又选不上，集群反复抖动。
		if term <= c.term {
			return false, c.term
		}
		if c.role == RoleLeader {
			return false, c.term
		}
		// 选举超时内还收到过主心跳：说明主还在，不该换人。
		if c.now().Sub(c.lastHeartbeat) < c.cfg.ElectionTimeout {
			return false, c.term
		}
		// 这里刻意不看 votedFor：预投票不消耗票，本任期已经许给别人不代表
		// 下个任期不能换人。按 votedFor 拒绝会让「主崩溃后残存的节点」互相拒绝，
		// 谁都进不了正式竞选（实测：三节点掉一个后残存两个永远选不出主）。
		return true, c.term
	}
	if term < c.term {
		return false, c.term
	}
	if term > c.term {
		// 更高任期出现：先无条件退位，再考虑投票。这一步是「旧主被拒写」的根源。
		if err := c.stepDownLocked(term); err != nil {
			c.stateErr = err.Error()
			return false, c.term
		}
	}
	if c.votedFor != "" && c.votedFor != candidate {
		return false, c.term
	}
	if c.votedFor == candidate {
		// 同一候选的重复请求（网络重传）：票已经写过盘，幂等返回。
		return true, c.term
	}
	// 授票前落盘：这是「每任期一票」的唯一保证点。
	if err := c.persistLocked(term, candidate); err != nil {
		c.stateErr = err.Error()
		return false, c.term
	}
	c.votedFor = candidate
	c.stateErr = ""
	c.lastHeartbeat = c.now()
	c.resetElectionTimerLocked() // 授票也重置计时器，避免同一轮里反复竞选
	return true, c.term
}

// HandleHeartbeat 处理主的心跳（POST /v2/cluster/heartbeat）。
func (c *Coordinator) HandleHeartbeat(term uint64, leader string) (bool, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term < c.term {
		return false, c.term
	}
	if term > c.term {
		if err := c.stepDownLocked(term); err != nil {
			c.stateErr = err.Error()
			return false, c.term
		}
		c.leader = leader
	}
	if c.role != RoleLeader {
		c.role = RoleFollower
		c.leader = leader
	}
	c.lastHeartbeat = c.now()
	c.resetElectionTimerLocked()
	return true, c.term
}

// stepDownLocked 切到 follower 并接受新任期。调用方必须持锁。
//
// 新任期先落盘再改内存：崩在中间时，重启后仍是旧 term（最多多一轮选举），
// 但内存里的 term 永远不可能跑在磁盘前面——否则重启后 term 回退，旧任期的票会重投。
func (c *Coordinator) stepDownLocked(term uint64) error {
	if err := c.persistLocked(term, ""); err != nil {
		return err
	}
	if c.role == RoleLeader {
		c.stepDowns++
	}
	c.term = term
	c.role = RoleFollower
	c.votedFor = ""
	c.leader = ""
	c.electing = false
	c.resetElectionTimerLocked()
	return nil
}

// persistLocked 把 (term, votedFor) 落到磁盘。单节点没有状态文件，直接返回。
func (c *Coordinator) persistLocked(term uint64, votedFor string) error {
	if c.statePath == "" {
		return nil
	}
	return saveState(c.statePath, persistentState{Term: term, VotedFor: votedFor})
}

// newJitter 返回这一轮选举额外的随机等待量：1x~2x 心跳超时。
func (c *Coordinator) newJitter() time.Duration {
	if c.cfg.ElectionTimeout <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(c.cfg.ElectionTimeout))) + c.cfg.ElectionTimeout
}

func (c *Coordinator) majority() int { return (len(c.peers)+1)/2 + 1 }

// leaseTimeout 是「多久没有多数派确认就必须下台」。
//
// 取 2×ElectionTimeout：必须明显大于一次选举超时，否则网络抖一下（单个心跳丢了）
// 就会换主，比不分主更糟。单节点没有 peers，多数派就是自己，永远不会失联。
// resetElectionTimerLocked 重抽抖动并重置「下次可竞选时刻」。调用方必须持锁。
func (c *Coordinator) resetElectionTimerLocked() {
	c.electJitter = c.newJitter()
	c.electionDeadline = c.now().Add(c.cfg.ElectionTimeout + c.electJitter)
}

func (c *Coordinator) leaseTimeout() time.Duration {
	if c.cfg.LeaseTimeout > 0 {
		return c.cfg.LeaseTimeout
	}
	return 2 * c.cfg.ElectionTimeout
}

// resignLocked 因失去多数派而主动下台。调用方必须持锁。
//
// 与 stepDownLocked 的区别：这里任期不变（没有看到更高的 term）。
// 落盘失败也必须下台——「继续当主」的风险（两个主同时写）远大于
// 「重启后 term 可能回退一轮」，后者最多多一轮选举。
func (c *Coordinator) resignLocked(reason string) {
	if c.role != RoleLeader {
		return
	}
	c.role = RoleFollower
	c.leader = ""
	c.electing = false
	c.leaseLost++
	c.stepDowns++
	c.leaseErr = reason
	if err := c.persistLocked(c.term, ""); err != nil {
		c.stateErr = err.Error()
	}
	c.lastHeartbeat = c.now()
	c.resetElectionTimerLocked()
}

func (c *Coordinator) loop() {
	defer c.wg.Done()
	tick := c.cfg.HeartbeatInterval / 2
	if tick < 5*time.Millisecond {
		tick = 5 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		c.mu.Lock()
		role, term, deadline := c.role, c.term, c.electionDeadline
		electing := c.electing
		c.mu.Unlock()

		switch role {
		case RoleLeader:
			c.mu.Lock()
			c.lastHeartbeat = c.now()
			c.mu.Unlock()
			acks := c.broadcastHeartbeat(term)
			now := c.now()
			c.mu.Lock()
			if acks >= c.majority() {
				c.lastQuorumAt = now
			} else if !c.lastQuorumAt.IsZero() && now.Sub(c.lastQuorumAt) > c.leaseTimeout() {
				// 与多数派失联超过租约：不能再自称主。否则一个被网络隔离的节点
				// 会无限期接受写入，而多数派那边已经选出新主——两边同时写，无法合并。
				if c.term == term {
					c.resignLocked("lost quorum for " + now.Sub(c.lastQuorumAt).Round(time.Millisecond).String())
				}
			}
			c.mu.Unlock()
		case RoleFollower, RoleCandidate:
			// 抖动：所有节点同时超时会 split vote，附加 1x~2x 超时的随机量错开。
			// 与 etcd 一样，抖动在计时开始时抽定，整轮不变。
			if !electing && c.now().After(deadline) {
				go c.runElection()
			}
		}
	}
}

func (c *Coordinator) runElection() {
	c.mu.Lock()
	if c.electing || c.role == RoleLeader {
		c.mu.Unlock()
		return
	}
	c.electing = true
	term := c.term
	// 竞选一开始就重置计时器，并**重抽抖动**。
	// 只重置不重抽是个隐蔽的坑：两个节点的初始抖动差 30ms，之后每轮都以各自的
	// 「结束时刻 + 固定抖动」重启，相对差永远是 30ms，于是每轮都几乎同时超时、
	// 互相打断，两节点集群可以僵持十几秒（实测 Term 停在 15、一次主都没选出来）。
	c.resetElectionTimerLocked()
	c.mu.Unlock()

	// 第一阶段：预投票。用 term+1 试探，但不推进自己的 term、不落盘。
	// 拿不到多数就直接放弃（孤立节点就在这里止步，term 不会空涨）。
	if !c.collectVotes(term+1, true) {
		c.mu.Lock()
		if c.electing && c.term == term && c.role != RoleLeader {
			c.electing = false
			c.resetElectionTimerLocked()
		}
		c.mu.Unlock()
		return
	}

	// 第二阶段：正式竞选。到这里才推进 term 并落盘自投。
	c.mu.Lock()
	if c.term != term || c.role == RoleLeader || !c.electing {
		c.electing = false
		c.resetElectionTimerLocked()
		c.mu.Unlock()
		return
	}
	c.term = term + 1
	c.role = RoleCandidate
	term = c.term
	c.resetElectionTimerLocked()
	// 自己那一票同样要落盘：落不了盘就放弃这轮竞选，而不是拿着一票没有记录的任期去拉票。
	if err := c.persistLocked(term, c.cfg.NodeID); err != nil {
		c.stateErr = err.Error()
		c.electing = false
		c.role = RoleFollower
		c.mu.Unlock()
		return
	}
	c.votedFor = c.cfg.NodeID
	c.elections++
	c.mu.Unlock()

	got := c.collectVotes(term, false)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.term != term {
		c.electing = false
		c.resetElectionTimerLocked()
		return // 竞选期间已经看到更高任期，放弃
	}
	c.electing = false
	if got {
		c.role = RoleLeader
		c.leader = c.cfg.NodeID
		c.lastHeartbeat = c.now()
		// 成为主的那一刻就算拿到过多数派：否则刚上台就会因为「还没确认过」
		// 被租约判死（lastQuorumAt 为零时租约检查会跳过，但显式设置更清楚）。
		c.lastQuorumAt = c.now()
		c.leaseErr = ""
		c.resetElectionTimerLocked()
	}
}

// collectVotes 拉票，返回是否达到多数派（自己那一票先算上）。
// pre=true 是预投票：对端不改状态，只回答「会不会投你」。
func (c *Coordinator) collectVotes(term uint64, pre bool) bool {
	votes := 1
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range c.peers {
		wg.Add(1)
		go func(p peer) {
			defer wg.Done()
			ok, pterm, err := c.requestVote(p, term, pre)
			if err != nil {
				return
			}
			if pterm > term {
				c.observeHigherTerm(pterm)
				return
			}
			if ok {
				mu.Lock()
				votes++
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	return votes >= c.majority()
}

// broadcastHeartbeat 广播心跳并返回「认可本任期的节点数」（含自己）。
// 只数真正回了 ok 的：连不上、超时、拒绝都不算——租约要的是别人的认可，
// 不是自己发了几个请求。
func (c *Coordinator) broadcastHeartbeat(term uint64) int {
	var mu sync.Mutex
	acks := 1 // 自己
	var wg sync.WaitGroup
	for _, p := range c.peers {
		wg.Add(1)
		go func(p peer) {
			defer wg.Done()
			ok, pterm, err := c.sendHeartbeat(p, term)
			if err != nil {
				return
			}
			if pterm > term {
				c.observeHigherTerm(pterm)
				return
			}
			if ok {
				mu.Lock()
				acks++
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	return acks
}

func (c *Coordinator) observeHigherTerm(term uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term > c.term {
		c.stepDownLocked(term)
	}
}

type voteReq struct {
	Term      uint64 `json:"term"`
	Candidate string `json:"candidate"`
	PreVote   bool   `json:"pre_vote,omitempty"`
}

type voteResp struct {
	Granted bool   `json:"granted"`
	Term    uint64 `json:"term"`
}

type hbReq struct {
	Term   uint64 `json:"term"`
	Leader string `json:"leader"`
}

func (c *Coordinator) requestVote(p peer, term uint64, pre bool) (bool, uint64, error) {
	var out voteResp
	if err := c.post(p.url+"/v2/cluster/vote", voteReq{Term: term, Candidate: c.cfg.NodeID, PreVote: pre}, &out); err != nil {
		return false, 0, err
	}
	return out.Granted, out.Term, nil
}

func (c *Coordinator) sendHeartbeat(p peer, term uint64) (bool, uint64, error) {
	var out voteResp
	if err := c.post(p.url+"/v2/cluster/heartbeat", hbReq{Term: term, Leader: c.cfg.NodeID}, &out); err != nil {
		return false, 0, err
	}
	return out.Granted, out.Term, nil
}

func (c *Coordinator) post(url string, body any, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.ElectionTimeout/2)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Arc-Cluster-Token", c.cfg.Token)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cluster: %s returned %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
