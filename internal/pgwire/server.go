// Package pgwire 实现 PostgreSQL v3 线协议的服务端最小可用集，让 psql / DBeaver /
// psycopg2 / node-postgres 这类 PG 客户端能直接连上 LIDB。
//
// 为什么现在补：0.11.0 曾主动删掉 PG/MySQL 线协议，理由是「半兼容」——连上了但 `\d`
// 没结果、两套凭据、端口嗅探。0.26.3 只加回 PG，并把这些坑在设计上堵掉：
//
//   - 独立端口（-pg-addr），不做单端口嗅探，HTTP 端口行为一点不变；
//   - 认证复用现有账户（用户名+密码），scope 决定只读/读写，不引入第二套凭据存储；
//   - 支持 simple query 与 extended query（Parse/Bind/Describe/Execute/Sync），
//     参数化能真用，不是只能跑字面量 SQL；
//   - 客户端探测用的少数元数据查询（version / current_database / pg_database /
//     pg_class）在协议层直接合成结果，让 \l \dt 有东西看；
//   - 明确不支持的（COPY、LISTEN/NOTIFY、游标、二进制参数）回 ErrorResponse，
//     不返回空结果假装成功——「连上了但什么都没查到」比连不上更坏。
package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// AuthFunc 校验用户名密码，成功返回该账户的 scope（read / write / admin）。
type AuthFunc func(user, password string) (scope string, ok bool)

// Server 是 PG 线协议入口。
type Server struct {
	DB    *sqlcore.DB
	Auth  AuthFunc
	Logf  func(format string, args ...any)
	pid   atomic.Uint32
	start time.Time
}

// Serve 在 ln 上接受连接，直到 ln 关闭。
func (s *Server) Serve(ln net.Listener) error {
	if s.start.IsZero() {
		s.start = time.Now()
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

type conn struct {
	srv *Server
	nc  net.Conn
	br  *bufio.Reader
	bw  *bufio.Writer

	user  string
	scope string
	sess  *sqlcore.Session
	inTx  bool
	txErr bool

	// psql 的 \d 是两段式：先 SELECT c.oid ... FROM pg_class 拿到 oid，
	// 再拿 oid 查 pg_attribute。这里按连接记住 oid→表名，两段才对得上同一张表。
	tableByOID map[int32]string
	nextOID    int32
}

func (s *Server) handle(nc net.Conn) {
	defer nc.Close()
	c := &conn{srv: s, nc: nc, br: bufio.NewReaderSize(nc, 16<<10), bw: bufio.NewWriterSize(nc, 16<<10),
		tableByOID: map[int32]string{}, nextOID: 16384}
	params, err := c.readStartup()
	if err != nil {
		return
	}
	if err := c.authenticate(params); err != nil {
		c.sendErr("FATAL", "28P01", err.Error())
		return
	}
	c.sess = s.DB.Session()
	if db := params["database"]; db != "" && !strings.EqualFold(db, "postgres") {
		// 客户端连的 database 名直接当 LIDB 的库名；不存在就让后续语句自然报错
		c.sess.SetDB(db)
	}
	if err := c.sendReady(); err != nil {
		return
	}
	c.loop()
}

// ---------- 启动与认证 ----------

func (c *conn) readStartup() (map[string]string, error) {
	for {
		var h [4]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return nil, err
		}
		n := int(binary.BigEndian.Uint32(h[:]))
		if n < 8 || n > 1<<20 {
			return nil, fmt.Errorf("pgwire: bad startup length %d", n)
		}
		body := make([]byte, n-4)
		if _, err := io.ReadFull(c.br, body); err != nil {
			return nil, err
		}
		code := binary.BigEndian.Uint32(body[:4])
		switch code {
		case 80877103: // SSLRequest：不提供 TLS，回 'N' 让客户端走明文（生产应在前面挂 TLS 终结）
			if _, err := c.bw.Write([]byte{'N'}); err != nil {
				return nil, err
			}
			if err := c.bw.Flush(); err != nil {
				return nil, err
			}
			continue
		case 80877102: // CancelRequest：没有可取消的长查询，直接断开
			return nil, io.EOF
		case 196608: // 3.0
			out := map[string]string{}
			rest := body[4:]
			for len(rest) > 1 {
				i := bytes.IndexByte(rest, 0)
				if i <= 0 {
					break
				}
				k := string(rest[:i])
				rest = rest[i+1:]
				j := bytes.IndexByte(rest, 0)
				if j < 0 {
					break
				}
				out[k] = string(rest[:j])
				rest = rest[j+1:]
			}
			return out, nil
		default:
			return nil, fmt.Errorf("pgwire: unsupported protocol version %d", code)
		}
	}
}

func (c *conn) authenticate(params map[string]string) error {
	c.user = params["user"]
	if c.user == "" {
		return fmt.Errorf("pgwire: startup 没带 user")
	}
	if c.srv.Auth == nil {
		return fmt.Errorf("pgwire: 没配置认证函数")
	}
	// AuthenticationCleartextPassword：PG 客户端普遍支持，且不需要服务端存 SCRAM verifier
	if err := c.writeMsg('R', be32v(3)); err != nil {
		return err
	}
	typ, payload, err := c.readMsg()
	if err != nil {
		return err
	}
	if typ != 'p' {
		return fmt.Errorf("pgwire: 期望 PasswordMessage，收到 %q", typ)
	}
	pass := strings.TrimRight(string(payload), "\x00")
	scope, ok := c.srv.Auth(c.user, pass)
	if !ok {
		return fmt.Errorf("password authentication failed for user %q", c.user)
	}
	c.scope = scope
	if err := c.writeMsg('R', be32v(0)); err != nil { // AuthenticationOk
		return err
	}
	// 这几个 ParameterStatus 客户端会用：没有 server_version 有些驱动直接报错
	for _, kv := range [][2]string{
		{"server_version", "16.0"},
		{"server_encoding", "UTF8"},
		{"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"},
		{"integer_datetimes", "on"},
		{"standard_conforming_strings", "on"},
		{"TimeZone", "UTC"},
		{"application_name", params["application_name"]},
	} {
		if kv[1] == "" {
			continue
		}
		var b bytes.Buffer
		b.WriteString(kv[0])
		b.WriteByte(0)
		b.WriteString(kv[1])
		b.WriteByte(0)
		if err := c.writeMsg('S', b.Bytes()); err != nil {
			return err
		}
	}
	c.srv.pid.Add(1)
	var k bytes.Buffer
	be32(&k, 1000+c.srv.pid.Load())
	be32(&k, uint32(time.Now().UnixNano()))
	if err := c.writeMsg('K', k.Bytes()); err != nil {
		return err
	}
	return nil
}

// ---------- 主循环 ----------

type prepared struct {
	sql string
	// 客户端在 Parse 里给的参数类型 OID；目前只用于诊断，不做严格类型校验
	paramOIDs []uint32
}

type portal struct {
	stmt   *prepared
	params []sqlcore.Value
}

func (c *conn) loop() {
	stmts := map[string]*prepared{}
	portals := map[string]*portal{}
	for {
		typ, payload, err := c.readMsg()
		if err != nil {
			return
		}
		switch typ {
		case 'Q': // simple query
			sql := strings.TrimRight(string(payload), "\x00")
			c.handleSimple(sql)
		case 'P': // Parse
			name, sql, oids, perr := parseParse(payload)
			if perr != nil {
				c.fail("08P01", perr.Error())
				continue
			}
			stmts[name] = &prepared{sql: sql, paramOIDs: oids}
			c.writeMsg('1', nil) // ParseComplete
		case 'B': // Bind
			name, stmtName, vals, berr := parseBind(payload)
			if berr != nil {
				c.fail("08P01", berr.Error())
				continue
			}
			st, ok := stmts[stmtName]
			if !ok {
				c.fail("26000", fmt.Sprintf("prepared statement %q does not exist", stmtName))
				continue
			}
			portals[name] = &portal{stmt: st, params: vals}
			c.writeMsg('2', nil) // BindComplete
		case 'D': // Describe
			// 只回 NoData：真结果集在执行时随 RowDescription 一起给。psycopg2 / pg /
			// psql 都接受，客户端拿到的 description 来自 Execute 后那条 RowDescription。
			c.writeMsg('n', nil)
		case 'E': // Execute
			pname, _, perr := parseExecute(payload)
			if perr != nil {
				c.fail("08P01", perr.Error())
				continue
			}
			p, ok := portals[pname]
			if !ok {
				c.fail("34000", fmt.Sprintf("portal %q does not exist", pname))
				continue
			}
			c.execOne(p.stmt.sql, p.params)
		case 'S': // Sync
			c.sendReady()
		case 'H': // Flush
			c.bw.Flush()
		case 'C': // Close
			c.writeMsg('3', nil) // CloseComplete
		case 'X':
			return
		default:
			// FunctionCall('F')、CopyData('d') 之类一律明确拒绝，不静默忽略
			c.fail("0A000", fmt.Sprintf("pgwire: 不支持的消息类型 %q", typ))
			c.sendReady()
		}
	}
}

func (c *conn) handleSimple(sql string) {
	for _, one := range splitStatements(sql) {
		if strings.TrimSpace(one) == "" {
			continue
		}
		if !c.execOne(one, nil) {
			break
		}
	}
	c.sendReady()
}

// execOne 执行一条语句并把它编码成协议消息；返回 false 表示出错（事务内标记为失败）。
func (c *conn) execOne(sql string, params []sqlcore.Value) bool {
	up := strings.ToUpper(strings.TrimSpace(sql))
	switch up {
	case "BEGIN", "BEGIN WORK", "START TRANSACTION", "BEGIN TRANSACTION":
		c.inTx = true
	case "COMMIT", "COMMIT WORK", "END":
		c.inTx, c.txErr = false, false
	case "ROLLBACK", "ABORT", "ROLLBACK WORK":
		c.inTx, c.txErr = false, false
	}
	if c.txErr {
		c.fail("25P02", "current transaction is aborted, commands ignored until end of transaction block")
		return false
	}

	res, err := c.run(sql, params)
	if err != nil {
		code := "42601"
		msg := err.Error()
		switch {
		case strings.Contains(msg, "permission denied"), strings.Contains(msg, "not allowed"):
			code = "42501" // insufficient_privilege
		case strings.Contains(msg, "does not exist"):
			code = "42P01" // undefined_table
		}
		c.fail(code, msg)
		if c.inTx {
			c.txErr = true
		}
		return false
	}
	if res == nil {
		c.writeMsg('C', cstr("OK"))
		return true
	}
	if len(res.Columns) > 0 {
		c.sendRows(res)
	}
	tag := res.Tag
	if tag == "" {
		tag = fmt.Sprintf("OK %d", res.Affected)
	}
	c.writeMsg('C', cstr(tag))
	return true
}

func (c *conn) run(sql string, params []sqlcore.Value) (*sqlcore.Result, error) {
	if res, ok := c.metaQuery(sql); ok {
		return res, nil
	}
	if c.scope == "read" && isWriteSQL(sql) {
		return nil, fmt.Errorf("permission denied: account %q is read-only (scope=read)", c.user)
	}
	return c.sess.Exec(sql, params)
}

// ---------- 元数据 ----------

// metaQuery 处理客户端连上就会发的探测语句。这些不是「假装实现了系统目录」，
// 而是把 LIDB 真有的东西（版本、当前库、库列表、表清单）按 PG 的列形状答回去。
func (c *conn) metaQuery(sql string) (*sqlcore.Result, bool) {
	n := normalize(sql)
	switch {
	case strings.HasPrefix(n, "select version()"), strings.Contains(n, "select version() as"):
		return rowsOf([]string{"version"}, [][]string{{"PostgreSQL 16.0 (LIDB)"}}), true
	case strings.Contains(n, "current_database()"):
		return rowsOf([]string{"current_database"}, [][]string{{c.sess.CurrentDB()}}), true
	case strings.Contains(n, "current_schema()"):
		return rowsOf([]string{"current_schema"}, [][]string{{"public"}}), true
	case strings.HasPrefix(n, "show server_version"):
		return rowsOf([]string{"server_version"}, [][]string{{"16.0"}}), true
	case strings.HasPrefix(n, "show transaction isolation level"):
		return rowsOf([]string{"transaction_isolation"}, [][]string{{"read committed"}}), true
	case strings.Contains(n, "set_config("), strings.Contains(n, "current_setting("):
		// psql 每条元命令前会 set_config('search_path', ...)，回一行空值即可
		val := "main"
		if strings.Contains(n, "current_setting(") {
			if strings.Contains(n, "server_version") {
				val = "16.0"
			}
		} else {
			val = ""
		}
		return rowsOf([]string{"set_config"}, [][]string{{val}}), true
	case strings.HasPrefix(n, "show "):
		// 其余 SHOW（search_path、client_encoding…）回一个空结果，避免驱动报未知参数
		return rowsOf([]string{strings.Fields(n)[1]}, nil), true
	case strings.Contains(n, "pg_catalog.pg_database"), strings.Contains(n, " from pg_database"):
		return c.listDatabases(), true
	// 顺序有讲究：psql 的 \d 同时出现 pg_class 与 pg_namespace，\dt 也带 join，
	// 所以更具体的 pg_attribute / pg_class 必须排在 pg_namespace 前面匹配。
	case strings.Contains(n, "pg_catalog.pg_attribute"), strings.Contains(n, "from pg_attribute"):
		return c.listColumns(sql), true
	case strings.Contains(n, "from pg_catalog.pg_class"), strings.Contains(n, "from pg_class"):
		return c.listTables(), true
	case strings.Contains(n, "pg_catalog.pg_namespace"):
		return rowsOf([]string{"nspname"}, [][]string{{"public"}}), true
	}
	return nil, false
}

func (c *conn) listDatabases() *sqlcore.Result {
	res, err := c.sess.Exec("SHOW DATABASES", nil)
	if err != nil {
		return rowsOf([]string{"datname"}, nil)
	}
	var out [][]string
	for _, row := range res.Rows {
		out = append(out, []string{row[0].Text()})
	}
	return rowsOf([]string{"datname"}, out)
}

func (c *conn) listTables() *sqlcore.Result {
	cols := []string{"oid", "nspname", "relname", "relkind"}
	res, err := c.sess.Exec("SHOW TABLES", nil)
	if err != nil {
		return rowsOf(cols, nil)
	}
	var out [][]string
	for _, row := range res.Rows {
		name := row[0].Text()
		oid, ok := c.oidOf(name)
		if !ok {
			oid = c.nextOID
			c.nextOID++
			c.tableByOID[oid] = name
		}
		out = append(out, []string{strconv.Itoa(int(oid)), "public", name, "r"})
	}
	return rowsOf(cols, out)
}

func (c *conn) oidOf(name string) (int32, bool) {
	for oid, n := range c.tableByOID {
		if n == name {
			return oid, true
		}
	}
	return 0, false
}

// listColumns 处理 psql \d：形如 SELECT ... FROM pg_attribute a ... WHERE a.attrelid = 't'::regclass
// 表名从 SQL 里的 'name'::regclass 或 WHERE 里出现的表名抠出来，拿 DESCRIBE 的结果填列。
func (c *conn) listColumns(sql string) *sqlcore.Result {
	table := regclassName(sql)
	if table == "" {
		// psql \d 的第二段用 oid（'16384'::pg_catalog.oid），从连接内的映射反查表名
		if oid := quotedOID(sql); oid != 0 {
			table = c.tableByOID[oid]
		}
	}
	if table == "" {
		return rowsOf([]string{"attname", "atttypid", "attnotnull"}, nil)
	}
	res, err := c.sess.Exec("DESCRIBE "+quoteIdent(table), nil)
	if err != nil {
		return rowsOf([]string{"attname", "atttypid", "attnotnull"}, nil)
	}
	var out [][]string
	for _, row := range res.Rows {
		// DESCRIBE 列：字段名 / 类型 / 主键 / 允许空 / 默认…
		name := row[0].Text()
		typ := "text"
		if len(row) > 1 {
			typ = row[1].Text()
		}
		pk := ""
		if len(row) > 2 {
			pk = row[2].Text()
		}
		notnull := "f"
		if strings.EqualFold(pk, "yes") || strings.EqualFold(pk, "true") || pk == "PRI" {
			notnull = "t"
		}
		out = append(out, []string{name, strconv.Itoa(int(typeOID(typ))), notnull})
	}
	return rowsOf([]string{"attname", "atttypid", "attnotnull"}, out)
}

// ---------- 结果编码 ----------

func (c *conn) sendRows(res *sqlcore.Result) {
	oids := make([]uint32, len(res.Columns))
	for i := range res.Columns {
		oids[i] = 25 // 默认 text：没有行可推断时，错也错在「都能当字符串读」这一侧
	}
	if len(res.Rows) > 0 {
		for i := range res.Columns {
			if i < len(res.Rows[0]) {
				oids[i] = valueOID(res.Rows[0][i])
			}
		}
	}
	var b bytes.Buffer
	be16(&b, uint16(len(res.Columns)))
	for i, name := range res.Columns {
		b.WriteString(name)
		b.WriteByte(0)
		be32(&b, 0)              // table oid
		be16(&b, 0)              // attnum
		be32(&b, oids[i])        // type oid
		var tl [2]byte
		binary.BigEndian.PutUint16(tl[:], uint16(typeLen(oids[i])))
		b.Write(tl[:])
		be32(&b, 0xFFFFFFFF)     // typmod = -1
		be16(&b, 0)              // format = text
	}
	c.writeMsg('T', b.Bytes())

	for _, row := range res.Rows {
		var d bytes.Buffer
		be16(&d, uint16(len(row)))
		for _, v := range row {
			if v.IsNull() {
				be32(&d, 0xFFFFFFFF)
				continue
			}
			txt := cellText(v)
			be32(&d, uint32(len(txt)))
			d.WriteString(txt)
		}
		c.writeMsg('D', d.Bytes())
	}
}

func cellText(v sqlcore.Value) string {
	if v.K == sqlcore.KBool {
		if v.B {
			return "t"
		}
		return "f"
	}
	return v.Text()
}

func valueOID(v sqlcore.Value) uint32 {
	switch v.K {
	case sqlcore.KNull:
		return 25
	case sqlcore.KInt:
		// 窄的按 int4 报：node-postgres 对 int8 一律返回字符串（怕超 JS 精度），
		// 报成 int4 才能拿到 number。超出 int32 的值退回 int8，精度不丢。
		if v.I >= -2147483648 && v.I <= 2147483647 {
			return 23
		}
		return 20
	case sqlcore.KFloat:
		return 701 // float8
	case sqlcore.KBool:
		return 16
	case sqlcore.KDec:
		return 1700 // numeric
	case sqlcore.KJSON:
		return 114 // json
	default:
		return 25
	}
}

// typeOID 把 LIDB 的列类型名映射成 PG 的 OID，供 \d 显示。
func typeOID(typ string) uint32 {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "int", "bigint":
		return 20
	case "float":
		return 701
	case "decimal", "numeric":
		return 1700
	case "bool", "boolean":
		return 16
	case "date":
		return 1082
	case "timestamp", "datetime":
		return 1114
	case "json", "jsonb":
		return 114
	default:
		return 25
	}
}

func typeLen(oid uint32) int32 {
	switch oid {
	case 20, 701, 1114:
		return 8
	case 23, 1082:
		return 4
	case 16:
		return 1
	case 1700:
		return -1
	default:
		return -1
	}
}

func rowsOf(cols []string, rows [][]string) *sqlcore.Result {
	out := &sqlcore.Result{Columns: cols}
	for _, r := range rows {
		vals := make([]sqlcore.Value, len(r))
		for i, s := range r {
			vals[i] = sqlcore.TextVal(s)
		}
		out.Rows = append(out.Rows, vals)
	}
	out.Tag = fmt.Sprintf("SELECT %d", len(out.Rows))
	return out
}

// ---------- 协议消息 ----------

func (c *conn) readMsg() (byte, []byte, error) {
	typ, err := c.br.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	var h [4]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(h[:]))
	if n < 4 || n > 64<<20 {
		return 0, nil, fmt.Errorf("pgwire: bad message length %d", n)
	}
	payload := make([]byte, n-4)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

func (c *conn) writeMsg(typ byte, payload []byte) error {
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(payload)+4))
	if _, err := c.bw.Write(h[:]); err != nil {
		return err
	}
	if _, err := c.bw.Write(payload); err != nil {
		return err
	}
	return c.bw.Flush()
}

func (c *conn) sendReady() error {
	st := byte('I')
	if c.txErr {
		st = 'E'
	} else if c.inTx {
		st = 'T'
	}
	return c.writeMsg('Z', []byte{st})
}

func (c *conn) fail(code, msg string) {
	c.sendErr("ERROR", code, msg)
}

func (c *conn) sendErr(sev, code, msg string) {
	var b bytes.Buffer
	b.WriteByte('S')
	b.WriteString(sev)
	b.WriteByte(0)
	b.WriteByte('V')
	b.WriteString(sev)
	b.WriteByte(0)
	b.WriteByte('C')
	b.WriteString(code)
	b.WriteByte(0)
	b.WriteByte('M')
	b.WriteString(msg)
	b.WriteByte(0)
	b.WriteByte(0)
	c.writeMsg('E', b.Bytes())
}

// ---------- 解析辅助 ----------

func parseParse(payload []byte) (name, sql string, oids []uint32, err error) {
	i := 0
	name, i, err = readCStr(payload, i)
	if err != nil {
		return
	}
	sql, i, err = readCStr(payload, i)
	if err != nil {
		return
	}
	if i+2 > len(payload) {
		return "", "", nil, fmt.Errorf("Parse 消息截断")
	}
	n := int(binary.BigEndian.Uint16(payload[i:]))
	i += 2
	for k := 0; k < n; k++ {
		if i+4 > len(payload) {
			return "", "", nil, fmt.Errorf("Parse 参数类型截断")
		}
		oids = append(oids, binary.BigEndian.Uint32(payload[i:]))
		i += 4
	}
	return name, sql, oids, nil
}

func parseBind(payload []byte) (portalName, stmtName string, vals []sqlcore.Value, err error) {
	i := 0
	portalName, i, err = readCStr(payload, i)
	if err != nil {
		return
	}
	stmtName, i, err = readCStr(payload, i)
	if err != nil {
		return
	}
	// 参数格式码
	if i+2 > len(payload) {
		return "", "", nil, fmt.Errorf("Bind 消息截断")
	}
	fn := int(binary.BigEndian.Uint16(payload[i:]))
	i += 2
	formats := make([]int, fn)
	for k := 0; k < fn; k++ {
		if i+2 > len(payload) {
			return "", "", nil, fmt.Errorf("Bind 格式码截断")
		}
		formats[k] = int(binary.BigEndian.Uint16(payload[i:]))
		i += 2
	}
	if i+2 > len(payload) {
		return "", "", nil, fmt.Errorf("Bind 消息截断")
	}
	pn := int(binary.BigEndian.Uint16(payload[i:]))
	i += 2
	for k := 0; k < pn; k++ {
		if i+4 > len(payload) {
			return "", "", nil, fmt.Errorf("Bind 参数截断")
		}
		l := int32(binary.BigEndian.Uint32(payload[i:]))
		i += 4
		if l < 0 {
			vals = append(vals, sqlcore.NullVal())
			continue
		}
		if i+int(l) > len(payload) {
			return "", "", nil, fmt.Errorf("Bind 参数长度越界")
		}
		raw := payload[i : i+int(l)]
		i += int(l)
		format := 0
		if len(formats) == 1 {
			format = formats[0]
		} else if k < len(formats) {
			format = formats[k]
		}
		if format != 0 {
			// 二进制参数：psycopg2 默认发文本，遇到二进制就明确拒绝，别猜
			return "", "", nil, fmt.Errorf("pgwire: 暂不支持二进制参数格式")
		}
		vals = append(vals, textValue(string(raw)))
	}
	return portalName, stmtName, vals, nil
}

func parseExecute(payload []byte) (portalName string, maxRows uint32, err error) {
	i := 0
	portalName, i, err = readCStr(payload, 0)
	if err != nil {
		return
	}
	if i+4 <= len(payload) {
		maxRows = binary.BigEndian.Uint32(payload[i:])
	}
	return portalName, maxRows, nil
}

func readCStr(b []byte, i int) (string, int, error) {
	j := bytes.IndexByte(b[i:], 0)
	if j < 0 {
		return "", i, fmt.Errorf("pgwire: 缺少字符串结尾")
	}
	return string(b[i : i+j]), i + j + 1, nil
}

// textValue 把协议里的文本参数转成 sqlcore.Value：能当整数/小数就转，否则当文本。
func textValue(s string) sqlcore.Value {
	if s == "" {
		return sqlcore.TextVal(s)
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return sqlcore.IntVal(i)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return sqlcore.FloatVal(f)
	}
	return sqlcore.TextVal(s)
}

// be32v 返回 4 字节大端，供需要直接取字节的调用点用（be32 是写进 Buffer）。
func be32v(v uint32) []byte {
	var x [4]byte
	binary.BigEndian.PutUint32(x[:], v)
	return x[:]
}

func be16(b *bytes.Buffer, v uint16) {
	var x [2]byte
	binary.BigEndian.PutUint16(x[:], v)
	b.Write(x[:])
}

func be32(b *bytes.Buffer, v uint32) {
	var x [4]byte
	binary.BigEndian.PutUint32(x[:], v)
	b.Write(x[:])
}

func cstr(s string) []byte {
	return append([]byte(s), 0)
}

func normalize(sql string) string {
	return strings.Join(strings.Fields(strings.ToLower(sql)), " ")
}

// splitStatements 按分号切多条语句，跳过单引号/双引号/注释里的分号。
func splitStatements(sql string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		switch {
		case quote != 0:
			cur.WriteByte(ch)
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
			cur.WriteByte(ch)
		case ch == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			cur.WriteByte('\n')
		case ch == ';':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

func isWriteSQL(sql string) bool {
	f := strings.ToUpper(strings.TrimSpace(sql))
	for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "CREATE", "DROP", "ALTER", "TRUNCATE", "GRANT", "REVOKE"} {
		if strings.HasPrefix(f, kw) {
			return true
		}
	}
	return false
}

// regclassName 从 `'orders'::regclass` 或 `relname = 'orders'` 里抠表名。
func regclassName(sql string) string {
	for _, pat := range []string{"::regclass", "::regclass)"} {
		if i := strings.Index(sql, pat); i > 0 {
			j := strings.LastIndex(sql[:i], "'")
			k := strings.LastIndex(sql[:j], "'")
			if k >= 0 && j > k {
				return sql[k+1 : j]
			}
		}
	}
	return ""
}

// quotedOID 从 `a.attrelid = '16384'::pg_catalog.oid` 里抠 oid。
func quotedOID(sql string) int32 {
	for _, pat := range []string{"::pg_catalog.oid", "::oid"} {
		if i := strings.Index(sql, pat); i > 0 {
			j := strings.LastIndex(sql[:i], "'")
			k := strings.LastIndex(sql[:j], "'")
			if k >= 0 && j > k {
				if n, err := strconv.ParseInt(sql[k+1:j], 10, 32); err == nil {
					return int32(n)
				}
			}
		}
	}
	return 0
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
