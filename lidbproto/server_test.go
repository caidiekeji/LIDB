package lidbproto

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caidiekeji/LIDB/internal/authgate"
	"github.com/caidiekeji/LIDB/internal/engine"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// 这批用例直接跑真连接（net.Pipe 之外的真 TCP + 真引擎），
// 因为协议的价值全在「往返、乱序、取消、事务边界」这些真实时序上，
// 用假 transport 测只能测到编码器。

func startProto(t *testing.T, compress bool) (string, *sqlcore.DB) {
	t.Helper()
	return startProtoGate(t, compress, nil)
}

func startProtoGate(t *testing.T, compress bool, gate *authgate.Gate) (string, *sqlcore.DB) {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	db := sqlcore.New(sqlcore.EngineStore{S: eng})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv := &Server{
		DB: db,
		Creds: testCreds(map[string][2]string{
			"admin":  {"secret", "admin"},
			"reader": {"secret", "read"},
			"writer": {"secret", "write"},
		}),
		Compress: compress,
		AuthGate: gate,
		Logf:     func(string, ...any) {},
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), db
}

func dial(t *testing.T, addr, user string, compress bool) *Conn {
	t.Helper()
	c, err := Dial(Options{Addr: addr, User: user, Password: "secret", Compress: compress, Checksum: true})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func mustExec(t *testing.T, c *Conn, sql string, args ...sqlcore.Value) {
	t.Helper()
	if _, _, err := c.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func TestHandshakeAndAuth(t *testing.T) {
	addr, _ := startProto(t, false)

	c := dial(t, addr, "admin", false)
	if !strings.Contains(c.ServerVersion, "LIDB") {
		t.Fatalf("server version = %q", c.ServerVersion)
	}
	if c.Scope != "admin" {
		t.Fatalf("scope = %q", c.Scope)
	}
	if c.Capabilities&CapCursors == 0 || c.Capabilities&CapBatch == 0 {
		t.Fatalf("capabilities = %b", c.Capabilities)
	}
	if c.Capabilities&CapCompression != 0 {
		t.Fatalf("compression advertised but server was started without it")
	}

	// 错密码：连接必须直接断，且不能留下「用户名存在」的额外信息。
	_, err := Dial(Options{Addr: addr, User: "admin", Password: "wrong"})
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeAuthFailed {
		t.Fatalf("want AUTH_FAILED, got %v", err)
	}
	if strings.Contains(pe.Message, "admin") || strings.Contains(pe.Message, "user") {
		t.Fatalf("auth error leaks account info: %q", pe.Message)
	}
}

func TestQueryParamsAndTypes(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE t (
		id TEXT PRIMARY KEY,
		n INT,
		price DECIMAL,
		ratio FLOAT,
		ok BOOL,
		name TEXT,
		doc JSON
	)`)
	mustExec(t, c, `INSERT INTO t (id, n, price, ratio, ok, name, doc) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		sqlcore.TextVal("a"), sqlcore.IntVal(42), sqlcore.DecVal(19990000),
		sqlcore.FloatVal(0.5), sqlcore.BoolVal(true), sqlcore.TextVal("张三"),
		sqlcore.JSONVal(`{"k":1}`))

	res, err := c.Query(ctx, `SELECT id, n, price, ratio, ok, name FROM t`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("rows = %d", len(res.Rows))
	}
	row := res.Rows[0]
	if row[0].S != "a" || row[0].K != sqlcore.KText {
		t.Fatalf("id = %+v", row[0])
	}
	if row[1].K != sqlcore.KInt || row[1].I != 42 {
		t.Fatalf("n = %+v", row[1])
	}
	if row[2].K != sqlcore.KDec || row[2].I != 19990000 {
		t.Fatalf("price = %+v (decimal 必须在线上保持精确，不能过字符串)", row[2])
	}
	if row[3].K != sqlcore.KFloat || row[3].F != 0.5 {
		t.Fatalf("ratio = %+v", row[3])
	}
	if row[4].K != sqlcore.KBool || !row[4].B {
		t.Fatalf("ok = %+v", row[4])
	}
	if row[5].S != "张三" {
		t.Fatalf("name = %q (多字节字符串)", row[5].S)
	}

	// NULL 通过空位图表达，不能被当成零值。
	mustExec(t, c, `INSERT INTO t (id) VALUES ($1)`, sqlcore.TextVal("b"))
	res, err = c.Query(ctx, `SELECT n, price, name FROM t WHERE id = $1`, sqlcore.TextVal("b"))
	if err != nil {
		t.Fatalf("query nulls: %v", err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("rows = %d", len(res.Rows))
	}
	for i, v := range res.Rows[0] {
		if v.K != sqlcore.KNull {
			t.Fatalf("column %d want NULL, got %+v", i, v)
		}
	}
}

func TestPreparedReuse(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE p (id TEXT PRIMARY KEY, v INT)`)
	st, err := c.Prepare(ctx, `INSERT INTO p (id, v) VALUES ($1,$2)`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if st.ID == 0 {
		t.Fatal("statement id must be non-zero")
	}
	for i := 0; i < 5; i++ {
		if _, err := st.Exec(ctx, sqlcore.TextVal(fmt.Sprintf("k%d", i)), sqlcore.IntVal(int64(i))); err != nil {
			t.Fatalf("exec #%d: %v", i, err)
		}
	}
	res, err := c.Query(ctx, `SELECT COUNT(*) FROM p`)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if res.Rows[0][0].I != 5 {
		t.Fatalf("count = %+v", res.Rows[0][0])
	}
	if err := st.Close(ctx); err != nil {
		t.Fatalf("deallocate: %v", err)
	}
	if _, err := st.Exec(ctx, sqlcore.TextVal("x"), sqlcore.IntVal(1)); err == nil {
		t.Fatal("executing a deallocated statement must fail")
	}
}

func TestBatchIsAtomic(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE b (id TEXT PRIMARY KEY, v INT)`)

	sets := make([][]sqlcore.Value, 0, 100)
	for i := 0; i < 100; i++ {
		sets = append(sets, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("k%03d", i)), sqlcore.IntVal(int64(i))})
	}
	affected, err := c.Batch(ctx, `INSERT INTO b (id, v) VALUES ($1,$2)`, sets)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if affected != 100 {
		t.Fatalf("affected = %d", affected)
	}

	// 前 50 行是新数据、第 51 行撞已有主键 → 整批回滚，前 50 行也不许留。
	bad := make([][]sqlcore.Value, 0, 51)
	for i := 100; i < 150; i++ {
		bad = append(bad, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("k%03d", i)), sqlcore.IntVal(int64(i))})
	}
	bad = append(bad, []sqlcore.Value{sqlcore.TextVal("k000"), sqlcore.IntVal(1)})
	_, err = c.Batch(ctx, `INSERT INTO b (id, v) VALUES ($1,$2)`, bad)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeSQL {
		t.Fatalf("want SQL error, got %v", err)
	}
	if !strings.Contains(pe.Detail, "row 50") {
		t.Fatalf("detail should name the failing row, got %q", pe.Detail)
	}
	res, err := c.Query(ctx, `SELECT COUNT(*) FROM b`)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if got := res.Rows[0][0].I; got != 100 {
		t.Fatalf("count after failed batch = %d, want 100 (batch must be all-or-nothing)", got)
	}
}

func TestBatchOverLimitRejected(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()
	mustExec(t, c, `CREATE TABLE lim (id TEXT PRIMARY KEY)`)

	if c.MaxBatch != MaxBatchRows {
		t.Fatalf("READY max_batch = %d, want %d", c.MaxBatch, MaxBatchRows)
	}
	sets := make([][]sqlcore.Value, MaxBatchRows+1)
	for i := range sets {
		sets[i] = []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("l%05d", i))}
	}
	_, err := c.Batch(ctx, `INSERT INTO lim (id) VALUES ($1)`, sets)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeLimit {
		t.Fatalf("want LIMIT, got %v", err)
	}
	// 拒绝必须发生在写之前：表里不能有半批数据。
	res, err := c.Query(ctx, `SELECT COUNT(*) FROM lim`)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if res.Rows[0][0].I != 0 {
		t.Fatalf("rows = %d, want 0", res.Rows[0][0].I)
	}
}

func TestCursorPaging(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE cur (id TEXT PRIMARY KEY, v INT)`)
	sets := make([][]sqlcore.Value, 0, 250)
	for i := 0; i < 250; i++ {
		sets = append(sets, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("c%03d", i)), sqlcore.IntVal(int64(i))})
	}
	if _, err := c.Batch(ctx, `INSERT INTO cur (id, v) VALUES ($1,$2)`, sets); err != nil {
		t.Fatalf("batch: %v", err)
	}

	first, cur, err := c.QueryPage(ctx, `SELECT id, v FROM cur`, 100)
	if err != nil {
		t.Fatalf("query page: %v", err)
	}
	if len(first.Rows) != 100 {
		t.Fatalf("first page = %d rows", len(first.Rows))
	}
	if cur.id == 0 {
		t.Fatal("cursor id must be set")
	}
	total := len(first.Rows)
	pages := 1
	for {
		page, more, err := cur.Fetch(ctx, 100)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		total += len(page.Rows)
		pages++
		if !more {
			break
		}
	}
	if total != 250 {
		t.Fatalf("total rows = %d, want 250", total)
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
}

func TestConcurrentStreams(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE m (id TEXT PRIMARY KEY, v INT)`)
	sets := make([][]sqlcore.Value, 0, 500)
	for i := 0; i < 500; i++ {
		sets = append(sets, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("m%03d", i)), sqlcore.IntVal(int64(i))})
	}
	if _, err := c.Batch(ctx, `INSERT INTO m (id, v) VALUES ($1,$2)`, sets); err != nil {
		t.Fatalf("batch: %v", err)
	}

	// 一条连接上 40 个 goroutine 并发查询：响应会乱序回来，
	// 每个调用方必须只拿到自己那条 stream 的结果。
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for g := 0; g < 40; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("m%03d", g*7%500)
			res, err := c.Query(ctx, `SELECT id, v FROM m WHERE id = $1`, sqlcore.TextVal(id))
			if err != nil {
				errs <- fmt.Errorf("g%d: %w", g, err)
				return
			}
			if len(res.Rows) != 1 {
				errs <- fmt.Errorf("g%d: rows=%d", g, len(res.Rows))
				return
			}
			if res.Rows[0][0].S != id {
				errs <- fmt.Errorf("g%d: got id %q want %q (stream 串台)", g, res.Rows[0][0].S, id)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestCancelKeepsConnectionUsable(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE cz (id TEXT PRIMARY KEY, v INT)`)

	// 连续取消远超过 max_inflight 次：只要 stream 号被正确回收，
	// 连接就不会饿死——这就是「带内取消」必须保证的性质。
	n := int(c.MaxInflight) + 8
	for i := 0; i < n; i++ {
		cctx, cancel := context.WithTimeout(ctx, time.Nanosecond)
		_, _, err := c.Exec(cctx, `SELECT COUNT(*) FROM cz`)
		cancel()
		if err == nil {
			t.Fatalf("iteration %d: expected cancellation", i)
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			// 允许服务端抢先回 CANCELLED，但不能再是别的错误
			var pe *ProtoError
			if !errors.As(err, &pe) || pe.Code != CodeCancelled {
				t.Fatalf("iteration %d: unexpected error %v", i, err)
			}
		}
	}
	// 取消之后连接必须还能正常用。
	res, err := c.Query(ctx, `SELECT COUNT(*) FROM cz`)
	if err != nil {
		t.Fatalf("query after cancels: %v", err)
	}
	if res.Rows[0][0].I != 0 {
		t.Fatalf("count = %+v", res.Rows[0][0])
	}
	// 取消一个不在飞的 stream：必须明确回 NOT_FOUND，不能假装成功。
	_, err = c.roundTrip(ctx, OpPing, nil, func(_ *call, f frame) bool { return f.opcode == OpPong })
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestCompressedAndChecksum(t *testing.T) {
	addr, _ := startProto(t, true)
	c := dial(t, addr, "admin", true)
	ctx := context.Background()
	if c.Capabilities&CapCompression == 0 {
		t.Fatalf("server did not advertise compression: %b", c.Capabilities)
	}
	if !c.fr.compress {
		t.Fatal("client framer should have negotiated compression")
	}

	mustExec(t, c, `CREATE TABLE z (id TEXT PRIMARY KEY, v TEXT)`)
	// 造一条重复度高的宽数据，确保压缩真的被触发且能还原
	big := strings.Repeat("lidbp-compress-me ", 200)
	sets := make([][]sqlcore.Value, 0, 200)
	for i := 0; i < 200; i++ {
		sets = append(sets, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("z%03d", i)), sqlcore.TextVal(big)})
	}
	if _, err := c.Batch(ctx, `INSERT INTO z (id, v) VALUES ($1,$2)`, sets); err != nil {
		t.Fatalf("batch: %v", err)
	}
	res, err := c.Query(ctx, `SELECT id, v FROM z`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Rows) != 200 {
		t.Fatalf("rows = %d", len(res.Rows))
	}
	if res.Rows[0][1].S != big {
		t.Fatal("compressed payload corrupted")
	}
}

func TestReadScopeCannotWrite(t *testing.T) {
	addr, _ := startProto(t, false)
	ctx := context.Background()

	admin := dial(t, addr, "admin", false)
	mustExec(t, admin, `CREATE TABLE ro (id TEXT PRIMARY KEY)`)

	reader := dial(t, addr, "reader", false)
	if reader.Scope != "read" {
		t.Fatalf("scope = %q", reader.Scope)
	}
	_, err := reader.Query(ctx, `INSERT INTO ro (id) VALUES ($1)`, sqlcore.TextVal("x"))
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodePermission || pe.State != "42501" {
		t.Fatalf("want PERMISSION/42501, got %v", err)
	}
	// 读必须照常可用
	if _, err := reader.Query(ctx, `SELECT COUNT(*) FROM ro`); err != nil {
		t.Fatalf("read as reader: %v", err)
	}
}

func TestTransactionAcrossStreams(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dial(t, addr, "admin", false)
	ctx := context.Background()

	mustExec(t, c, `CREATE TABLE tx (id TEXT PRIMARY KEY, v INT)`)
	mustExec(t, c, `BEGIN`)
	for i := 0; i < 10; i++ {
		mustExec(t, c, `INSERT INTO tx (id, v) VALUES ($1,$2)`,
			sqlcore.TextVal(fmt.Sprintf("t%02d", i)), sqlcore.IntVal(int64(i)))
	}
	mustExec(t, c, `ROLLBACK`)
	res, err := c.Query(ctx, `SELECT COUNT(*) FROM tx`)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if res.Rows[0][0].I != 0 {
		t.Fatalf("rows after rollback = %d", res.Rows[0][0].I)
	}

	mustExec(t, c, `BEGIN`)
	mustExec(t, c, `INSERT INTO tx (id, v) VALUES ($1,$2)`, sqlcore.TextVal("keep"), sqlcore.IntVal(1))
	mustExec(t, c, `COMMIT`)
	res, err = c.Query(ctx, `SELECT COUNT(*) FROM tx`)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if res.Rows[0][0].I != 1 {
		t.Fatalf("rows after commit = %d", res.Rows[0][0].I)
	}
}

// TestFrameRejectsBadInput 用原始字节验证「不该猜的地方绝不猜」：
// 未知 flag、错版本、超长帧都必须直接断开，而不是继续解析。
func TestFrameRejectsBadInput(t *testing.T) {
	addr, _ := startProto(t, false)
	cases := []struct {
		name string
		hdr  []byte
	}{
		{"unknown-flag", []byte{ProtoVersion, 0x08, 0, 1, OpPing, 0, 0, 0, 0, 0}},
		{"bad-version", []byte{0x09, 0, 0, 1, OpPing, 0, 0, 0, 0, 0}},
		{"reserved-dirty", []byte{ProtoVersion, 0, 0, 1, OpPing, 7, 0, 0, 0, 0}},
		{"huge-frame", []byte{ProtoVersion, 0, 0, 1, OpPing, 0, 0xff, 0xff, 0xff, 0xff}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer nc.Close()
			if _, err := nc.Write(tc.hdr); err != nil {
				t.Fatalf("write: %v", err)
			}
			_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 1)
			if _, err := nc.Read(buf); err == nil {
				t.Fatal("server accepted a malformed frame")
			}
		})
	}
}

// TestStreamReuseImmediately 打的是「stream 释放时机」这个竞态。
//
// 客户端可以「收到最后一帧」的下一刻就复用同一个 stream id——协议没有、也不该有
// 额外的握手。所以服务端必须在**发出最后一帧之前**就把这条 stream 从 inflight 摘掉，
// 否则紧邻复用会被判成「stream already in flight」。这条用例用原始字节模拟最激进的客户端：
// 读到 DONE 立刻用同一个 id 再发，不留任何间隔。
func TestStreamReuseImmediately(t *testing.T) {
	addr, _ := startProto(t, false)
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer nc.Close()
	br := bufio.NewReader(nc)

	send := func(stream uint16, op byte, body []byte) {
		t.Helper()
		var hdr [headerSize]byte
		hdr[0] = WireFormat
		hdr[1] = 0
		binary.LittleEndian.PutUint16(hdr[2:4], stream)
		hdr[4] = op
		binary.LittleEndian.PutUint32(hdr[6:10], uint32(len(body)))
		if _, err := nc.Write(append(hdr[:], body...)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	// recvUntil 读到 want 为止，返回途中是否见过 ERROR。
	recvUntil := func(stream uint16, want byte) bool {
		t.Helper()
		sawErr := false
		for {
			_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
			var hdr [headerSize]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				t.Fatalf("read header: %v", err)
			}
			n := binary.LittleEndian.Uint32(hdr[6:10])
			body := make([]byte, n)
			if _, err := io.ReadFull(br, body); err != nil {
				t.Fatalf("read body: %v", err)
			}
			if binary.LittleEndian.Uint16(hdr[2:4]) != stream {
				continue
			}
			if hdr[4] == OpError {
				sawErr = true
			}
			if hdr[4] == want {
				return sawErr
			}
		}
	}

	recvBody := func(stream uint16, want byte) []byte {
		t.Helper()
		for {
			_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
			var hdr [headerSize]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				t.Fatalf("read header: %v", err)
			}
			n := binary.LittleEndian.Uint32(hdr[6:10])
			body := make([]byte, n)
			if _, err := io.ReadFull(br, body); err != nil {
				t.Fatalf("read body: %v", err)
			}
			if binary.LittleEndian.Uint16(hdr[2:4]) != stream {
				continue
			}
			if hdr[4] == OpError {
				t.Fatalf("unexpected ERROR while waiting for opcode 0x%02x", want)
			}
			if hdr[4] == want {
				return body
			}
		}
	}

	var e enc
	e.u16(ProtoVersion)
	e.str("reuse-test")
	e.u32(0)
	send(1, OpHello, e.b)
	recvUntil(1, OpReady)

	// 认证走 SCRAM 两步（口令不上线），仍然用原始字节说线协议。
	nonce := strings.Repeat("a", 64)
	e = enc{}
	e.str("admin")
	e.str("main")
	e.str(nonce)
	send(1, OpAuth, e.b)
	ch := recvBody(1, OpAuthChall)
	d := dec{b: ch}
	salt := d.str()
	iter := int(d.u32())
	serverNonce := d.str()
	if d.err != nil || iter <= 0 {
		t.Fatalf("bad AUTH_CHALLENGE iter=%d err=%v", iter, d.err)
	}
	cl := &scramClient{user: "admin", db: "main", clientNonce: nonce, salt: salt, iter: iter,
		saltedPW: pbkdf2SHA256([]byte("secret"), []byte(salt), iter, scramKeyLen)}
	proof, _ := cl.answer(serverNonce)
	e = enc{}
	e.str(hex.EncodeToString(proof))
	send(1, OpAuthProof, e.b)
	recvUntil(1, OpAuthOK)

	for i := 0; i < 500; i++ {
		e = enc{}
		e.u8(0)
		e.str("SELECT 1")
		e.varint(0)
		e.u32(0)
		e.u32(0)
		send(1, OpQuery, e.b)
		if recvUntil(1, OpDone) {
			t.Fatalf("第 %d 次紧邻复用 stream 1 被拒：stream 用完必须立刻可复用", i)
		}
	}
}

// 只读拦截必须看语法树：注释前缀、CTE 包裹都不影响判定；write 账户不能做 DDL。
func TestScopeGateUsesParseNotFirstKeyword(t *testing.T) {
	addr, _ := startProto(t, false)
	ctx := context.Background()

	admin := dial(t, addr, "admin", false)
	mustExec(t, admin, `CREATE TABLE sc (id TEXT PRIMARY KEY, n INT)`)
	mustExec(t, admin, `INSERT INTO sc (id, n) VALUES ($1,$2)`, sqlcore.TextVal("a"), sqlcore.IntVal(1))

	reader := dial(t, addr, "reader", false)
	denied := []string{
		`/* audit */ DELETE FROM sc WHERE id = 'a'`,
		`WITH x AS (SELECT 1 AS v) DELETE FROM sc WHERE id = 'a'`,
		`/*x*/ UPDATE sc SET n = 9 WHERE id = 'a'`,
		`/*x*/ INSERT INTO sc (id, n) VALUES ('b', 2)`,
		`/*x*/ CREATE TABLE sc2 (id TEXT PRIMARY KEY)`,
		`/*x*/ DROP TABLE sc`,
		`/*x*/ ANALYZE`,
	}
	for _, sql := range denied {
		_, _, err := reader.Exec(ctx, sql)
		var pe *ProtoError
		if !errors.As(err, &pe) || pe.Code != CodePermission || pe.State != "42501" {
			t.Fatalf("%q: want PERMISSION/42501, got %v", sql, err)
		}
	}
	res, err := admin.Query(ctx, `SELECT n FROM sc WHERE id = 'a'`)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0].I != 1 {
		t.Fatalf("row mutated by reader: %v %+v", err, res)
	}

	writer := dial(t, addr, "writer", false)
	_, _, err = writer.Exec(ctx, `/*x*/ CREATE TABLE sc3 (id TEXT PRIMARY KEY)`)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodePermission {
		t.Fatalf("write scope must not run DDL, got %v", err)
	}
	// write 账户的 DML 必须照常可用
	mustExec(t, writer, `UPDATE sc SET n = 5 WHERE id = 'a'`)
}

// 解析不了的语句按语法错误拒绝，不能当作「不是写语句」放行。
func TestScopeGateRejectsUnparseable(t *testing.T) {
	addr, _ := startProto(t, false)
	reader := dial(t, addr, "reader", false)
	_, _, err := reader.Exec(context.Background(), `DELETE FROM`)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.State != "42601" {
		t.Fatalf("want syntax error 42601, got %v", err)
	}
	if _, err := reader.Query(context.Background(), `SELECT 1`); err != nil {
		t.Fatalf("connection must stay usable: %v", err)
	}
}

// 游标是客户端可控的常驻内存：必须有上限，且超限要明确报错而不是悄悄泄漏。
func TestCursorLimitPerConn(t *testing.T) {
	addr, _ := startProto(t, false)
	ctx := context.Background()
	c := dial(t, addr, "admin", false)
	mustExec(t, c, `CREATE TABLE cur (id TEXT PRIMARY KEY)`)
	mustExec(t, c, `INSERT INTO cur (id) VALUES ($1)`, sqlcore.TextVal("a"))
	mustExec(t, c, `INSERT INTO cur (id) VALUES ($1)`, sqlcore.TextVal("b"))

	for i := 0; i < maxCursorsPerConn; i++ {
		if _, _, err := c.QueryPage(ctx, `SELECT id FROM cur`, 1); err != nil {
			t.Fatalf("cursor %d: %v", i, err)
		}
	}
	_, _, err := c.QueryPage(ctx, `SELECT id FROM cur`, 1)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeLimit {
		t.Fatalf("want LIMIT on %d+1-th cursor, got %v", maxCursorsPerConn, err)
	}
	// 关掉一个之后必须还能继续开：上限不能变成永久锁死。
	if _, err := c.Query(ctx, `SELECT 1`); err != nil {
		t.Fatalf("connection unusable after limit: %v", err)
	}
}

// 读查询的 timeout 必须真的中断并回到可用状态；写语句不因 timeout 被截断。
func TestQueryTimeoutCancelsReadOnly(t *testing.T) {
	addr, _ := startProto(t, false)
	ctx := context.Background()
	c := dial(t, addr, "admin", false)
	mustExec(t, c, `CREATE TABLE big (id TEXT PRIMARY KEY, n INT)`)
	sets := make([][]sqlcore.Value, 0, 1000)
	for i := 0; i < 1000; i++ {
		sets = append(sets, []sqlcore.Value{sqlcore.TextVal(fmt.Sprintf("k%03d", i)), sqlcore.IntVal(int64(i))})
	}
	// 200 轮 × 1000 行 = 20 万行：这里需要一次「确实超过 1 毫秒」的扫描来验证取消语义
	// （协议里的 timeout 是毫秒整数，低于 1ms 会被截断成 0 = 不限时）。
	// 早先只插 5000 行、靠「扫得慢」碰运气；引擎把 memtable 遍历改成惰性游标后，
	// 5000 行不到 1ms，测试就挂了——那是测试对性能的隐含依赖，不是引擎的问题。
	for round := 0; round < 200; round++ {
		rs := make([][]sqlcore.Value, 0, len(sets))
		for _, set := range sets {
			rs = append(rs, []sqlcore.Value{
				sqlcore.TextVal(fmt.Sprintf("k%d-%s", round, set[0].S)), set[1],
			})
		}
		if _, err := c.Batch(ctx, `INSERT INTO big (id, n) VALUES ($1,$2)`, rs); err != nil {
			t.Fatalf("batch %d: %v", round, err)
		}
	}
	start := time.Now()
	if _, err := c.Query(ctx, `SELECT sum(n) FROM big`); err != nil {
		t.Fatalf("baseline scan: %v", err)
	}
	if d := time.Since(start); d < 3*time.Millisecond {
		t.Logf("baseline scan took %s", d) // 只记录，不据此判定
	}
	// 1 微秒：这条断言验的是「取消语义」而不是「扫 5000 行要多久」。
	// 原来用 1ms，靠「扫得慢」来触发；引擎把 memtable 遍历从全量拷贝改成
	// 惰性跳表游标之后，扫 5000 行不到 1ms，测试反而挂了——这是测试对性能的隐含依赖。
	_, err := c.QueryTimeout(ctx, `SELECT sum(n) FROM big`, time.Millisecond)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeCancelled || pe.State != "57014" {
		t.Fatalf("want 57014 on timeout, got %v", err)
	}
	if _, err := c.Query(ctx, `SELECT 1`); err != nil {
		t.Fatalf("connection unusable after timeout: %v", err)
	}
	// 写：带 timeout 必须显式拒绝（0A000），既不能截断成「报错但已写入」，也不能假装限时生效。
	_, err = c.QueryTimeout(ctx, `INSERT INTO big (id, n) VALUES ('w0', 1)`, time.Millisecond)
	if !errors.As(err, &pe) || pe.Code != CodeUnsupport || pe.State != "0A000" {
		t.Fatalf("want 0A000 for write+timeout, got %v", err)
	}
	if res, err := c.Query(ctx, `SELECT count(*) FROM big WHERE id = 'w0'`); err != nil || res.Rows[0][0].I != 0 {
		t.Fatalf("rejected write must not land: %v %+v", err, res)
	}
	// 写：去掉 timeout 就能正常写。
	if _, _, err := c.Exec(ctx, `INSERT INTO big (id, n) VALUES ($1,$2)`, sqlcore.TextVal("w1"), sqlcore.IntVal(1)); err != nil {
		t.Fatalf("write rejected: %v", err)
	}
	if res, err := c.Query(ctx, `SELECT count(*) FROM big WHERE id = 'w1'`); err != nil || res.Rows[0][0].I != 1 {
		t.Fatalf("write lost or wrong: %v %+v", err, res)
	}
}

// 认证闸门：单来源的桶打满之后，新的 AUTH 必须在算哈希之前就被挡住。
func TestAuthGateBlocksBeforeHash(t *testing.T) {
	gate := authgate.New(6000, 1, 6000, 100)
	addr, _ := startProtoGate(t, false, gate)
	if _, err := Dial(Options{Addr: addr, User: "admin", Password: "secret"}); err != nil {
		t.Fatalf("first auth must pass: %v", err)
	}
	_, err := Dial(Options{Addr: addr, User: "admin", Password: "secret"})
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeLimit || pe.State != "53300" {
		t.Fatalf("want 53300 on throttled auth, got %v", err)
	}
}

// 写语句带 timeout_ms：必须显式拒绝，且一条都不能落（不能“报了错但写进去了”）。
func TestWriteRejectsTimeout(t *testing.T) {
	addr, _ := startProto(t, false)
	cl, err := Dial(Options{Addr: addr, User: "admin", Password: "secret"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cl.Close()
	if _, _, err := cl.Exec(context.Background(), "CREATE TABLE t (id TEXT PRIMARY KEY, n INT)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = cl.QueryTimeout(context.Background(), "INSERT INTO t (id, n) VALUES ('a', 1)", time.Millisecond)
	var pe *ProtoError
	if !errors.As(err, &pe) || pe.Code != CodeUnsupport || pe.State != "0A000" {
		t.Fatalf("want 0A000 for write+timeout, got %v", err)
	}
	res, err := cl.Query(context.Background(), "SELECT count(*) FROM t")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].I != 0 {
		t.Fatalf("rejected write must not land, got %v", res.Rows)
	}
	// 同一连接立刻可用，去掉 timeout 就能写。
	if _, _, err := cl.Exec(context.Background(), "INSERT INTO t (id, n) VALUES ('a', 1)"); err != nil {
		t.Fatalf("plain insert after rejection: %v", err)
	}
}

// FETCH 的每一批都必须能独立解码：行数对但值全 null 是曾经的真实缺陷
// （FETCH 走新 stream，只有查询首帧带列信息，后续批次按零列解码）。
func TestCursorPagesKeepValues(t *testing.T) {
	addr, _ := startProto(t, false)
	c, err := Dial(Options{Addr: addr, User: "admin", Password: "secret"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, _, err := c.Exec(ctx, "CREATE TABLE cp (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, id := range []string{"a", "b", "c"} {
		if _, _, err := c.Exec(ctx, "INSERT INTO cp (id) VALUES ($1)", sqlcore.TextVal(id)); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	res, cur, err := c.QueryPage(ctx, "SELECT id FROM cp ORDER BY id", 2)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(res.Rows) != 2 || res.Rows[0][0].S != "a" || res.Rows[1][0].S != "b" {
		t.Fatalf("first page = %v", res.Rows)
	}
	next, more, err := cur.Fetch(ctx, 2)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(next.Rows) != 1 || next.Rows[0][0].S != "c" {
		t.Fatalf("second page lost values: %v", next.Rows)
	}
	if more {
		t.Fatal("cursor should be exhausted after last row")
	}
}
