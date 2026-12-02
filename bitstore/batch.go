package bitstore

import (
	"fmt"
	"math/big"
)

// 一次批次的完整生命周期:
//  1. 整批参数预校验(键、宽度、枚举、偏移),任何结构性错误整批不执行。
//  2. 上键级条带锁(同键串行),从索引定位记录,复制位串到本地缓冲。
//  3. 在本地缓冲上按顺序执行子操作;读缺失鸽子按全零,加减缺失鸽子先分配。
//     溢出 Skip 的子操作只影响自己,后续子操作继续。
//  4. 若位串发生变化:原地能放下就原地写;放不下就墓碑旧记录、找/分新页安置;
//     整页因此清空则回收进空闲链。先写 WAL 再改数据页。
//  5. 更新索引与统计,返回逐子操作结果。

// validateOp 在不触碰数据的前提下校验单个子操作的结构合法性。
func validateOp(op Op) error {
	switch op.Type {
	case OpReadBit, OpWriteBit:
		if op.OffsetUnit != OffsetBits {
			return fmt.Errorf("%w: bit ops only support bit offsets", ErrOffset)
		}
		return nil
	case OpRead, OpWrite, OpAdd, OpSub:
		if !op.OffsetUnit.valid() {
			return fmt.Errorf("%w: bad offset unit", ErrOffset)
		}
		if !op.Endian.valid() {
			return fmt.Errorf("%w: bad endian", ErrPolicy)
		}
		if op.Type == OpAdd || op.Type == OpSub {
			if !op.Policy.valid() {
				return fmt.Errorf("%w: bad overflow policy", ErrPolicy)
			}
		}
		if op.Signed {
			if op.Width < 1 || op.Width > 64 {
				return fmt.Errorf("%w: signed width must be in 1..64, got %d", ErrWidth, op.Width)
			}
		} else {
			if op.Width < 1 || op.Width > 63 {
				return fmt.Errorf("%w: unsigned width must be in 1..63, got %d", ErrWidth, op.Width)
			}
		}
		return nil
	default:
		return fmt.Errorf("bitstore: unknown op type %d", op.Type)
	}
}

// absOffset 把偏移按计量单位换算成绝对位偏移。
func absOffset(op Op) (uint64, error) {
	switch op.OffsetUnit {
	case OffsetBits:
		return op.Offset, nil
	case OffsetFieldWidth:
		// 给定值是字段宽度的倍数:第 N 个同宽字段起始于 N*Width。
		return op.Offset * op.Width, nil
	default:
		return 0, fmt.Errorf("%w: bad offset unit", ErrOffset)
	}
}

// localState 是批次执行期间一只鸽子的本地工作副本。
type localState struct {
	key     string
	bits    []byte // 本地位串缓冲(可能比原记录长)
	bitLen  uint64 // 当前有效位长
	existed bool   // 批次开始时是否已有记录
	origin  loc    // 原记录位置
	dirty   bool   // 是否发生过写
	touched []BitRange
	maxBits uint64
}

// ensureLength 把位串扩展到至少 needBits 位,新补的位保证为零。
func (st *localState) ensureLength(needBits uint64) error {
	if needBits > st.maxBits {
		return fmt.Errorf("%w: need %d bits, max is %d", ErrMaxLength, needBits, st.maxBits)
	}
	needBytes := bitLenBytes(needBits)
	if needBytes > len(st.bits) {
		grown := make([]byte, needBytes)
		copy(grown, st.bits) // 旧内容保留,新增字节天然为零
		st.bits = grown
	}
	if needBits > st.bitLen {
		st.bitLen = needBits
		st.dirty = true
	}
	return nil
}

// bitAt 带越界补零语义的读位:超出当前位长一律读作 0。
func (st *localState) bitAt(off uint64) bool {
	if off >= st.bitLen {
		return false
	}
	return getBit(st.bits, off)
}

// readField 读字段,越界部分按零参与拼接。
func (st *localState) readField(off, w uint64, e Endian) uint64 {
	if off+w <= st.bitLen {
		if e == LittleEndian {
			return readFieldLE(st.bits, off, w)
		}
		return readFieldBE(st.bits, off, w)
	}
	// 慢路径:逐位读,越界位取零。
	var v uint64
	for i := uint64(0); i < w; i++ {
		b := uint64(0)
		if st.bitAt(off + i) {
			b = 1
		}
		if e == LittleEndian {
			// 第 off+i 位对应数值的第 i 位(LSB 起算)。
			v |= b << i
		} else {
			v |= b << (w - 1 - i)
		}
	}
	return v
}

// writeField 写字段,必要时自动补零扩展;返回是否实际改变了数据。
func (st *localState) writeField(off, w uint64, e Endian, v uint64) error {
	if err := st.ensureLength(off + w); err != nil {
		return err
	}
	if e == LittleEndian {
		writeFieldLE(st.bits, off, w, v)
	} else {
		writeFieldBE(st.bits, off, w, v)
	}
	st.dirty = true
	return nil
}

func (st *localState) addTouch(r BitRange) {
	st.touched = append(st.touched, r)
}

// Batch 在一次调用里顺序执行多个子操作。
func (s *Store) Batch(key string, ops []Op) (*BatchResult, error) {
	if len(key) == 0 || len(key) > maxKeyLen {
		return nil, fmt.Errorf("%w: key length must be 1..%d", ErrKey, maxKeyLen)
	}
	if len(ops) == 0 {
		return &BatchResult{Results: nil}, nil
	}
	for i, op := range ops {
		if err := validateOp(op); err != nil {
			return nil, fmt.Errorf("op[%d]: %w", i, err)
		}
	}

	lock := stripeLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	origin, existed := s.index[key]
	s.mu.Unlock()

	st := &localState{key: key, maxBits: s.maxBits, existed: existed, origin: origin}
	if existed {
		payload, bitLen, err := s.readRecordPayload(key, origin)
		if err != nil {
			return nil, err
		}
		st.bits = append([]byte(nil), payload...)
		st.bitLen = bitLen
	}

	res := &BatchResult{Results: make([]OpResult, len(ops)), Allocated: !existed}

	for i, op := range ops {
		r := &res.Results[i]
		absOff, err := absOffset(op)
		if err != nil {
			r.Err = err
			continue
		}
		switch op.Type {
		case OpReadBit:
			r.BitOffset = absOff
			r.BitWidth = 1
			b := st.bitAt(absOff)
			r.Bit = b
			if b {
				r.Value = 1
			}
			st.addTouch(BitRange{Start: absOff, Width: 1})
		case OpWriteBit:
			r.BitOffset = absOff
			r.BitWidth = 1
			if err := st.ensureLength(absOff + 1); err != nil {
				r.Err = err
				continue
			}
			b := op.Value&1 == 1
			setBit(st.bits, absOff, b)
			st.dirty = true
			r.Bit = b
			r.Value = op.Value & 1
			st.addTouch(BitRange{Start: absOff, Width: 1})
		case OpRead:
			r.BitOffset = absOff
			r.BitWidth = op.Width
			raw := st.readField(absOff, op.Width, op.Endian)
			r.Value = raw
			r.SignedValue = signExtend(raw, op.Width)
			st.addTouch(BitRange{Start: absOff, Width: op.Width})
		case OpWrite:
			r.BitOffset = absOff
			r.BitWidth = op.Width
			// 无符号:值不得超出宽度表达范围;有符号:按补码宽度校验。
			if err := checkWriteRange(op, op.Value); err != nil {
				r.Err = err
				continue
			}
			raw := lowBits(op.Value, op.Width)
			if err := st.writeField(absOff, op.Width, op.Endian, raw); err != nil {
				r.Err = err
				continue
			}
			r.Value = raw
			r.SignedValue = signExtend(raw, op.Width)
			st.addTouch(BitRange{Start: absOff, Width: op.Width})
		case OpAdd, OpSub:
			r.BitOffset = absOff
			r.BitWidth = op.Width
			// 加减缺失鸽子:先分配"刚好够长"的位串(覆盖整个字段即可)。
			if !st.existed && st.bitLen == 0 {
				if err := st.ensureLength(absOff + op.Width); err != nil {
					r.Err = err
					continue
				}
			} else if absOff+op.Width > st.maxBits {
				r.Err = fmt.Errorf("%w: field end %d exceeds max %d", ErrMaxLength, absOff+op.Width, st.maxBits)
				continue
			}
			cur := st.readField(absOff, op.Width, op.Endian)
			var ar arithResult
			if op.Signed {
				if op.Type == OpAdd {
					ar = signedAdd(cur, op.Value, op.Width, op.Policy)
				} else {
					ar = signedSub(cur, op.Value, op.Width, op.Policy)
				}
			} else {
				if op.Type == OpAdd {
					ar = unsignedAdd(cur, op.Value, op.Width, op.Policy)
				} else {
					ar = unsignedSub(cur, op.Value, op.Width, op.Policy)
				}
			}
			if ar.skipped {
				r.Skipped = true
				r.Err = ErrOverflow
				r.Value = cur
				r.SignedValue = signExtend(cur, op.Width)
				st.addTouch(BitRange{Start: absOff, Width: op.Width})
				continue
			}
			if err := st.writeField(absOff, op.Width, op.Endian, ar.raw); err != nil {
				r.Err = err
				continue
			}
			r.Value = ar.raw
			r.SignedValue = signExtend(ar.raw, op.Width)
			st.addTouch(BitRange{Start: absOff, Width: op.Width})
		}
	}

	res.Touched = mergeTouches(st.touched)
	res.FinalBitLen = st.bitLen

	if !st.dirty {
		// 纯读批次:零磁盘 IO。
		return res, nil
	}
	if err := s.persist(key, st, res); err != nil {
		return nil, err
	}
	return res, nil
}

// checkWriteRange 校验写值能否被字段宽度容纳。
func checkWriteRange(op Op, v uint64) error {
	if op.Signed {
		sv := signExtend(v, op.Width)
		lo, hi := signedBounds(op.Width)
		bv := big.NewInt(sv)
		if bv.Cmp(lo) < 0 || bv.Cmp(hi) > 0 {
			return fmt.Errorf("%w: value %d out of signed %d-bit range", ErrOverflow, sv, op.Width)
		}
		return nil
	}
	if op.Width >= 64 {
		return nil // 无符号宽度上限是 63,这里防御性处理
	}
	// 注意 1<<w 在 w=63 时会溢出 int64,必须先转 uint64 再移位。
	if v >= uint64(1)<<op.Width {
		return fmt.Errorf("%w: value %d out of unsigned %d-bit range", ErrOverflow, v, op.Width)
	}
	return nil
}

// mergeTouches 把相邻或重叠的触达区间合并,网页展示更干净。
func mergeTouches(in []BitRange) []BitRange {
	if len(in) <= 1 {
		return in
	}
	// 复制后按起点排序。
	ranges := append([]BitRange(nil), in...)
	// 简单插入排序,子操作数量通常很小。
	for i := 1; i < len(ranges); i++ {
		for j := i; j > 0 && ranges[j-1].Start > ranges[j].Start; j-- {
			ranges[j-1], ranges[j] = ranges[j], ranges[j-1]
		}
	}
	out := ranges[:1]
	for _, r := range ranges[1:] {
		last := &out[len(out)-1]
		if r.Start <= last.Start+last.Width {
			if end := r.Start + r.Width; end > last.Start+last.Width {
				last.Width = end - last.Start
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}
