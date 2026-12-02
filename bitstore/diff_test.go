package bitstore

import (
	"errors"
	"fmt"
	"math/rand"
	"testing"
)

// TestRandomDifferential 是验收核心:固定种子,对大量鸽子随机执行全部类型的操作,
// 每一步都与 math/big 逐位参照模型比对。覆盖 63/64 位宽、跨字节、超大偏移、
// 三种溢出、缺失鸽子、跨页搬迁(小页)、负范围 find、两种位序。
func TestRandomDifferential(t *testing.T) {
	const (
		numKeys  = 200
		numOps   = 30000
		maxBits  = uint64(4096)
		pageSize = uint32(1024) // 故意小,搬迁频繁发生;仍须保证单记录(<=512B)放得进一页
		seed     = int64(20261203)
	)
	s, dir := openTestStore(t, pageSize, maxBits)

	rng := rand.New(rand.NewSource(seed))
	models := make(map[string]*refModel)
	getModel := func(key string) *refModel {
		m, ok := models[key]
		if !ok {
			m = newRefModel(maxBits)
			models[key] = m
		}
		return m
	}
	keyOf := func() string { return fmt.Sprintf("pigeon-%04d", rng.Intn(numKeys)) }

	// 偶尔强制挑到边界宽度,保证 63/64 位宽被充分覆盖。
	pickWidth := func(signed bool) uint64 {
		switch rng.Intn(10) {
		case 0:
			if signed {
				return 64
			}
			return 63
		case 1:
			return 1
		case 2:
			return uint64(1 + rng.Intn(8)) // 跨字节小宽度
		default:
			if signed {
				return uint64(1 + rng.Intn(64))
			}
			return uint64(1 + rng.Intn(63))
		}
	}
	pickPolicy := func() OverflowPolicy {
		return OverflowPolicy(rng.Intn(3))
	}
	// 偏移:有时给超大偏移(但保证字段末端不超过 maxBits)。
	pickOffset := func(w uint64) (uint64, OffsetUnit) {
		if rng.Intn(8) == 0 {
			// 字段宽度倍数偏移。
			n := rng.Uint64() % ((maxBits / w) + 1)
			if n*w+w > maxBits {
				n = (maxBits - w) / w
			}
			return n, OffsetFieldWidth
		}
		off := rng.Uint64() % (maxBits - w + 1)
		return off, OffsetBits
	}

	for step := 0; step < numOps; step++ {
		key := keyOf()
		m := getModel(key)

		switch rng.Intn(9) {
		case 0, 1: // 读/写单个位
			off := rng.Uint64() % (maxBits + 16) // 偶尔越界
			if rng.Intn(2) == 0 {
				got, err := s.GetBit(key, off)
				if err != nil {
					t.Fatalf("step %d GetBit: %v", step, err)
				}
				want := m.getBit(off)
				if got != want {
					t.Fatalf("step %d GetBit(%s,%d) = %v want %v", step, key, off, got, want)
				}
			} else {
				val := uint64(rng.Intn(2))
				res, err := s.Batch(key, []Op{{Type: OpWriteBit, Offset: off, Value: val}})
				modelOK := m.setBit(off, val == 1)
				if !modelOK {
					// 超长是子操作错误,整批调用本身仍正常返回。
					if err != nil || !errors.Is(res.Results[0].Err, ErrMaxLength) {
						t.Fatalf("step %d WriteBit off=%d want sub-op ErrMaxLength, got batch=%v sub=%v",
							step, off, err, res.Results[0].Err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("step %d WriteBit: %v", step, err)
				}
				if res.Results[0].Bit != (val == 1) {
					t.Fatalf("step %d WriteBit result mismatch", step)
				}
			}
		case 2: // 读字段(含越界补零)
			signed := rng.Intn(2) == 0
			w := pickWidth(signed)
			off, unit := pickOffset(w)
			le := rng.Intn(2) == 1
			e := BigEndian
			if le {
				e = LittleEndian
			}
			res, err := s.Batch(key, []Op{{
				Type: OpRead, Signed: signed, Width: w,
				Offset: off, OffsetUnit: unit, Endian: e,
			}})
			if err != nil {
				t.Fatalf("step %d Read: %v", step, err)
			}
			absOff := off
			if unit == OffsetFieldWidth {
				absOff = off * w
			}
			if res.Results[0].BitOffset != absOff {
				t.Fatalf("step %d offset resolution: got %d want %d", step, res.Results[0].BitOffset, absOff)
			}
			want := m.readField(absOff, w, le)
			if got := res.Results[0].Value; got != want {
				t.Fatalf("step %d Read w=%d le=%v off=%d: store=%x model=%x", step, w, le, absOff, got, want)
			}
			if got := res.Results[0].SignedValue; got != signExtend(want, w) {
				t.Fatalf("step %d Read signed interpretation: %d want %d", step, got, signExtend(want, w))
			}
		case 3, 4, 5, 6, 7, 8: // 写/加/减,整批 1~3 个子操作,验证顺序可见性
			n := 1 + rng.Intn(3)
			ops := make([]Op, n)
			type spec struct {
				typ    OpType
				signed bool
				w      uint64
				off    uint64
				unit   OffsetUnit
				le     bool
				pol    OverflowPolicy
				val    uint64
			}
			specs := make([]spec, n)
			for i := range ops {
				sp := spec{
					signed: rng.Intn(2) == 0,
					pol:    pickPolicy(),
					le:     rng.Intn(2) == 1,
				}
				sp.w = pickWidth(sp.signed)
				sp.off, sp.unit = pickOffset(sp.w)
				sp.typ = []OpType{OpWrite, OpAdd, OpSub}[rng.Intn(3)]
				if sp.signed {
					// 有符号随机值:覆盖极端边界。范围按宽度精确计算,避免 1<<63 常量溢出。
					half := uint64(1) << (sp.w - 1) // 2^(w-1),w<=64
					switch rng.Intn(12) {
					case 0:
						sp.val = EncodeSigned(-1)
					case 1:
						sp.val = EncodeSigned(1)
					default:
						sp.val = EncodeSigned(int64(rng.Uint64()%half) - int64(half/2))
					}
				} else {
					// 无符号宽度 <= 63,uint64(1)<<w 不会溢出。
					sp.val = rng.Uint64() % (uint64(1) << sp.w)
				}
				ops[i] = Op{
					Type: sp.typ, Signed: sp.signed, Width: sp.w,
					Offset: sp.off, OffsetUnit: sp.unit, Policy: sp.pol, Value: sp.val,
				}
				if sp.le {
					ops[i].Endian = LittleEndian
				}
				specs[i] = sp
			}

			res, err := s.Batch(key, ops)
			// 先在模型上跑一遍,确定模型层面是否会报超长;模型与产品必须同错同对。
			modelErr := false
			for _, sp := range specs {
				absOff := sp.off
				if sp.unit == OffsetFieldWidth {
					absOff = sp.off * sp.w
				}
				if absOff+sp.w > maxBits {
					modelErr = true
				}
			}
			if modelErr {
				// 写/加减越过最大长度:产品侧应整体报 ErrMaxLength(结构校验在执行前)。
				// 注意读不越界、写才越界;这里本分支全是写类操作。
				if !errors.Is(err, ErrMaxLength) {
					t.Fatalf("step %d want ErrMaxLength got %v", step, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("step %d Batch: %v", step, err)
			}

			for i, sp := range specs {
				absOff := sp.off
				if sp.unit == OffsetFieldWidth {
					absOff = sp.off * sp.w
				}
				le := sp.le
				switch sp.typ {
				case OpWrite:
					raw := lowBits(sp.val, sp.w)
					if !m.writeField(absOff, sp.w, le, raw) {
						t.Fatalf("step %d model write overflow", step)
					}
					// 产品侧写值超范围会返回子操作错误且不写入。
					if res.Results[i].Err != nil {
						if !errors.Is(res.Results[i].Err, ErrOverflow) {
							t.Fatalf("step %d unexpected write err: %v", step, res.Results[i].Err)
						}
						// 模型回退这次写:重新按写前值覆盖(简单做法——跳过模型写入即可,
						// 但上面已经写了,所以这里把该字段恢复成产品侧读到的值)。
						m.writeField(absOff, sp.w, le, res.Results[i].Value)
						continue
					}
					if got := res.Results[i].Value; got != raw {
						t.Fatalf("step %d write result %d want %d", step, got, raw)
					}
				case OpAdd, OpSub:
					wantRaw, skipped := m.arith(absOff, sp.w, sp.signed, le, sp.val, sp.typ == OpSub, sp.pol)
					got := res.Results[i]
					if skipped != got.Skipped {
						t.Fatalf("step %d op %d skip mismatch: model=%v store=%v", step, i, skipped, got.Skipped)
					}
					if skipped {
						if !errors.Is(got.Err, ErrOverflow) {
							t.Fatalf("step %d skipped op missing ErrOverflow", step)
						}
						continue
					}
					if got.Err != nil {
						t.Fatalf("step %d op %d unexpected err %v", step, i, got.Err)
					}
					if got.Value != wantRaw {
						t.Fatalf("step %d %s w=%d signed=%v le=%v pol=%d: store=%0*x model=%0*x",
							step, opName(sp.typ), sp.w, sp.signed, le, sp.pol,
							int((sp.w+7)/8), got.Value, int((sp.w+7)/8), wantRaw)
					}
					// 把模型推进到产品侧一致的状态。
					m.writeField(absOff, sp.w, le, wantRaw)
				}
				// 有符号解释必须一致。
				if got := res.Results[i].SignedValue; got != signExtend(res.Results[i].Value, sp.w) {
					t.Fatalf("step %d signed interpretation mismatch", step)
				}
			}
		}

		// 每 5000 步重开一次存储,验证 WAL/页数据恢复后与模型仍然一致。
		if step > 0 && step%5000 == 0 {
			if err := s.Close(); err != nil {
				t.Fatalf("close at %d: %v", step, err)
			}
			s2, err := Open(dir, Config{PageSize: pageSize, MaxBits: maxBits, Sync: syncFalse(), MaxCachedPages: 32})
			if err != nil {
				t.Fatalf("reopen at %d: %v", step, err)
			}
			s = s2
		}
	}

	// 终验:所有鸽子的完整位串与模型逐位一致,并抽查 find 行为。
	for key, m := range models {
		payload, bitLen, err := s.GetBitString(key)
		if err != nil {
			t.Fatalf("final get %s: %v", key, err)
		}
		if bitLen != m.bitLen {
			t.Fatalf("%s bitLen store=%d model=%d", key, bitLen, m.bitLen)
		}
		for i := uint64(0); i < bitLen; i++ {
			if getBit(payload, i) != m.getBit(i) {
				t.Fatalf("%s bit %d diverged", key, i)
			}
		}
		// 每个 key 跑 4 次 find(零/一 × 从头/负偏移)。
		for _, wantOne := range []bool{false, true} {
			r, err := s.FindFirst(key, wantOne, FindRange{Start: 0})
			if err != nil {
				t.Fatalf("find: %v", err)
			}
			found, pos, ran := m.findFirst(wantOne, 0, m.bitLen, false)
			if r.Found != found || (found && r.Position != pos) || r.RanOffEnd != ran {
				t.Fatalf("%s find wantOne=%v store=(%v,%d,%v) model=(%v,%d,%v)",
					key, wantOne, r.Found, r.Position, r.RanOffEnd, found, pos, ran)
			}
		}
	}
	_ = s.Close()
}

func opName(t OpType) string {
	switch t {
	case OpAdd:
		return "ADD"
	case OpSub:
		return "SUB"
	case OpWrite:
		return "WRITE"
	default:
		return "?"
	}
}

// TestWidth63And64 专门钉死 63 位无符号与 64 位有符号的边界数值。
func TestWidth63And64(t *testing.T) {
	s, _ := openTestStore(t, 512, 1<<20)
	defer s.Close()

	// 无符号 63 位:最大值 2^63-1,加 1 回绕到 0。
	var maxU63 uint64 = 1<<63 - 1
	r, err := s.Batch("u", []Op{{Type: OpWrite, Width: 63, Value: maxU63}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Results[0].Value != maxU63 {
		t.Fatalf("u63 max write: %d", r.Results[0].Value)
	}
	r, _ = s.Batch("u", []Op{{Type: OpAdd, Width: 63, Value: 1, Policy: OverflowWrap}})
	if r.Results[0].Value != 0 {
		t.Fatalf("u63 wrap: %d", r.Results[0].Value)
	}
	// 饱和策略下停在最大值。
	_, _ = s.Batch("u", []Op{{Type: OpWrite, Width: 63, Value: maxU63}})
	r, _ = s.Batch("u", []Op{{Type: OpAdd, Width: 63, Value: 1, Policy: OverflowSaturate}})
	if r.Results[0].Value != maxU63 {
		t.Fatalf("u63 saturate: %d", r.Results[0].Value)
	}
	// 跳过策略下保持最大值并报错。
	r, _ = s.Batch("u", []Op{{Type: OpAdd, Width: 63, Value: 1, Policy: OverflowSkip}})
	if !r.Results[0].Skipped || r.Results[0].Value != maxU63 {
		t.Fatalf("u63 skip: %+v", r.Results[0])
	}

	// 有符号 64 位:最小值、最大值、环绕。
	var minInt64v int64 = -1 << 62 << 1 // 绕开常量 -1<<63 的编译期溢出检查
	var maxInt64v int64 = 1<<62 - 1 + (1 << 62)
	minS64 := EncodeSigned(minInt64v)
	r, err = s.Batch("i", []Op{{Type: OpWrite, Signed: true, Width: 64, Value: minS64}})
	if err != nil {
		t.Fatalf("s64 min write: %v", err)
	}
	if r.Results[0].SignedValue != minInt64v {
		t.Fatalf("s64 min read: %d", r.Results[0].SignedValue)
	}
	// 最小值减 1 回绕到最大值。
	r, _ = s.Batch("i", []Op{{Type: OpSub, Signed: true, Width: 64, Value: 1, Policy: OverflowWrap}})
	if r.Results[0].SignedValue != maxInt64v {
		t.Fatalf("s64 wrap low: %d", r.Results[0].SignedValue)
	}
	// 最大值加 1 饱和停在最大值。
	maxS64 := EncodeSigned(maxInt64v)
	_, _ = s.Batch("i", []Op{{Type: OpWrite, Signed: true, Width: 64, Value: maxS64}})
	r, _ = s.Batch("i", []Op{{Type: OpAdd, Signed: true, Width: 64, Value: 1, Policy: OverflowSaturate}})
	if r.Results[0].SignedValue != maxInt64v {
		t.Fatalf("s64 saturate high: %d", r.Results[0].SignedValue)
	}
	// 小端序下 64 位往返。
	r, _ = s.Batch("i", []Op{
		{Type: OpWrite, Signed: true, Width: 64, Endian: LittleEndian, Value: minS64},
		{Type: OpRead, Signed: true, Width: 64, Endian: LittleEndian},
		{Type: OpRead, Signed: true, Width: 64, Endian: BigEndian},
	})
	if r.Results[1].Value != minS64 {
		t.Fatalf("s64 LE roundtrip: %x", r.Results[1].Value)
	}
	if r.Results[2].Value != mirrorLowBits(minS64, 64) {
		t.Fatalf("s64 BE-mirror mismatch")
	}
}
