// Package sqlcore 在自研 KV 引擎之上提供 SQL 子集：词法 → 语法 → 执行。
//
// 设计约束（与 PG 的差距是有意为之，写在 docs 里，不装作支持）：
//   - 一张 SQL 表对应引擎里的一张文档表，主键是隐式列 id（字符串）；
//   - 列是 JSON 文档的顶层字段，类型在 CREATE TABLE 时声明并在写入时校验；
//   - 没有 JOIN、没有子查询、没有窗口函数、没有外键和触发器。
package sqlcore

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Kind 是词法单元类型。
type Kind int

const (
	TokEOF Kind = iota
	TokIdent
	TokKeyword // 关键字按 Ident 的文本比较，这里单独标记便于报错定位
	TokNumber
	TokString
	TokParam // ? 或 $1
	TokOp    // 比较与算术运算符
	TokPunct // , ( ) ; .
)

// Token 是一个词法单元。Text 对字符串是解码后的值，对参数是编号（"1" 或 "?"）。
type Token struct {
	Kind Kind
	Text string
	Pos  int // 字节偏移，报错用
}

var keywords = map[string]bool{
	"select": true, "from": true, "where": true, "insert": true, "into": true, "values": true,
	"update": true, "set": true, "delete": true, "create": true, "table": true, "index": true,
	"drop": true, "primary": true, "key": true, "not": true, "null": true, "and": true, "or": true,
	"order": true, "by": true, "asc": true, "desc": true, "limit": true, "offset": true,
	"begin": true, "commit": true, "rollback": true, "transaction": true, "if": true, "exists": true,
	"true": true, "false": true, "like": true, "in": true, "is": true, "between": true,
	"distinct": true, "as": true, "group": true, "having": true, "count": true, "sum": true,
	"avg": true, "min": true, "max": true, "unique": true, "default": true, "on": true,
	"int": true, "integer": true, "bigint": true, "text": true, "varchar": true, "bool": true,
	"boolean": true, "double": true, "real": true, "json": true, "jsonb": true, "float": true,
}

// Lex 把 SQL 文本切成词法单元。返回的错误带字节位置，便于客户端定位。
func Lex(src string) ([]Token, error) {
	var out []Token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(src) && src[i+1] == '-': // 行注释
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*': // 块注释
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("sql: unterminated comment at %d", i)
			}
			i += 2 + end + 2
		case c == '\'':
			s, n, err := lexString(src, i)
			if err != nil {
				return nil, err
			}
			out = append(out, Token{Kind: TokString, Text: s, Pos: i})
			i = n
		case c == '"' || c == '`': // 引号标识符
			s, n, err := lexQuotedIdent(src, i, c)
			if err != nil {
				return nil, err
			}
			out = append(out, Token{Kind: TokIdent, Text: s, Pos: i})
			i = n
		case c >= '0' && c <= '9':
			j := i
			for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '.') {
				j++
			}
			// 指数形式：1e3 / 1.5E-2。驱动把 float 参数格式化成 1.5e0，不接受会让
			// pymysql 之类客户端的参数化插入直接语法报错。
			if j < len(src) && (src[j] == 'e' || src[j] == 'E') {
				k := j + 1
				if k < len(src) && (src[k] == '+' || src[k] == '-') {
					k++
				}
				if k < len(src) && src[k] >= '0' && src[k] <= '9' {
					for k < len(src) && src[k] >= '0' && src[k] <= '9' {
						k++
					}
					j = k
				}
			}
			out = append(out, Token{Kind: TokNumber, Text: src[i:j], Pos: i})
			i = j
		case c == '$':
			j := i + 1
			for j < len(src) && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			out = append(out, Token{Kind: TokParam, Text: src[i+1 : j], Pos: i})
			i = j
		case c == '?':
			out = append(out, Token{Kind: TokParam, Text: "?", Pos: i})
			i++
		case isIdentStart(rune(c)) || c >= 0x80:
			j := i
			for j < len(src) {
				r := rune(src[j])
				if src[j] >= 0x80 { // 允许中文等 UTF-8 标识符
					j++
					continue
				}
				if !isIdentPart(r) {
					break
				}
				j++
			}
			word := src[i:j]
			k := TokIdent
			if keywords[strings.ToLower(word)] {
				k = TokKeyword
			}
			out = append(out, Token{Kind: k, Text: word, Pos: i})
			i = j
		default:
			two := ""
			if i+1 < len(src) {
				two = src[i : i+2]
			}
			switch two {
			case "<=", ">=", "<>", "!=", "||":
				out = append(out, Token{Kind: TokOp, Text: two, Pos: i})
				i += 2
				continue
			case "::": // PG 的类型转换 $1::text / 1::int / 'a'::varchar(3)
				out = append(out, Token{Kind: TokPunct, Text: "::", Pos: i})
				i += 2
				continue
			}
			switch c {
			case '=', '<', '>', '+', '-', '*', '/', '%':
				out = append(out, Token{Kind: TokOp, Text: string(c), Pos: i})
			case ',', '(', ')', ';', '.':
				out = append(out, Token{Kind: TokPunct, Text: string(c), Pos: i})
			default:
				return nil, fmt.Errorf("sql: unexpected character %q at %d", c, i)
			}
			i++
		}
	}
	out = append(out, Token{Kind: TokEOF, Pos: len(src)})
	return out, nil
}

func isIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// lexString 处理 'text' 形式，” 表示一个单引号（SQL 标准，与 PG 一致）。
func lexString(src string, i int) (string, int, error) {
	var b strings.Builder
	j := i + 1
	for j < len(src) {
		if src[j] == '\'' {
			if j+1 < len(src) && src[j+1] == '\'' {
				b.WriteByte('\'')
				j += 2
				continue
			}
			return b.String(), j + 1, nil
		}
		b.WriteByte(src[j])
		j++
	}
	return "", 0, fmt.Errorf("sql: unterminated string at %d", i)
}

func lexQuotedIdent(src string, i int, quote byte) (string, int, error) {
	var b strings.Builder
	j := i + 1
	for j < len(src) {
		if src[j] == quote {
			if j+1 < len(src) && src[j+1] == quote {
				b.WriteByte(quote)
				j += 2
				continue
			}
			return b.String(), j + 1, nil
		}
		b.WriteByte(src[j])
		j++
	}
	return "", 0, fmt.Errorf("sql: unterminated identifier at %d", i)
}

// ParseNumber 把数字字面量转成 float64；整数场景由调用方按类型截断。
func ParseNumber(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("sql: bad number %q", s)
	}
	return f, nil
}
