package arc

import "fmt"

// LZCompress 把 src 编码成一整块 LZ 数据（供网络协议层复用同一套自研编码）。
// 返回值可能比 src 更大（不可压数据），调用方应自行比较后再决定是否采用。
func LZCompress(src []byte) []byte {
	if len(src) == 0 {
		return nil
	}
	return lzEncode(make([]byte, 0, len(src)+32), src, nil)
}

// LZDecompress 把 LZCompress 的输出还原成恰好 rawLen 字节。
// rawLen 必须由发送方随数据一起给出，且受调用方的上限校验（lzMaxBlock）。
// 损坏数据一律返回 error，不 panic——网络上收到的是不可信输入。
func LZDecompress(src []byte, rawLen int) ([]byte, error) {
	if rawLen < 0 || rawLen > lzMaxBlock {
		return nil, fmt.Errorf("lz: bad output length %d", rawLen)
	}
	if rawLen == 0 {
		return []byte{}, nil
	}
	return lzDecode(src, rawLen)
}
