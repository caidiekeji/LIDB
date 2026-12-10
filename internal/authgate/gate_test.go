package authgate

import "testing"

func TestGateBurstThenBlock(t *testing.T) {
	g := New(6000, 2, 6000, 10) // 100 次/秒：测试里不靠等待补额度
	if ok, _ := g.Allow("1.1.1.1"); !ok {
		t.Fatal("first attempt blocked")
	}
	if ok, _ := g.Allow("1.1.1.1"); !ok {
		t.Fatal("second attempt blocked")
	}
	ok, wait := g.Allow("1.1.1.1")
	if ok || wait <= 0 {
		t.Fatalf("burst not enforced: ok=%v wait=%d", ok, wait)
	}
	// 另一个来源有自己的桶（除非全局也满了）。
	if ok, _ := g.Allow("2.2.2.2"); !ok {
		t.Fatal("second IP must not share the per-IP bucket")
	}
	if g.Blocked() == 0 {
		t.Fatal("blocked counter not incremented")
	}
}

func TestGateGlobalCap(t *testing.T) {
	g := New(600000, 100, 6000, 2) // 全局每秒 100，桶 2：第三个来源就该被全局挡住
	g.Allow("a")
	g.Allow("b")
	if ok, _ := g.Allow("c"); ok {
		t.Fatal("global bucket not enforced")
	}
}

func TestNilGateAllows(t *testing.T) {
	var g *Gate
	if ok, _ := g.Allow("x"); !ok {
		t.Fatal("nil gate must allow")
	}
	if g.Blocked() != 0 {
		t.Fatal("nil gate blocked counter")
	}
}
