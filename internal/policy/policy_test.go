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
	stripped := string(p.Strip("docs", mine))
	if strings.Contains(stripped, "card_no") || strings.Contains(stripped, "6222") {
		t.Fatalf("hidden column not stripped: %s", stripped)
	}
	if string(p.Strip("orders", mine)) != string(mine) {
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
