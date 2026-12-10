// Package lidbproto 实现 LIDB 原生连接协议 LIDBP/1（见 docs/PROTOCOL.md）。
//
// 设计取舍只为一件事：让 LIDB 自己的客户端在不牺牲语义的前提下少付往返。
// 与 PG 端口的定位区分：
//
//	9718 = PostgreSQL 线协议，生态零改动接进来（兼容优先，能力受限）
//	9719 = LIDBP/1，自家客户端拿满能力（stream 多路复用、列式批量、原子批处理、
//	       服务端游标、带内取消、可选压缩）
package lidbproto

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sync"

	"github.com/caidiekeji/LIDB/internal/arc"
)

// WireFormat 是帧信封格式（帧头首字节的魔数）。帧形状没变过，所以它一直是 1。
const WireFormat = 1

// ProtoVersion 是协议语义版本，在 HELLO 里协商。破坏性变更才 +1。
//
// v2（0.29.0）：认证从明文 AUTH 换成 SCRAM（AUTH → AUTH_CHALLENGE → AUTH_PROOF）。
// 语义变了但帧形状没变，所以只升这个号：v1 客户端在 HELLO 就会收到
// 「unsupported protocol version 1」，而不是一句含糊的 malformed AUTH，
// 也不会只看到一个断连。
const ProtoVersion = 2

// 帧头常量。
const (
	headerSize = 10
	// MaxFrameDefault 是默认单帧上限；超限即 PROTOCOL 错误并断开。
	MaxFrameDefault = 16 << 20
	// DefaultMaxInflight 是单连接默认最大并发 stream 数。
	DefaultMaxInflight = 64
	// compressMin 是尝试压缩的体长门槛：小于它压了也白压。
	compressMin = 512
)

const (
	// FlagCompressed 表示帧体是「u32 原始长度 + LZ 块」。
	FlagCompressed = 1 << 0
	// FlagChecksum 表示体后跟 u32le CRC-32C（覆盖头+体）。
	FlagChecksum = 1 << 1
	// FlagMore 由服务端置位，提示本 stream 后续还有帧。
	FlagMore = 1 << 2

	flagKnown = FlagCompressed | FlagChecksum | FlagMore
)

// ReqFlagPage 是 QUERY/EXECUTE **体**内 flags 的 bit0：按 page_size 分页并返回游标。
// 它不在帧头里——帧头 flags 只管传输层（压缩/校验），业务语义不能混进去，
// 否则 bit0 既可能是「压缩」又可能是「分页」，解析就成了猜。
const ReqFlagPage = 1 << 0

// 操作码。0x00-0x7F 客户端发，0x80-0xFF 服务端发。
const (
	OpHello       = 0x01
	OpAuth        = 0x02 // 客户端第一步：用户名 + 库 + client_nonce
	OpAuthProof   = 0x03 // 客户端第二步：SCRAM 证明
	OpQuery       = 0x10
	OpPrepare     = 0x11
	OpExecute     = 0x12
	OpBatch       = 0x13
	OpFetch       = 0x14
	OpCloseCursor = 0x15
	OpPing        = 0x16
	OpCancel      = 0x17
	OpDeallocate  = 0x18
	OpSubscribe   = 0x20

	OpError      = 0x80
	OpReady      = 0x81
	OpAuthOK     = 0x82
	OpAuthChall  = 0x83 // 服务端第一步：salt + 迭代次数 + server_nonce
	OpRowsHeader = 0x90
	OpRowBatch   = 0x91
	OpDone       = 0x92
	OpPrepared   = 0x93
	OpPong       = 0x94
	OpEvent      = 0x95
)

// 错误码。
const (
	CodeProtocol   = 1
	CodeAuthFailed = 2
	CodePermission = 3
	CodeNotFound   = 4
	CodeSQL        = 5
	CodeConflict   = 6
	CodeUnsupport  = 7
	CodeLimit      = 8
	CodeCancelled  = 9
	CodeInternal   = 10
)

// 能力位。
const (
	CapCompression = 1 << 0
	CapCursors     = 1 << 1
	CapBatch       = 1 << 2
	CapSubscribe   = 1 << 3
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

var (
	errShortFrame   = errors.New("lidbp: truncated frame")
	errBadVersion   = fmt.Errorf("lidbp: unsupported protocol version")
	errBadFlags     = errors.New("lidbp: unknown frame flags")
	errFrameTooBig  = errors.New("lidbp: frame exceeds max_frame")
	errChecksum     = errors.New("lidbp: checksum mismatch")
	errBodyShort    = errors.New("lidbp: body shorter than declared fields")
	errBadOpcodeDir = errors.New("lidbp: opcode not valid in this direction")
)

// frame 是一帧的解析结果。
type frame struct {
	flags  uint8
	stream uint16
	opcode uint8
	body   []byte
}

// framer 负责一条连接上的帧读写。写方向由 wmu 串行化，保证单帧不会被另一
// 个 goroutine 的响应切碎——多路复用允许「帧间交错」，不允许「帧内交错」。
type framer struct {
	br       *bufio.Reader
	bw       *bufio.Writer
	wmu      sync.Mutex
	maxBody  uint32
	compress bool
}

func newFramer(rw io.ReadWriter, maxBody uint32) *framer {
	return &framer{
		br:      bufio.NewReaderSize(rw, 32<<10),
		bw:      bufio.NewWriterSize(rw, 32<<10),
		maxBody: maxBody,
	}
}

// read 读一帧。返回的 body 已解压、已校验。
func (fr *framer) read() (frame, error) {
	var hdr [headerSize]byte
	if _, err := io.ReadFull(fr.br, hdr[:]); err != nil {
		return frame{}, err
	}
	if hdr[0] != WireFormat {
		return frame{}, fmt.Errorf("%w: got 0x%02x want 0x%02x", errBadVersion, hdr[0], WireFormat)
	}
	flags := hdr[1]
	if flags&^byte(flagKnown) != 0 {
		return frame{}, fmt.Errorf("%w: 0x%02x", errBadFlags, flags)
	}
	if hdr[5] != 0 {
		return frame{}, fmt.Errorf("lidbp: reserved byte must be 0, got 0x%02x", hdr[5])
	}
	stream := binary.LittleEndian.Uint16(hdr[2:4])
	op := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[6:10])
	if n > fr.maxBody {
		return frame{}, fmt.Errorf("%w: %d > %d", errFrameTooBig, n, fr.maxBody)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(fr.br, body); err != nil {
		return frame{}, errShortFrame
	}
	if flags&FlagChecksum != 0 {
		var sum [4]byte
		if _, err := io.ReadFull(fr.br, sum[:]); err != nil {
			return frame{}, errShortFrame
		}
		h := crc32.Update(0, crcTable, hdr[:])
		h = crc32.Update(h, crcTable, body)
		if h != binary.LittleEndian.Uint32(sum[:]) {
			return frame{}, errChecksum
		}
	}
	if flags&FlagCompressed != 0 {
		if len(body) < 4 {
			return frame{}, errBodyShort
		}
		rawLen := binary.LittleEndian.Uint32(body[:4])
		if rawLen > fr.maxBody {
			return frame{}, fmt.Errorf("%w: inflated %d > %d", errFrameTooBig, rawLen, fr.maxBody)
		}
		out, err := arc.LZDecompress(body[4:], int(rawLen))
		if err != nil {
			return frame{}, fmt.Errorf("lidbp: decompress: %w", err)
		}
		body = out
	}
	return frame{flags: flags, stream: stream, opcode: op, body: body}, nil
}

// outFrame 是一个待发出的帧。
type outFrame struct {
	opcode byte
	stream uint16
	flags  uint8
	body   []byte
	// release 是这一帧发出去之前要执行的清理（通常是「把 stream 从 inflight 里摘掉」）。
	// 它必须在这里做，而不是在写完之后：客户端「收到最后一帧」的下一刻就可能复用这个
	// stream id，而那一刻服务端如果还没释放，就会被判成「stream 已在飞」——负载一高必然撞上。
	release func()
}

// write 写一帧。
func (fr *framer) write(opcode byte, stream uint16, flags uint8, body []byte) error {
	return fr.writeAll([]outFrame{{opcode: opcode, stream: stream, flags: flags, body: body}})
}

// writeAll 一次写完一组帧，只 flush 一次。
//
// 为什么要有这个：一条查询的响应天然是「ROWS_HEADER + N×ROW_BATCH + DONE」三到多帧，
// 逐帧 flush 就是逐帧一次 write 系统调用。串行点查场景下这是纯损耗（实测占往返的 1/4）。
// 顺带一个好性质：同一 stream 的响应在字节流里是连续的，不会被别的 stream 插进来。
func (fr *framer) writeAll(frames []outFrame) error {
	fr.wmu.Lock()
	defer fr.wmu.Unlock()
	for _, f := range frames {
		if f.release != nil {
			// 持写锁执行：释放之后，同一 stream 的新请求即便立刻被接住，
			// 它的响应也必须等这次 flush 完成才能写出去，顺序不会乱。
			f.release()
		}
		if err := fr.pack(f); err != nil {
			return err
		}
	}
	return fr.bw.Flush()
}

// pack 把一帧写进缓冲区（不 flush）。compress 只在已协商且收益为正时启用。
func (fr *framer) pack(f outFrame) error {
	opcode, stream, flags, body := f.opcode, f.stream, f.flags, f.body
	if uint32(len(body)) > fr.maxBody {
		return fmt.Errorf("%w: body %d > %d", errFrameTooBig, len(body), fr.maxBody)
	}
	// 压缩是纯收益判断：压不小就发原文，别为了「用了压缩」而变大。
	if fr.compress && len(body) >= compressMin && flags&FlagCompressed == 0 {
		if z := arc.LZCompress(body); len(z)+4 < len(body) {
			merged := make([]byte, 4, 4+len(z))
			binary.LittleEndian.PutUint32(merged, uint32(len(body)))
			merged = append(merged, z...)
			body = merged
			flags |= FlagCompressed
		}
	}
	var hdr [headerSize]byte
	hdr[0] = WireFormat
	hdr[1] = flags
	binary.LittleEndian.PutUint16(hdr[2:4], stream)
	hdr[4] = opcode
	hdr[5] = 0
	binary.LittleEndian.PutUint32(hdr[6:10], uint32(len(body)))

	if _, err := fr.bw.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := fr.bw.Write(body); err != nil {
		return err
	}
	if flags&FlagChecksum != 0 {
		h := crc32.Update(0, crcTable, hdr[:])
		h = crc32.Update(h, crcTable, body)
		var sum [4]byte
		binary.LittleEndian.PutUint32(sum[:], h)
		if _, err := fr.bw.Write(sum[:]); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 编码 / 解码 ----------

type enc struct{ b []byte }

func (e *enc) u8(v byte)       { e.b = append(e.b, v) }
func (e *enc) bool(v bool)     { e.u8(boolByte(v)) }
func (e *enc) u16(v uint16)    { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *enc) u32(v uint32)    { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) u64(v uint64)    { e.b = binary.LittleEndian.AppendUint64(e.b, v) }
func (e *enc) i64(v int64)     { e.u64(uint64(v)) }
func (e *enc) f64(v float64)   { e.u64(math.Float64bits(v)) }
func (e *enc) varint(v uint64) { e.b = binary.AppendUvarint(e.b, v) }
func (e *enc) str(s string)    { e.varint(uint64(len(s))); e.b = append(e.b, s...) }
func (e *enc) blob(p []byte)   { e.varint(uint64(len(p))); e.b = append(e.b, p...) }

func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

type dec struct {
	b   []byte
	err error
}

func (d *dec) fail(msg string) {
	if d.err == nil {
		d.err = fmt.Errorf("%w: %s", errBodyShort, msg)
	}
}

func (d *dec) need(n int) bool {
	if d.err != nil {
		return false
	}
	if len(d.b) < n {
		d.fail("need " + fmt.Sprint(n) + " bytes, have " + fmt.Sprint(len(d.b)))
		return false
	}
	return true
}

func (d *dec) u8() byte {
	if !d.need(1) {
		return 0
	}
	v := d.b[0]
	d.b = d.b[1:]
	return v
}

func (d *dec) u16() uint16 {
	if !d.need(2) {
		return 0
	}
	v := binary.LittleEndian.Uint16(d.b)
	d.b = d.b[2:]
	return v
}

func (d *dec) u32() uint32 {
	if !d.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(d.b)
	d.b = d.b[4:]
	return v
}

func (d *dec) u64() uint64 {
	if !d.need(8) {
		return 0
	}
	v := binary.LittleEndian.Uint64(d.b)
	d.b = d.b[8:]
	return v
}

func (d *dec) i64() int64 { return int64(d.u64()) }

func (d *dec) f64() float64 { return math.Float64frombits(d.u64()) }

func (d *dec) varint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail("bad varint")
		return 0
	}
	d.b = d.b[n:]
	return v
}

// blob 返回的是 d.b 的切片（零拷贝）；调用方需要在解析完成后仍然持有它时自行复制。
func (d *dec) blob() []byte {
	n := d.varint()
	if d.err != nil {
		return nil
	}
	if uint64(len(d.b)) < n {
		d.fail("blob length exceeds body")
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}

func (d *dec) str() string { return string(d.blob()) }
