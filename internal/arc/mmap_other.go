//go:build !unix

package arc

import "os"

// mapFile 在非 unix 平台退化成一次性读入：功能一致，但没有「页可回收」的好处。
func mapFile(f *os.File, size int) ([]byte, error) {
	buf := make([]byte, size)
	if size == 0 {
		return buf, nil
	}
	if _, err := f.ReadAt(buf, 0); err != nil {
		return nil, err
	}
	return buf, nil
}

func anonMap(size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	return make([]byte, size), nil
}

func unmapFile([]byte) error { return nil }
