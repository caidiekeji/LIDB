package sqlcore

import (
	"strings"
	"testing"
)

func typeFixture(t *testing.T) *Session {
	t.Helper()
	s := New(newMemStore()).Session()
	mustExec(t, s, `CREATE TABLE bills (
		id TEXT PRIMARY KEY,
		amount DECIMAL(12,2) NOT NULL,
		day DATE NOT NULL,
		ts TIMESTAMP
	)`)
	return s
}

func TestDecimalExactArithmetic(t *testing.T) {
	s := typeFixture(t)
	mustExec(t, s, `INSERT INTO bills (id,amount,day) VALUES ('b1',0.10,'2026-01-01'), ('b2',0.20,'2026-01-01')`)
	// 0.1 + 0.2 必须是 0.30，不能是 0.30000000000000004
	r := mustExec(t, s, `SELECT SUM(amount) AS total FROM bills`)
	checkRows(t, r, "0.30")
	if got := r.Rows[0][0].Text(); got != "0.30" {
		t.Fatalf("SUM = %q", got)
	}

	r = mustExec(t, s, `SELECT amount * 3 AS m, amount / 4 AS d FROM bills WHERE id = 'b1'`)
	checkRows(t, r, "0.30|0.025")

	// 落盘后再读回仍然精确（定点以字符串存，不经过 float64）
	mustExec(t, s, `UPDATE bills SET amount = amount + 0.005 WHERE id = 'b1'`)
	r = mustExec(t, s, `SELECT amount FROM bills WHERE id = 'b1'`)
	checkRows(t, r, "0.105")

	// 比较是数值比较，不是字符串比较：0.105 < 0.20
	r = mustExec(t, s, `SELECT id FROM bills WHERE amount < 0.2 ORDER BY id`)
	checkRows(t, r, "b1")

	// 精度到 6 位，超出部分四舍五入
	mustExec(t, s, `INSERT INTO bills (id,amount,day) VALUES ('b3',1.23456789,'2026-01-02')`)
	r = mustExec(t, s, `SELECT amount FROM bills WHERE id = 'b3'`)
	checkRows(t, r, "1.234568")
}

func TestDecimalAggregateKeepsPrecision(t *testing.T) {
	s := typeFixture(t)
	for i := 1; i <= 10; i++ {
		mustExec(t, s, `INSERT INTO bills (id,amount,day) VALUES ('x`+itoa(i)+`',0.10,'2026-01-01')`)
	}
	r := mustExec(t, s, `SELECT SUM(amount) AS s, AVG(amount) AS a FROM bills`)
	checkRows(t, r, "1.00|0.10")
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestDateValidation(t *testing.T) {
	s := typeFixture(t)
	// 2 月 30 日必须报错，不能静默存成字符串
	if err := execErr(t, s, `INSERT INTO bills (id,amount,day) VALUES ('d1',1,'2026-02-30')`); err == nil || !strings.Contains(err.Error(), "valid date") {
		t.Fatalf("2026-02-30: err = %v", err)
	}
	// 非 ISO 输入会被规范化
	mustExec(t, s, `INSERT INTO bills (id,amount,day) VALUES ('d2',1,'2026/1/5')`)
	r := mustExec(t, s, `SELECT day FROM bills WHERE id = 'd2'`)
	checkRows(t, r, "2026-01-05")

	// 日期范围查询按日期序
	mustExec(t, s, `INSERT INTO bills (id,amount,day) VALUES ('d3',1,'2026-03-01')`)
	r = mustExec(t, s, `SELECT id FROM bills WHERE day BETWEEN '2026-01-01' AND '2026-02-01' ORDER BY id`)
	checkRows(t, r, "d2")

	// date() / current_date 都是真实值
	r = mustExec(t, s, `SELECT date('2026-1-9') AS d`)
	checkRows(t, r, "2026-01-09")
}

func TestTimestampNormalized(t *testing.T) {
	s := typeFixture(t)
	mustExec(t, s, `INSERT INTO bills (id,amount,day,ts) VALUES ('t1',1,'2026-01-01','2026-01-01T08:30:00')`)
	r := mustExec(t, s, `SELECT ts FROM bills WHERE id = 't1'`)
	checkRows(t, r, "2026-01-01 08:30:00")
}
