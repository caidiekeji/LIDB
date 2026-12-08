package policy

// 行级 / 列级访问策略的公共定义。
//
// 放独立包的原因很实际：engine 要在 Key 记录里存策略，sqlcore 要在 Store 层执行策略，
// 而 sqlcore 已经 import 了 engine（引擎适配层），engine 不能再反向 import sqlcore。
// 两边共用一份类型，避免「存进去的和执行的不是同一套字段」。
//
// 行规则为什么只做「单列 + 一个比较符」：这组操作符的求值就是一次比较，读写两侧用
// 同一个函数判定，不存在「SELECT 过滤对了、写校验漏了」的空间。任意表达式（函数、
// 子查询、跨行聚合）无法用一次比较证明，只能变成 SQL 注入，漏一条就是静默越权。
//
// 列掩码与列隐藏是两件事，必须分开说：
//   - 隐藏（Mask 为空）：值从结果里消失，语句里点名这一列直接 403；
//   - 掩码（Mask 非空）：值被替换成掩码，语句可以点名，但拿到的永远是掩码。
// 两种都不允许写：写进去读不回来（或读回来是掩码）比拒绝更危险，会让人以为存上了。

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ErrForbidden 表示越过了 Key 的行/列策略。
var ErrForbidden = fmt.Errorf("policy: forbidden by key policy")

// 行规则支持的操作符。空字符串等价于 "="，是为了读得动 0.17.0 存下的旧策略
// （那时只有 values，没有 op 字段）。
const (
	OpEq      = "="
	OpNe      = "!="
	OpLt      = "<"
	OpLe      = "<="
	OpGt      = ">"
	OpGe      = ">="
	OpIn      = "in"
	OpNotIn   = "not in"
	MaskFull  = "full"  // 整个值变成 ***
	MaskLast4 = "last4" // 保留末 4 位，其余用 * 盖住
	MaskEmail = "email" // 保留首字母与域名：a***@example.com
)

// RowRule 是一条行级规则：table 里 column 的值必须满足 op 与 value(s)。
type RowRule struct {
	Table  string   `json:"table"`
	Column string   `json:"column"`
	Op     string   `json:"op,omitempty"`
	Values []string `json:"values,omitempty"`
	Value  string   `json:"value,omitempty"`
}

// ColRule 是列级规则：隐藏（Mask 为空）或掩码（Mask 取 Mask* 常量）。
type ColRule struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	Mask    string   `json:"mask,omitempty"`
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

// ColsFor 返回某张表里被隐藏（不是掩码）的列，小写键。
func (p Policy) ColsFor(table string) map[string]bool {
	var out map[string]bool
	for _, c := range p.Cols {
		if c.Table != table || c.Mask != "" {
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

// MasksFor 返回某张表的掩码规则：小写列名 → 掩码算法。
func (p Policy) MasksFor(table string) map[string]string {
	var out map[string]string
	for _, c := range p.Cols {
		if c.Table != table || c.Mask == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		for _, col := range c.Columns {
			out[strings.ToLower(col)] = c.Mask
		}
	}
	return out
}

// NormalizedMask 把用户写的掩码算法归一化；空串表示隐藏，未知算法报错。
// 不认识的算法一律拒绝：静默当成 full 会让人以为「只是遮一下」。
func NormalizedMask(m string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "":
		return "", nil
	case MaskFull, "***":
		return MaskFull, nil
	case MaskLast4:
		return MaskLast4, nil
	case MaskEmail:
		return MaskEmail, nil
	}
	return "", fmt.Errorf("unknown mask %q (want full / last4 / email)", m)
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

// op 返回规范化后的操作符。
func (r RowRule) op() string {
	o := strings.ToLower(strings.TrimSpace(r.Op))
	if o == "" {
		if r.Value != "" && len(r.Values) == 0 {
			return OpEq
		}
		if len(r.Values) > 1 {
			return OpIn
		}
		return OpEq
	}
	return o
}

// wanted 返回比较用的目标值（in / not in 之外的规则只有一个）。
func (r RowRule) wanted() string {
	if r.Value != "" {
		return r.Value
	}
	if len(r.Values) > 0 {
		return r.Values[0]
	}
	return ""
}

// cmpValue 比较两个值：规则值是数字时按数值比（行值不是数字则不可比），否则按字典序。
// 关键点：规则写 `amount>=1000` 而某行 amount 是 "abc"，必须判为不匹配，
// 不能因为 "a" > "1" 就放行——那是把「范围规则」变成「什么都放行」。
func cmpValue(got, want string) (int, bool) {
	w, err := strconv.ParseFloat(strings.TrimSpace(want), 64)
	if err != nil {
		return strings.Compare(got, want), true
	}
	g, err := strconv.ParseFloat(strings.TrimSpace(got), 64)
	if err != nil {
		return 0, false
	}
	switch {
	case g < w:
		return -1, true
	case g > w:
		return 1, true
	}
	return 0, true
}

// eval 判断一行的某列是否满足规则。缺列一律不满足（宁严不漏），
// 包括 != 与 not in：缺失不等于「不匹配」，而是「无法证明它属于你」。
func (r RowRule) eval(got string, present bool) bool {
	if !present {
		return false
	}
	switch r.op() {
	case OpEq:
		return got == r.wanted()
	case OpNe:
		return got != r.wanted()
	case OpIn:
		for _, v := range r.Values {
			if got == v {
				return true
			}
		}
		return false
	case OpNotIn:
		for _, v := range r.Values {
			if got == v {
				return false
			}
		}
		return true
	case OpLt, OpLe, OpGt, OpGe:
		c, ok := cmpValue(got, r.wanted())
		if !ok {
			return false
		}
		switch r.op() {
		case OpLt:
			return c < 0
		case OpLe:
			return c <= 0
		case OpGt:
			return c > 0
		default:
			return c >= 0
		}
	}
	return false
}

// AllowsRow 判断一行是否落在策略内：同一张表的多条规则是「与」。
func (p Policy) AllowsRow(table string, doc json.RawMessage) bool {
	rs := p.RowsFor(table)
	if len(rs) == 0 {
		return true
	}
	for _, r := range rs {
		got, ok := docField(doc, r.Column)
		if !r.eval(got, ok) {
			return false
		}
	}
	return true
}

// maskValue 按算法把一个值替换成掩码。任何异常输入都退化成 ***，绝不放行原值。
func maskValue(mask, v string) string {
	switch mask {
	case MaskLast4:
		if len(v) <= 4 {
			return "***"
		}
		// 长度不保留：前缀固定 4 个星号，免得「掩码长度」本身泄漏信息。
		return "****" + v[len(v)-4:]
	case MaskEmail:
		at := strings.LastIndex(v, "@")
		if at <= 0 || at == len(v)-1 {
			return "***"
		}
		return v[:1] + "***" + v[at:]
	default:
		return "***"
	}
}

// Apply 返回按策略处理过的 doc：隐藏列被删除，掩码列被替换成掩码。
// 用 map 重新序列化会丢键顺序（无意义），但会丢重复键——重复键本身就该由写入路径拒绝。
func (p Policy) Apply(table string, doc json.RawMessage) json.RawMessage {
	hide := p.ColsFor(table)
	masks := p.MasksFor(table)
	if len(hide) == 0 && len(masks) == 0 {
		return doc
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		// 无法解析就没法裁剪：整份返回空对象，而不是原样返回。
		// 原样返回会让「策略 Key 读到未裁剪数据」这种事悄悄发生。
		return json.RawMessage(`{}`)
	}
	changed := false
	for k, raw := range m {
		lk := strings.ToLower(k)
		if hide[lk] {
			delete(m, k)
			changed = true
			continue
		}
		if mask, ok := masks[lk]; ok {
			var v any
			var s string
			if json.Unmarshal(raw, &v) == nil {
				switch x := v.(type) {
				case string:
					s = x
				case nil:
					s = ""
				default:
					s = string(raw)
				}
			}
			b, err := json.Marshal(maskValue(mask, s))
			if err != nil {
				b = []byte(`"***"`)
			}
			m[k] = b
			changed = true
		}
	}
	if !changed {
		return doc
	}
	out, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

// DeniedColumnIn 返回 cols 里第一个被隐藏的列名（小写比较）；没有则返回空串。
// 只看「列名是否出现在语句里」，不判断它属于哪张表——保守但不会漏。
// 掩码列不参与：它允许出现在语句里，值与写入由 Apply / CheckWrite 处理。
func (p Policy) DeniedColumnIn(cols []string) string {
	if len(p.Cols) == 0 {
		return ""
	}
	denied := map[string]bool{}
	for _, cr := range p.Cols {
		if cr.Mask != "" {
			continue
		}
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

// CheckWrite 校验一次写入是否被允许：行必须满足全部行规则，且不能写隐藏/掩码列。
func (p Policy) CheckWrite(table, id string, doc json.RawMessage) error {
	hide := p.ColsFor(table)
	masks := p.MasksFor(table)
	if len(hide) > 0 || len(masks) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(doc, &m); err == nil {
			for k := range m {
				lk := strings.ToLower(k)
				if hide[lk] {
					return fmt.Errorf("%w: column %q of %q is hidden by your key policy", ErrForbidden, k, table)
				}
				if _, ok := masks[lk]; ok {
					return fmt.Errorf("%w: column %q of %q is masked on your key; writing it would overwrite the real value", ErrForbidden, k, table)
				}
			}
		}
	}
	if !p.AllowsRow(table, doc) {
		return fmt.Errorf("%w: row %q of %q is outside your key policy", ErrForbidden, id, table)
	}
	return nil
}

// MaskedColumns 返回全库所有被掩码的列名（小写）。
// 只用于「这一列在语句里出现的位置是否安全」的判断，不区分表——与其他列名判定同口径。
func (p Policy) MaskedColumns() map[string]bool {
	var out map[string]bool
	for _, c := range p.Cols {
		if c.Mask == "" {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		for _, col := range c.Columns {
			out[strings.ToLower(col)] = true
		}
	}
	return out
}
