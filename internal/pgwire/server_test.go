package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 这批用例用原始字节讲 PG v3 协议，不依赖 psycopg2/psql 是否装了：
// 握手、simple query、extended query 带参数、错密码、只读作用域。
// 真驱动（psycopg2）另在一台机器上手工验过，见 .jie/changelog.md。

type testClient struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
	bw *bufio.Writer
}

func startTestServer(t *testing.T, auth AuthFunc) (*sqlcore.DB, string) {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	if auth == nil {
		auth = func(u, p string) (string, bool) {
			if u == "admin" && p == "secret" {
				return "admin", true
			}
			return "", false
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	srv := &Server{DB: db, Auth: auth, Logf: func(string, ...any) {}}
	go srv.Serve(ln)
	return db, ln.Addr().String()
}

func dialTest(t *testing.T, addr, user, pass string) *testClient {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { c.Close() })
	cl := &testClient{t: t, c: c, br: bufio.NewReader(c), bw: bufio.NewWriter(c)}
	cl.startup(user)
	// AuthenticationCleartextPassword
	typ, body := cl.read()
	if typ != 'R' || len(body) != 4 || binary.BigEndian.Uint32(body) != 3 {
		t.Fatalf("want cleartext password request, got %q %v", typ, body)
	}
	cl.write('p', append([]byte(pass), 0))
	return cl
}

func (cl *testClient) startup(user string) {
	var body bytes.Buffer
	var c [4]byte
	binary.BigEndian.PutUint32(c[:], 196608)
	body.Write(c[:])
	body.WriteString("user")
	body.WriteByte(0)
	body.WriteString(user)
	body.WriteByte(0)
	body.WriteString("database")
	body.WriteByte(0)
	body.WriteString("main")
	body.WriteByte(0)
	body.WriteByte(0)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(body.Len()+4))
	cl.bw.Write(l[:])
	cl.bw.Write(body.Bytes())
	if err := cl.bw.Flush(); err != nil {
		cl.t.Fatalf("flush startup: %v", err)
	}
}

func (cl *testClient) write(typ byte, body []byte) {
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(body)+4))
	cl.bw.Write(h[:])
	cl.bw.Write(body)
	if err := cl.bw.Flush(); err != nil {
		cl.t.Fatalf("flush %q: %v", typ, err)
	}
}

func (cl *testClient) read() (byte, []byte) {
	typ, err := cl.br.ReadByte()
	if err != nil {
		cl.t.Fatalf("read message: %v", err)
	}
	var h [4]byte
	if _, err := io.ReadFull(cl.br, h[:]); err != nil {
		cl.t.Fatalf("read length: %v", err)
	}
	n := int(binary.BigEndian.Uint32(h[:]))
	body := make([]byte, n-4)
	if _, err := io.ReadFull(cl.br, body); err != nil {
		cl.t.Fatalf("read body: %v", err)
	}
	return typ, body
}

// untilReady 读到 ReadyForQuery 为止，返回沿途消息类型序列与内容。
func (cl *testClient) untilReady() ([]byte, [][]byte) {
	var types []byte
	var bodies [][]byte
	for {
		typ, body := cl.read()
		types = append(types, typ)
		bodies = append(bodies, body)
		if typ == 'Z' {
			return types, bodies
		}
	}
}

func (cl *testClient) mustAuthOK() {
	typ, body := cl.read()
	if typ != 'R' || binary.BigEndian.Uint32(body) != 0 {
		cl.t.Fatalf("want AuthenticationOk, got %q %v", typ, body)
	}
	// 参数状态、BackendKeyData、ReadyForQuery
	for {
		typ, _ := cl.read()
		if typ == 'Z' {
			return
		}
	}
}

func (cl *testClient) simple(sql string) ([]byte, [][]byte) {
	cl.write('Q', append([]byte(sql), 0))
	return cl.untilReady()
}

func firstDataRow(t *testing.T, types []byte, bodies [][]byte) []string {
	t.Helper()
	for i, typ := range types {
		if typ != 'D' {
			continue
		}
		body := bodies[i]
		n := int(binary.BigEndian.Uint16(body))
		pos := 2
		out := make([]string, 0, n)
		for k := 0; k < n; k++ {
			l := int32(binary.BigEndian.Uint32(body[pos:]))
			pos += 4
			if l < 0 {
				out = append(out, "<null>")
				continue
			}
			out = append(out, string(body[pos:pos+int(l)]))
			pos += int(l)
		}
		return out
	}
	t.Fatalf("no DataRow in %q", types)
	return nil
}

func TestSimpleQueryRoundTrip(t *testing.T) {
	_, addr := startTestServer(t, nil)
	cl := dialTest(t, addr, "admin", "secret")
	cl.mustAuthOK()

	types, bodies := cl.simple("SELECT 1 AS one")
	if string(types) != "TDCZ" {
		t.Fatalf("want TDCZ, got %q", types)
	}
	if got := firstDataRow(t, types, bodies); len(got) != 1 || got[0] != "1" {
		t.Fatalf("want [1], got %v", got)
	}
	if tag := string(bytes.TrimRight(bodies[2], "\x00")); tag != "SELECT 1" {
		t.Fatalf("want tag SELECT 1, got %q", tag)
	}

	// 一条 Q 里多条语句要逐条执行
	types, _ = cl.simple("CREATE TABLE t (id INT PRIMARY KEY, name TEXT); INSERT INTO t (id, name) VALUES (1,'a')")
	if types[len(types)-1] != 'Z' {
		t.Fatalf("multi-statement should end with ReadyForQuery, got %q", types)
	}
	if bytes.Count(types, []byte{'C'}) != 2 {
		t.Fatalf("want 2 CommandComplete, got %q", types)
	}
}

func TestMetaQueriesForClients(t *testing.T) {
	_, addr := startTestServer(t, nil)
	cl := dialTest(t, addr, "admin", "secret")
	cl.mustAuthOK()

	types, bodies := cl.simple("SELECT version()")
	if got := firstDataRow(t, types, bodies); len(got) != 1 || got[0] != "PostgreSQL 16.0 (LIDB)" {
		t.Fatalf("version(): %v", got)
	}

	types, bodies = cl.simple("SELECT current_database()")
	if got := firstDataRow(t, types, bodies); len(got) != 1 || got[0] != "main" {
		t.Fatalf("current_database(): %v", got)
	}

	// \dt 走的就是这条：表清单得反映当前库
	cl.simple("CREATE TABLE shown (id INT PRIMARY KEY)")
	types, bodies = cl.simple("SELECT n.nspname, c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace")
	var names []string
	for i, typ := range types {
		if typ != 'D' {
			continue
		}
		body := bodies[i]
		n := int(binary.BigEndian.Uint16(body))
		pos := 2
		// 结果列是 oid / nspname / relname / relkind，表名在第三列（index 2）
		col := ""
		for k := 0; k < n; k++ {
			l := int32(binary.BigEndian.Uint32(body[pos:]))
			pos += 4
			if l < 0 {
				continue
			}
			if k == 2 {
				col = string(body[pos : pos+int(l)])
			}
			pos += int(l)
		}
		names = append(names, col)
	}
	found := false
	for _, n := range names {
		if n == "shown" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pg_class 清单里没有 shown: %v", names)
	}
}

func TestExtendedQueryWithParams(t *testing.T) {
	_, addr := startTestServer(t, nil)
	cl := dialTest(t, addr, "admin", "secret")
	cl.mustAuthOK()
	cl.simple("CREATE TABLE p (id INT PRIMARY KEY, name TEXT)")
	cl.simple("INSERT INTO p (id, name) VALUES (1,'a'), (2,'b')")

	// Parse
	var parse bytes.Buffer
	parse.WriteByte(0) // 匿名语句
	parse.WriteString("SELECT name FROM p WHERE id = $1")
	parse.WriteByte(0)
	parse.Write([]byte{0, 0}) // 参数类型留空，服务端按文本猜
	cl.write('P', parse.Bytes())
	if typ, _ := cl.read(); typ != '1' {
		t.Fatalf("want ParseComplete, got %q", typ)
	}

	// Bind：参数 "2"
	var bind bytes.Buffer
	bind.WriteByte(0) // 匿名 portal
	bind.WriteByte(0) // 匿名语句
	bind.Write([]byte{0, 0})
	bind.Write([]byte{0, 1}) // 1 个参数
	bind.Write([]byte{0, 0, 0, 1})
	bind.WriteString("2")
	bind.Write([]byte{0, 0}) // 结果格式：全部文本
	cl.write('B', bind.Bytes())
	if typ, _ := cl.read(); typ != '2' {
		t.Fatalf("want BindComplete, got %q", typ)
	}

	// Describe 必须在 Execute 之前把列答全：lib/pq 靠这条 RowDescription 建结果集，
	// 并且把 Execute 阶段再出现的 'T' 判为协议错误。
	cl.write('D', []byte{'S', 0})
	if typ, body := cl.read(); typ != 't' {
		t.Fatalf("want ParameterDescription, got %q", typ)
	} else if n := int(binary.BigEndian.Uint16(body)); n != 1 {
		t.Fatalf("ParameterDescription 应报 1 个参数，got %d", n)
	}
	if typ, body := cl.read(); typ != 'T' {
		t.Fatalf("want RowDescription, got %q", typ)
	} else if n := int(binary.BigEndian.Uint16(body)); n != 1 {
		t.Fatalf("RowDescription 应报 1 列，got %d", n)
	}

	var exec bytes.Buffer
	exec.WriteByte(0)
	exec.Write([]byte{0, 0, 0, 0})
	cl.write('E', exec.Bytes())
	cl.write('S', nil)
	types, bodies := cl.untilReady()
	if got := firstDataRow(t, types, bodies); len(got) != 1 || got[0] != "b" {
		t.Fatalf("参数化查询应该只取到 id=2 的 b，got %v", got)
	}
}

func TestReadScopeCannotWrite(t *testing.T) {
	_, addr := startTestServer(t, func(u, p string) (string, bool) {
		if u == "reader" && p == "secret" {
			return "read", true
		}
		return "", false
	})
	cl := dialTest(t, addr, "reader", "secret")
	cl.mustAuthOK()

	types, bodies := cl.simple("CREATE TABLE nope (id INT PRIMARY KEY)")
	if bytes.IndexByte(types, 'E') < 0 {
		t.Fatalf("只读作用域写表应报错，got %q", types)
	}
	if bytes.IndexByte(types, 'C') >= 0 {
		t.Fatalf("只读作用域不该有 CommandComplete，got %q", types)
	}
	// 42501 insufficient_privilege：PG 里只读角色写表就是这个码
	if code := errorField(bodies[0], 'C'); code != "42501" {
		t.Fatalf("want SQLSTATE 42501, got %q", code)
	}

	// 读也要能用
	types, _ = cl.simple("SELECT 1 AS one")
	if bytes.IndexByte(types, 'C') < 0 {
		t.Fatalf("只读作用域应该能读，got %q", types)
	}
}

func TestBadPasswordRejected(t *testing.T) {
	_, addr := startTestServer(t, nil)
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	cl := &testClient{t: t, c: c, br: bufio.NewReader(c), bw: bufio.NewWriter(c)}
	cl.startup("admin")
	if typ, _ := cl.read(); typ != 'R' {
		t.Fatalf("want auth request, got %q", typ)
	}
	cl.write('p', append([]byte("wrong"), 0))
	typ, body := cl.read()
	if typ != 'E' {
		t.Fatalf("错密码应回 ErrorResponse，got %q", typ)
	}
	if code := errorField(body, 'C'); code != "28P01" {
		t.Fatalf("want 28P01, got %q", code)
	}
}

// errorField 从 ErrorResponse 里取某个字段（'C' 是 SQLSTATE）。
func errorField(body []byte, field byte) string {
	i := 0
	for i < len(body) {
		if body[i] == 0 {
			return ""
		}
		f := body[i]
		i++
		j := bytes.IndexByte(body[i:], 0)
		if j < 0 {
			return ""
		}
		val := string(body[i : i+j])
		i += j + 1
		if f == field {
			return val
		}
	}
	return ""
}

func TestSplitStatementsIgnoresQuotedSemicolon(t *testing.T) {
	got := splitStatements("SELECT 'a;b'; SELECT 2")
	if len(got) != 2 {
		t.Fatalf("want 2 statements, got %d: %q", len(got), got)
	}
	if got[0] != "SELECT 'a;b'" {
		t.Fatalf("引号里的分号不该切: %q", got[0])
	}
}

// lib/pq 对 int2/4/8 会自动要「二进制结果格式」。服务端必须照它要的宽度编码，
// 否则客户端拿 8 字节当 4 字节解，值直接错位——这里按字节验一遍。
func TestBinaryResultFormat(t *testing.T) {
	_, addr := startTestServer(t, nil)
	cl := dialTest(t, addr, "admin", "secret")
	cl.mustAuthOK()
	cl.simple("CREATE TABLE b (id INT PRIMARY KEY)")
	cl.simple("INSERT INTO b (id) VALUES (70000)")

	var parse bytes.Buffer
	parse.WriteByte(0)
	parse.WriteString("SELECT id FROM b")
	parse.WriteByte(0)
	parse.Write([]byte{0, 0})
	cl.write('P', parse.Bytes())
	if typ, _ := cl.read(); typ != '1' {
		t.Fatalf("want ParseComplete, got %q", typ)
	}
	cl.write('D', []byte{'S', 0})
	if typ, _ := cl.read(); typ != 't' {
		t.Fatalf("want ParameterDescription, got %q", typ)
	}
	typ, body := cl.read()
	if typ != 'T' {
		t.Fatalf("want RowDescription, got %q", typ)
	}
	if n := int(binary.BigEndian.Uint16(body)); n != 1 {
		t.Fatalf("RowDescription 应 1 列，got %d", n)
	}
	// 列结构：name cstr + tableoid(4) + attnum(2) + oid(4)
	name, i, err := readCStr(body, 2)
	if err != nil || name != "id" {
		t.Fatalf("列名应为 id，got %q err=%v", name, err)
	}
	// i 指向 tableoid，+4 跳过它，+2 跳过 attnum
	oid := binary.BigEndian.Uint32(body[i+6:])
	if oid != 20 {
		t.Fatalf("INT 列应报 int8(20)，got %d", oid)
	}

	var bind bytes.Buffer
	bind.WriteByte(0)
	bind.WriteByte(0)
	bind.Write([]byte{0, 0}) // 无参数
	bind.Write([]byte{0, 0}) // 无参数值
	bind.Write([]byte{0, 1}) // 结果格式：1 个
	bind.Write([]byte{0, 1}) // 二进制
	cl.write('B', bind.Bytes())
	if typ, _ := cl.read(); typ != '2' {
		t.Fatalf("want BindComplete, got %q", typ)
	}

	var exec bytes.Buffer
	exec.WriteByte(0)
	exec.Write([]byte{0, 0, 0, 0})
	cl.write('E', exec.Bytes())
	cl.write('S', nil)
	types, bodies := cl.untilReady()
	if bytes.IndexByte(types, 'T') >= 0 {
		t.Fatalf("Describe 已发过 RowDescription，Execute 不该再发，got %q", types)
	}
	idx := bytes.IndexByte(types, 'D')
	if idx < 0 {
		t.Fatalf("没有 DataRow，got %q", types)
	}
	d := bodies[idx]
	if n := int(binary.BigEndian.Uint16(d)); n != 1 {
		t.Fatalf("应 1 列，got %d", n)
	}
	l := binary.BigEndian.Uint32(d[2:])
	if l != 8 {
		t.Fatalf("二进制 int8 应 8 字节，got %d", l)
	}
	if got := int64(binary.BigEndian.Uint64(d[6:])); got != 70000 {
		t.Fatalf("want 70000, got %d", got)
	}
}
