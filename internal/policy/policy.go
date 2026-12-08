package policy

// 行级 / 列级访问策略的公共定义。
//
// 放独立包的原因很实际：engine 要在 Key 记录里存策略，sqlcore 要在 Store 层执行策略，
// 而 sqlcore 已经 import 了 engine（引擎适配层），engine 不能再反向 import sqlcore。
// 两边共用一份类型，避免「存进去的和执行的不是同一套字段」。
//
// 行规则有两档：
//   - 单列比较（Column + Op + Values）：求值就是一次比较，读写两侧同一个函数，最不容易走样；
//   - 表达式（Expr）：`dept_id = 3 OR owner = 'me'`、`amount <= 10000`、`id IN (SELECT ...)`。
//     表达式不在这里求值——policy 包不能 import sqlcore（会成环），它只存字符串；
//     真正的编译与逐行求值在 sqlcore.PolicyStore（见 rowpolicy.go），编译器就是执行器自己，
//     所以函数、跨列、比较、子查询的语义与 SQL 里写同一句话完全一致。
//
// 列掩码与列隐藏是两件事，必须分开说：
//   - 隐藏（Mask 为空）：值从结果里消失，语句里点名这一列直接 403；
//   - 掩码（Mask 非空）：值被替换成掩码，语句可以点名，但拿到的永远是掩码。
// 两种都不允许写：写进去读不回来（或读回来是掩码）比拒绝更危险，会让人以为存上了。

import (
	"crypto/sha256"
	"encoding/hex"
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
	OpEq        = "="
	OpNe        = "!="
	OpLt        = "<"
	OpLe        = "<="
	OpGt        = ">"
	OpGe        = ">="
	OpIn        = "in"
	OpNotIn     = "not in"
	MaskFull    = "full"     // 整个值变成 ***
	MaskLast4   = "last4"    // 保留末 4 位，其余用 * 盖住（长度不保留）
	MaskEmail   = "email"    // 保留首字母与域名：a***@example.com
	MaskKeep    = "keep:"    // keep:N 保留前 N 位，其余 * 补齐（长度保留）
	MaskTail    = "tail:"    // tail:N 保留后 N 位，其余 * 补齐（长度保留）
	MaskPattern = "pattern:" // pattern:XXX-****-XXXX，X 保留该位、* 遮住、其余字面量照抄
	MaskHash    = "hash"     // sha256(值) 前 16 位：同值可比对、不可反推
)

// RowRule 是一条行级规则：table 里 column 的值必须满足 op 与 value(s)。
type RowRule struct {
	Table  string   `json:"table"`
	Column string   `json:"column"`
	Op     string   `json:"op,omitempty"`
	Values []string `json:"values,omitempty"`
	Value  string   `json:"value,omitempty"`
	// Expr 非空时按表达式求值，Column/Op/Values 忽略：
	// `status = 'paid' AND amount >= 100`、`dept_id IN (SELECT id FROM departments WHERE ...)`。
	// 列名按 doc 的键（不分大小写），缺列当 NULL。
	Expr string `json:"expr,omitempty"`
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
	s := strings.ToLower(strings.TrimSpace(m))
	switch s {
	case "":
		return "", nil
	case MaskFull, "***":
		return MaskFull, nil
	case MaskLast4:
		return MaskLast4, nil
	case MaskEmail:
		return MaskEmail, nil
	case MaskHash:
		return MaskHash, nil
	}
	if n, ok := maskCount(s, MaskKeep); ok {
		return MaskKeep + n, nil
	}
	if n, ok := maskCount(s, MaskTail); ok {
		return MaskTail + n, nil
	}
	if strings.HasPrefix(s, MaskPattern) {
		tmpl := strings.TrimSpace(s[len(MaskPattern):])
		if err := checkPattern(tmpl); err != nil {
			return "", err
		}
		return MaskPattern + tmpl, nil
	}
	return "", fmt.Errorf("unknown mask %q (want full / last4 / email / hash / keep:N / tail:N / pattern:<模板>)", m)
}

// maskCount 解析 keep:N / tail:N 里的位数（1..64）。
func maskCount(s, prefix string) (string, bool) {
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	n, err := strconv.Atoi(strings.TrimSpace(s[len(prefix):]))
	if err != nil || n <= 0 || n > 64 {
		return "", false
	}
	return strconv.Itoa(n), true
}

// checkPattern 校验掩码模板：只允许 X（保留）、*（遮住）与常见分隔符。
// 不认识的字符一律拒绝：掩码模板会原样出现在结果里，允许任意字符等于让「掩码」
// 变成一段可以夹带内容的输出。
func checkPattern(tmpl string) error {
	if tmpl == "" {
		return fmt.Errorf("empty mask pattern")
	}
	if len(tmpl) > 64 {
		return fmt.Errorf("mask pattern too long (%d chars, max 64)", len(tmpl))
	}
	for _, r := range tmpl {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			// 字面量字符（如分隔符位置上的固定前缀）允许，但会原样输出。
		case r == 'x', r == '*', r == '-', r == '_', r == '.', r == '/', r == ' ', r == ':', r == '#', r == '@':
		default:
			return fmt.Errorf("mask pattern contains unsupported character %q", r)
		}
	}
	if !strings.Contains(tmpl, "x") {
		return fmt.Errorf("mask pattern must contain at least one x (a keep position)")
	}
	if !strings.Contains(tmpl, "*") {
		// 全是 x 的模板等于「原样输出」，那不叫掩码。
		return fmt.Errorf("mask pattern must contain at least one * (a hidden position)")
	}
	return nil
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

// AllowsValue 判定一个列值是否满足这条单列规则（执行层复用同一判定，不另写一遍）。
func (r RowRule) AllowsValue(got string, present bool) bool {
	return r.eval(got, present)
}

// AllowsRow 判断一行是否落在策略内：同一张表的多条规则是「与」。
//
// 表达式规则（RowRule.Expr）在这里判不了——它需要执行器的表达式求值（函数、子查询）。
// 所以本函数遇到表达式规则时返回 false（拒绝），把「能不能看」交给 sqlcore.PolicyStore，
// 它才是执行期的判定点。声明路径（写校验）宁可拒绝，也不会因为漏判而放行。
func (p Policy) AllowsRow(table string, doc json.RawMessage) bool {
	rs := p.RowsFor(table)
	if len(rs) == 0 {
		return true
	}
	for _, r := range rs {
		if r.Expr != "" {
			return false
		}
		got, ok := docField(doc, r.Column)
		if !r.eval(got, ok) {
			return false
		}
	}
	return true
}

// RowExprsFor 返回某张表上的表达式规则（RowRule.Expr 非空）。
func (p Policy) RowExprsFor(table string) []string {
	var out []string
	for _, r := range p.Rows {
		if r.Table == table && r.Expr != "" {
			out = append(out, r.Expr)
		}
	}
	return out
}

// HasRowExpr 报告策略里是否有任何表达式规则。
func (p Policy) HasRowExpr() bool {
	for _, r := range p.Rows {
		if r.Expr != "" {
			return true
		}
	}
	return false
}

// maskValue 按算法把一个值替换成掩码。任何异常输入都退化成 ***，绝不放行原值。
//
// 三档强度，选的时候要清楚：
//   - full / last4 / email：不保留长度（last4 前缀固定 4 个星号），泄漏最少；
//   - keep:N / tail:N / pattern：保留长度与部分字符，能看清格式（客服核对卡尾、
//     前端展示 138****8000），代价是长度与格式本身成了信息；
//   - hash：没法反查，也无法看出格式，但同值恒等——它给的是「可比对」而不是「看不见」。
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
	case MaskHash:
		sum := sha256.Sum256([]byte(v))
		return "#" + hex.EncodeToString(sum[:8])
	}
	if n, ok := maskCount(mask, MaskKeep); ok {
		return keepHead(v, atoi(n))
	}
	if n, ok := maskCount(mask, MaskTail); ok {
		return keepTail(v, atoi(n))
	}
	if strings.HasPrefix(mask, MaskPattern) {
		return applyPattern(strings.TrimPrefix(mask, MaskPattern), v)
	}
	return "***"
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// keepHead / keepTail 保留一侧的 n 位，其余补 *（长度保留）。
// 值比 n 短时整串遮住：`keep:6` 遇到 3 位的值，露出全部等于没遮。
func keepHead(v string, n int) string {
	if n <= 0 || len(v) <= n {
		return strings.Repeat("*", len(v))
	}
	return v[:n] + strings.Repeat("*", len(v)-n)
}

func keepTail(v string, n int) string {
	if n <= 0 || len(v) <= n {
		return strings.Repeat("*", len(v))
	}
	return strings.Repeat("*", len(v)-n) + v[len(v)-n:]
}

// applyPattern 按模板输出：x 保留对应的输入位、* 遮住对应的输入位、其他字面量照抄。
//
// 关键约定：**字面量不消耗输入位**。`pattern:xxxx-****-****-xxxx` 对 16 位卡号
// 输出 `6222-****-****-1111`，分隔符是按模板插入的装饰，不是「第 5 个字符必须也是 -」。
// 按字符位置硬对齐会让「带分隔符的模板」与「不带分隔符的值」永远错位一位。
//
// 输入比模板的数据位短：整串遮住（长度按输入）。否则 keep 语义会变成
// 「值越短露得越多」——3 位的值遇到 keep:6 直接全露，这不能接受。
func applyPattern(tmpl, v string) string {
	slots := 0
	for i := 0; i < len(tmpl); i++ {
		if tmpl[i] == 'x' || tmpl[i] == '*' {
			slots++
		}
	}
	if slots == 0 || len(v) < slots {
		return strings.Repeat("*", len(v))
	}
	var b strings.Builder
	pos := 0
	for i := 0; i < len(tmpl); i++ {
		switch tmpl[i] {
		case 'x':
			b.WriteByte(v[pos])
			pos++
		case '*':
			b.WriteByte('*')
			pos++
		default:
			b.WriteByte(tmpl[i])
		}
	}
	for ; pos < len(v); pos++ {
		b.WriteByte('*')
	}
	return b.String()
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

// CheckWriteColumns 校验写入没有碰到隐藏列或掩码列。
// 与行规则分开，是因为执行层要自己判定行（表达式规则要执行器才算得出来）。
func (p Policy) CheckWriteColumns(table string, doc json.RawMessage) error {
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
	return nil
}

// CheckWrite 校验一次写入是否被允许：行必须满足全部行规则，且不能写隐藏/掩码列。
// 表达式规则判不了，遇到就直接拒绝——执行层（sqlcore.PolicyStore）走的是
// CheckWriteColumns + 自己的行判定，不会经过这里。
func (p Policy) CheckWrite(table, id string, doc json.RawMessage) error {
	if err := p.CheckWriteColumns(table, doc); err != nil {
		return err
	}
	if !p.AllowsRow(table, doc) {
		return fmt.Errorf("%w: row %q of %q is outside your key policy", ErrForbidden, id, table)
	}
	return nil
}

// HiddenByTable 返回「表 → 被隐藏列集合」，用于按表归属精确判定列级拒绝。
// 表名与列名都是小写：SQL 层解析出来的归属名已归一。
func (p Policy) HiddenByTable() map[string]map[string]bool {
	var out map[string]map[string]bool
	for _, c := range p.Cols {
		if c.Mask != "" {
			continue
		}
		t := strings.ToLower(c.Table)
		if out == nil {
			out = map[string]map[string]bool{}
		}
		if out[t] == nil {
			out[t] = map[string]bool{}
		}
		for _, col := range c.Columns {
			out[t][strings.ToLower(col)] = true
		}
	}
	return out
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
