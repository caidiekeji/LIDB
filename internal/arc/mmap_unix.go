//go:build unix

package arc

import (
	"os"
	"syscall"
)

// mapFile 把一个只读文件映射进地址空间。
//
// 为什么用 mmap 而不是 read：段文件可能有几百 MB，读进 Go 堆就等于回到「全内存」；
// mmap 之后这些页属于内核页缓存，内存紧张时可以被回收，进程常驻内存只跟热点走。
func mapFile(f *os.File, size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	return syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
}

// anonMap 分配一段匿名只读内存（不落盘、不进 Go 堆）。
// 加密向量段解密后放这里：仍然享受「页可回收」的好处，只是不再走文件页缓存。
func anonMap(size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	return syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

func unmapFile(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}
