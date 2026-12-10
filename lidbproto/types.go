package lidbproto

import (
	"fmt"

	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 值类型码（线上类型），见 docs/PROTOCOL.md §5。
const (
	TypeNull    = 0x00
	TypeInt     = 0x01
	TypeFloat   = 0x02
	TypeText    = 0x03
	TypeBool    = 0x04
	TypeDecimal = 0x05
	TypeJSON    = 0x06
	TypeBytes   = 0x07
)

// DecScale 是 DECIMAL 的线上标度，与 sqlcore.decScale 一致。
const DecScale = 1000000

// colDesc 是结果集/语句的一列描述。
type colDesc struct {
	Name  string
	Type  byte
	Scale byte
}

func (c colDesc) encode(e *enc) {
	e.str(c.Name)
	e.u8(c.Type)
	e.u8(c.Scale)
}

func (c colDesc) decode(d *dec) colDesc {
	var out colDesc
	out.Name = d.str()
	out.Type = d.u8()
	out.Scale = d.u8()
	return out
}

func typeCodeOfName(t string) byte {
	switch t {
	case "int", "bigint", "smallint", "int2", "int4", "int8", "serial":
		return TypeInt
	case "float", "double", "real", "numeric_float":
		return TypeFloat
	case "bool", "boolean":
		return TypeBool
	case "json", "jsonb":
		return TypeJSON
	case "decimal", "numeric", "money":
		return TypeDecimal
	default:
		return TypeText
	}
}

func scaleOf(t byte) byte {
	if t == TypeDecimal {
		return 6
	}
	return 0
}

func kindOfType(t byte) sqlcore.ValKind {
	switch t {
	case TypeInt:
		return sqlcore.KInt
	case TypeFloat:
		return sqlcore.KFloat
	case TypeBool:
		return sqlcore.KBool
	case TypeDecimal:
		return sqlcore.KDec
	case TypeJSON:
		return sqlcore.KJSON
	default:
		return sqlcore.KText
	}
}

// encodeParam 写一个自描述参数：u8 类型 + 值。
func encodeParam(e *enc, v sqlcore.Value) {
	switch v.K {
	case sqlcore.KNull:
		e.u8(TypeNull)
	case sqlcore.KInt:
		e.u8(TypeInt)
		e.i64(v.I)
	case sqlcore.KFloat:
		e.u8(TypeFloat)
		e.f64(v.F)
	case sqlcore.KBool:
		e.u8(TypeBool)
		e.bool(v.B)
	case sqlcore.KDec:
		e.u8(TypeDecimal)
		e.i64(v.I)
	case sqlcore.KJSON:
		e.u8(TypeJSON)
		e.blob([]byte(v.S))
	default:
		e.u8(TypeText)
		e.blob([]byte(v.S))
	}
}

func decodeParam(d *dec) (sqlcore.Value, error) {
	t := d.u8()
	if d.err != nil {
		return sqlcore.Value{}, d.err
	}
	switch t {
	case TypeNull:
		return sqlcore.NullVal(), nil
	case TypeInt:
		return sqlcore.IntVal(d.i64()), nil
	case TypeFloat:
		return sqlcore.FloatVal(d.f64()), nil
	case TypeBool:
		return sqlcore.BoolVal(d.u8() != 0), nil
	case TypeDecimal:
		return sqlcore.DecVal(d.i64()), nil
	case TypeJSON:
		return sqlcore.JSONVal(d.str()), nil
	case TypeText, TypeBytes:
		return sqlcore.TextVal(d.str()), nil
	default:
		return sqlcore.Value{}, fmt.Errorf("lidbp: unknown value type 0x%02x", t)
	}
}

// inferTypes 按实际数据推断每列的线上类型。
//
// 为什么不信 Describe：Describe 只能静态推断单表 SELECT，JOIN/子查询直接返回空；
// 而线上类型必须和实际发出去的值一致。这里按「实际值的种类」判定，
// 一列里混了多种种类就整体退化成 TEXT（用 Text() 统一格式化），
// 这样绝不会出现「声明 INT 却发了文本」的错位——列式编码没有逐值类型前缀，
// 类型说错一次就是整列垃圾。
func inferTypes(res *sqlcore.Result) []byte {
	out := make([]byte, len(res.Columns))
	for i := range res.Columns {
		var kind sqlcore.ValKind
		mixed := false
		for _, row := range res.Rows {
			if i >= len(row) {
				continue
			}
			v := row[i]
			if v.K == sqlcore.KNull {
				continue
			}
			if kind == sqlcore.KNull {
				kind = v.K
				continue
			}
			if v.K != kind {
				mixed = true
				break
			}
		}
		if mixed || kind == sqlcore.KNull {
			out[i] = TypeText
			continue
		}
		switch kind {
		case sqlcore.KInt:
			out[i] = TypeInt
		case sqlcore.KFloat:
			out[i] = TypeFloat
		case sqlcore.KBool:
			out[i] = TypeBool
		case sqlcore.KDec:
			out[i] = TypeDecimal
		case sqlcore.KJSON:
			out[i] = TypeJSON
		default:
			out[i] = TypeText
		}
	}
	return out
}

func colDescs(res *sqlcore.Result, types []byte) []colDesc {
	out := make([]colDesc, len(res.Columns))
	for i, n := range res.Columns {
		out[i] = colDesc{Name: n, Type: types[i], Scale: scaleOf(types[i])}
	}
	return out
}

// encodeBatch 把 res.Rows[from:to] 按列式编码进一个 ROW_BATCH 体。
//
// 列式：先 row_count，再逐列「空位图 + 紧凑值」。
// 前提：types[i] 由 inferTypes 给出，保证该列非 NULL 值的 Kind 与类型一致。
func encodeBatch(res *sqlcore.Result, types []byte, from, to int) []byte {
	n := to - from
	var e enc
	e.b = make([]byte, 0, 16+len(types)*(8+n*6))
	e.varint(uint64(n))
	bitmapBytes := (n + 7) / 8
	bitmap := make([]byte, bitmapBytes)
	for ci := range types {
		for i := range bitmap {
			bitmap[i] = 0
		}
		for r := from; r < to; r++ {
			row := res.Rows[r]
			if ci < len(row) && row[ci].K != sqlcore.KNull {
				k := r - from
				bitmap[k/8] |= 1 << uint(k%8)
			}
		}
		e.b = append(e.b, bitmap...)
		t := types[ci]
		for r := from; r < to; r++ {
			row := res.Rows[r]
			if ci >= len(row) || row[ci].K == sqlcore.KNull {
				continue
			}
			v := row[ci]
			switch t {
			case TypeInt, TypeDecimal:
				e.i64(v.I)
			case TypeFloat:
				e.f64(v.F)
			case TypeBool:
				e.bool(v.B)
			default:
				e.blob([]byte(v.Text()))
			}
		}
	}
	return e.b
}

// encodeRowsHeader 编码 ROWS_HEADER。
func encodeRowsHeader(cursor uint32, cols []colDesc, total uint64) []byte {
	var e enc
	e.u32(cursor)
	e.varint(uint64(len(cols)))
	for _, c := range cols {
		c.encode(&e)
	}
	e.u64(total)
	return e.b
}

// encodeDone 编码 DONE。
func encodeDone(tag string, affected int64, hasMore bool, txStatus byte) []byte {
	var e enc
	e.str(tag)
	e.i64(affected)
	e.bool(hasMore)
	e.u8(txStatus)
	return e.b
}

// encodeError 编码 ERROR。
func encodeError(code uint32, state, msg, detail string, txStatus byte) []byte {
	var e enc
	e.u32(code)
	e.str(state)
	e.str(msg)
	e.str(detail)
	e.u8(txStatus)
	return e.b
}

// Value / Result 是 sqlcore 类型的别名。
//
// 这样做的目的：调用方（含发行包之外的 Go 项目）只依赖 lidbproto 一个包，
// 不必也不允许直接 import internal/sqlcore——协议层对外暴露的是「线上的值」，
// 引擎的内部表示不该成为使用者的编译期依赖。
type (
	Value  = sqlcore.Value
	Result = sqlcore.Result
)

// 值构造器，语义与线上类型一一对应。
func Null() Value            { return sqlcore.NullVal() }
func Int(i int64) Value      { return sqlcore.IntVal(i) }
func Float(f float64) Value  { return sqlcore.FloatVal(f) }
func Text(s string) Value    { return sqlcore.TextVal(s) }
func Bool(b bool) Value      { return sqlcore.BoolVal(b) }
func Dec(scaled int64) Value { return sqlcore.DecVal(scaled) }
func JSON(s string) Value    { return sqlcore.JSONVal(s) }
