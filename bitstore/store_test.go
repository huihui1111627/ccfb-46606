package bitstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// syncFalse 是测试用的 fsync 开关,避免上千次 fsync 拖慢用例。
func syncFalse() *bool { b := false; return &b }

// syncWaitGroup 只是 sync.WaitGroup 的别名,让用例读起来更短。
type syncWaitGroup = sync.WaitGroup

// binaryPutMagic 写 WAL 魔数(构造残缺帧用)。
func binaryPutMagic(b []byte) {
	binary.LittleEndian.PutUint64(b, walMagic)
}

// openTestStore 在临时目录打开一个小页存储,迫使搬迁尽早发生。
func openTestStore(t *testing.T, pageSize uint32, maxBits uint64) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir, Config{PageSize: pageSize, MaxBits: maxBits, Sync: syncFalse(), MaxCachedPages: 32})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, dir
}

// TestBitOpsPrimitives 先把底层位原语与端序镜像测实。
func TestBitOpsPrimitives(t *testing.T) {
	buf := make([]byte, 8)
	writeFieldBE(buf, 0, 12, 0b101100101110)
	if got := readFieldBE(buf, 0, 12); got != 0b101100101110 {
		t.Fatalf("BE roundtrip got %012b", got)
	}
	if got := readFieldLE(buf, 0, 12); got != mirrorLowBits(0b101100101110, 12) {
		t.Fatalf("LE read != mirror(BE)")
	}
	// 小端写入再用大端读,必须等于镜像值。
	writeFieldLE(buf, 16, 10, 0b110011)
	if got := readFieldBE(buf, 16, 10); got != mirrorLowBits(0b110011, 10) {
		t.Fatalf("BE-after-LE got %010b want %010b", got, mirrorLowBits(0b110011, 10))
	}
	if got := readFieldLE(buf, 16, 10); got != 0b110011 {
		t.Fatalf("LE roundtrip got %b", got)
	}
	// 符号扩展。
	if got := signExtend(0b1111, 4); got != -1 {
		t.Fatalf("sign extend 1111 = %d, want -1", got)
	}
	if got := signExtend(0b0111, 4); got != 7 {
		t.Fatalf("sign extend 0111 = %d, want 7", got)
	}
	minInt64 := uint64(1) << 63
	if got := signExtend(minInt64, 64); got != int64(minInt64) {
		t.Fatalf("sign extend 64-bit failed: %d", got)
	}
}

// TestWidthLimits 验证宽度边界:无符号 63 合法、64 非法;有符号 64 合法。
func TestWidthLimits(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	if _, err := s.Batch("p1", []Op{{Type: OpRead, Width: 64}}); !errors.Is(err, ErrWidth) {
		t.Fatalf("unsigned width 64 should fail, got %v", err)
	}
	if _, err := s.Batch("p1", []Op{{Type: OpRead, Width: 63}}); err != nil {
		t.Fatalf("unsigned width 63 should pass, got %v", err)
	}
	if _, err := s.Batch("p1", []Op{{Type: OpRead, Signed: true, Width: 64}}); err != nil {
		t.Fatalf("signed width 64 should pass, got %v", err)
	}
	if _, err := s.Batch("p1", []Op{{Type: OpRead, Signed: true, Width: 0}}); !errors.Is(err, ErrWidth) {
		t.Fatalf("width 0 should fail, got %v", err)
	}
}

// TestMaxLength 自动补零扩展与超长报错。
func TestMaxLength(t *testing.T) {
	s, _ := openTestStore(t, 256, 64) // 每鸽最多 64 位
	defer s.Close()

	// 偏移超过当前长度:自动扩展,中间补零。
	res, err := s.Batch("p1", []Op{
		{Type: OpWriteBit, Offset: 10, Value: 1},
		{Type: OpReadBit, Offset: 5},
		{Type: OpReadBit, Offset: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Results[1].Bit || !res.Results[2].Bit {
		t.Fatalf("auto extend zero-fill wrong: %+v", res.Results)
	}
	if res.FinalBitLen != 11 {
		t.Fatalf("bitLen = %d want 11", res.FinalBitLen)
	}
	// 超过最大长度:子操作报错,且不破坏已有数据。
	r2, err := s.Batch("p1", []Op{{Type: OpWriteBit, Offset: 64, Value: 1}})
	if err != nil {
		t.Fatalf("max-length violation should be a sub-op error, got batch error: %v", err)
	}
	if !errors.Is(r2.Results[0].Err, ErrMaxLength) {
		t.Fatalf("want sub-op ErrMaxLength, got %v", r2.Results[0].Err)
	}
	bits, bitLen, err := s.GetBitString("p1")
	if err != nil || bitLen != 11 || !getBit(bits, 10) {
		t.Fatalf("data corrupted after max-length error: %d %v", bitLen, err)
	}
}

// TestOverflowPolicies 三种溢出方式,每种都和手工数值核对。
func TestOverflowPolicies(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	// 4 位无符号,初值 15。
	if _, err := s.Batch("p", []Op{{Type: OpWrite, Width: 4, Value: 15}}); err != nil {
		t.Fatal(err)
	}
	// 回绕:15+1 = 0。
	r, err := s.Batch("p", []Op{{Type: OpAdd, Width: 4, Value: 1, Policy: OverflowWrap}})
	if err != nil || r.Results[0].Value != 0 {
		t.Fatalf("wrap add: %+v err=%v", r.Results, err)
	}
	// 饱和:0-1 截到 0。
	r, _ = s.Batch("p", []Op{{Type: OpSub, Width: 4, Value: 1, Policy: OverflowSaturate}})
	if r.Results[0].Value != 0 {
		t.Fatalf("saturate sub: %d", r.Results[0].Value)
	}
	// 跳过:0-1 不执行,值保持 0,返回 ErrOverflow。
	r, _ = s.Batch("p", []Op{{Type: OpSub, Width: 4, Value: 1, Policy: OverflowSkip}})
	if !r.Results[0].Skipped || !errors.Is(r.Results[0].Err, ErrOverflow) || r.Results[0].Value != 0 {
		t.Fatalf("skip sub: %+v", r.Results[0])
	}
	// 跳过后同批后续子操作照常执行。
	r, _ = s.Batch("p", []Op{
		{Type: OpSub, Width: 4, Value: 1, Policy: OverflowSkip},
		{Type: OpAdd, Width: 4, Value: 3, Policy: OverflowWrap},
	})
	if !r.Results[0].Skipped || r.Results[1].Value != 3 {
		t.Fatalf("skip then continue: %+v", r.Results)
	}

	// 有符号 4 位:范围 -8..7。7+1 回绕到 -8。
	if _, err := s.Batch("q", []Op{{Type: OpWrite, Signed: true, Width: 4, Value: EncodeSigned(7)}}); err != nil {
		t.Fatal(err)
	}
	r, _ = s.Batch("q", []Op{{Type: OpAdd, Signed: true, Width: 4, Value: 1, Policy: OverflowWrap}})
	if r.Results[0].SignedValue != -8 {
		t.Fatalf("signed wrap: %d", r.Results[0].SignedValue)
	}
	// 饱和:先写回 7,7+1 越界截到 7。
	_, _ = s.Batch("q", []Op{{Type: OpWrite, Signed: true, Width: 4, Value: EncodeSigned(7)}})
	r, _ = s.Batch("q", []Op{{Type: OpAdd, Signed: true, Width: 4, Value: 1, Policy: OverflowSaturate}})
	if r.Results[0].SignedValue != 7 {
		t.Fatalf("signed saturate: %d", r.Results[0].SignedValue)
	}
	// 饱和下界:写 -8 后 -8-1 越界截到 -8。
	_, _ = s.Batch("q", []Op{{Type: OpWrite, Signed: true, Width: 4, Value: EncodeSigned(-8)}})
	r, _ = s.Batch("q", []Op{{Type: OpSub, Signed: true, Width: 4, Value: 1, Policy: OverflowSaturate}})
	if r.Results[0].SignedValue != -8 {
		t.Fatalf("signed saturate low: %d", r.Results[0].SignedValue)
	}
}

// TestEmptyPigeon 未登记鸽子的读全零、加减先分配。
func TestEmptyPigeon(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	b, err := s.GetBit("ghost", 3)
	if err != nil || b {
		t.Fatalf("missing pigeon bit should read zero: %v %v", b, err)
	}
	r, err := s.Batch("ghost", []Op{{Type: OpRead, Width: 8, Offset: 4}})
	if err != nil || r.Results[0].Value != 0 {
		t.Fatalf("missing pigeon field read: %+v", err)
	}
	// 对缺失鸽子加减:分配刚好够长的位串(字段末端即位串长度)。
	r, err = s.Batch("ghost", []Op{{Type: OpAdd, Width: 8, Offset: 4, Value: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Allocated || r.FinalBitLen != 12 {
		t.Fatalf("missing pigeon alloc: allocated=%v bitLen=%d", r.Allocated, r.FinalBitLen)
	}
	bits, bitLen, _ := s.GetBitString("ghost")
	if bitLen != 12 || readFieldBE(bits, 4, 8) != 5 {
		t.Fatalf("missing pigeon payload wrong: bitLen=%d", bitLen)
	}
	// 读位段一部分超出当前长度:超出部分按零。
	// 大端读 16 位:值 5 位于字段高 8 位,低 8 位补零 -> 5<<8。
	r, _ = s.Batch("ghost", []Op{{Type: OpRead, Width: 16, Offset: 4}})
	if r.Results[0].Value != 5<<8 {
		t.Fatalf("BE partial overread: %d want %d", r.Results[0].Value, 5<<8)
	}
	// 小端读同一区间:字段低 8 位的物理模式是大端写入的 00000101,
	// 按小端解释正好是位镜像 10100000 = 160,验证两种位序各自的定义。
	r, _ = s.Batch("ghost", []Op{{Type: OpRead, Width: 16, Offset: 4, Endian: LittleEndian}})
	if r.Results[0].Value != 160 {
		t.Fatalf("LE partial overread: %d want 160", r.Results[0].Value)
	}
}

// TestEndianIdentity 同一段位用两种位序写读,数值都符合各自定义。
func TestEndianIdentity(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	// 小端写 0xBEEF(16 位),大端读出必须是位镜像。
	const v = uint64(0xBEEF)
	if _, err := s.Batch("e", []Op{{Type: OpWrite, Width: 16, Endian: LittleEndian, Value: v}}); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Batch("e", []Op{
		{Type: OpRead, Width: 16, Endian: LittleEndian},
		{Type: OpRead, Width: 16, Endian: BigEndian},
	})
	if r.Results[0].Value != v {
		t.Fatalf("LE readback = %x", r.Results[0].Value)
	}
	if r.Results[1].Value != mirrorLowBits(v, 16) {
		t.Fatalf("BE read = %x want %x", r.Results[1].Value, mirrorLowBits(v, 16))
	}
	// 跨字节边界:3 位宽、偏移 7,两种端序各自往返。
	for _, e := range []Endian{BigEndian, LittleEndian} {
		if _, err := s.Batch("e2", []Op{{Type: OpWrite, Width: 3, Offset: 7, Endian: e, Value: 0b101}}); err != nil {
			t.Fatal(err)
		}
		r, _ := s.Batch("e2", []Op{{Type: OpRead, Width: 3, Offset: 7, Endian: e}})
		if r.Results[0].Value != 0b101 {
			t.Fatalf("endian %v cross-byte roundtrip = %b", e, r.Results[0].Value)
		}
	}
}

// TestFieldWidthOffset 偏移按字段宽度倍数给出。
func TestFieldWidthOffset(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	// 第 3 个 8 位字段:偏移 3*8=24。
	if _, err := s.Batch("p", []Op{{Type: OpWrite, Width: 8, Offset: 3, OffsetUnit: OffsetFieldWidth, Value: 77}}); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Batch("p", []Op{{Type: OpRead, Width: 8, Offset: 24}})
	if r.Results[0].Value != 77 {
		t.Fatalf("field-width offset = %d", r.Results[0].Value)
	}
}

// TestFindRules 首零首一、范围、负数、两种无结尾规则。
func TestFindRules(t *testing.T) {
	s, _ := openTestStore(t, 4096, 1<<20)
	defer s.Close()

	// 位串: 1111 0000 (位 0..3 = 1, 位 4..7 = 0)
	for i := uint64(0); i < 4; i++ {
		if _, err := s.Batch("p", []Op{{Type: OpWriteBit, Offset: i, Value: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	// 第一个零在 4。
	r, err := s.FindFirst("p", false, FindRange{Start: 0})
	if err != nil || !r.Found || r.Position != 4 || !r.RanOffEnd {
		t.Fatalf("first zero: %+v err=%v", r, err)
	}
	// 第一个一在 0。
	r, _ = s.FindFirst("p", true, FindRange{Start: 0})
	if !r.Found || r.Position != 0 {
		t.Fatalf("first one: %+v", r)
	}
	// 限定结尾(开区间 [2,4)):区间内没有零;给了结尾 -> 找不到。
	end := int64(4)
	r, _ = s.FindFirst("p", false, FindRange{Start: 2, End: &end})
	if r.Found || r.RanOffEnd {
		t.Fatalf("bounded no-zero should be not-found: %+v", r)
	}
	// 不给结尾且全 1 的鸽子:零落在紧接末尾的补零位。
	for i := uint64(0); i < 6; i++ {
		_, _ = s.Batch("ones", []Op{{Type: OpWriteBit, Offset: i, Value: 1}})
	}
	r, _ = s.FindFirst("ones", false, FindRange{Start: 0})
	if !r.Found || r.Position != 6 || !r.RanOffEnd {
		t.Fatalf("all-ones implicit zero: %+v", r)
	}
	// 找一不给结尾找不到:起点在位长之内、区间只剩零位,返回 not-found。
	r, err = s.FindFirst("p", true, FindRange{Start: 4})
	if err != nil {
		t.Fatalf("find one from bit 4: %v", err)
	}
	if r.Found {
		t.Fatalf("one beyond range should not find: %+v", r)
	}
	// 起点超出位长:报 ErrRange。
	if _, err := s.FindFirst("p", true, FindRange{Start: 5}); !errors.Is(err, ErrRange) {
		t.Fatalf("start beyond bitLen should be ErrRange, got %v", err)
	}
	// 负数范围:从末尾往前数。-4 即位 4。
	r, _ = s.FindFirst("p", false, FindRange{Start: -4})
	if !r.Found || r.Position != 4 {
		t.Fatalf("negative start: %+v", r)
	}
	// 字节单位:起始字节 0 = 位 0,第一个零仍在 4。
	r, err = s.FindFirst("p", false, FindRange{Start: 0, UnitByte: true})
	if err != nil || !r.Found || r.Position != 4 {
		t.Fatalf("byte unit start: %+v err=%v", r, err)
	}
	// 字节单位 + 负数:造一个 16 位的位串,-1 字节 = 位 8,从那里找第一个一。
	for i := uint64(0); i < 16; i++ {
		_, _ = s.Batch("wide", []Op{{Type: OpWriteBit, Offset: i, Value: 1}})
	}
	r, err = s.FindFirst("wide", true, FindRange{Start: -1, UnitByte: true})
	if err != nil || !r.Found || r.Position != 8 {
		t.Fatalf("byte unit negative start: %+v err=%v", r, err)
	}
	// 字节单位起点越过位长:同样报 ErrRange。
	if _, err := s.FindFirst("p", false, FindRange{Start: 1, UnitByte: true}); !errors.Is(err, ErrRange) {
		t.Fatalf("byte start beyond bitLen should be ErrRange, got %v", err)
	}
	// 负数过头报错。
	_, err = s.FindFirst("p", false, FindRange{Start: -9})
	if !errors.Is(err, ErrRange) {
		t.Fatalf("negative overrun should be ErrRange: %v", err)
	}
	// 不存在的鸽子:找零立即在位置 0 命中补零。
	r, err = s.FindFirst("ghost", false, FindRange{Start: 0})
	if err != nil || !r.Found || r.Position != 0 || !r.RanOffEnd {
		t.Fatalf("empty pigeon find zero: %+v err=%v", r, err)
	}
}

// TestPageMove 位串变长放不下当前页时搬迁,且数据不丢、旧页可回收。
func TestPageMove(t *testing.T) {
	// 256 字节的小页(净容量 240B)。
	s, _ := openTestStore(t, 256, 1750)
	defer s.Close()

	key := "racer-001"
	// 先写目标记录(此时它在页 1),再写若干占位记录把页 1 尾部空间吃掉,
	// 这样目标记录下一次变长时无法"页尾就地扩展",只能跨页搬迁。
	if _, err := s.Batch(key, []Op{{Type: OpWriteBit, Offset: 7, Value: 1}}); err != nil {
		t.Fatal(err)
	}
	// 每个占位记录约 26 字节(160 位),放 7 个即可占满页 1 剩余空间。
	for i := 0; i < 7; i++ {
		occ := fmt.Sprintf("occ-%d", i)
		_, err := s.Batch(occ, []Op{{Type: OpWriteBit, Offset: 159, Value: 1}})
		if err != nil {
			t.Fatalf("occupant %d: %v", i, err)
		}
	}

	moves := 0
	var lastPage uint32
	// 逐步把位串从 8 位长到 ~1600 位,页 1 无尾部空间,每次超限都触发搬迁。
	for bits := uint64(45); bits <= 1600; bits += 37 {
		r, err := s.Batch(key, []Op{{Type: OpWriteBit, Offset: bits - 1, Value: 1}})
		if err != nil {
			t.Fatalf("grow to %d: %v", bits, err)
		}
		if r.MovedFromPage != 0 && r.MovedToPage != lastPage {
			moves++
			lastPage = r.MovedToPage
		}
	}
	if moves == 0 {
		t.Fatal("expected at least one page move")
	}

	// 数据完整性:所有写过的位都还在。
	payload, bitLen, err := s.GetBitString(key)
	if err != nil {
		t.Fatal(err)
	}
	for bits := uint64(45); bits <= 1600; bits += 37 {
		if !getBit(payload, bits-1) {
			t.Fatalf("bit %d lost after page moves", bits-1)
		}
	}
	if bitLen != 1599 {
		t.Fatalf("bitLen = %d want 1599", bitLen)
	}
	// 页面统计自洽:占位记录 + 目标记录都存活,搬迁留下墓碑。
	pages, err := s.Pages()
	if err != nil {
		t.Fatal(err)
	}
	totalLive, totalDead := 0, 0
	for _, p := range pages {
		totalLive += p.LiveRecords
		totalDead += p.DeadRecords
		if p.Free && p.LiveRecords != 0 {
			t.Fatalf("free page %d still has live records", p.ID)
		}
	}
	if totalLive != 8 { // 7 个占位 + 1 个目标
		t.Fatalf("live records = %d want 8", totalLive)
	}
	if totalDead == 0 {
		t.Fatal("expected tombstones from moves")
	}
}

// TestWALReplay 写入后重开存储,数据必须完整;并手工构造崩溃残留日志验证重放。
func TestWALReplay(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Config{PageSize: 512, Sync: syncFalse()})
	if err != nil {
		t.Fatal(err)
	}
	for k := 0; k < 50; k++ {
		key := fmt.Sprintf("p-%03d", k)
		_, err := s.Batch(key, []Op{
			{Type: OpWrite, Width: 13, Value: uint64(k * 7)},
			{Type: OpAdd, Width: 13, Value: 1, Policy: OverflowWrap},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir, Config{PageSize: 512, Sync: syncFalse()})
	if err != nil {
		t.Fatal(err)
	}
	for k := 0; k < 50; k++ {
		r, err := s2.Batch(fmt.Sprintf("p-%03d", k), []Op{{Type: OpRead, Width: 13}})
		if err != nil {
			t.Fatal(err)
		}
		if want := uint64(k*7 + 1); r.Results[0].Value != want {
			t.Fatalf("after reopen p-%03d = %d want %d", k, r.Results[0].Value, want)
		}
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	// 手工追加一帧合法 WAL 再追加半帧垃圾:重放应落实好帧、截掉坏帧。
	s3, err := Open(dir, Config{PageSize: 512, Sync: syncFalse()})
	if err != nil {
		t.Fatal(err)
	}
	page, err := s3.getPage(1)
	if err != nil {
		t.Fatal(err)
	}
	setPageUsed(page, pageUsed(page)) // 内容不变,仅为产生一帧
	if err := s3.appendWAL(1, page); err != nil {
		t.Fatal(err)
	}
	// 半帧:只有魔数,缺其余内容。
	var hdr [walHdrSize]byte
	binaryPutMagic(hdr[:])
	f, err := os.OpenFile(filepath.Join(dir, walFileName), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := s3.Close(); err != nil {
		t.Fatal(err)
	}
	s4, err := Open(dir, Config{PageSize: 512, Sync: syncFalse()})
	if err != nil {
		t.Fatalf("reopen with torn WAL frame: %v", err)
	}
	r, err := s4.Batch("p-000", []Op{{Type: OpRead, Width: 13}})
	if err != nil || r.Results[0].Value != 1 {
		t.Fatalf("data after torn WAL: %+v err=%v", r, err)
	}
	_ = s4.Close()
}

// TestConcurrent 多 goroutine 同时打同一批鸽子,最终结果必须与串行参照一致。
func TestConcurrent(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<16)
	defer s.Close()

	const goroutines = 16
	const perG = 200
	var wg syncWaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < perG; i++ {
				key := fmt.Sprintf("p-%02d", rng.Intn(12))
				_, _ = s.Batch(key, []Op{
					{Type: OpAdd, Width: 10, Value: 1, Policy: OverflowWrap},
				})
			}
		}(int64(g + 1))
	}
	wg.Wait()

	total := uint64(0)
	for k := 0; k < 12; k++ {
		r, err := s.Batch(fmt.Sprintf("p-%02d", k), []Op{{Type: OpRead, Width: 10}})
		if err != nil {
			t.Fatal(err)
		}
		total += r.Results[0].Value
	}
	if total != goroutines*perG {
		t.Fatalf("concurrent adds lost: total=%d want=%d", total, goroutines*perG)
	}
}
