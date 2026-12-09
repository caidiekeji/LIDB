package arc

import (
	"errors"
	"testing"
)

// 写栅栏必须在写入临界区内生效：guard 返回错误时这次写不能落盘，也不能占提交序号。
func TestWriteGuardRejectsInsideLock(t *testing.T) {
	deny := true
	var calls int
	d, err := Open(t.TempDir(), Options{
		MemtableSize: 1 << 16,
		WriteGuard: func() error {
			calls++
			if deny {
				return errors.New("not leader")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Put("k", []byte("v")); err == nil || err.Error() != "not leader" {
		t.Fatalf("guard 应拒绝写入，实际 %v", err)
	}
	if calls == 0 {
		t.Fatal("guard 没有被调用")
	}
	if ts := d.LastTs(); ts != 0 {
		t.Fatalf("被拒绝的写不该占用提交序号，LastTs=%d", ts)
	}
	if _, err := d.Get("k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("被拒绝的写不该落盘: %v", err)
	}
	// 事务路径同样要挡。
	if _, err := d.Update(func(tx *Tx) error { tx.Put("k2", []byte("v")); return nil }); err == nil {
		t.Fatal("Update 也必须被 guard 挡住")
	}

	deny = false
	if _, err := d.Put("k", []byte("v")); err != nil {
		t.Fatalf("放行后应能写: %v", err)
	}
	if v, err := d.Get("k"); err != nil || string(v) != "v" {
		t.Fatalf("Get = %q, %v", v, err)
	}
}
