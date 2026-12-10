package lidbproto

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caidiekeji/LIDB/internal/authgate"
	"github.com/caidiekeji/LIDB/internal/sqlcore"
)

// MaxBatchRows 是单次 BATCH 的行数上限，与引擎的 engine.MaxBatchOps 对齐：
// 引擎一次原子写最多 1000 个操作，超过就不是「一个原子单元」而是导入工具的活。
// 协议层提前拒绝，而不是让调用方在提交时收到一个半懂不懂的错误。
const MaxBatchRows = 1000

// Server 是 LIDBP/1 服务端。零值不可用，至少要给 DB 与 Creds。
type Server struct {
	DB *sqlcore.DB
	// Creds 按用户名交出 SCRAM 验证据所需的最小材料。生产用它（engine.ScramCredentials）。
	Creds CredsFunc

	Logf func(format string, args ...any)

	// MaxFrame 是单帧体上限，0 取 MaxFrameDefault。
	MaxFrame uint32
	// MaxInflight 是单连接并发 stream 上限，0 取 DefaultMaxInflight。
	MaxInflight int
	// Compress 允许压缩（仍需客户端在 HELLO 里声明支持）。
	Compress bool
	// AuthGate 是认证尝试闸门；nil 时用进程默认参数（按来源 IP + 全局）。
	// 口令哈希单次约 0.5 s CPU，AUTH 是匿名可达的，不设闸门就是一个放大器。
	AuthGate *authgate.Gate
	gateOnce sync.Once
}

// CredsFunc 返回 (salt, iter, SaltedPassword, scope, ok)。
// ok=false 时也必须返回可用的假材料，让服务端照常跑完证明再失败。
type CredsFunc func(user string) (salt string, iter int, saltedPW []byte, scope string, ok bool)

// remoteIP 返回对端 IP（不带端口），作为认证闸门的计数维度。
func (c *serverConn) remoteIP() string {
	host := c.nc.RemoteAddr().String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// authGate 返回认证闸门（未注入时惰性创建默认参数版本）。
func (s *Server) authGate() *authgate.Gate {
	s.gateOnce.Do(func() {
		if s.AuthGate == nil {
			s.AuthGate = authgate.Default()
		}
	})
	return s.AuthGate
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) maxFrame() uint32 {
	if s.MaxFrame == 0 {
		return MaxFrameDefault
	}
	return s.MaxFrame
}

func (s *Server) maxInflight() int {
	if s.MaxInflight == 0 {
		return DefaultMaxInflight
	}
	return s.MaxInflight
}

// capabilities 是服务端能力位。SUBSCRIBE 在 v1 明确不置位——
// 置位就等于承诺能订阅，而我们没有变更日志的推送路径。
func (s *Server) capabilities() uint32 {
	c := uint32(CapCursors | CapBatch)
	if s.Compress {
		c |= CapCompression
	}
	return c
}

// Serve 在 ln 上接受连接，直到 ln 关闭。每个连接一个 goroutine，
// 连接内的多条语句各自一个 goroutine（受 MaxInflight 限制）。
func (s *Server) Serve(ln net.Listener) error {
	for {
		nc, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.serveConn(nc)
	}
}

type reqState struct {
	op        byte
	cancelled atomic.Bool
	// cancel 由执行该请求的 goroutine 注册：CANCEL_STREAM 直接打断正在跑的读查询，
	// 而不是等它跑完才回一个「已取消」。
	cmu    sync.Mutex
	cancel context.CancelFunc
}

func (r *reqState) setCancel(fn context.CancelFunc) {
	r.cmu.Lock()
	r.cancel = fn
	r.cmu.Unlock()
}

func (r *reqState) doCancel() {
	r.cmu.Lock()
	fn := r.cancel
	r.cmu.Unlock()
	if fn != nil {
		fn()
	}
}

type preparedStmt struct {
	sql    string
	cols   []colDesc
	params int
}

// maxCursorsPerConn 是单连接同时打开的游标上限。游标持有整份 Result（含全部行），
// 不设上限时一条 SQL 就能用 CREATE_CURSOR 把服务端内存按住不放到断连。
const maxCursorsPerConn = 64

// maxStatementsPerConn 是单连接同时存在的预备语句上限（每条只存 SQL 与列描述，成本小，
// 但同样是客户端可控的常驻内存，必须有上界）。
const maxStatementsPerConn = 256

type cursor struct {
	res   *sqlcore.Result
	types []byte
	cols  []colDesc
	pos   int
	mu    sync.Mutex
}

type serverConn struct {
	srv *Server
	nc  net.Conn
	fr  *framer

	// sess 承载连接级事务状态；无事务的语句用独立 Session 并行跑，
	// 因此只有事务相关路径需要拿 smu/txMu。
	sess *sqlcore.Session
	smu  sync.Mutex // 保护 sess 的读写（事务状态、当前库）
	txMu sync.Mutex // 事务内语句串行，避免 BEGIN 与 INSERT 交错

	authed    bool
	pending   *scramServer // AUTH 与 AUTH_PROOF 之间的中间态；空表示没有进行中的认证
	pendingDB string
	user      string
	scope     string
	cliCaps   uint32
	stmts     map[uint32]*preparedStmt
	cursors   map[uint32]*cursor
	cmu       sync.Mutex
	nextStmt  uint32
	nextCur   uint32

	inflight map[uint16]*reqState
	imu      sync.Mutex
	sem      chan struct{}
	closed   atomic.Bool
}

func (s *Server) serveConn(nc net.Conn) {
	c := &serverConn{
		srv:      s,
		nc:       nc,
		fr:       newFramer(nc, s.maxFrame()),
		stmts:    map[uint32]*preparedStmt{},
		cursors:  map[uint32]*cursor{},
		inflight: map[uint16]*reqState{},
		sem:      make(chan struct{}, s.maxInflight()),
		nextStmt: 1,
		nextCur:  1,
	}
	defer c.close()
	for {
		f, err := c.fr.read()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) && !isEOF(err) {
				s.logf("lidbp: read: %v", err)
			}
			return
		}
		if !c.dispatch(f) {
			return
		}
	}
}

func isEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errShortFrame)
}

func (c *serverConn) close() {
	if c.closed.Swap(true) {
		return
	}
	c.cmu.Lock()
	c.cursors = map[uint32]*cursor{}
	c.stmts = map[uint32]*preparedStmt{}
	c.cmu.Unlock()
	_ = c.nc.Close()
}

// dispatch 决定这一帧是就地处理还是丢给 goroutine。
// 返回 false 表示要关闭连接。
func (c *serverConn) dispatch(f frame) bool {
	// 控制通道：CANCEL 必须能被正在跑的请求立刻看到，所以就地处理、不排队。
	if f.stream == 0 {
		if f.opcode != OpCancel {
			c.sendError(0, CodeProtocol, "08P01", "stream 0 is reserved for control frames", "", c.txStatus())
			return false
		}
		c.handleCancel(f)
		return true
	}
	if !c.authed && f.opcode != OpHello && f.opcode != OpAuth && f.opcode != OpAuthProof && f.opcode != OpPing {
		c.sendError(f.stream, CodeAuthFailed, "28000", "authenticate first (AUTH)", "", 'I')
		return false
	}

	c.imu.Lock()
	if _, dup := c.inflight[f.stream]; dup {
		c.imu.Unlock()
		c.sendError(f.stream, CodeProtocol, "08P01",
			fmt.Sprintf("stream %d already in flight", f.stream), "stream ids must be unique per connection while in flight", c.txStatus())
		return false
	}
	rs := &reqState{op: f.opcode}
	c.inflight[f.stream] = rs
	c.imu.Unlock()

	select {
	case c.sem <- struct{}{}:
	default:
		c.imu.Lock()
		delete(c.inflight, f.stream)
		c.imu.Unlock()
		// 满了不代表连接坏了：只拒绝这一条，别的 stream 继续。
		c.sendError(f.stream, CodeLimit, "53300", "too many concurrent requests on this connection",
			fmt.Sprintf("max_inflight=%d", c.srv.maxInflight()), c.txStatus())
		return true
	}

	go func() {
		defer func() {
			<-c.sem
			c.imu.Lock()
			delete(c.inflight, f.stream)
			c.imu.Unlock()
		}()
		c.handle(f, rs)
	}()
	return true
}

func (c *serverConn) handle(f frame, rs *reqState) {
	defer func() {
		if r := recover(); r != nil {
			c.srv.logf("lidbp: panic in op 0x%02x: %v", f.opcode, r)
			c.sendErrorFinal(f.stream, CodeInternal, "XX000", "internal error", fmt.Sprint(r), c.txStatus())
		}
	}()
	if rs.cancelled.Load() {
		c.sendErrorFinal(f.stream, CodeCancelled, "57014", "cancelled before execution", "", c.txStatus())
		return
	}
	switch f.opcode {
	case OpHello:
		c.handleHello(f)
	case OpAuth:
		c.handleAuth(f)
	case OpAuthProof:
		c.handleAuthProof(f)
	case OpQuery:
		c.handleQuery(f, rs)
	case OpPrepare:
		c.handlePrepare(f)
	case OpExecute:
		c.handleExecute(f, rs)
	case OpBatch:
		c.handleBatch(f, rs)
	case OpFetch:
		c.handleFetch(f)
	case OpCloseCursor:
		c.handleCloseCursor(f)
	case OpPing:
		var e enc
		e.u64(uint64(time.Now().UnixMilli()))
		_ = c.writeLast(OpPong, f.stream, 0, e.b)
	case OpDeallocate:
		c.handleDeallocate(f)
	case OpSubscribe:
		c.sendErrorFinal(f.stream, CodeUnsupport, "0A000", "SUBSCRIBE is not implemented in this protocol version",
			"reserved for change streaming; capability bit is not advertised", c.txStatus())
	default:
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01",
			fmt.Sprintf("unknown opcode 0x%02x", f.opcode), "", c.txStatus())
	}
}

// ---------- 握手 ----------

func (c *serverConn) handleHello(f frame) {
	d := dec{b: f.body}
	ver := d.u16()
	_ = d.str() // client_name：日志里没用上就不解析出变量
	caps := d.u32()
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", 'I')
		return
	}
	if ver != ProtoVersion {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01",
			fmt.Sprintf("unsupported protocol version %d (this server speaks v%d: SCRAM auth)", ver, ProtoVersion),
			"v1 clients (0.28.0) used plaintext AUTH; upgrade the client", 'I')
		c.close()
		return
	}
	c.cliCaps = caps
	// 压缩必须双方都同意：服务端开了、客户端也说支持，才在出站帧上压。
	c.fr.compress = c.srv.Compress && caps&CapCompression != 0

	var e enc
	e.u16(ProtoVersion)
	e.str(sqlcore.Version)
	e.u32(c.srv.capabilities())
	e.u32(c.srv.maxFrame())
	e.u16(uint16(c.srv.maxInflight()))
	e.u32(MaxBatchRows)
	_ = c.writeLast(OpReady, f.stream, 0, e.b)
}

func (c *serverConn) handleAuth(f frame) {
	d := dec{b: f.body}
	user := d.str()
	db := d.str()
	nonce := d.str()
	if d.err != nil || len(nonce) < 16 {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", "malformed AUTH", "", 'I')
		return
	}
	c.pendingDB = db
	// 闸门在算任何哈希之前：ScramCredentials 对存在的用户名要跑 60 万轮 PBKDF2，
	// 不放行就不该花这笔 CPU。
	if ok, wait := c.srv.authGate().Allow(c.remoteIP()); !ok {
		c.sendErrorFinal(f.stream, CodeLimit, "53300",
			fmt.Sprintf("too many authentication attempts from this address, retry in %ds", wait), "", 'I')
		c.close()
		return
	}

	var salt string
	var iter int
	var saltedPW []byte
	var scope string
	known := false
	if c.srv.Creds != nil {
		salt, iter, saltedPW, scope, known = c.srv.Creds(user)
	} else {
		c.sendErrorFinal(f.stream, CodeAuthFailed, "28P01", "password authentication failed", "", 'I')
		return
	}

	srv, err := newScramServer(user, db, nonce, salt, iter, saltedPW, known)
	if err != nil {
		c.sendErrorFinal(f.stream, CodeInternal, "XX000", "auth setup failed", err.Error(), 'I')
		return
	}
	c.smu.Lock()
	c.pending = srv
	c.user, c.scope = user, scope
	c.smu.Unlock()

	var e enc
	e.str(srv.salt)
	e.u32(uint32(iter))
	e.str(srv.serverNonce)
	_ = c.writeLast(OpAuthChall, f.stream, 0, e.b)
}

// handleAuthProof 收客户端证明：验过才建会话，并把 ServerSignature 回给客户端做双向确认。
func (c *serverConn) handleAuthProof(f frame) {
	d := dec{b: f.body}
	// 线上用十六进制传证明与签名：二进制塞进变长字符串字段在各语言里都是坑。
	proof, err := hex.DecodeString(d.str())
	if err != nil || len(proof) != scramKeyLen {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", "malformed AUTH_PROOF", "", 'I')
		return
	}
	c.smu.Lock()
	srv := c.pending
	user, db := c.user, c.pendingDB
	c.smu.Unlock()
	if srv == nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", "AUTH_PROOF without AUTH", "", 'I')
		return
	}
	sig, err := srv.verify(proof)
	c.smu.Lock()
	c.pending = nil
	c.smu.Unlock()
	if err != nil {
		// 一次失败就断：不给在线爆破留窗口，也不给「这个名字存在」的信号。
		c.sendErrorFinal(f.stream, CodeAuthFailed, "28P01", "password authentication failed", "", 'I')
		c.close()
		return
	}

	sess := c.srv.DB.Session()
	sess.SetDB(db)
	c.smu.Lock()
	c.sess = sess
	c.authed = true
	scope := c.scope
	c.smu.Unlock()

	var e enc
	e.str(user)
	e.str(scope)
	e.str(db)
	e.str(hex.EncodeToString(sig))
	_ = c.writeLast(OpAuthOK, f.stream, 0, e.b)
}

// ---------- 执行 ----------

func (c *serverConn) txStatus() byte {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.sess == nil {
		return 'I'
	}
	return c.sess.TxStatus()
}

// run 执行一条语句，并按「是否在事务里」决定用哪个会话。
//
// 事务是连接级状态：事务内的语句必须落在同一个 Session 上，而且必须串行，
// 否则两个 stream 的写会在事务缓冲里交错。事务外的语句各用一份新 Session，
// 因此 SELECT 之间是真并行——这是 HTTP 接口与 PG 单连接都做不到的。
func (c *serverConn) run(sql string, params []sqlcore.Value) (*sqlcore.Result, error) {
	return c.runCtx(nil, sql, params)
}

// runCtx 同 run，但把 ctx 交给执行器：读路径的扫描循环会因此可被取消。
func (c *serverConn) runCtx(ctx context.Context, sql string, params []sqlcore.Value) (*sqlcore.Result, error) {
	exec := func(sess *sqlcore.Session) (*sqlcore.Result, error) {
		if ctx == nil {
			return sess.Exec(sql, params)
		}
		return sess.ExecContext(ctx, sql, params)
	}
	c.smu.Lock()
	if c.sess != nil && (c.sess.InTx() || sqlcore.IsTxControl(sql)) {
		c.txMu.Lock()
		sess := c.sess
		c.smu.Unlock()
		defer c.txMu.Unlock()
		return exec(sess)
	}
	db := ""
	if c.sess != nil {
		db = c.sess.CurrentDB()
	}
	c.smu.Unlock()

	sess := c.srv.DB.Session()
	sess.SetDB(db)
	return exec(sess)
}

// execWithCancel 执行一条语句，并把「可取消 / 超时」的语义按语句种类区分：
//
//   - 读（select/other）：注册取消钩子，CANCEL_STREAM 立即打断，timeout 到点返回 57014，
//     连接保持可用（扫描循环在读侧轮询 ctx，不会留下任何副作用）；
//   - 写（insert/update/delete/ddl/write）：不注册取消，也不接受超时。写到一半停下会留下
//     半截修改，那比「超时没生效」严重得多；而静默忽略 timeout 会让人以为写被限时了，
//     所以带 timeout 的写语句直接报 0A000，由客户端决定去掉 timeout 还是包 BEGIN/COMMIT。
func (c *serverConn) execWithCancel(stream uint16, rs *reqState, sql string, params []sqlcore.Value, info sqlcore.StmtInfo, timeout time.Duration) (*sqlcore.Result, bool) {
	readOnly := info.Kind == "select" || info.Kind == "other"
	if !readOnly {
		if timeout > 0 {
			c.sendErrorFinal(stream, CodeUnsupport, "0A000",
				"timeout_ms is not supported for write statements: execution is not interruptible, so a timeout could report failure after part of the write landed; drop timeout_ms (or wrap the batch in BEGIN/COMMIT)", "", c.txStatus())
			return nil, false
		}
		res, err := c.run(sql, params)
		if err != nil {
			c.sendSQLError(stream, err)
			return nil, false
		}
		return res, true
	}
	ctx, cancel := context.WithCancel(context.Background())
	rs.setCancel(cancel)
	defer func() {
		rs.setCancel(nil)
		cancel()
	}()
	if timeout > 0 {
		var tc context.CancelFunc
		ctx, tc = context.WithTimeout(ctx, timeout)
		defer tc()
	}
	res, err := c.runCtx(ctx, sql, params)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			msg := "cancelled"
			state := "57014"
			if errors.Is(cerr, context.DeadlineExceeded) {
				msg = "query timeout exceeded"
			}
			c.sendErrorFinal(stream, CodeCancelled, state, msg, "", c.txStatus())
			return nil, false
		}
		c.sendSQLError(stream, err)
		return nil, false
	}
	return res, true
}

func (c *serverConn) handleQuery(f frame, rs *reqState) {
	d := dec{b: f.body}
	flags := d.u8()
	sql := d.str()
	n := int(d.varint())
	params := make([]sqlcore.Value, 0, n)
	for i := 0; i < n; i++ {
		v, err := decodeParam(&d)
		if err != nil {
			c.sendErrorFinal(f.stream, CodeProtocol, "08P01", err.Error(), "", c.txStatus())
			return
		}
		params = append(params, v)
	}
	page := int(d.u32())
	timeoutMS := int(d.u32())
	if flags&ReqFlagPage == 0 {
		page = 0 // 没声明 PAGE 就不能悄悄开游标
	}
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	info, ok := c.checkScopeAt(f.stream, sql)
	if !ok {
		return
	}
	res, ok := c.execWithCancel(f.stream, rs, sql, params, info, time.Duration(timeoutMS)*time.Millisecond)
	if !ok {
		return
	}
	c.sendResult(f.stream, res, page)
}

func (c *serverConn) handlePrepare(f frame) {
	d := dec{b: f.body}
	sql := d.str()
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.smu.Lock()
	sess := c.sess
	db := ""
	if sess != nil {
		db = sess.CurrentDB()
	}
	c.smu.Unlock()
	probe := c.srv.DB.Session()
	probe.SetDB(db)
	infos, err := probe.Describe(sql)
	if err != nil {
		c.sendSQLError(f.stream, err)
		return
	}
	cols := make([]colDesc, 0, len(infos))
	for _, in := range infos {
		t := typeCodeOfName(in.Type)
		cols = append(cols, colDesc{Name: in.Name, Type: t, Scale: scaleOf(t)})
	}

	c.cmu.Lock()
	if len(c.stmts) >= maxStatementsPerConn {
		c.cmu.Unlock()
		c.sendErrorFinal(f.stream, CodeLimit, "54000",
			fmt.Sprintf("too many prepared statements on this connection (limit %d): deallocate some first", maxStatementsPerConn),
			"", c.txStatus())
		return
	}
	id := c.nextStmt
	c.nextStmt++
	c.stmts[id] = &preparedStmt{sql: sql, cols: cols}
	c.cmu.Unlock()

	var e enc
	e.u32(id)
	e.varint(0) // param_count：v1 不做静态参数类型推断，见 PROTOCOL.md §7.4
	e.varint(uint64(len(cols)))
	for _, cl := range cols {
		cl.encode(&e)
	}
	_ = c.writeLast(OpPrepared, f.stream, 0, e.b)
}

func (c *serverConn) handleExecute(f frame, rs *reqState) {
	d := dec{b: f.body}
	id := d.u32()
	flags := d.u8() // bit0 PAGE；结果格式在 v1 只有一种（列式二进制）
	n := int(d.varint())
	params := make([]sqlcore.Value, 0, n)
	for i := 0; i < n; i++ {
		v, err := decodeParam(&d)
		if err != nil {
			c.sendErrorFinal(f.stream, CodeProtocol, "08P01", err.Error(), "", c.txStatus())
			return
		}
		params = append(params, v)
	}
	page := int(d.u32())
	timeoutMS := int(d.u32())
	if flags&ReqFlagPage == 0 {
		page = 0
	}
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.cmu.Lock()
	st := c.stmts[id]
	c.cmu.Unlock()
	if st == nil {
		c.sendErrorFinal(f.stream, CodeNotFound, "26000", fmt.Sprintf("statement %d does not exist", id),
			"it may have been deallocated, or belonged to another connection", c.txStatus())
		return
	}
	info, ok := c.checkScopeAt(f.stream, st.sql)
	if !ok {
		return
	}
	res, ok := c.execWithCancel(f.stream, rs, st.sql, params, info, time.Duration(timeoutMS)*time.Millisecond)
	if !ok {
		return
	}
	c.sendResult(f.stream, res, page)
}

// handleBatch 在同一个隐式事务里跑 N 组参数：全部成功才提交。
// 为什么不做成 N 条 EXECUTE：那样落盘会散成 N 次批次写，
// 中途失败会留下半个事务；这里交给引擎的提交路径做一次原子写。
func (c *serverConn) handleBatch(f frame, rs *reqState) {
	d := dec{b: f.body}
	id := d.u32()
	sql := ""
	if id == 0 {
		sql = d.str()
	} else {
		c.cmu.Lock()
		st := c.stmts[id]
		c.cmu.Unlock()
		if st == nil {
			c.sendErrorFinal(f.stream, CodeNotFound, "26000", fmt.Sprintf("statement %d does not exist", id), "", c.txStatus())
			return
		}
		sql = st.sql
	}
	_ = d.u8() // flags（保留）
	rows := int(d.varint())
	sets := make([][]sqlcore.Value, 0, rows)
	for r := 0; r < rows; r++ {
		pn := int(d.varint())
		set := make([]sqlcore.Value, 0, pn)
		for i := 0; i < pn; i++ {
			v, err := decodeParam(&d)
			if err != nil {
				c.sendErrorFinal(f.stream, CodeProtocol, "08P01", err.Error(), "", c.txStatus())
				return
			}
			set = append(set, v)
		}
		sets = append(sets, set)
	}
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	if _, ok := c.checkScopeAt(f.stream, sql); !ok {
		return
	}
	if len(sets) > MaxBatchRows {
		// 硬拒，不悄悄拆成多个事务：拆了就不原子了，而「原子」是这个 opcode 的全部卖点。
		c.sendErrorFinal(f.stream, CodeLimit, "54000",
			fmt.Sprintf("batch has %d rows, max_batch is %d", len(sets), MaxBatchRows),
			"split into multiple BATCH calls; each call is one atomic unit", c.txStatus())
		return
	}

	c.smu.Lock()
	if c.sess != nil && c.sess.InTx() {
		c.smu.Unlock()
		// 显式事务里再套一个隐式事务会变成嵌套语义，宁可明确拒绝。
		c.sendErrorFinal(f.stream, CodeProtocol, "25001", "BATCH is not allowed inside an explicit transaction",
			"commit or roll back the open transaction first", c.txStatus())
		return
	}
	db := ""
	if c.sess != nil {
		db = c.sess.CurrentDB()
	}
	c.smu.Unlock()

	sess := c.srv.DB.Session()
	sess.SetDB(db)

	// 快路径：能安全改写成一条多行 VALUES 的，走引擎原生的单次批量写
	// （1 次解析 + 1 次原子落盘）。改写失败或出错才退回逐行。
	if affected, handled, err := c.batchOnce(sess, sql, sets); handled {
		if err == nil {
			_ = c.writeLast(OpDone, f.stream, 0,
				encodeDone(fmt.Sprintf("BATCH %d", len(sets)), affected, false, c.txStatus()))
			return
		}
		// 快路径是整条语句失败，报不出「第几行」。重放一遍逐行执行拿行号：
		// 只在失败时付这份代价，正常路径不受影响。
		detail, located := c.locateBatchFailure(db, sql, sets)
		if located {
			c.sendSQLErrorDetail(f.stream, err, detail)
		} else {
			c.sendSQLErrorDetail(f.stream, err, "whole batch rolled back")
		}
		return
	}

	if _, err := sess.Exec("BEGIN", nil); err != nil {
		c.sendSQLError(f.stream, err)
		return
	}
	var affected int64
	for i, set := range sets {
		if rs.cancelled.Load() {
			_, _ = sess.Exec("ROLLBACK", nil)
			c.sendErrorFinal(f.stream, CodeCancelled, "57014", "cancelled during batch",
				fmt.Sprintf("rolled back after row %d", i), 'I')
			return
		}
		res, err := sess.Exec(sql, set)
		if err != nil {
			_, _ = sess.Exec("ROLLBACK", nil)
			c.sendSQLErrorDetail(f.stream, err, fmt.Sprintf("row %d of %d; whole batch rolled back", i, len(sets)))
			return
		}
		if res != nil {
			affected += res.Affected
		}
	}
	if _, err := sess.Exec("COMMIT", nil); err != nil {
		_, _ = sess.Exec("ROLLBACK", nil)
		c.sendSQLErrorDetail(f.stream, err, "commit failed; batch rolled back")
		return
	}
	_ = c.writeLast(OpDone, f.stream, 0,
		encodeDone(fmt.Sprintf("BATCH %d", len(sets)), affected, false, c.txStatus()))
}

// locateBatchFailure 在失败后重放一遍逐行执行，把「第几行」找出来。
// 用独立会话，不污染调用方的连接状态。
func (c *serverConn) locateBatchFailure(db, sql string, sets [][]sqlcore.Value) (string, bool) {
	sess := c.srv.DB.Session()
	sess.SetDB(db)
	if _, err := sess.Exec("BEGIN", nil); err != nil {
		return "", false
	}
	defer func() { _, _ = sess.Exec("ROLLBACK", nil) }()
	for i, set := range sets {
		if _, err := sess.Exec(sql, set); err != nil {
			return fmt.Sprintf("row %d of %d; whole batch rolled back", i, len(sets)), true
		}
	}
	return "", false
}

func (c *serverConn) handleFetch(f frame) {
	d := dec{b: f.body}
	id := d.u32()
	maxRows := int(d.u32())
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.cmu.Lock()
	cur := c.cursors[id]
	c.cmu.Unlock()
	if cur == nil {
		c.sendErrorFinal(f.stream, CodeNotFound, "34000", fmt.Sprintf("cursor %d does not exist", id), "", c.txStatus())
		return
	}
	cur.mu.Lock()
	defer cur.mu.Unlock()
	total := len(cur.res.Rows)
	if maxRows <= 0 || cur.pos+maxRows > total {
		maxRows = total - cur.pos
	}
	to := cur.pos + maxRows
	// FETCH 也要带 ROWS_HEADER：客户端每次 FETCH 是一条新的 stream，若只在查询首帧带列信息，
	// 后续批次就只能按「零列」解码——行数对、值全是 null。这个头重复一次成本可以忽略。
	out := []outFrame{{opcode: OpRowsHeader, stream: f.stream, body: encodeRowsHeader(id, cur.cols, uint64(total))}}
	var err error
	out, err = c.appendRows(out, f.stream, cur.res, cur.types, cur.pos, to)
	if err != nil {
		c.srv.logf("lidbp: write row batch: %v", err)
		c.close()
		return
	}
	cur.pos = to
	more := cur.pos < total
	if !more {
		c.cmu.Lock()
		delete(c.cursors, id)
		c.cmu.Unlock()
	}
	out = append(out, outFrame{opcode: OpDone, stream: f.stream, release: c.freeStream(f.stream),
		body: encodeDone("FETCH", int64(to), more, c.txStatus())})
	if err := c.fr.writeAll(out); err != nil {
		c.srv.logf("lidbp: write fetch: %v", err)
		c.close()
	}
}

func (c *serverConn) handleCloseCursor(f frame) {
	d := dec{b: f.body}
	id := d.u32()
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.cmu.Lock()
	_, ok := c.cursors[id]
	delete(c.cursors, id)
	c.cmu.Unlock()
	if !ok {
		c.sendErrorFinal(f.stream, CodeNotFound, "34000", fmt.Sprintf("cursor %d does not exist", id), "", c.txStatus())
		return
	}
	_ = c.writeLast(OpDone, f.stream, 0, encodeDone("CLOSE CURSOR", 0, false, c.txStatus()))
}

func (c *serverConn) handleDeallocate(f frame) {
	d := dec{b: f.body}
	id := d.u32()
	if d.err != nil {
		c.sendErrorFinal(f.stream, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.cmu.Lock()
	_, ok := c.stmts[id]
	delete(c.stmts, id)
	c.cmu.Unlock()
	if !ok {
		c.sendErrorFinal(f.stream, CodeNotFound, "26000", fmt.Sprintf("statement %d does not exist", id), "", c.txStatus())
		return
	}
	_ = c.writeLast(OpDone, f.stream, 0, encodeDone("DEALLOCATE", 0, false, c.txStatus()))
}

func (c *serverConn) handleCancel(f frame) {
	d := dec{b: f.body}
	target := d.u16()
	if d.err != nil {
		c.sendErrorFinal(0, CodeProtocol, "08P01", d.err.Error(), "", c.txStatus())
		return
	}
	c.imu.Lock()
	rs := c.inflight[target]
	c.imu.Unlock()
	if rs == nil {
		// 目标已经结束：回 NOT_FOUND 而不是假装取消成功——
		// 「发了取消但没生效」是最坑客户端的情形。
		c.sendErrorFinal(0, CodeNotFound, "00000", fmt.Sprintf("stream %d is not in flight", target), "", c.txStatus())
		return
	}
	rs.cancelled.Store(true)
	// 只对读路径生效：写语句中途停下会留下半截修改，所以写路径根本不注册 ctx 取消。
	rs.doCancel()
	_ = c.fr.write(OpDone, 0, 0, encodeDone("CANCEL", 0, false, c.txStatus()))
}

// ---------- 结果发送 ----------

func (c *serverConn) sendResult(stream uint16, res *sqlcore.Result, page int) {
	if res == nil {
		_ = c.writeLast(OpDone, stream, 0, encodeDone("OK", 0, false, c.txStatus()))
		return
	}
	if len(res.Columns) == 0 {
		tag := res.Tag
		if tag == "" {
			tag = fmt.Sprintf("OK %d", res.Affected)
		}
		_ = c.writeLast(OpDone, stream, 0, encodeDone(tag, res.Affected, false, c.txStatus()))
		return
	}
	types := inferTypes(res)
	cols := colDescs(res, types)
	total := len(res.Rows)

	if page > 0 && total > page {
		c.cmu.Lock()
		if len(c.cursors) >= maxCursorsPerConn {
			c.cmu.Unlock()
			c.sendErrorFinal(stream, CodeLimit, "54000",
				fmt.Sprintf("too many open cursors on this connection (limit %d): close some with CLOSE_CURSOR", maxCursorsPerConn),
				"", c.txStatus())
			return
		}
		cur := &cursor{res: res, types: types, cols: cols, pos: page}
		id := c.nextCur
		c.nextCur++
		c.cursors[id] = cur
		c.cmu.Unlock()
		out := []outFrame{{opcode: OpRowsHeader, stream: stream, body: encodeRowsHeader(id, cols, uint64(total))}}
		out, err := c.appendRows(out, stream, res, types, 0, page)
		if err != nil {
			c.srv.logf("lidbp: write rows: %v", err)
			c.close()
			return
		}
		out = append(out, outFrame{opcode: OpDone, stream: stream, release: c.freeStream(stream),
			body: encodeDone(fmt.Sprintf("SELECT %d", page), 0, true, c.txStatus())})
		if err := c.fr.writeAll(out); err != nil {
			c.srv.logf("lidbp: write: %v", err)
			c.close()
		}
		return
	}

	out := []outFrame{{opcode: OpRowsHeader, stream: stream, body: encodeRowsHeader(0, cols, uint64(total))}}
	out, err := c.appendRows(out, stream, res, types, 0, total)
	if err != nil {
		c.srv.logf("lidbp: write rows: %v", err)
		c.close()
		return
	}
	out = append(out, outFrame{opcode: OpDone, stream: stream, release: c.freeStream(stream),
		body: encodeDone(fmt.Sprintf("SELECT %d", total), 0, false, c.txStatus())})
	if err := c.fr.writeAll(out); err != nil {
		c.srv.logf("lidbp: write: %v", err)
		c.close()
	}
}

// appendRows 把 [from,to) 按帧切开追加到 out。切块大小同时受行数与帧上限约束：
// 一帧太大客户端的 buffer 会被顶穿，太小则帧头开销上升。
func (c *serverConn) appendRows(out []outFrame, stream uint16, res *sqlcore.Result, types []byte, from, to int) ([]outFrame, error) {
	const maxRows = 512
	limit := int(c.srv.maxFrame()) / 2
	for from < to {
		n := to - from
		if n > maxRows {
			n = maxRows
		}
		var body []byte
		for {
			body = encodeBatch(res, types, from, from+n)
			if len(body) <= limit || n == 1 {
				break
			}
			n /= 2
		}
		if len(body) > int(c.srv.maxFrame()) {
			return out, fmt.Errorf("%w: single row %d bytes", errFrameTooBig, len(body))
		}
		out = append(out, outFrame{opcode: OpRowBatch, stream: stream, body: body})
		from += n
	}
	return out, nil
}

// ---------- 错误发送 ----------

func (c *serverConn) sendError(stream uint16, code uint32, state, msg, detail string, tx byte) {
	_ = c.fr.write(OpError, stream, 0, encodeError(code, state, msg, detail, tx))
}

// freeStream 返回「把这条 stream 从 inflight 摘掉」的回调，供最后一帧使用。
func (c *serverConn) freeStream(stream uint16) func() {
	return func() {
		c.imu.Lock()
		delete(c.inflight, stream)
		c.imu.Unlock()
	}
}

// writeLast 发出一条 stream 的最后一帧：先释放 stream，再 flush。
// 顺序不能反——客户端收到这一帧后可以立刻复用该 id，服务端必须在那之前认为它已空闲。
func (c *serverConn) writeLast(opcode byte, stream uint16, flags uint8, body []byte) error {
	return c.fr.writeAll([]outFrame{{opcode: opcode, stream: stream, flags: flags, body: body, release: c.freeStream(stream)}})
}

// sendErrorFinal 是「这条 stream 到此结束」的错误；sendError 留给「错误与本次请求无关」
// 的场合（握手前的拒绝、重复 stream、inflight 满、取消目标不存在），那种情况不能释放别人的 stream。
func (c *serverConn) sendErrorFinal(stream uint16, code uint32, state, msg, detail string, tx byte) {
	_ = c.writeLast(OpError, stream, 0, encodeError(code, state, msg, detail, tx))
}

// checkScopeAt 是 checkScope 的带流版本（错误要回给发起的那条 stream）。
//
// 判定必须按语法树（sqlcore.Analyze）而不是首词：`/*x*/ DELETE ...`、`WITH x AS (...)
// DELETE ...` 的首词都不是 DELETE，首词匹配等于给只读账户留了写入口。解析失败一律拒绝。
func (c *serverConn) checkScopeAt(stream uint16, sql string) (sqlcore.StmtInfo, bool) {
	info, err := sqlcore.Analyze(sql)
	if err != nil {
		c.sendErrorFinal(stream, CodeSQL, "42601", "cannot parse statement: "+err.Error(), "", c.txStatus())
		return info, false
	}
	if c.scope == "admin" {
		return info, true
	}
	if info.NeedsDDL {
		c.sendErrorFinal(stream, CodePermission, "42501",
			"permission denied: DDL requires an admin account", sql, c.txStatus())
		return info, false
	}
	// read 账户只允许读：select / explain / describe / 事务控制 / SET 都归在 select 与 other。
	// ANALYZE 与 DML 归类在 insert/update/delete/write，一律拒绝。
	if c.scope == "read" && info.Kind != "select" && info.Kind != "other" {
		c.sendErrorFinal(stream, CodePermission, "42501",
			"permission denied: read-only account cannot run "+info.Kind, sql, c.txStatus())
		return info, false
	}
	return info, true
}

func (c *serverConn) sendSQLError(stream uint16, err error) {
	c.sendSQLErrorDetail(stream, err, "")
}

func (c *serverConn) sendSQLErrorDetail(stream uint16, err error, detail string) {
	code := uint32(CodeSQL)
	if errors.Is(err, sqlcore.ErrConflict) || strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), "retry") {
		code = CodeConflict
	}
	c.sendErrorFinal(stream, code, sqlcore.SQLState(err), err.Error(), detail, c.txStatus())
}
