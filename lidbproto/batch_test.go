package lidbproto

import "testing"

// fastBatchSQL 是「把 N 条单行 INSERT 合成一条多行 INSERT」的唯一入口，
// 它认错形状就等于改错语义。所以这里的用例以「必须不匹配」为主。
func TestFastBatchSQLMatch(t *testing.T) {
	ok := []struct {
		name string
		sql  string
		rows int
		p    int
		want string
	}{
		{
			name: "标准插入",
			sql:  "INSERT INTO t (a,b) VALUES ($1,$2)",
			rows: 2, p: 2,
			want: "INSERT INTO t (a,b) VALUES ($1,$2),($3,$4)",
		},
		{
			name: "小写 + 分号",
			sql:  "insert into t values ($1);",
			rows: 2, p: 1,
			want: "insert into t values ($1),($2)",
		},
		{
			name: "带空白",
			sql:  "INSERT INTO t\n  (a, b, c)\nVALUES ( $1 , $2 , $3 )",
			rows: 1, p: 3,
			want: "INSERT INTO t\n  (a, b, c)\nVALUES ( $1 , $2 , $3 )",
		},
	}
	for _, tc := range ok {
		got, matched := fastBatchSQL(tc.sql, tc.rows, tc.p)
		if !matched {
			t.Fatalf("%s: 应当匹配但没匹配", tc.name)
		}
		if got != tc.want {
			t.Fatalf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestFastBatchSQLRejects(t *testing.T) {
	bad := []struct {
		name string
		sql  string
		rows int
		p    int
	}{
		{"表达式参数", "INSERT INTO t (a,b) VALUES ($1, $2 + 1)", 2, 2},
		{"函数调用", "INSERT INTO t (a) VALUES (now())", 2, 1},
		{"已是多元组", "INSERT INTO t (a,b) VALUES ($1,$2),($3,$4)", 2, 2},
		{"带了 ON CONFLICT", "INSERT INTO t (a) VALUES ($1) ON CONFLICT DO NOTHING", 2, 1},
		{"UPDATE 不是 INSERT", "UPDATE t SET a = $1 WHERE b = $2", 2, 2},
		{"参数顺序乱", "INSERT INTO t (a,b) VALUES ($2,$1)", 2, 2},
		{"占位符数量对不上", "INSERT INTO t (a,b) VALUES ($1,$2)", 2, 3},
		{"子查询", "INSERT INTO t (a) SELECT $1 FROM u", 2, 1},
		{"参数里放常量", "INSERT INTO t (a,b) VALUES ($1,'x')", 2, 2},
	}
	for _, tc := range bad {
		if _, matched := fastBatchSQL(tc.sql, tc.rows, tc.p); matched {
			t.Fatalf("%s: 不该匹配，但匹配了 —— 会改写成语义不同的语句", tc.name)
		}
	}
}

// 三个参数、两行时占位符必须从 $1 连续编到 $6，不能出现 $1 重复。
func TestFastBatchSQLRenumbersAll(t *testing.T) {
	got, ok := fastBatchSQL("INSERT INTO t (a,b,c) VALUES ($1,$2,$3)", 3, 3)
	if !ok {
		t.Fatal("应当匹配")
	}
	want := "INSERT INTO t (a,b,c) VALUES ($1,$2,$3),($4,$5,$6),($7,$8,$9)"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
