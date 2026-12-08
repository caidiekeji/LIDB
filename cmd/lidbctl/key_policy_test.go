package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRowRule(t *testing.T) {
	cases := []struct {
		in   string
		op   string
		key  string // value 或 values 的 JSON
		fail bool
	}{
		{in: "orders.tenant=acme", op: "=", key: `"acme"`},
		{in: "orders.tenant=acme,acme-sg", op: "in", key: `["acme","acme-sg"]`},
		{in: "orders.amount>=1000", op: ">=", key: `"1000"`},
		{in: "orders.amount< 500", op: "<", key: `"500"`},
		{in: "orders.status<>void", op: "!=", key: `"void"`},
		{in: "orders.status in (paid, refunded)", op: "in", key: `["paid","refunded"]`},
		{in: "orders.status NOT IN (void)", op: "not in", key: `["void"]`},
		{in: "orders=acme", fail: true},
		{in: "orders.amount>=", fail: true},
		{in: "orders.amount", fail: true},
		{in: "orders.status in ()", fail: true},
	}
	for _, c := range cases {
		got, err := parseRowRule(c.in)
		if c.fail {
			if err == nil {
				t.Fatalf("%q should fail, got %v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if got["op"] != c.op {
			t.Fatalf("%q op = %v, want %s", c.in, got["op"], c.op)
		}
		var field any
		switch c.op {
		case "in", "not in":
			field = got["values"]
		default:
			field = got["value"]
		}
		b, _ := json.Marshal(field)
		if string(b) != c.key {
			t.Fatalf("%q payload = %s, want %s", c.in, b, c.key)
		}
		if got["table"] != "orders" {
			t.Fatalf("%q table = %v", c.in, got["table"])
		}
	}
}

func TestBuildPolicyMasks(t *testing.T) {
	pol, err := buildPolicy(
		multiFlag{"docs.amount>=10"},
		nil,
		multiFlag{"docs.secret"},
		multiFlag{"docs.card_no=last4", "docs.email=email"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(pol)
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	rows := back["rows"].([]any)
	row := rows[0].(map[string]any)
	if row["op"] != ">=" || row["value"] != "10" {
		t.Fatalf("row rule = %v", row)
	}
	var masks []string
	for _, c := range back["cols"].([]any) {
		cr := c.(map[string]any)
		if m, ok := cr["mask"].(string); ok {
			masks = append(masks, m)
		}
	}
	if strings.Join(masks, ",") != "last4,email" {
		t.Fatalf("masks = %v", masks)
	}
	if _, err := buildPolicy(nil, nil, nil, multiFlag{"docs.card_no"}); err == nil {
		t.Fatal("mask without algorithm must fail")
	}
	if _, err := buildPolicy(nil, nil, nil, multiFlag{"docs.card_no=md5"}); err != nil {
		// 未知算法由引擎侧 ValidatePolicy 拒绝，CLI 只保证结构完整。
		t.Logf("unknown mask passes CLI parse (engine rejects): %v", err)
	}
}

// TestBuildPolicyRowExpr 校验 表=条件 的解析与报错。
func TestBuildPolicyRowExpr(t *testing.T) {
	type rule struct {
		Table  string `json:"table"`
		Column string `json:"column"`
		Op     string `json:"op"`
		Value  string `json:"value"`
		Expr   string `json:"expr"`
	}
	parse := func(rows, exprs multiFlag) []rule {
		t.Helper()
		pol, err := buildPolicy(rows, exprs, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(pol)
		var back struct {
			Rows []rule `json:"rows"`
		}
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		return back.Rows
	}
	got := parse(nil, multiFlag{"Docs=dept = 3 OR owner = 'me'"})
	if len(got) != 1 || got[0].Table != "docs" || got[0].Expr != "dept = 3 OR owner = 'me'" {
		t.Fatalf("expr rule = %+v", got)
	}
	for _, bad := range []string{"docs", "=dept = 3", "docs="} {
		if _, err := buildPolicy(nil, multiFlag{bad}, nil, nil); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
	// 单列规则与表达式可以混用，顺序与输入一致
	got = parse(multiFlag{"docs.dept=3"}, multiFlag{"docs=amount <= 100"})
	if len(got) != 2 || got[0].Column != "dept" || got[1].Expr != "amount <= 100" {
		t.Fatalf("mixed rules = %+v", got)
	}
}
