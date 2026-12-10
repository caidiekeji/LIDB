package lidbproto

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// ProtoError 是服务端回的错误。Code 见 §8，State 与 PG 的 SQLSTATE 同族。
type ProtoError struct {
	Code    uint32
	State   string
	Message string
	Detail  string
	Tx      byte
}

func (e *ProtoError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("lidbp: %s (%s): %s", e.Message, e.State, e.Detail)
	}
	return fmt.Sprintf("lidbp: %s (%s)", e.Message, e.State)
}

// Options 是客户端拨号配置。
type Options struct {
	Addr        string
	User        string
	Password    string
	Database    string
	ClientName  string
	Compress    bool // 建议开启：结果集越大收益越明显（压不小会自动发原文）
	Checksum    bool // 链路不可信时开启，代价是每帧多算一次 CRC-32C
	DialTimeout time.Duration
}

// Conn 是一条 LIDBP 连接。可被多个 goroutine 同时使用：
// 每条请求占一个 stream，响应按 stream 回收，互不阻塞。
type Conn struct {
	nc net.Conn
	fr *framer

	ids chan uint16 // 可用 stream 号（本身就是并发上限）

	mu      sync.Mutex
	pending map[uint16]*call // 受 mu 保护
	wmu     sync.Mutex       // 串行化帧写入，避免多 goroutine 把帧写花

	ServerVersion string
	Capabilities  uint32
	MaxFrame      uint32
	MaxInflight   uint16
	MaxBatch      uint32
	Scope         string
	checksum      bool
	closed        atomic.Bool
}

type call struct {
	mu       sync.Mutex
	cols     []colDesc
	rows     [][]sqlcore.Value
	cursor   uint32
	stmtID   uint32
	total    uint64
	tag      string
	affected int64
	tx       byte
	more     bool
	raw      []byte
	err      *ProtoError
	ch       chan struct{}
	onFrame  func(cl *call, f frame) bool // 返回 true 表示这是终帧
	finished bool
}

// Dial 建立连接并完成 HELLO + AUTH。
func Dial(opts Options) (*Conn, error) {
	if opts.Addr == "" {
		return nil, errors.New("lidbp: empty addr")
	}
	if opts.DialTimeout == 0 {
		opts.DialTimeout = 5 * time.Second
	}
	nc, err := net.DialTimeout("tcp", opts.Addr, opts.DialTimeout)
	if err != nil {
		return nil, err
	}
	c := &Conn{
		nc:       nc,
		fr:       newFramer(nc, MaxFrameDefault),
		pending:  map[uint16]*call{},
		checksum: opts.Checksum,
	}
	// 握手是同步的：协商完能力才知道并发上限与是否压缩，之后再起读循环。
	if err := c.handshake(opts); err != nil {
		_ = nc.Close()
		return nil, err
	}
	n := int(c.MaxInflight)
	if n <= 0 {
		n = DefaultMaxInflight
	}
	c.ids = make(chan uint16, n)
	for i := 1; i <= n; i++ {
		c.ids <- uint16(i)
	}
	go c.readLoop()
	return c, nil
}

func (c *Conn) handshake(opts Options) error {
	name := opts.ClientName
	if name == "" {
		name = "lidbgo"
	}
	var e enc
	e.u16(ProtoVersion)
	e.str(name)
	var caps uint32
	if opts.Compress {
		caps |= CapCompression
	}
	e.u32(caps)
	if err := c.writeFrame(OpHello, 1, 0, e.b); err != nil {
		return err
	}
	f, err := c.fr.read()
	if err != nil {
		return err
	}
	if f.opcode == OpError {
		return decodeProtoError(f.body)
	}
	if f.opcode != OpReady {
		return fmt.Errorf("lidbp: expected READY, got opcode 0x%02x", f.opcode)
	}
	d := dec{b: f.body}
	ver := d.u16()
	c.ServerVersion = d.str()
	c.Capabilities = d.u32()
	c.MaxFrame = d.u32()
	c.MaxInflight = d.u16()
	c.MaxBatch = d.u32()
	if d.err != nil {
		return d.err
	}
	if ver != ProtoVersion {
		return fmt.Errorf("lidbp: server speaks version %d", ver)
	}
	if c.MaxFrame > 0 {
		c.fr.maxBody = c.MaxFrame
	}
	c.fr.compress = opts.Compress && c.Capabilities&CapCompression != 0

	// SCRAM：先要 salt 与迭代次数，再交证明——口令不上线。
	nonce, err := newClientNonce()
	if err != nil {
		return err
	}
	sc := &scramClient{user: opts.User, db: opts.Database, clientNonce: nonce}
	var a enc
	a.str(opts.User)
	a.str(opts.Database)
	a.str(nonce)
	if err := c.writeFrame(OpAuth, 2, 0, a.b); err != nil {
		return err
	}
	f, err = c.fr.read()
	if err != nil {
		return err
	}
	if f.opcode == OpError {
		return decodeProtoError(f.body)
	}
	if f.opcode != OpAuthChall {
		return fmt.Errorf("lidbp: expected AUTH_CHALLENGE, got opcode 0x%02x", f.opcode)
	}
	d = dec{b: f.body}
	sc.salt = d.str()
	sc.iter = int(d.u32())
	serverNonce := d.str()
	if d.err != nil {
		return d.err
	}
	if sc.iter <= 0 || sc.iter > 10_000_000 || sc.salt == "" || len(serverNonce) < 16 {
		return fmt.Errorf("lidbp: server sent an unusable SCRAM challenge")
	}
	sc.saltedPW = pbkdf2SHA256([]byte(opts.Password), []byte(sc.salt), sc.iter, scramKeyLen)
	proof, wantSig := sc.answer(serverNonce)

	var p enc
	p.str(hex.EncodeToString(proof))
	if err := c.writeFrame(OpAuthProof, 3, 0, p.b); err != nil {
		return err
	}
	f, err = c.fr.read()
	if err != nil {
		return err
	}
	if f.opcode == OpError {
		return decodeProtoError(f.body)
	}
	if f.opcode != OpAuthOK {
		return fmt.Errorf("lidbp: expected AUTH_OK, got opcode 0x%02x", f.opcode)
	}
	d = dec{b: f.body}
	_ = d.str() // user
	c.Scope = d.str()
	_ = d.str() // database
	serverSig, err := hex.DecodeString(d.str())
	if err != nil {
		return fmt.Errorf("lidbp: malformed ServerSignature")
	}
	if d.err != nil {
		return d.err
	}
	// 双向认证：对面拿不出 ServerSignature，说明它不是知道同一个口令的服务端。
	if subtle.ConstantTimeCompare(serverSig, wantSig) != 1 {
		return fmt.Errorf("lidbp: server failed SCRAM verification (possible impersonation)")
	}
	return nil
}

func decodeProtoError(body []byte) *ProtoError {
	d := dec{b: body}
	e := &ProtoError{}
	e.Code = d.u32()
	e.State = d.str()
	e.Message = d.str()
	e.Detail = d.str()
	e.Tx = d.u8()
	if d.err != nil {
		return &ProtoError{Code: CodeProtocol, State: "08P01", Message: "malformed error frame"}
	}
	return e
}

func (c *Conn) writeFrame(op byte, stream uint16, flags uint8, body []byte) error {
	if c.closed.Load() {
		return net.ErrClosed
	}
	if c.checksum {
		flags |= FlagChecksum
	}
	return c.fr.write(op, stream, flags, body)
}

// readLoop 是唯一的读 goroutine：所有响应在这里按 stream 派发。
// 单一读者避免多 goroutine 抢同一 buffer，也让「响应乱序」这件事只在一处处理。
func (c *Conn) readLoop() {
	for {
		f, err := c.fr.read()
		if err != nil {
			c.failAll(err)
			return
		}
		c.mu.Lock()
		cl := c.pending[f.stream]
		c.mu.Unlock()
		if cl == nil {
			continue // 已被放弃的请求（客户端取消后迟到的帧），丢弃
		}
		if cl.onFrame(cl, f) {
			c.finish(f.stream, cl)
		}
	}
}

func (c *Conn) finish(stream uint16, cl *call) {
	c.mu.Lock()
	delete(c.pending, stream)
	c.mu.Unlock()
	cl.mu.Lock()
	cl.finished = true
	cl.mu.Unlock()
	close(cl.ch)
	select {
	case c.ids <- stream:
	default:
	}
}

func (c *Conn) failAll(err error) {
	c.mu.Lock()
	pend := c.pending
	c.pending = map[uint16]*call{}
	c.mu.Unlock()
	for _, cl := range pend {
		cl.mu.Lock()
		if cl.err == nil {
			cl.err = &ProtoError{Code: CodeInternal, State: "08006", Message: "connection lost: " + err.Error()}
		}
		cl.finished = true
		cl.mu.Unlock()
		close(cl.ch)
	}
}

func (c *Conn) acquire(ctx context.Context) (uint16, error) {
	select {
	case s := <-c.ids:
		return s, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// roundTrip 发一条请求并等到终帧。onFrame 负责解析中间帧。
func (c *Conn) roundTrip(ctx context.Context, op byte, body []byte, onFrame func(cl *call, f frame) bool) (*call, error) {
	if c.closed.Load() {
		return nil, net.ErrClosed
	}
	stream, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	cl := &call{ch: make(chan struct{}), onFrame: onFrame}
	c.mu.Lock()
	c.pending[stream] = cl
	c.mu.Unlock()

	if err := c.writeFrame(op, stream, 0, body); err != nil {
		c.mu.Lock()
		delete(c.pending, stream)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-cl.ch:
		if cl.err != nil {
			return nil, cl.err
		}
		return cl, nil
	case <-ctx.Done():
		// 超时/取消：发带内 CANCEL，然后用一个后台 goroutine 收尾，
		// 保证这个 stream 号最终归还——否则调用方连取消几次就把连接饿死。
		c.sendCancel(stream)
		go func() {
			select {
			case <-cl.ch:
			case <-time.After(30 * time.Second):
				c.mu.Lock()
				delete(c.pending, stream)
				c.mu.Unlock()
				select {
				case c.ids <- stream:
				default:
				}
			}
		}()
		return nil, ctx.Err()
	}
}

func (c *Conn) sendCancel(target uint16) {
	var e enc
	e.u16(target)
	_ = c.writeFrame(OpCancel, 0, 0, e.b)
}

// ---------- 结果解析 ----------

// resultReceiver 返回一个 onFrame：累积 ROWS_HEADER/ROW_BATCH，遇到 DONE/ERROR 收尾。
func (c *Conn) resultReceiver() func(cl *call, f frame) bool {
	return func(cl *call, f frame) bool {
		switch f.opcode {
		case OpRowsHeader:
			d := dec{b: f.body}
			cur := d.u32()
			n := int(d.varint())
			cols := make([]colDesc, n)
			for i := 0; i < n; i++ {
				cols[i] = cols[i].decode(&d)
			}
			total := d.u64()
			cl.mu.Lock()
			cl.cols = cols
			cl.cursor = cur
			cl.total = total
			cl.mu.Unlock()
			return false
		case OpRowBatch:
			cl.mu.Lock()
			types := make([]byte, len(cl.cols))
			for i := range cl.cols {
				types[i] = cl.cols[i].Type
			}
			rows, err := decodeBatch(f.body, types)
			if err != nil {
				cl.err = &ProtoError{Code: CodeProtocol, State: "08P01", Message: err.Error()}
				cl.mu.Unlock()
				return true
			}
			cl.rows = append(cl.rows, rows...)
			cl.mu.Unlock()
			return false
		case OpDone:
			d := dec{b: f.body}
			tag := d.str()
			affected := d.i64()
			more := d.u8() != 0
			tx := d.u8()
			cl.mu.Lock()
			cl.tag, cl.affected, cl.more, cl.tx = tag, affected, more, tx
			cl.mu.Unlock()
			return true
		case OpError:
			cl.err = decodeProtoError(f.body)
			return true
		default:
			return true
		}
	}
}

func (c *Conn) callOf(stream uint16) *call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending[stream]
}

func decodeBatch(body []byte, types []byte) ([][]sqlcore.Value, error) {
	d := dec{b: body}
	n := int(d.varint())
	if d.err != nil {
		return nil, d.err
	}
	rows := make([][]sqlcore.Value, n)
	for i := range rows {
		row := make([]sqlcore.Value, len(types))
		for j := range row {
			row[j] = sqlcore.NullVal()
		}
		rows[i] = row
	}
	bitmapBytes := (n + 7) / 8
	for ci, t := range types {
		if !d.need(bitmapBytes) {
			return nil, d.err
		}
		bitmap := d.b[:bitmapBytes]
		d.b = d.b[bitmapBytes:]
		for r := 0; r < n; r++ {
			if bitmap[r/8]&(1<<uint(r%8)) == 0 {
				continue
			}
			switch t {
			case TypeInt:
				rows[r][ci] = sqlcore.IntVal(d.i64())
			case TypeDecimal:
				rows[r][ci] = sqlcore.DecVal(d.i64())
			case TypeFloat:
				rows[r][ci] = sqlcore.FloatVal(d.f64())
			case TypeBool:
				rows[r][ci] = sqlcore.BoolVal(d.u8() != 0)
			case TypeJSON:
				rows[r][ci] = sqlcore.JSONVal(d.str())
			default:
				rows[r][ci] = sqlcore.TextVal(d.str())
			}
			if d.err != nil {
				return nil, d.err
			}
		}
	}
	return rows, nil
}

func (cl *call) toResult() *sqlcore.Result {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	res := &sqlcore.Result{Tag: cl.tag, Affected: cl.affected}
	names := make([]string, len(cl.cols))
	for i, c := range cl.cols {
		names[i] = c.Name
	}
	res.Columns = names
	res.Rows = cl.rows
	return res
}

// ---------- 对外 API ----------

// Query 执行一条 SQL 并取回全部行（大结果集请用 QueryPage）。
func (c *Conn) Query(ctx context.Context, sql string, args ...sqlcore.Value) (*sqlcore.Result, error) {
	return c.queryOpts(ctx, 0, sql, 0, args)
}

// QueryTimeout 执行查询并给服务端一个墙钟上限（毫秒）。超时后服务端返回 57014，
// 连接保持可用——读路径是可取消的，取消不会留下副作用。
//
// 写语句（INSERT/UPDATE/DELETE/DDL）带 timeout 会被服务端拒绝（0A000）：写不可中断，
// 静默忽略超时会让调用方以为写被限时了。要限时就在客户端用 ctx，或把批量写包进事务。
func (c *Conn) QueryTimeout(ctx context.Context, sql string, timeout time.Duration, args ...sqlcore.Value) (*sqlcore.Result, error) {
	res, _, err := c.queryPageOptsTimeout(ctx, 0, sql, 0, timeout, args)
	return res, err
}

// QueryPage 用服务端游标分页：先返回第一批 page 行，余下用 Cursor.Fetch 取。
func (c *Conn) QueryPage(ctx context.Context, sql string, page int, args ...sqlcore.Value) (*sqlcore.Result, *Cursor, error) {
	res, curID, err := c.queryPageOpts(ctx, 0, sql, page, args)
	if err != nil {
		return nil, nil, err
	}
	if res == nil {
		return nil, nil, nil
	}
	return res, &Cursor{c: c, res: res, id: curID}, nil
}

func (c *Conn) queryOpts(ctx context.Context, stmt uint32, sql string, page int, args []sqlcore.Value) (*sqlcore.Result, error) {
	res, _, err := c.queryPageOpts(ctx, stmt, sql, page, args)
	return res, err
}

// queryPageOpts 是 Query/QueryPage/Stmt 的共同实现，额外吐出服务端游标号。
func (c *Conn) queryPageOpts(ctx context.Context, stmt uint32, sql string, page int, args []sqlcore.Value) (*sqlcore.Result, uint32, error) {
	return c.queryPageOptsTimeout(ctx, stmt, sql, page, 0, args)
}

func (c *Conn) queryPageOptsTimeout(ctx context.Context, stmt uint32, sql string, page int, timeout time.Duration, args []sqlcore.Value) (*sqlcore.Result, uint32, error) {
	if page < 0 {
		return nil, 0, errors.New("lidbp: page must be >= 0")
	}
	var e enc
	if stmt == 0 {
		var flags byte
		if page > 0 {
			flags |= ReqFlagPage
		}
		e.u8(flags)
		e.str(sql)
	} else {
		e.u32(stmt)
		var flags byte
		if page > 0 {
			flags |= ReqFlagPage
		}
		e.u8(flags)
	}
	e.varint(uint64(len(args)))
	for _, a := range args {
		encodeParam(&e, a)
	}
	e.u32(uint32(page))
	e.u32(uint32(timeout / time.Millisecond))

	op := byte(OpQuery)
	if stmt != 0 {
		op = OpExecute
	}
	cl, err := c.roundTrip(ctx, op, e.b, c.resultReceiver())
	if err != nil {
		return nil, 0, err
	}
	return cl.toResult(), cl.cursor, nil
}

// Exec 执行一条不取行的语句，返回命令标签与影响行数。
func (c *Conn) Exec(ctx context.Context, sql string, args ...sqlcore.Value) (string, int64, error) {
	res, err := c.Query(ctx, sql, args...)
	if err != nil {
		return "", 0, err
	}
	if res == nil {
		return "", 0, nil
	}
	return res.Tag, res.Affected, nil
}

// Batch 把 N 组参数交给服务端在同一个隐式事务里执行：全部成功才提交。
// 一次往返、一次原子落盘，这是 PG 线协议里做不到的形状。
func (c *Conn) Batch(ctx context.Context, sql string, sets [][]sqlcore.Value) (int64, error) {
	var e enc
	e.u32(0)
	e.str(sql)
	e.u8(0)
	e.varint(uint64(len(sets)))
	for _, set := range sets {
		e.varint(uint64(len(set)))
		for _, v := range set {
			encodeParam(&e, v)
		}
	}
	cl, err := c.roundTrip(ctx, OpBatch, e.b, c.resultReceiver())
	if err != nil {
		return 0, err
	}
	return cl.affected, nil
}

// Ping 探活。
func (c *Conn) Ping(ctx context.Context) error {
	_, err := c.roundTrip(ctx, OpPing, nil, func(_ *call, f frame) bool {
		return f.opcode == OpPong || f.opcode == OpError
	})
	return err
}

// Cursor 是服务端游标。取完后自动释放；提前不用了调 Close。
type Cursor struct {
	c      *Conn
	res    *sqlcore.Result
	id     uint32
	closed bool
}

// First 返回首页（即 QueryPage 已经取到的那批）。
func (cur *Cursor) First() *sqlcore.Result { return cur.res }

// Fetch 取下一页；more 为 false 表示已到尾。
func (cur *Cursor) Fetch(ctx context.Context, n int) (*sqlcore.Result, bool, error) {
	if cur.closed {
		return nil, false, errors.New("lidbp: cursor closed")
	}
	id := cur.c.cursorIDOf(cur)
	if id == 0 {
		return nil, false, errors.New("lidbp: cursor has no server handle")
	}
	var e enc
	e.u32(id)
	e.u32(uint32(n))
	cl, err := cur.c.roundTrip(ctx, OpFetch, e.b, cur.c.resultReceiver())
	if err != nil {
		return nil, false, err
	}
	res := cl.toResult()
	if !cl.more {
		cur.closed = true
	}
	return res, cl.more, nil
}

// Close 释放服务端游标。
func (cur *Cursor) Close(ctx context.Context) error {
	if cur.closed {
		return nil
	}
	cur.closed = true
	id := cur.c.cursorIDOf(cur)
	if id == 0 {
		return nil
	}
	var e enc
	e.u32(id)
	_, err := cur.c.roundTrip(ctx, OpCloseCursor, e.b, func(_ *call, f frame) bool {
		return f.opcode == OpDone || f.opcode == OpError
	})
	return err
}

func (c *Conn) cursorIDOf(cur *Cursor) uint32 { return cur.id }

// Stmt 是服务端语句句柄。可在多个 goroutine 并发执行（各占一个 stream）。
type Stmt struct {
	c    *Conn
	ID   uint32
	SQL  string
	Cols []sqlcore.ColInfo
}

// Prepare 预编译一条语句。列描述由服务端静态推断，猜不出时返回空（如实告知）。
func (c *Conn) Prepare(ctx context.Context, sql string) (*Stmt, error) {
	var e enc
	e.str(sql)
	cl, err := c.roundTrip(ctx, OpPrepare, e.b, func(cl *call, f frame) bool {
		switch f.opcode {
		case OpPrepared:
			d := dec{b: f.body}
			id := d.u32()
			pn := int(d.varint())
			for i := 0; i < pn; i++ {
				_ = d.u8() // 参数类型（v1 恒为 ANY）
			}
			cn := int(d.varint())
			cols := make([]colDesc, cn)
			for i := 0; i < cn; i++ {
				cols[i] = cols[i].decode(&d)
			}
			cl.mu.Lock()
			cl.stmtID = id
			cl.cols = cols
			cl.mu.Unlock()
			return true
		case OpError:
			cl.err = decodeProtoError(f.body)
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	cl.mu.Lock()
	id := cl.stmtID
	cols := cl.cols
	cl.mu.Unlock()
	st := &Stmt{c: c, ID: id, SQL: sql}
	for _, cd := range cols {
		st.Cols = append(st.Cols, sqlcore.ColInfo{Name: cd.Name, Type: typeNameOf(cd.Type)})
	}
	return st, nil
}

func typeNameOf(t byte) string {
	switch t {
	case TypeInt:
		return "int"
	case TypeFloat:
		return "float"
	case TypeBool:
		return "bool"
	case TypeDecimal:
		return "decimal"
	case TypeJSON:
		return "json"
	default:
		return "text"
	}
}

// Query 用句柄执行并取回全部行。
func (s *Stmt) Query(ctx context.Context, args ...sqlcore.Value) (*sqlcore.Result, error) {
	return s.c.queryOpts(ctx, s.ID, s.SQL, 0, args)
}

// Exec 用句柄执行不取行的语句。
func (s *Stmt) Exec(ctx context.Context, args ...sqlcore.Value) (int64, error) {
	res, err := s.Query(ctx, args...)
	if err != nil {
		return 0, err
	}
	if res == nil {
		return 0, nil
	}
	return res.Affected, nil
}

// Close 释放句柄。
func (s *Stmt) Close(ctx context.Context) error {
	var e enc
	e.u32(s.ID)
	_, err := s.c.roundTrip(ctx, OpDeallocate, e.b, func(_ *call, f frame) bool {
		return f.opcode == OpDone || f.opcode == OpError
	})
	return err
}

// Close 关闭连接。
func (c *Conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.nc.Close()
}
