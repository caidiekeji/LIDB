package lidbproto

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// testCreds 把「用户名 → (口令, scope)」变成 CredsFunc：
// 现场算 SaltedPassword（迭代数压到 1000，纯粹为了让测试跑得快）。
func testCreds(users map[string][2]string) CredsFunc {
	const iter = 1000
	salt := "testsalt0123456789abcdef01234567"
	type rec struct {
		salted []byte
		scope  string
	}
	table := map[string]rec{}
	for name, up := range users {
		table[name] = rec{
			salted: pbkdf2SHA256([]byte(up[0]), []byte(salt), iter, scramKeyLen),
			scope:  up[1],
		}
	}
	return func(user string) (string, int, []byte, string, bool) {
		if r, ok := table[user]; ok {
			return salt, iter, r.salted, r.scope, true
		}
		// 用户不存在时也要给可用材料，让服务端照常算完再失败。
		return "00000000000000000000000000000000", iter, make([]byte, scramKeyLen), "", false
	}
}

// rawConn 让用例直接说线协议字节，不经过 client.go——要测的正是线上时序。
type rawConn struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
}

func dialRaw(t *testing.T, addr string) *rawConn {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	return &rawConn{t: t, nc: nc, br: bufio.NewReader(nc)}
}

func (c *rawConn) send(stream uint16, op byte, body []byte) {
	c.t.Helper()
	var hdr [headerSize]byte
	hdr[0] = ProtoVersion
	binary.LittleEndian.PutUint16(hdr[2:4], stream)
	hdr[4] = op
	binary.LittleEndian.PutUint32(hdr[6:10], uint32(len(body)))
	if _, err := c.nc.Write(append(hdr[:], body...)); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// recv 读一帧；deadline 防止用例在服务端不响应时永久挂住。
func (c *rawConn) recv() (uint16, byte, []byte) {
	c.t.Helper()
	_ = c.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hdr [headerSize]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		c.t.Fatalf("read header: %v", err)
	}
	n := binary.LittleEndian.Uint32(hdr[6:10])
	body := make([]byte, n)
	if _, err := io.ReadFull(c.br, body); err != nil {
		c.t.Fatalf("read body: %v", err)
	}
	return binary.LittleEndian.Uint16(hdr[2:4]), hdr[4], body
}

func (c *rawConn) hello(stream uint16) {
	c.t.Helper()
	var e enc
	e.u16(ProtoVersion)
	e.str("scram-test")
	e.u32(0)
	c.send(stream, OpHello, e.b)
	if _, op, _ := c.recv(); op != OpReady {
		c.t.Fatalf("expected READY, got 0x%02x", op)
	}
}

// auth 跑完 SCRAM 两步，返回最后一帧的 opcode 与 body（成功是 AUTH_OK）。
// 失败路径上服务端会直接断连，这里把「读到 EOF」当作失败返回。
func (c *rawConn) auth(stream uint16, user, pass, db string) (byte, []byte) {
	c.t.Helper()
	nonce, err := newClientNonce()
	if err != nil {
		c.t.Fatal(err)
	}
	var e enc
	e.str(user)
	e.str(db)
	e.str(nonce)
	c.send(stream, OpAuth, e.b)
	_, op, body := c.recv()
	if op != OpAuthChall {
		return op, body
	}
	d := dec{b: body}
	salt := d.str()
	iter := int(d.u32())
	serverNonce := d.str()
	if d.err != nil || iter <= 0 {
		c.t.Fatalf("bad challenge: iter=%d err=%v", iter, d.err)
	}
	cl := &scramClient{user: user, db: db, clientNonce: nonce, salt: salt, iter: iter,
		saltedPW: pbkdf2SHA256([]byte(pass), []byte(salt), iter, scramKeyLen)}
	proof, wantSig := cl.answer(serverNonce)
	var p enc
	p.str(hex.EncodeToString(proof))
	c.send(stream, OpAuthProof, p.b)
	_, op, body = c.recv()
	if op == OpAuthOK {
		d := dec{b: body}
		_ = d.str() // user
		_ = d.str() // scope
		_ = d.str() // db
		if got := d.str(); got != hex.EncodeToString(wantSig) {
			c.t.Fatal("server signature mismatch: 服务端没能证明它知道同一个口令")
		}
	}
	return op, body
}

func TestScramRoundTripMatches(t *testing.T) {
	salt := "abcdef0123456789abcdef0123456789"
	pw := "s3cr3t-密码"
	salted := pbkdf2SHA256([]byte(pw), []byte(salt), 4096, scramKeyLen)

	cl := &scramClient{user: "u", db: "d", clientNonce: strings.Repeat("c", 64), salt: salt, iter: 4096, saltedPW: salted}
	srv, err := newScramServer("u", "d", cl.clientNonce, salt, 4096, salted, true)
	if err != nil {
		t.Fatal(err)
	}
	proof, wantSig := cl.answer(srv.serverNonce)
	gotSig, err := srv.verify(proof)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if string(gotSig) != string(wantSig) {
		t.Fatal("server signature mismatch: 双向认证不成立")
	}

	// 换一个口令，证明必须不通过。
	badSalted := pbkdf2SHA256([]byte("wrong"), []byte(salt), 4096, scramKeyLen)
	bad, _ := newScramServer("u", "d", cl.clientNonce, salt, 4096, badSalted, true)
	if _, err := bad.verify(proof); err == nil {
		t.Fatal("wrong password accepted")
	}

	// 用户不存在：材料是假的，同样必须失败（但走完整计算）。
	unknown, _ := newScramServer("u", "d", cl.clientNonce, salt, 4096, badSalted, false)
	if _, err := unknown.verify(proof); err == nil {
		t.Fatal("unknown user accepted")
	}
}

// 线上握手：AUTH → AUTH_CHALLENGE → AUTH_PROOF → AUTH_OK，且双向认证成立。
func TestScramHandshakeOverWire(t *testing.T) {
	addr, _ := startProto(t, false)
	for _, tc := range []struct {
		user, pass string
		ok         bool
	}{
		{"admin", "secret", true},
		{"admin", "nope", false},
		{"ghost", "secret", false},
	} {
		c := dialRaw(t, addr)
		c.hello(1)
		op, body := c.auth(2, tc.user, tc.pass, "main")
		if !tc.ok {
			if op != OpError {
				t.Fatalf("%s/%s: expected ERROR, got 0x%02x", tc.user, tc.pass, op)
			}
			if st := decodeProtoError(body).State; st != "28P01" {
				t.Fatalf("%s/%s: expected 28P01, got %s", tc.user, tc.pass, st)
			}
			continue
		}
		if op != OpAuthOK {
			t.Fatalf("%s: expected AUTH_OK, got 0x%02x", tc.user, op)
		}
	}
}

// 认证失败后必须断连：不给在线爆破留连接复用窗口。
func TestScramFailClosesConnection(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dialRaw(t, addr)
	c.hello(1)
	if op, _ := c.auth(2, "admin", "wrong", "main"); op != OpError {
		t.Fatalf("expected ERROR, got 0x%02x", op)
	}
	_ = c.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.br.ReadByte(); err == nil {
		t.Fatal("服务端在认证失败后没有断连")
	}
}

// AUTH_PROOF 不先 AUTH 必须被拒。
func TestScramProofWithoutAuth(t *testing.T) {
	addr, _ := startProto(t, false)
	c := dialRaw(t, addr)
	c.hello(1)
	var p enc
	p.str(strings.Repeat("00", scramKeyLen))
	c.send(3, OpAuthProof, p.b)
	if _, op, _ := c.recv(); op != OpError {
		t.Fatalf("expected ERROR, got 0x%02x", op)
	}
}

// Go 客户端整条链路（含双向认证校验）必须通。
func TestClientSCRAMLogin(t *testing.T) {
	addr, _ := startProto(t, false)
	conn, err := Dial(Options{Addr: addr, User: "reader", Password: "secret", Database: "main"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if conn.Scope != "read" {
		t.Fatalf("scope = %q, want read", conn.Scope)
	}
	if _, err := Dial(Options{Addr: addr, User: "reader", Password: "bad", Database: "main"}); err == nil {
		t.Fatal("wrong password accepted")
	}
}
