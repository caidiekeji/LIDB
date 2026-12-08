package policy

// 行级 / 列级访问策略的公共定义。
//
// 放独立包的原因很实际：engine 要在 Key 记录里存策略，sqlcore 要在 Store 层执行策略，
// 而 sqlcore 已经 import 了 engine（引擎适配层），engine 不能再反向 import sqlcore。
// 两边共用一份类型，避免「存进去的和执行的不是同一套字段」。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ErrForbidden 表示越过了 Key 的行/列策略。
var ErrForbidden = fmt.Errorf("policy: forbidden by key policy")

// RowRule 是一行级等值规则：table 里 column 的值必须落在 values 中。
// 只支持等值是可验证性换来的：更复杂的表达式策略很难证明「真的拦得住」。
type RowRule struct {
	Table  string   `json:"table"`
	Column string   `json:"column"`
	Values []string `json:"values"`
}

// ColRule 是列级拒绝规则：这些列对持有该策略的 Key 不可见、不可写。
type ColRule struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

// Policy 是一个 Key 的访问策略。零值表示不限制。
type Policy struct {
	Rows []RowRule `json:"rows,omitempty"`
	Cols []ColRule `json:"cols,omitempty"`
}

// Empty 报告这份策略是否什么都没限制。
func (p Policy) Empty() bool { return len(p.Rows) == 0 && len(p.Cols) == 0 }

// RowsFor / ColsFor 取某张表的规则。
func (p Policy) RowsFor(table string) []RowRule {
	var out []RowRule
	for _, r := range p.Rows {
		if r.Table == table {
			out = append(out, r)
		}
	}
	return out
}

func (p Policy) ColsFor(table string) map[string]bool {
	var out map[string]bool
	for _, c := range p.Cols {
		if c.Table != table {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		for _, col := range c.Columns {
			// 列名统一小写：SQL 列名不区分大小写，而 JSON 的键区分——
			// 不归一化的话 `-deny-col docs.Card_No` 拦不住 `{"card_no":...}`。
			out[strings.ToLower(col)] = true
		}
	}
	return out
}

// docField 按字符串取出一列：数字/布尔按字面量比较，null 与缺失都视为空。
func docField(doc json.RawMessage, col string) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		return "", false
	}
	v, ok := m[col]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "", false
		}
		return string(b), true
	}
}

// allowRow 判断一行是否落在策略内。没有规则的列一律拒绝（宁严不漏）。
func (p Policy) AllowsRow(table string, doc json.RawMessage) bool {
	rs := p.RowsFor(table)
	if len(rs) == 0 {
		return true
	}
	for _, r := range rs {
		got, ok := docField(doc, r.Column)
		if !ok {
			return false
		}
		hit := false
		for _, want := range r.Values {
			if got == want {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// strip 删掉禁止的列，返回新的 doc；没有禁止列时原样返回。
// 用 map 重新序列化会丢键顺序（无意义），但会丢重复键——重复键本身就该由写入路径拒绝。
func (p Policy) Strip(table string, doc json.RawMessage) json.RawMessage {
	cols := p.ColsFor(table)
	if len(cols) == 0 {
		return doc
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		return doc
	}
	changed := false
	for k := range m {
		if cols[strings.ToLower(k)] {
			delete(m, k)
			changed = true
		}
	}
	if !changed {
		return doc
	}
	out, err := json.Marshal(m)
	if err != nil {
		return doc
	}
	return out
}

// DeniedColumnIn 返回 cols 里第一个被禁止的列名（小写比较）；没有则返回空串。
// 只看「列名是否出现在语句里」，不判断它属于哪张表——保守但不会漏。
func (p Policy) DeniedColumnIn(cols []string) string {
	if len(p.Cols) == 0 {
		return ""
	}
	denied := map[string]bool{}
	for _, cr := range p.Cols {
		for _, c := range cr.Columns {
			denied[strings.ToLower(c)] = true
		}
	}
	for _, c := range cols {
		if denied[strings.ToLower(c)] {
			return c
		}
	}
	return ""
}

// checkWrite 校验一次写入是否被允许：行键必须在策略内，且不能写被禁止的列。
func (p Policy) CheckWrite(table, id string, doc json.RawMessage) error {
	if len(p.ColsFor(table)) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(doc, &m); err == nil {
			cols := p.ColsFor(table)
			for k := range m {
				if cols[strings.ToLower(k)] {
					return fmt.Errorf("%w: column %q of %q is hidden by your key policy", ErrForbidden, k, table)
				}
			}
		}
	}
	if !p.AllowsRow(table, doc) {
		return fmt.Errorf("%w: row %q of %q is outside your key policy", ErrForbidden, id, table)
	}
	return nil
}

