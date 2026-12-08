package policy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAllowsRowAndStrip(t *testing.T) {
	p := Policy{
		Rows: []RowRule{{Table: "docs", Column: "tenant", Values: []string{"acme", "acme-sg"}}},
		Cols: []ColRule{{Table: "docs", Columns: []string{"card_no"}}},
	}
	mine := json.RawMessage(`{"tenant":"acme","card_no":"6222","n":1}`)
	other := json.RawMessage(`{"tenant":"beta","n":2}`)
	if !p.AllowsRow("docs", mine) {
		t.Fatal("own row should be allowed")
	}
	if p.AllowsRow("docs", other) {
		t.Fatal("foreign row should be denied")
	}
	// 别的表不受这条规则影响
	if !p.AllowsRow("orders", other) {
		t.Fatal("rules must be per table")
	}
	// 缺列 = 不匹配（宁严不漏）
	if p.AllowsRow("docs", json.RawMessage(`{"n":1}`)) {
		t.Fatal("missing rule column should be denied")
	}
	// 数字值按字面量比较
	p2 := Policy{Rows: []RowRule{{Table: "t", Column: "n", Values: []string{"7"}}}}
	if !p2.AllowsRow("t", json.RawMessage(`{"n":7}`)) {
		t.Fatal("numeric literal should compare as text")
	}
	stripped := string(p.Apply("docs", mine))
	if strings.Contains(stripped, "card_no") || strings.Contains(stripped, "6222") {
		t.Fatalf("hidden column not stripped: %s", stripped)
	}
	if string(p.Apply("orders", mine)) != string(mine) {
		t.Fatal("strip must not touch other tables")
	}
}

func TestCheckWriteAndDeniedColumn(t *testing.T) {
	p := Policy{
		Rows: []RowRule{{Table: "docs", Column: "tenant", Values: []string{"acme"}}},
		Cols: []ColRule{{Table: "docs", Columns: []string{"Card_No"}}},
	}
	if err := p.CheckWrite("docs", "x", json.RawMessage(`{"tenant":"acme","n":1}`)); err != nil {
		t.Fatalf("own-tenant write rejected: %v", err)
	}
	if err := p.CheckWrite("docs", "x", json.RawMessage(`{"tenant":"beta"}`)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign write = %v, want ErrForbidden", err)
	}
	if err := p.CheckWrite("docs", "x", json.RawMessage(`{"tenant":"acme","card_no":"1"}`)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writing a hidden column = %v, want ErrForbidden", err)
	}
	// 列名大小写不敏感
	if bad := p.DeniedColumnIn([]string{"id", "CARD_NO"}); bad == "" {
		t.Fatal("case-insensitive column match failed")
	}
	if bad := p.DeniedColumnIn([]string{"id", "n"}); bad != "" {
		t.Fatalf("unexpected denied column %q", bad)
	}
}

// 范围规则：数字按数值比，OCR 风格的怪值不能被「字典序」放行。
func TestRangeRules(t *testing.T) {
	p := Policy{Rows: []RowRule{
		{Table: "orders", Column: "amount", Op: OpGe, Value: "1000"},
		{Table: "orders", Column: "status", Op: OpIn, Values: []string{"paid", "shipped"}},
	}}
	ok := func(doc string) bool { return p.AllowsRow("orders", json.RawMessage(doc)) }
	if !ok(`{"amount":1000,"status":"paid"}`) {
		t.Fatal("boundary 1000 must pass >=")
	}
	if ok(`{"amount":999,"status":"paid"}`) {
		t.Fatal("999 must fail >=")
	}
	if ok(`{"amount":5000,"status":"refunded"}`) {
		t.Fatal("status not in list must fail")
	}
	// 关键：规则是数值，行值是文本 → 必须拒绝，不能靠字符串字典序放行
	if ok(`{"amount":"abc","status":"paid"}`) {
		t.Fatal("non-numeric value must not pass a numeric range rule")
	}
	if ok(`{"status":"paid"}`) {
		t.Fatal("missing column must fail")
	}
	// 字符串范围按字典序
	p2 := Policy{Rows: []RowRule{{Table: "t", Column: "day", Op: OpGe, Value: "2026-01-01"}}}
	if !p2.AllowsRow("t", json.RawMessage(`{"day":"2026-03-01"}`)) {
		t.Fatal("string range should compare lexicographically")
	}
	if p2.AllowsRow("t", json.RawMessage(`{"day":"2025-12-31"}`)) {
		t.Fatal("string range should exclude earlier date")
	}
	// != / not in
	p3 := Policy{Rows: []RowRule{
		{Table: "t", Column: "a", Op: OpNe, Value: "x"},
		{Table: "t", Column: "b", Op: OpNotIn, Values: []string{"p", "q"}},
	}}
	if p3.AllowsRow("t", json.RawMessage(`{"a":"x","b":"r"}`)) {
		t.Fatal("!= should reject equal value")
	}
	if p3.AllowsRow("t", json.RawMessage(`{"a":"y","b":"p"}`)) {
		t.Fatal("not in should reject listed value")
	}
	if !p3.AllowsRow("t", json.RawMessage(`{"a":"y","b":"r"}`)) {
		t.Fatal("y/r should pass")
	}
	// 缺列时 != 也拒绝：无法证明这一行属于你
	if p3.AllowsRow("t", json.RawMessage(`{"b":"r"}`)) {
		t.Fatal("missing column must fail even for !=")
	}
}

// 列掩码：值被替换，字段保留；掩码不参与「列名出现即 403」，但禁止写入。
func TestColumnMask(t *testing.T) {
	p := Policy{Cols: []ColRule{
		{Table: "docs", Columns: []string{"card_no"}, Mask: MaskLast4},
		{Table: "docs", Columns: []string{"email"}, Mask: MaskEmail},
		{Table: "docs", Columns: []string{"secret"}}, // 隐藏
	}}
	doc := json.RawMessage(`{"id":"a1","card_no":"6222021234561111","email":"alice@example.com","secret":"s3"}`)
	out := string(p.Apply("docs", doc))
	for _, want := range []string{`"card_no":"****1111"`, `"email":"a***@example.com"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("masked doc missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "6222021234561111") || strings.Contains(out, "s3") {
		t.Fatalf("raw value leaked: %s", out)
	}
	// 掩码列可以出现在语句里，隐藏列不行
	if got := p.DeniedColumnIn([]string{"card_no", "email"}); got != "" {
		t.Fatalf("masked column must not be denied, got %q", got)
	}
	if got := p.DeniedColumnIn([]string{"card_no", "secret"}); got != "secret" {
		t.Fatalf("hidden column should be denied, got %q", got)
	}
	// 写掩码列会被拒绝（否则一次 UPDATE 就把真值覆盖成 "****1111"）
	if err := p.CheckWrite("docs", "a1", json.RawMessage(`{"card_no":"6222"}`)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("writing masked col = %v, want ErrForbidden", err)
	}
	// 短值与怪值
	if got := maskValue(MaskLast4, "123"); got != "***" {
		t.Fatalf("short value mask = %q", got)
	}
	if got := maskValue(MaskEmail, "not-an-email"); got != "***" {
		t.Fatalf("non-email mask = %q", got)
	}
	// 纯数字/布尔值的掩码不会 panic，且一定不是原值
	for _, s := range []string{`{"card_no":6222021234561111}`, `{"card_no":true}`, `{"card_no":null}`} {
		got := string(p.Apply("docs", json.RawMessage(s)))
		if strings.Contains(got, "6222021234561111") {
			t.Fatalf("numeric raw value leaked: %s", got)
		}
	}
	// 解析不了的 doc 不能原样返回
	if got := string(p.Apply("docs", json.RawMessage(`not json`))); got != "{}" {
		t.Fatalf("unparsable doc = %q, want {}", got)
	}
	if _, err := NormalizedMask("bogus"); err == nil {
		t.Fatal("unknown mask must be rejected, not silently treated as full")
	}
}

// 自定义掩码：keep:N / tail:N / pattern / hash。
// 这几种会保留长度或格式，是明确的取舍（客服核对卡尾、前端展示 138****8000），
// 但必须在「值比位数短」时整串遮住——否则 keep:6 遇到 3 位的值等于没遮。
func TestCustomMask(t *testing.T) {
	cases := []struct{ mask, in, want string }{
		{"keep:3", "13800008000", "138********"},
		{"keep:6", "12345", "*****"},             // 比位数短：整串遮
		{"tail:4", "13800008000", "*******8000"}, // 与 last4 不同：保留长度
		{"pattern:xxxx-****-****-xxxx", "6222021234561111", "6222-****-****-1111"},
		{"pattern:xxx***", "ab", "**"}, // 短于模板数据位：整串遮
		{"pattern:xxx***", "abcdef", "abc***"},
		{"pattern:xxx***", "abcdefgh", "abc*****"}, // 超出模板的部分一律遮
		{"full", "whatever", "***"},
	}
	for _, c := range cases {
		if got := maskValue(c.mask, c.in); got != c.want {
			t.Fatalf("maskValue(%q, %q) = %q, want %q", c.mask, c.in, got, c.want)
		}
	}
	// hash：同值恒等、不同值不同、不回显原值
	h1 := maskValue(MaskHash, "6222021234561111")
	h2 := maskValue(MaskHash, "6222021234561111")
	h3 := maskValue(MaskHash, "6222021234561112")
	if h1 != h2 || h1 == h3 || strings.Contains(h1, "6222") || len(h1) != 17 {
		t.Fatalf("hash mask = %q %q %q", h1, h2, h3)
	}

	// 归一化：大小写、*** 视为 full、非法值必须报错而不是静默当成 full
	for _, in := range []string{"FULL", "***", " Keep:4 ", "TAIL:9", "pattern:XX-**", "hash"} {
		if _, err := NormalizedMask(in); err != nil {
			t.Fatalf("NormalizedMask(%q) = %v", in, err)
		}
	}
	for _, in := range []string{"keep:0", "keep:99", "tail:x", "pattern:", "pattern:xxxx", "pattern:xx$xx", "keep", "sha1"} {
		if got, err := NormalizedMask(in); err == nil {
			t.Fatalf("NormalizedMask(%q) should fail, got %q", in, got)
		}
	}

	// 端到端：掩码列在结果里是新格式，真值不出现
	p := Policy{Cols: []ColRule{
		{Table: "docs", Columns: []string{"mobile"}, Mask: "keep:3"},
		{Table: "docs", Columns: []string{"pan"}, Mask: "pattern:xxxx-****-****-xxxx"},
	}}
	out := string(p.Apply("docs", json.RawMessage(`{"id":"a1","mobile":"13800008000","pan":"6222021234561111"}`)))
	for _, want := range []string{`"mobile":"138********"`, `"pan":"6222-****-****-1111"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("custom mask missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "13800008000") || strings.Contains(out, "6222021234561111") {
		t.Fatalf("raw value leaked: %s", out)
	}
}
