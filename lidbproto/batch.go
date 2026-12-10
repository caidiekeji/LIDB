package lidbproto

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 单元组参数化 INSERT 的识别式。
//
// 匹配面故意收得很窄：表名后面最多一个列清单，VALUES 后面只有「一个括号，
// 括号里只有 $n,$n,...」。任何表达式、子查询、ON CONFLICT、多元组、
// 函数调用都匹配不上，直接走保守路径（逐行 Exec）——宁可慢，不可错。
var reSingleTupleInsert = regexp.MustCompile(`(?is)^\s*insert\s+into\s+\S+\s*(?:\([^()]*\))?\s*values\s*\(([^()]*)\)\s*;?\s*$`)
var reParamList = regexp.MustCompile(`^\s*\$\d+\s*(?:,\s*\$\d+\s*)*$`)
var reParam = regexp.MustCompile(`\$(\d+)`)

// fastBatchSQL 把「N 组参数 + 同一条单行 INSERT」改写成一条多行 VALUES 语句。
//
// 为什么值得做：直接循环 sess.Exec 会让同一条 SQL 被解析 N 次，
// 而引擎本身有「多行 INSERT 单次原子批提交」的快路径（0.23.2）。
// 改写后 N 行 = 1 次解析 + 1 次批量写，BATCH 才配得上「一次往返」这个卖点。
//
// 返回 ok=false 表示这条 SQL 不在可安全改写的形状内，调用方应走逐行路径。
func fastBatchSQL(sql string, rows, paramsPerRow int) (string, bool) {
	if rows <= 0 || paramsPerRow <= 0 {
		return "", false
	}
	loc := reSingleTupleInsert.FindStringSubmatchIndex(sql)
	if loc == nil {
		return "", false
	}
	// loc[2],loc[3] 是括号内那段（$1,$2,...）的位置
	inner := sql[loc[2]:loc[3]]
	if !reParamList.MatchString(inner) {
		return "", false
	}
	ids := reParam.FindAllStringSubmatch(inner, -1)
	if len(ids) != paramsPerRow {
		return "", false
	}
	// 参数必须正好是 $1..$n：出现 $3 只出现一次却缺 $2 这种写法就不改写，
	// 因为「第 k 个占位符对应第 k 个参数」是改写成立的前提。
	for i, m := range ids {
		if m[1] != strconv.Itoa(i+1) {
			return "", false
		}
	}

	var b strings.Builder
	b.Grow(len(sql) + rows*len(inner))
	b.WriteString(sql[:loc[2]-1]) // 到 VALUES ( 之前，保留 "VALUES "
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		b.WriteString(reParam.ReplaceAllStringFunc(inner, func(s string) string {
			k, _ := strconv.Atoi(s[1:])
			return "$" + strconv.Itoa(r*paramsPerRow+k)
		}))
		b.WriteByte(')')
	}
	return b.String(), true
}

// batchOnce 尝试走改写后的单语句快路径。返回 handled=false 表示不适用。
func (c *serverConn) batchOnce(sess *sqlcore.Session, sql string, sets [][]sqlcore.Value) (int64, bool, error) {
	if len(sets) == 0 {
		return 0, true, nil
	}
	p := len(sets[0])
	for _, s := range sets[1:] {
		if len(s) != p {
			return 0, false, nil // 参数个数不一致：不改写，交给逐行路径报错
		}
	}
	multi, ok := fastBatchSQL(sql, len(sets), p)
	if !ok {
		return 0, false, nil
	}
	flat := make([]sqlcore.Value, 0, len(sets)*p)
	for _, s := range sets {
		flat = append(flat, s...)
	}
	res, err := sess.Exec(multi, flat)
	if err != nil {
		return 0, true, err
	}
	if res != nil {
		return res.Affected, true, nil
	}
	return 0, true, nil
}
