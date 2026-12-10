package sqlcore

import "strings"

// IsWriteSQL 判断一条语句是否会写数据。
//
// 只做首词判定：这是给「接入层」用的快速阀门（只读账户 / 只读连接），
// 真正的权限判定在引擎的策略层。它只负责挡掉明显是写的语句，
// 挡不住的（比如带 CTE 的 INSERT）由策略层兜底——两层都在，不做单点防御。
func IsWriteSQL(sql string) bool {
	f := strings.ToUpper(strings.TrimSpace(sql))
	// 只列会改数据的动词；事务控制（BEGIN/COMMIT）不算写——
	// 只读账户完全可以开事务跑 SELECT，用 IsTxControl 单独判定。
	for _, kw := range []string{
		"INSERT", "UPDATE", "DELETE", "CREATE", "DROP", "ALTER", "TRUNCATE",
		"GRANT", "REVOKE",
	} {
		if strings.HasPrefix(f, kw) {
			return true
		}
	}
	return false
}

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
