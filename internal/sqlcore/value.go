package sqlcore

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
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
)

// Value 是执行期的标量。用结构体而不是 interface{}，避免到处类型断言。
type Value struct {
	K ValKind
	I int64
	F float64
	S string
	B bool
}

func NullVal() Value           { return Value{K: KNull} }
func IntVal(i int64) Value     { return Value{K: KInt, I: i} }
func FloatVal(f float64) Value { return Value{K: KFloat, F: f} }
func TextVal(s string) Value   { return Value{K: KText, S: s} }
func BoolVal(b bool) Value     { return Value{K: KBool, B: b} }
func JSONVal(s string) Value   { return Value{K: KJSON, S: s} }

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
	// 数值之间按数值比；字符串与数字混比时按字符串比，与 PG 的隐式转换不同，
	// 这里选择「不猜」，宁可让类型不匹配的比较结果为 UNKNOWN。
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
	as, bs := a.Text(), b.Text()
	switch {
	case as < bs:
		return -1, false
	case as > bs:
		return 1, false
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
	case "text":
		if v.K == KJSON {
			return v, fmt.Errorf("sql: cannot store object/array in a text column")
		}
		return TextVal(v.Text()), nil
	case "json":
		return v, nil
	}
	return v, fmt.Errorf("sql: unknown column type %q", typ)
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
