package bitstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestCorruptionDetection 损坏的文件头与页内容必须被识别为 ErrCorrupt,而不是静默错乱。
func TestCorruptionDetection(t *testing.T) {
	dir := t.TempDir()
	syncOff := false
	s, err := Open(dir, Config{PageSize: 512, Sync: &syncOff})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Batch("p1", []Op{{Type: OpWrite, Width: 8, Value: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 砸坏元数据页 magic。
	path := filepath.Join(dir, dataFileName)
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("BADMAGIC"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if _, err := Open(dir, Config{PageSize: 512, Sync: &syncOff}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad magic should be ErrCorrupt, got %v", err)
	}
}

// TestWALClearedAfterCommit 正常提交后 WAL 应被清空,重启走纯页数据路径。
func TestWALClearedAfterCommit(t *testing.T) {
	dir := t.TempDir()
	syncOff := false
	s, err := Open(dir, Config{PageSize: 512, Sync: &syncOff})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, err := s.Batch(keyOfN(i), []Op{{Type: OpAdd, Width: 12, Value: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	walPath := filepath.Join(dir, walFileName)
	fi, err := os.Stat(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Fatalf("WAL should be truncated after commits, size=%d", fi.Size())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 重开后数据仍在。
	s2, err := Open(dir, Config{PageSize: 512, Sync: &syncOff})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s2.Batch(keyOfN(7), []Op{{Type: OpRead, Width: 12}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Results[0].Value != 1 {
		t.Fatalf("value after reopen = %d", r.Results[0].Value)
	}
	_ = s2.Close()
}

// TestCrossByteBoundary 跨字节边界的各类宽度在两种位序下都正确往返。
func TestCrossByteBoundary(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<16)
	defer s.Close()

	widths := []uint64{1, 2, 3, 5, 7, 8, 9, 11, 16, 17, 31, 32, 33, 63}
	for _, w := range widths {
		// 偏移 1..7 强制跨字节;值取该宽度的一个非平凡模式。
		v := (uint64(0x55AA55AA55AA55AA)) % (uint64(1) << w)
		for _, off := range []uint64{1, 3, 7} {
			for _, e := range []Endian{BigEndian, LittleEndian} {
				key := "k"
				_, err := s.Batch(key, []Op{{Type: OpWrite, Width: w, Offset: off, Endian: e, Value: v}})
				if err != nil {
					t.Fatalf("write w=%d off=%d e=%v: %v", w, off, e, err)
				}
				r, err := s.Batch(key, []Op{{Type: OpRead, Width: w, Offset: off, Endian: e}})
				if err != nil {
					t.Fatal(err)
				}
				if r.Results[0].Value != v {
					t.Fatalf("roundtrip w=%d off=%d e=%v: got %x want %x", w, off, e, r.Results[0].Value, v)
				}
			}
		}
	}
}

func keyOfN(i int) string { return fmt.Sprintf("p-%c%d", 'a'+rune(i%26), i/26) }
