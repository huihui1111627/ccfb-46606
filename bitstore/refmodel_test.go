package bitstore

import (
	"math/big"
)

// refModel 是用大整数逐位模拟的参照实现:位 i 对应大整数的第 i 个二进制位,
// 位串长度单独记录。所有字段语义都用最直白的数学定义实现,刻意不与产品代码共用函数。
type refModel struct {
	val    *big.Int // 位 i 的值
	bitLen uint64   // 有效位长
	maxBit uint64
}

func newRefModel(maxBit uint64) *refModel {
	return &refModel{val: new(big.Int), bitLen: 0, maxBit: maxBit}
}

func (m *refModel) ensure(need uint64) bool {
	if need > m.maxBit {
		return false
	}
	if need > m.bitLen {
		m.bitLen = need // 新补的位在大整数里天然是 0
	}
	return true
}

func (m *refModel) getBit(off uint64) bool {
	if off >= m.bitLen {
		return false
	}
	return m.val.Bit(int(off)) == 1
}

func (m *refModel) setBit(off uint64, b bool) bool {
	if !m.ensure(off + 1) {
		return false
	}
	m.val.SetBit(m.val, int(off), b2i(b))
	return true
}

func b2i(b bool) uint {
	if b {
		return 1
	}
	return 0
}

// readField 按位序读取字段。大端:存储位 off+i 是数值位 w-1-i;
// 小端:存储位 off+i 是数值位 i。越界位按 0 读。
func (m *refModel) readField(off, w uint64, le bool) uint64 {
	var v big.Int
	for i := uint64(0); i < w; i++ {
		if m.getBit(off + i) {
			idx := i
			if !le {
				idx = w - 1 - i
			}
			v.SetBit(&v, int(idx), 1)
		}
	}
	return v.Uint64()
}

// writeField 返回 false 表示超过最大长度。
func (m *refModel) writeField(off, w uint64, le bool, v uint64) bool {
	if !m.ensure(off + w) {
		return false
	}
	for i := uint64(0); i < w; i++ {
		idx := i
		if !le {
			idx = w - 1 - i
		}
		b := v&(uint64(1)<<i) != 0
		m.val.SetBit(m.val, int(off+idx), b2i(b))
	}
	return true
}

// refArith 参照模型的加减,返回 (新原始值, skipped)。
func (m *refModel) arith(off, w uint64, signed bool, le bool, delta uint64, subtract bool, policy OverflowPolicy) (uint64, bool) {
	curRaw := m.readField(off, w, le)
	var cur, d, res big.Int
	if signed {
		cur.SetInt64(signExtend(curRaw, w))
		d.SetInt64(signExtend(delta, w))
	} else {
		cur.SetUint64(curRaw)
		d.SetUint64(delta)
	}
	if subtract {
		res.Sub(&cur, &d)
	} else {
		res.Add(&cur, &d)
	}

	var lo, hi big.Int
	if signed {
		l, h := signedBounds(w)
		lo.Set(l)
		hi.Set(h)
	} else {
		l, h := unsignedBounds(w)
		lo.Set(l)
		hi.Set(h)
	}

	if res.Cmp(&lo) >= 0 && res.Cmp(&hi) <= 0 {
		if signed {
			return signedToRaw(&res, w), false
		}
		return res.Uint64(), false
	}
	switch policy {
	case OverflowWrap:
		// 模 2^w:无符号字段必须只保留低 w 位(63 位时尤其要去掉 bit63)。
		mod := new(big.Int).Lsh(big.NewInt(2), uint(w))
		res.Mod(&res, mod)
		out := res.Uint64()
		if w < 64 {
			out &= (uint64(1) << w) - 1
		}
		return out, false
	case OverflowSkip:
		return curRaw, true
	default:
		if res.Cmp(&hi) > 0 {
			if signed {
				return signedToRaw(&hi, w), false
			}
			return hi.Uint64(), false
		}
		if signed {
			return signedToRaw(&lo, w), false
		}
		return lo.Uint64(), false
	}
}

// findFirst 参照模型的搜索,语义与 Store.FindFirst 保持一致。
func (m *refModel) findFirst(wantOne bool, start, end uint64, hasEnd bool) (found bool, pos uint64, ranOffEnd bool) {
	for i := start; i < end; i++ {
		b := i < m.bitLen && m.val.Bit(int(i)) == 1
		if b == wantOne {
			return true, i, false
		}
	}
	if !wantOne && !hasEnd {
		return true, m.bitLen, true
	}
	return false, m.bitLen, false
}
