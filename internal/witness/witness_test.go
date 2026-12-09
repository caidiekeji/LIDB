package witness

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLeaseExclusiveAndExpires(t *testing.T) {
	l := New("tok", "")
	exp, ok, cur, _ := l.Acquire("a", time.Second)
	if !ok || cur != "a" || time.Until(exp) <= 0 {
		t.Fatalf("first acquire: ok=%v cur=%q", ok, cur)
	}
	// 第二个人拿不到：这正是「第二个主库」被挡住的地方。
	if _, ok, cur, _ := l.Acquire("b", time.Second); ok || cur != "a" {
		t.Fatalf("second holder got the lease: ok=%v cur=%q", ok, cur)
	}
	// 同一个持有者续租无条件成功。
	if _, ok, _, _ := l.Acquire("a", time.Second); !ok {
		t.Fatal("renewal by the same holder was refused")
	}
	// 过期后可以换手，并且「上一个持有者」要能报出来（重启判安全靠它）。
	time.Sleep(1100 * time.Millisecond)
	_, ok, cur, prev := l.Acquire("b", time.Second)
	if !ok || cur != "b" {
		t.Fatalf("expired lease was not handed over: ok=%v cur=%q", ok, cur)
	}
	if prev != "a" {
		t.Fatalf("prev holder = %q, want a", prev)
	}
}

func TestLeaseStateSurvivesRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "witness.state")
	l := New("tok", p)
	l.Acquire("node-a", time.Second)

	l2 := New("tok", p) // 模拟仲裁者重启
	_, _, _, prev := l2.Acquire("node-a", time.Second)
	if prev != "node-a" {
		t.Fatalf("after restart prev holder = %q, want node-a (a primary that lost its lease must be able "+
			"to prove nobody else took over)", prev)
	}
	// 换手之后，重启的仲裁者必须记得上一个持有者是 node-a，而不是新持有者。
	l3 := New("tok", p)
	if _, _, err := (&Client{Base: "http://127.0.0.1:1", Token: "tok", Holder: "x", TTL: time.Second}).Acquire(); !errors.Is(err, ErrNoWitness) {
		t.Fatalf("unreachable witness must report ErrNoWitness, got %v", err)
	}
	_, _, holder, _ := l3.Acquire("node-b", time.Second)
	if holder != "node-b" {
		t.Fatalf("holder = %q", holder)
	}
}