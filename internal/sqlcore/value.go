package sqlcore

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ValKind 是单元格的值类型。只保留这几种：SQL 子集不需要更细的类型系统。
type ValKind uint8

const (
	KNull ValKind = iota
	KInt
	KFloat
	KText
	KBool
	KJSON // 文档里嵌套的对象/数组，SQL 里当不透明值
	KDec  // 定点小数：I 存放大 1e6 倍后的整数，加减乘除精确到 6 位
)

// decScale 是定点小数的标度：1e6，即 6 位小数。
const decScale int64 = 1000000

// Value 是执行期的标量。用结构体而不是 interface{}，避免到处类型断言。
type Value struct {
	K ValKind
	I int64
	F float64
	S string
	B bool
}

func NullVal() Value            { return Value{K: KNull} }
func IntVal(i int64) Value      { return Value{K: KInt, I: i} }
func FloatVal(f float64) Value  { return Value{K: KFloat, F: f} }
func TextVal(s string) Value    { return Value{K: KText, S: s} }
func BoolVal(b bool) Value      { return Value{K: KBool, B: b} }
func JSONVal(s string) Value    { return Value{K: KJSON, S: s} }
func DecVal(scaled int64) Value { return Value{K: KDec, I: scaled} }

// ParseDec 严格解析十进制文本成定点值，超出 6 位的部分四舍五入。
func ParseDec(s string) (Value, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Value{}, fmt.Errorf("empty decimal")
	}
	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	if intPart == "" && fracPart == "" {
		return Value{}, fmt.Errorf("%q is not a decimal", s)
	}
	var ip int64
	if intPart != "" {
		n, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("%q is not a decimal", s)
		}
		ip = n
	}
	// 小数部分补/截到 6 位
	roundUp := false
	if len(fracPart) > 6 {
		if fracPart[6] >= '5' {
			roundUp = true
		}
		fracPart = fracPart[:6]
	}
	for len(fracPart) < 6 {
		fracPart += "0"
	}
	var fp int64
	if fracPart != "" {
		n, err := strconv.ParseInt(fracPart, 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("%q is not a decimal", s)
		}
		fp = n
	}
	if roundUp {
		fp++
		if fp >= decScale {
			fp -= decScale
			ip++
		}
	}
	if ip > (1<<62)/decScale {
		return Value{}, fmt.Errorf("decimal %q out of range", s)
	}
	scaled := ip*decScale + fp
	if neg {
		scaled = -scaled
	}
	return DecVal(scaled), nil
}

// formatDec 输出定点小数：保留 6 位内部精度，展示时至少两位小数。
func formatDec(i int64, full bool) string {
	neg := i < 0
	if neg {
		i = -i
	}
	s := fmt.Sprintf("%d.%06d", i/decScale, i%decScale)
	if !full {
		s = strings.TrimRight(s, "0")
		if dot := strings.IndexByte(s, '.'); dot < 0 {
			s += ".00"
		} else if len(s)-dot-1 < 2 {
			s += strings.Repeat("0", 2-(len(s)-dot-1))
		}
	}
	if neg {
		s = "-" + s
	}
	return s
}

// IsNull 判断值是否 SQL NULL。
func (v Value) IsNull() bool { return v.K == KNull }

// Truth 返回 SQL 三值逻辑下的真值：known=false 表示「未知」（NULL 参与比较的结果）。
func (v Value) Truth() (t bool, known bool) {
	switch v.K {
	case KNull:
		return false, false
	case KBool:
		return v.B, true
	case KInt:
		return v.I != 0, true
	case KFloat:
		return v.F != 0, true
	case KText:
		return v.S != "", true
	}
	return false, true
}

// AsFloat 把数值转成 float64；非数值返回 ok=false。
func (v Value) AsFloat() (float64, bool) {
	switch v.K {
	case KInt:
		return float64(v.I), true
	case KDec:
		return float64(v.I) / float64(decScale), true
	case KFloat:
		return v.F, true
	case KBool:
		if v.B {
			return 1, true
		}
		return 0, true
	case KText:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v.S), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// Text 是协议层与 JSON 共用的字符串化。NULL 用空串表示由调用方决定是否替换。
func (v Value) Text() string {
	switch v.K {
	case KNull:
		return ""
	case KInt:
		return strconv.FormatInt(v.I, 10)
	case KFloat:
		return strconv.FormatFloat(v.F, 'g', -1, 64)
	case KBool:
		if v.B {
			return "t"
		}
		return "f"
	case KDec:
		return formatDec(v.I, false)
	case KText, KJSON:
		return v.S
	}
	return ""
}

// JSON 把值编码成文档字段。文本已经带引号时原样输出（KJSON），否则加引号。
func (v Value) JSON() json.RawMessage {
	switch v.K {
	case KNull:
		return json.RawMessage("null")
	case KInt:
		return json.RawMessage(strconv.FormatInt(v.I, 10))
	case KFloat:
		if math.IsNaN(v.F) || math.IsInf(v.F, 0) {
			return json.RawMessage("null")
		}
		return json.RawMessage(strconv.FormatFloat(v.F, 'g', -1, 64))
	case KBool:
		if v.B {
			return json.RawMessage("true")
		}
		return json.RawMessage("false")
	case KDec:
		// 定点数以字符串落盘，JSON 数字的 float64 往返会丢精度
		b, _ := json.Marshal(formatDec(v.I, true))
		return b
	case KJSON:
		return json.RawMessage(v.S)
	}
	b, _ := json.Marshal(v.S)
	return b
}

// cmpValues 比较两个值。返回 -1/0/1；incomparable 为 true 表示无法比较（类型不兼容或含 NULL），
// 这时 SQL 语义上结果是 UNKNOWN，走三值逻辑处理。
func cmpValues(a, b Value) (int, bool) {
	if a.K == KNull || b.K == KNull {
		return 0, true
	}
	// 一侧文本、另一侧数值：文本能解析成数值就按数值比，解析不了就 UNKNOWN。
	// 这条规则必须与「表 / 表达式策略」共享：PolicyStore 的表达式规则走的也是这个函数，
	// 如果这里退化成文本比较，把 amount 存成字符串 "5" 就能让 amount >= 1000 成立。
	if a.K == KText && isNumericKind(b.K) {
		if n, ok := numericText(a.S); ok {
			return cmpValues(n, b)
		}
		return 0, true
	}
	if b.K == KText && isNumericKind(a.K) {
		if n, ok := numericText(b.S); ok {
			return cmpValues(a, n)
		}
		return 0, true
	}
	// 定点：与整数、其它定点之间按标度后整数精确比较，避免 float64 末位误差
	if a.K == KDec || b.K == KDec {
		ai, aok := decOf(a)
		bi, bok := decOf(b)
		if aok && bok {
			switch {
			case ai < bi:
				return -1, false
			case ai > bi:
				return 1, false
			}
			return 0, false
		}
	}
	// 数值之间按数值比。类型不匹配（文本对数字、JSON 对数字）在上面已经返回 UNKNOWN，
	// 不再落到文本比较——「不猜」比「给出一个看起来对的结果」安全。
	if fa, oka := a.AsFloat(); oka && a.K != KText {
		if fb, okb := b.AsFloat(); okb && b.K != KText {
			switch {
			case fa < fb:
				return -1, false
			case fa > fb:
				return 1, false
			}
			return 0, false
		}
	}
	if a.K == KBool && b.K == KBool {
		switch {
		case a.B == b.B:
			return 0, false
		case !a.B:
			return -1, false
		}
		return 1, false
	}
	// 两边要么都是字符串，要么其它可文本化类型（JSON 等）：按文本序比较。
	if isTextualKind(a.K) && isTextualKind(b.K) {
		as, bs := a.Text(), b.Text()
		switch {
		case as < bs:
			return -1, false
		case as > bs:
			return 1, false
		}
		return 0, false
	}
	return 0, true
}

func isNumericKind(k ValKind) bool {
	return k == KInt || k == KDec || k == KFloat
}

func isTextualKind(k ValKind) bool {
	return k == KText || k == KJSON
}

// numericText 把「看起来像数字」的文本转成数值：先整数、再定点、最后浮点。
// 解析不出来返回 ok=false，调用方据此返回 UNKNOWN，而不是退回字符串比较。
func numericText(s string) (Value, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return Value{}, false
	}
	if i, err := strconv.ParseInt(t, 10, 64); err == nil {
		return IntVal(i), true
	}
	if d, err := ParseDec(t); err == nil {
		return Value{K: KDec, I: d.I}, true
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil {
		return FloatVal(f), true
	}
	return Value{}, false
}

// decOf 把整数/定点/十进制文本转成标度后的整数；浮点与其它类型返回 ok=false。
func decOf(v Value) (int64, bool) {
	switch v.K {
	case KDec:
		return v.I, true
	case KInt:
		if v.I > (1<<62)/decScale || v.I < -(1<<62)/decScale {
			return 0, false
		}
		return v.I * decScale, true
	case KText:
		d, err := ParseDec(v.S)
		if err != nil {
			return 0, false
		}
		return d.I, true
	}
	return 0, false
}

// Coerce 把值按列类型转换，写库前调用。类型不合法直接报错，不做静默截断。
func Coerce(v Value, typ string) (Value, error) {
	if v.K == KNull {
		return v, nil
	}
	switch typ {
	case "int":
		switch v.K {
		case KInt:
			return v, nil
		case KFloat:
			if v.F != math.Trunc(v.F) {
				return v, fmt.Errorf("sql: %v is not an integer", v.F)
			}
			return IntVal(int64(v.F)), nil
		case KBool:
			if v.B {
				return IntVal(1), nil
			}
			return IntVal(0), nil
		case KText:
			n, err := strconv.ParseInt(strings.TrimSpace(v.S), 10, 64)
			if err != nil {
				return v, fmt.Errorf("sql: %q is not an integer", v.S)
			}
			return IntVal(n), nil
		}
	case "float":
		if f, ok := v.AsFloat(); ok {
			return FloatVal(f), nil
		}
		return v, fmt.Errorf("sql: %q is not a number", v.Text())
	case "bool":
		switch v.K {
		case KBool:
			return v, nil
		case KInt:
			return BoolVal(v.I != 0), nil
		case KText:
			switch strings.ToLower(strings.TrimSpace(v.S)) {
			case "t", "true", "1", "yes":
				return BoolVal(true), nil
			case "f", "false", "0", "no":
				return BoolVal(false), nil
			}
		}
		return v, fmt.Errorf("sql: %q is not a boolean", v.Text())
	case "decimal":
		switch v.K {
		case KDec:
			return v, nil
		case KInt:
			if v.I > (1<<62)/decScale || v.I < -(1<<62)/decScale {
				return v, fmt.Errorf("sql: %d out of range for decimal", v.I)
			}
			return DecVal(v.I * decScale), nil
		case KFloat:
			return ParseDec(strconv.FormatFloat(v.F, 'f', 6, 64))
		case KText:
			return ParseDec(v.S)
		case KBool:
			if v.B {
				return DecVal(decScale), nil
			}
			return DecVal(0), nil
		}
		return v, fmt.Errorf("sql: %q is not a decimal", v.Text())
	case "date":
		s, err := normalizeDate(v, false)
		if err != nil {
			return v, err
		}
		return TextVal(s), nil
	case "timestamp":
		s, err := normalizeDate(v, true)
		if err != nil {
			return v, err
		}
		return TextVal(s), nil
	case "text":
		if v.K == KDec {
			return TextVal(v.Text()), nil
		}
		if v.K == KJSON {
			return v, fmt.Errorf("sql: cannot store object/array in a text column")
		}
		return TextVal(v.Text()), nil
	case "json":
		return v, nil
	}
	return v, fmt.Errorf("sql: unknown column type %q", typ)
}

// normalizeDate 校验并规范化日期：date 输出 YYYY-MM-DD，timestamp 输出 YYYY-MM-DD HH:MM:SS。
// 非法日期（2 月 30 日之类）直接报错，不做静默纠正。
func normalizeDate(v Value, withTime bool) (string, error) {
	s := strings.TrimSpace(v.Text())
	if s == "" {
		return "", fmt.Errorf("sql: empty date")
	}
	layouts := []string{"2006-01-02", "2006/01/02", "2006-1-2", "2006/1/2"}
	if withTime {
		layouts = append(layouts,
			"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04",
			"2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05.999999")
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			if withTime {
				return t.Format("2006-01-02 15:04:05"), nil
			}
			return t.Format("2006-01-02"), nil
		}
	}
	kind := "date"
	if withTime {
		kind = "timestamp"
	}
	return "", fmt.Errorf("sql: %q is not a valid %s", s, kind)
}

// fromJSON 把文档里的一个字段还原成 Value。
func fromJSON(raw json.RawMessage) Value {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return NullVal()
	}
	switch s[0] {
	case '"':
		var str string
		if json.Unmarshal(raw, &str) == nil {
			return TextVal(str)
		}
	case 't', 'f':
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			return BoolVal(b)
		}
	case '{', '[':
		return JSONVal(s)
	default:
		var n json.Number
		if json.Unmarshal(raw, &n) == nil {
			if i, err := n.Int64(); err == nil {
				return IntVal(i)
			}
			if f, err := n.Float64(); err == nil {
				return FloatVal(f)
			}
		}
	}
	return TextVal(s)
}

// ParseIntText / ParseFloatText / ParseBoolText 供协议层解码客户端发来的文本参数。
func ParseIntText(s string) (Value, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return Value{}, fmt.Errorf("%q is not an integer", s)
	}
	return IntVal(n), nil
}

func ParseFloatText(s string) (Value, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return Value{}, fmt.Errorf("%q is not a number", s)
	}
	return FloatVal(f), nil
}

func ParseBoolText(s string) (Value, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "t", "true", "1", "yes", "on":
		return BoolVal(true), nil
	case "f", "false", "0", "no", "off":
		return BoolVal(false), nil
	}
	return Value{}, fmt.Errorf("%q is not a boolean", s)
}

// InferText 在协议没给类型时按内容猜：整数、浮点、布尔优先，否则按文本。
// 猜错也不会写坏数据——写库前还有按列类型的 Coerce 把关。
func InferText(s string) Value {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return IntVal(n)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return FloatVal(f)
	}
	switch s {
	case "true", "t":
		return BoolVal(true)
	case "false", "f":
		return BoolVal(false)
	}
	return TextVal(s)
}

// castTypeOf 把 PG 的类型名映射成 LIDB 的内部列类型，供 x::type 使用。
// 没列出来的类型一律当文本：LIDB 没有 uuid/inet/interval 这些独立类型，
// 按文本处理既不丢信息，也不会让 $1::uuid 这种常见写法直接报错。
func castTypeOf(t string) string {
	switch t {
	case "int", "int2", "int4", "int8", "integer", "bigint", "smallint",
		"serial", "bigserial", "smallserial":
		return "int"
	case "float", "float4", "float8", "real", "double", "double precision":
		return "float"
	case "bool", "boolean":
		return "bool"
	case "decimal", "numeric", "money":
		return "decimal"
	case "date":
		return "date"
	case "timestamp", "timestamptz", "datetime", "time":
		return "timestamp"
	case "json", "jsonb":
		return "json"
	default:
		return "text"
	}
}
