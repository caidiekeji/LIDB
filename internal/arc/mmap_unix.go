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

func unmapFile(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}
