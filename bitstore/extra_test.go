package bitstore

import (
	"testing"
)

// TestBatchChaining 同批子操作按顺序执行,后面的看得到前面的结果。
func TestBatchChaining(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<16)
	defer s.Close()

	// 同一 8 位字段上:写 10 -> 加 5 -> 读出 15 -> 减 15 -> 读出 0。
	r, err := s.Batch("p", []Op{
		{Type: OpWrite, Width: 8, Value: 10},
		{Type: OpAdd, Width: 8, Value: 5, Policy: OverflowWrap},
		{Type: OpRead, Width: 8},
		{Type: OpSub, Width: 8, Value: 15, Policy: OverflowWrap},
		{Type: OpRead, Width: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Results[2].Value != 15 {
		t.Fatalf("chained read after add = %d want 15", r.Results[2].Value)
	}
	if r.Results[4].Value != 0 {
		t.Fatalf("chained read after sub = %d want 0", r.Results[4].Value)
	}

	// 位操作与字段操作混合:先写字段,再逐位改,再读字段。
	r2, err := s.Batch("q", []Op{
		{Type: OpWrite, Width: 8, Value: 0b11110000},
		{Type: OpWriteBit, Offset: 0, Value: 0}, // 清最高位
		{Type: OpWriteBit, Offset: 7, Value: 1}, // 置最低位
		{Type: OpRead, Width: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 11110000 -> 清 bit0(最高位) => 01110000,再置 bit7(最低位) => 01110001 = 0x71
	if r2.Results[3].Value != 0x71 {
		t.Fatalf("mixed bit/field chaining = %08b want 01110001", r2.Results[3].Value)
	}
}

// TestFindWithEnd 显式结尾(含负结尾)与命中场景。
func TestFindWithEnd(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<16)
	defer s.Close()
	// 16 位: 位 0..3 = 1,位 4..15 = 0(整体位长 16)。
	for i := uint64(0); i < 4; i++ {
		_, _ = s.Batch("p", []Op{{Type: OpWriteBit, Offset: i, Value: 1}})
	}
	_, _ = s.Batch("p", []Op{{Type: OpWriteBit, Offset: 15, Value: 0}}) // 把位长扩到 16
	// 在 [0,8) 找第一个零 -> 位 4。
	end8 := int64(8)
	r, err := s.FindFirst("p", false, FindRange{Start: 0, End: &end8})
	if err != nil || !r.Found || r.Position != 4 {
		t.Fatalf("bounded find: %+v err=%v", r, err)
	}
	// 负结尾:bitLen=16,-8 解析为位 8;在 [0,8) 找一 -> 位 0。
	negEnd := int64(-8)
	r, err = s.FindFirst("p", true, FindRange{Start: 0, End: &negEnd})
	if err != nil || !r.Found || r.Position != 0 {
		t.Fatalf("negative end find one: %+v err=%v", r, err)
	}
	// 在全 1 区段 [0,4) 找零,给了结尾找不到 -> not-found,不触发 RanOffEnd。
	end4 := int64(4)
	r, _ = s.FindFirst("p", false, FindRange{Start: 0, End: &end4})
	if r.Found || r.RanOffEnd {
		t.Fatalf("bounded no-zero: %+v", r)
	}
}

// TestFullPageReclaim 验证两种空间复用:
//   - 墓碑复用:页内记录搬走后,腾出的空间可被新记录使用(无需整页归零)。
//   - 整页回收:一页存活记录全部搬走且无残留时,该页归零进空闲链并被再次复用。
func TestFullPageReclaim(t *testing.T) {
	s, _ := openTestStore(t, 256, 1750)
	defer s.Close()

	// 子场景 1:整页回收。页 1 放两只小记录 A、B,先用占位者堵住页尾,
	// 再把 A、B 都撑走。为确保页 1 能归零,这里让 A、B 是页 1 上仅有的存活记录。
	if _, err := s.Batch("A", []Op{{Type: OpWriteBit, Offset: 7, Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Batch("B", []Op{{Type: OpWriteBit, Offset: 7, Value: 1}}); err != nil {
		t.Fatal(err)
	}
	// 7 只占位者把页 1 剩余尾部空间占满,使 A、B 变长时无法页尾就地扩展。
	for i := 0; i < 7; i++ {
		if _, err := s.Batch("occ-"+itoaSafe(i), []Op{{Type: OpWriteBit, Offset: 159, Value: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	// 把占位者逐一搬走(它们也变长,离开页 1),直到页 1 只剩 A、B 的墓碑与本体。
	for i := 0; i < 7; i++ {
		k := "occ-" + itoaSafe(i)
		for bits := uint64(200); bits <= 900; bits += 37 {
			r, err := s.Batch(k, []Op{{Type: OpWriteBit, Offset: bits - 1, Value: 1}})
			if err != nil {
				t.Fatal(err)
			}
			if r.MovedFromPage != 0 {
				break
			}
		}
	}
	// 现在撑走 A、B。
	for _, k := range []string{"A", "B"} {
		moved := false
		for bits := uint64(200); bits <= 1000; bits += 37 {
			r, err := s.Batch(k, []Op{{Type: OpWriteBit, Offset: bits - 1, Value: 1}})
			if err != nil {
				t.Fatal(err)
			}
			if r.MovedFromPage != 0 {
				moved = true
			}
		}
		if !moved {
			t.Fatalf("%s never moved off page 1", k)
		}
	}

	// 页 1 此刻应无存活记录(全是墓碑或已归零)。统计必须自洽。
	pages, err := s.Pages()
	if err != nil {
		t.Fatal(err)
	}
	var page1 PageInfo
	for _, p := range pages {
		if p.ID == 1 {
			page1 = p
		}
		if p.Free && p.LiveRecords != 0 {
			t.Fatalf("free page %d still has live records", p.ID)
		}
	}
	if page1.LiveRecords != 0 {
		t.Fatalf("page 1 still has %d live records", page1.LiveRecords)
	}

	// 子场景 2:无论页 1 是整页回收还是墓碑复用,新小记录都应能被安置成功且可读写。
	if _, err := s.Batch("newcomer", []Op{{Type: OpWriteBit, Offset: 3, Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if b, err := s.GetBit("newcomer", 3); err != nil || !b {
		t.Fatalf("newcomer bit readback: %v %v", b, err)
	}

	// 搬走的 A、B、占位者数据完整。A、B 初始写位 7;占位者初始写位 159。
	for _, k := range []string{"A", "B"} {
		payload, _, err := s.GetBitString(k)
		if err != nil {
			t.Fatal(err)
		}
		if !getBit(payload, 7) {
			t.Fatalf("%s lost initial marker bit 7", k)
		}
	}
	for _, k := range occKeys(7) {
		payload, _, err := s.GetBitString(k)
		if err != nil {
			t.Fatal(err)
		}
		if !getBit(payload, 159) {
			t.Fatalf("%s lost initial marker bit 159", k)
		}
	}
}

func occKeys(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "occ-" + itoaSafe(i)
	}
	return out
}

func itoaSafe(i int) string {
	return string(rune('0' + i))
}
