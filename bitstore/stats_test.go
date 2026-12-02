package bitstore

import (
	"errors"
	"strings"
	"testing"
)

// TestStatsAndInspection 覆盖 Pages/Records/Stats/MaxBits/GetBit/GetBitString 的各条分支。
func TestStatsAndInspection(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<16)
	defer s.Close()

	if got := s.MaxBits(); got != 1<<16 {
		t.Fatalf("MaxBits = %d", got)
	}

	// 缺失鸽子的各读取入口都按全零/空处理。
	if b, err := s.GetBit("ghost", 7); err != nil || b {
		t.Fatalf("ghost GetBit: %v %v", b, err)
	}
	if bits, bl, err := s.GetBitString("ghost"); err != nil || bits != nil || bl != 0 {
		t.Fatalf("ghost GetBitString: %v %d %v", bits, bl, err)
	}
	if _, err := s.GetBit("", 0); !errors.Is(err, ErrKey) {
		t.Fatalf("empty key GetBit: %v", err)
	}
	if _, _, err := s.GetBitString(strings.Repeat("k", maxKeyLen+1)); !errors.Is(err, ErrKey) {
		t.Fatalf("long key should fail: %v", err)
	}

	// 写两条记录。
	if _, err := s.Batch("a", []Op{{Type: OpWrite, Width: 16, Value: 0xABCD}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Batch("b", []Op{{Type: OpWriteBit, Offset: 31, Value: 1}}); err != nil {
		t.Fatal(err)
	}

	stats, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.NumRecords != 2 {
		t.Fatalf("NumRecords = %d want 2", stats.NumRecords)
	}
	if stats.PageSize != 512 || stats.NumPages == 0 {
		t.Fatalf("stats page info wrong: %+v", stats)
	}

	recs, err := s.Records()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Key != "a" || recs[1].Key != "b" {
		t.Fatalf("records not sorted as expected: %+v", recs)
	}
	if recs[1].BitLen != 32 || recs[1].ByteLen != 4 {
		t.Fatalf("record b dims: %+v", recs[1])
	}

	pages, err := s.Pages()
	if err != nil {
		t.Fatal(err)
	}
	var usedPages int
	for _, p := range pages {
		if p.LiveRecords > 0 {
			usedPages++
			if p.Capacity != 512-pageHdrSize {
				t.Fatalf("page capacity = %d", p.Capacity)
			}
		}
	}
	if usedPages == 0 {
		t.Fatal("expected at least one used page")
	}

	// GetBit 命中已写位与未写位。
	if b, _ := s.GetBit("b", 31); !b {
		t.Fatal("bit 31 should be 1")
	}
	if b, _ := s.GetBit("b", 0); b {
		t.Fatal("bit 0 should be 0")
	}
	// 越界位按零,不报错。
	if b, _ := s.GetBit("b", 999); b {
		t.Fatal("out-of-range bit should read zero")
	}
}

// TestClosedStore 覆盖关闭后的错误分支。
func TestClosedStore(t *testing.T) {
	s, _ := openTestStore(t, 256, 1024)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Batch("a", []Op{{Type: OpReadBit}}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Batch: %v", err)
	}
	if err := s.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("double close: %v", err)
	}
	if _, err := s.Pages(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Pages: %v", err)
	}
	if _, err := s.FindFirst("a", true, FindRange{Start: 0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Find: %v", err)
	}
}
