package cluster

import (
	"testing"
	"time"
)

// 两节点集群：任期相同、都投自己时谁都不让，容易互相抬任期形成 livelock。
// 这个用例锁住两条约束：
//  1. 选举超时的随机抖动只在计时开始时抽一次（不是每个 tick 重抽，否则等于取最小值）；
//  2. 每一轮竞选无论以什么方式结束，都必须重置计时器（否则下一个 tick 立刻再选）。
//
// 回归表现：10s 内任期涨到几百、一次主都选不出来。
func TestTwoNodeClusterElectsWithoutTermRunaway(t *testing.T) {
	nodes := newCluster(t, 2)

	deadline := time.Now().Add(8 * time.Second)
	var maxTerm uint64
	var leader *testNode
	for time.Now().Before(deadline) {
		if term := nodes[0].c.Term(); term > maxTerm {
			maxTerm = term
		}
		if term := nodes[1].c.Term(); term > maxTerm {
			maxTerm = term
		}
		if ls := leaders(nodes); len(ls) == 1 {
			leader = ls[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if leader == nil {
		t.Fatalf("8s 内没有选出主，任期已涨到 %d", maxTerm)
	}
	// 正常应在 1~2 轮内选出；任期暴涨说明又回到「每个 tick 重抽抖动」的老路。
	if maxTerm > 20 {
		t.Fatalf("选举期间任期涨到 %d，说明进入了 livelock", maxTerm)
	}
}
