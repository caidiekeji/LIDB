package engine

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/caidiekeji/LIDB/internal/arc"
)

func mergeOpen(t *testing.T, node string) *Engine {
	t.Helper()
	e, err := Open(Options{Dir: t.TempDir(), MemtableSize: 1 << 16, NodeID: node})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// 两个节点各自写同一条记录，按 (ts, origin) 收敛到同一个值。
func TestMergeLastWriterWins(t *testing.T) {
	a := mergeOpen(t, "n1")
	b := mergeOpen(t, "n2")

	// a 先写（ts=100），b 后写（ts=200），然后互相交换变更。
	if res, err := a.MergeChange("d|t|x", json.RawMessage(`{"v":"a"}`), false, 100, "n1"); err != nil || !res.Applied {
		t.Fatalf("a merge: %+v %v", res, err)
	}
	if res, err := b.MergeChange("d|t|x", json.RawMessage(`{"v":"b"}`), false, 200, "n2"); err != nil || !res.Applied {
		t.Fatalf("b merge: %+v %v", res, err)
	}
	// a 收到 b 的新值：接受
	res, err := a.MergeChange("d|t|x", json.RawMessage(`{"v":"b"}`), false, 200, "n2")
	if err != nil || !res.Applied {
		t.Fatalf("a 应接受更新的版本: %+v %v", res, err)
	}
	// b 收到 a 的旧值：拒绝（本地更新）
	res, err = b.MergeChange("d|t|x", json.RawMessage(`{"v":"a"}`), false, 100, "n1")
	if err != nil || res.Applied {
		t.Fatalf("b 应拒绝过期版本: %+v %v", res, err)
	}
	for name, e := range map[string]*Engine{"a": a, "b": b} {
		doc, _, err := e.GetRecord("t", "x")
		if err != nil {
			t.Fatal(err)
		}
		if string(doc) != `{"v":"b"}` {
			t.Fatalf("%s 未收敛: %s", name, doc)
		}
	}
	// 重复推送同一条不应反复写
	res, err = a.MergeChange("d|t|x", json.RawMessage(`{"v":"b"}`), false, 200, "n2")
	if err != nil || res.Applied || res.Reason != "local_wins" {
		t.Fatalf("重复推送应被忽略: %+v %v", res, err)
	}
}

// 同一 (ts, origin) 上墓碑优先：先写后删、先删后写都要收敛到「删」。
func TestMergeTombstoneWinsOnTie(t *testing.T) {
	a := mergeOpen(t, "n1")
	b := mergeOpen(t, "n2")
	const ts = 500

	if res, err := a.MergeChange("d|t|x", json.RawMessage(`{"v":1}`), false, ts, "n1"); err != nil || !res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	// b 先收到删除，再收到同一时刻的写入：删除保留
	if res, err := b.MergeChange("d|t|x", nil, true, ts, "n1"); err != nil || !res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := b.MergeChange("d|t|x", json.RawMessage(`{"v":1}`), false, ts, "n1"); err != nil || res.Applied {
		t.Fatalf("同 ts 同 origin 的写入不该覆盖墓碑: %+v %v", res, err)
	}
	if _, _, err := b.GetRecord("t", "x"); !errors.Is(err, arc.ErrNotFound) {
		t.Fatalf("记录应已被删除: %v", err)
	}
	// a 收到删除：接受（墓碑优先于同 ts 的活值）
	if res, err := a.MergeChange("d|t|x", nil, true, ts, "n1"); err != nil || !res.Applied {
		t.Fatalf("墓碑应覆盖同 ts 的活值: %+v %v", res, err)
	}
	if _, _, err := a.GetRecord("t", "x"); err == nil {
		t.Fatal("a 的记录也应已删除")
	}
}

// 同 ts 不同节点：origin 字典序大的胜，且两边判断一致（对称）。
func TestMergeTieBreakByOrigin(t *testing.T) {
	a := mergeOpen(t, "n1")
	if res, err := a.MergeChange("d|t|y", json.RawMessage(`{"v":"zz"}`), false, 7, "zz"); err != nil || !res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	// 更小的 origin 同 ts：拒绝
	if res, err := a.MergeChange("d|t|y", json.RawMessage(`{"v":"aa"}`), false, 7, "aa"); err != nil || res.Applied {
		t.Fatalf("origin 较小的同 ts 变更应被拒绝: %+v %v", res, err)
	}
	// 更大的 origin 同 ts：接受
	if res, err := a.MergeChange("d|t|y", json.RawMessage(`{"v":"zzz"}`), false, 7, "zzz"); err != nil || !res.Applied {
		t.Fatalf("origin 较大的同 ts 变更应被接受: %+v %v", res, err)
	}
}

// 本地写在集群模式下要留下水位，否则对端的老变更能覆盖它。
func TestMergeLocalWriteIsStamped(t *testing.T) {
	e := mergeOpen(t, "n1")
	if _, err := e.PutRecord("t", "z", json.RawMessage(`{"local":true}`)); err != nil {
		t.Fatal(err)
	}
	st, err := e.readStamp("d|t|z")
	if err != nil {
		t.Fatal(err)
	}
	if st.Ts == 0 || st.Origin != "n1" || st.Del {
		t.Fatalf("水位不对: %+v", st)
	}
	// 对端一条明显更老的变更不能覆盖本地写
	if res, err := e.MergeChange("d|t|z", json.RawMessage(`{"local":false}`), false, st.Ts-1, "n2"); err != nil || res.Applied {
		t.Fatalf("老变更不该覆盖本地写: %+v %v", res, err)
	}
	// 更新的变更可以覆盖
	if res, err := e.MergeChange("d|t|z", json.RawMessage(`{"local":false}`), false, st.Ts+1, "n2"); err != nil || !res.Applied {
		t.Fatalf("新变更应覆盖: %+v %v", res, err)
	}
	doc, _, err := e.GetRecord("t", "z")
	if err != nil || string(doc) != `{"local":false}` {
		t.Fatalf("值不对: %s %v", doc, err)
	}
	// 删除也要留墓碑水位
	if _, err := e.DeleteRecord("t", "z"); err != nil {
		t.Fatal(err)
	}
	st, err = e.readStamp("d|t|z")
	if err != nil || !st.Del {
		t.Fatalf("删除后水位应为墓碑: %+v %v", st, err)
	}
}

// 合并只认记录与向量：索引/鉴权/幂等键拒绝，避免派生结构被对端覆盖。
func TestMergeRejectsNonDataKeys(t *testing.T) {
	e := mergeOpen(t, "n1")
	for _, k := range []string{"idx|t|f|6162|x", "o|t|score|00|x", "#auth|abc", "#idem|tok", "#merge|d|t|x", "x|t|x"} {
		if _, err := e.MergeChange(k, []byte("v"), false, 9, "n1"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s 应被拒绝，得到 %v", k, err)
		}
	}
	if _, err := e.MergeChange("d|t|x", []byte(`{}`), false, 0, "n1"); !errors.Is(err, ErrInvalid) {
		t.Fatal("ts=0 应被拒绝（没有时间戳就无法裁决）")
	}
}

// 分片模式下合并按 key 路由到单个分片，不会跨片。
func TestMergeVectorRoutesToShard(t *testing.T) {
	e := mergeOpen(t, "n1")
	if err := e.CreateCollection("c", 2, "l2", Options{}); err != nil {
		t.Fatal(err)
	}
	vec := encodeVector([]float32{1, 2}, nil)
	if res, err := e.MergeChange("v|c|p1", vec, false, 11, "n2"); err != nil || !res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	hits, err := e.SearchVectors("c", []float32{1, 2}, 1, 16)
	if err != nil || len(hits) != 1 || hits[0].ID != "p1" {
		t.Fatalf("向量未落地: %+v %v", hits, err)
	}
}
