package arc

import (
	"errors"
	"strconv"
	"sync"
	"testing"
)

func TestUpdateAtomic(t *testing.T) {
	d := openTest(t, Options{MemtableSize: 1 << 20})
	defer d.Close()
	if _, err := d.Put("k", []byte("v0")); err != nil {
		t.Fatal(err)
	}
	before := d.LastTs()
	boom := errors.New("业务校验失败")
	_, err := d.Update(func(tx *Tx) error {
		tx.Put("k", []byte("v1"))
		tx.Put("k2", []byte("v2"))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v want %v", err, boom)
	}
	if d.LastTs() != before {
		t.Fatalf("失败的事务推进了 LastTs: %d -> %d", before, d.LastTs())
	}
	if v, _ := d.Get("k"); string(v) != "v0" {
		t.Fatalf("k=%q want v0", v)
	}
	if _, err := d.Get("k2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("k2 不应存在: %v", err)
	}
}

func TestUpdateReadYourWrites(t *testing.T) {
	d := openTest(t, Options{MemtableSize: 1 << 20})
	defer d.Close()
	if _, err := d.Put("k", []byte("old")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Update(func(tx *Tx) error {
		if v, _, err := tx.Get("k"); err != nil || string(v) != "old" {
			t.Fatalf("先读到已提交值: v=%q err=%v", v, err)
		}
		tx.Put("k", []byte("new"))
		if v, _, err := tx.Get("k"); err != nil || string(v) != "new" {
			t.Fatalf("应读到自己未提交的写: v=%q err=%v", v, err)
		}
		tx.Delete("k")
		if _, _, err := tx.Get("k"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("删除后应 not found: %v", err)
		}
		tx.Put("k", []byte("final"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if v, _ := d.Get("k"); string(v) != "final" {
		t.Fatalf("k=%q want final", v)
	}
}

// 同一批写入共用一个版本号：调用方靠 GetVersioned 拿 ts 做 CAS，必须能读到同一个数字。
func TestUpdateSingleTs(t *testing.T) {
	d := openTest(t, Options{MemtableSize: 1 << 20})
	defer d.Close()
	ts, err := d.Update(func(tx *Tx) error {
		tx.Put("a", []byte("1"))
		tx.Put("b", []byte("2"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := d.NewSnapshot()
	for _, k := range []string{"a", "b"} {
		_, ets, err := s.GetVersioned(k)
		if err != nil || ets != ts {
			t.Fatalf("%s ts=%d want %d (err=%v)", k, ets, ts, err)
		}
	}
}

// 并发自增：读-改-写如果不在同一临界区，这里一定少于 n。
// 这是「计数器 / 唯一约束 / 幂等键」能不能用的分水岭。
func TestUpdateSerializesWriters(t *testing.T) {
	d := openTest(t, Options{MemtableSize: 1 << 20})
	defer d.Close()
	if _, err := d.Put("n", []byte("0")); err != nil {
		t.Fatal(err)
	}
	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.Update(func(tx *Tx) error {
				v, _, err := tx.Get("n")
				if err != nil {
					return err
				}
				cur, _ := strconv.Atoi(string(v))
				tx.Put("n", []byte(strconv.Itoa(cur+1)))
				return nil
			}); err != nil {
				t.Errorf("update: %v", err)
			}
		}()
	}
	wg.Wait()
	v, _ := d.Get("n")
	if string(v) != strconv.Itoa(n) {
		t.Fatalf("n=%s want %d（出现丢更新）", v, n)
	}
}

// 条件不满足时事务不落盘：CAS 的失败路径必须零副作用。
func TestUpdateConditionFailedNoWrite(t *testing.T) {
	d := openTest(t, Options{MemtableSize: 1 << 20})
	defer d.Close()
	_, _ = d.Put("k", []byte("v1"))
	before := d.LastTs()
	_, err := d.Update(func(tx *Tx) error {
		_, ets, err := tx.Get("k")
		if err != nil {
			return err
		}
		if ets != 999 {
			return errors.New("conflict")
		}
		tx.Put("k", []byte("v2"))
		return nil
	})
	if err == nil {
		t.Fatal("期望冲突")
	}
	if d.LastTs() != before {
		t.Fatal("冲突分支不应推进 LastTs")
	}
	if v, _ := d.Get("k"); string(v) != "v1" {
		t.Fatalf("k=%q want v1", v)
	}
}

func TestUpdateSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	opts := Options{MemtableSize: 1 << 20}
	d, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Update(func(tx *Tx) error {
		tx.Put("a", []byte("1"))
		tx.Put("b", []byte("2"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	for k, want := range map[string]string{"a": "1", "b": "2"} {
		if v, err := d2.Get(k); err != nil || string(v) != want {
			t.Fatalf("%s=%q err=%v want %q", k, v, err, want)
		}
	}
}
