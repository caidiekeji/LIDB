package sqlcore

import "strings"

// 说明：这里曾经有一个 IsWriteSQL（按首词判断是否写），它诱发了「只读账户可写」的洞——
// 首词匹配挡不住 INSERT ... WITH、也挡不住注释前缀。权限判定必须走 Analyze 的 Kind，
// 所以这个阀门已经删除，不留「看起来能用」的第二个入口。

// IsTxControl 判断是否事务控制语句。接入层用它决定「这条语句要不要占会话锁」。
func IsTxControl(sql string) bool {
	f := strings.ToUpper(strings.TrimSpace(sql))
	for _, kw := range []string{"BEGIN", "START TRANSACTION", "COMMIT", "END", "ROLLBACK", "ABORT"} {
		if strings.HasPrefix(f, kw) {
			return true
		}
	}
	return false
}

// SQLState 把执行错误映射成 SQLSTATE 五字符码。
// 只覆盖能稳定识别的几类，其余归到 42601（syntax_error / general），
// 不做「猜一个看起来更对」的码——错的码比笼统的码更难排查。
func SQLState(err error) string {
	if err == nil {
		return "00000"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "permission denied"), strings.Contains(msg, "not allowed"):
		return "42501" // insufficient_privilege
	case strings.Contains(msg, "duplicate key"), strings.Contains(msg, "unique constraint"):
		return "23505" // unique_violation
	case strings.Contains(msg, "foreign key"):
		return "23503" // foreign_key_violation
	case strings.Contains(msg, "does not exist"):
		return "42P01" // undefined_table
	case strings.Contains(msg, "write conflict"), strings.Contains(msg, "transaction conflict"):
		return "40001" // serialization_failure
	case strings.Contains(msg, "transaction is aborted"):
		return "25P02" // in_failed_sql_transaction
	}
	return "42601"
}
