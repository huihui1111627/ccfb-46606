package bitstore

import (
	"fmt"
)

// find 的范围规则(需求 6):
//   - Start/End 是相对位偏移,负数从位串末尾倒数(-1 = 最后一位)。
//   - UnitByte 时数值先乘 8 再按位解释。
//   - End 为 nil 表示不给结尾,搜索一直走到当前位串末尾。
//   - 起点解析后落在 [0, bitLen] 之外(含从末尾倒数过头)报 ErrRange。
//   - 找第一个一:找不到一律返回 Found=false、Position=bitLen。
//   - 找第一个零且给了结尾:找不到返回 Found=false、Position=bitLen。
//   - 找第一个零且没给结尾:找不到说明现有位全是 1,按"自动补零扩展"的直觉,
//     第一个零就在紧接末尾的位置,返回 Found=true、Position=bitLen、RanOffEnd=true。

// resolveBound 把单个带符号边界解析成绝对位偏移。allowTail=true 时允许结果等于 bitLen。
func resolveBound(v int64, unitByte bool, bitLen uint64) (uint64, error) {
	scale := uint64(1)
	if unitByte {
		scale = 8
	}
	if v < 0 {
		// 负数:从末尾往前数。-1 对应最后一位(bitLen-1)。
		dist := uint64(-v) * scale
		if dist > bitLen {
			return 0, fmt.Errorf("%w: negative bound %d runs before start (bitLen=%d)", ErrRange, v, bitLen)
		}
		return bitLen - dist, nil
	}
	return uint64(v) * scale, nil
}

// FindFirst 在位串上搜索第一个目标位。wantOne=true 找一,false 找零。
// 不存在的鸽子按全零空串处理。
func (s *Store) FindFirst(key string, wantOne bool, r FindRange) (*FindResult, error) {
	if len(key) == 0 || len(key) > maxKeyLen {
		return nil, fmt.Errorf("%w: bad key", ErrKey)
	}
	lock := stripeLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	l, ok := s.index[key]
	s.mu.Unlock()

	var payload []byte
	var bitLen uint64
	if ok {
		p, bl, err := s.readRecordPayload(key, l)
		if err != nil {
			return nil, err
		}
		payload, bitLen = p, bl
	}

	start, err := resolveBound(r.Start, r.UnitByte, bitLen)
	if err != nil {
		return nil, err
	}
	if start > bitLen {
		return nil, fmt.Errorf("%w: start %d beyond bit length %d", ErrRange, start, bitLen)
	}

	var end uint64
	hasEnd := r.End != nil
	if hasEnd {
		end, err = resolveBound(*r.End, r.UnitByte, bitLen)
		if err != nil {
			return nil, err
		}
		// 结尾按开区间处理;允许 end == bitLen(覆盖到末尾)。
		if end > bitLen {
			end = bitLen
		}
		if end < start {
			return nil, fmt.Errorf("%w: end %d before start %d", ErrRange, end, start)
		}
	} else {
		end = bitLen
	}

	out := &FindResult{SearchStart: start, SearchEnd: end}

	scan := func(lo, hi uint64) (uint64, bool) {
		for i := lo; i < hi; i++ {
			b := false
			if i < bitLen {
				b = getBit(payload, i)
			}
			if b == wantOne {
				return i, true
			}
		}
		return 0, false
	}

	if pos, found := scan(start, end); found {
		out.Found = true
		out.Position = pos
		return out, nil
	}

	// 区间内没找到。
	out.Position = bitLen
	if !wantOne && !hasEnd {
		// 找零且没给结尾:紧接末尾的补零位就是答案。
		out.Found = true
		out.RanOffEnd = true
		out.Position = bitLen
		out.SearchEnd = bitLen
		return out, nil
	}
	out.Found = false
	return out, nil
}
