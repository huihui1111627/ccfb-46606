package bitstore

import (
	"math/big"
)

// 字段加减的语义集中在这里。
//   - 回绕(OverflowWrap):无符号按模 2^w;有符号在同样的模运算之后重新做符号解释,
//     等价于在有符号取值区间两端环绕。
//   - 饱和(OverflowSaturate):结果落在区间外就截到最近的边界。
//   - 跳过(OverflowSkip):落在区间外则本子操作不执行,由上层返回 ErrOverflow。
//
// 回绕路径完全用 uint64 机器运算(含进位/借位);饱和与跳过用 math/big 精确判定,
// 避免在 63/64 位宽附近被 Go 自身的移位未定义行为坑到。

var (
	bigOne = big.NewInt(1)
	bigTwo = big.NewInt(2)
)

// unsignedBounds 返回宽度 w 的无符号区间 [0, 2^w-1]。
func unsignedBounds(w uint64) (lo, hi *big.Int) {
	lo = new(big.Int)
	hi = new(big.Int).Sub(new(big.Int).Lsh(bigOne, uint(w)), bigOne)
	return lo, hi
}

// signedBounds 返回宽度 w 的有符号区间 [-2^(w-1), 2^(w-1)-1]。
func signedBounds(w uint64) (lo, hi *big.Int) {
	if w == 1 {
		// 1 位有符号数按两位补码处理:取值 -1..0。
		return big.NewInt(-1), new(big.Int)
	}
	lo = new(big.Int).Neg(new(big.Int).Lsh(bigOne, uint(w-1)))
	hi = new(big.Int).Sub(new(big.Int).Lsh(bigOne, uint(w-1)), bigOne)
	return lo, hi
}

// arithResult 是一次加减的机器无关结果。
type arithResult struct {
	raw     uint64 // 落盘用的原始位模式(低 w 位)
	skipped bool   // OverflowSkip 且结果越界
}

// unsignedAdd 无符号加法。cur 是字段当前原始值,delta 是加数原始值。
func unsignedAdd(cur, delta, w uint64, policy OverflowPolicy) arithResult {
	switch policy {
	case OverflowWrap:
		return arithResult{raw: lowBits(cur+delta, w)}
	default:
		// 精确值 = cur + delta
		sum := new(big.Int).Add(new(big.Int).SetUint64(cur), new(big.Int).SetUint64(delta))
		_, hi := unsignedBounds(w)
		if sum.Cmp(hi) <= 0 {
			return arithResult{raw: sum.Uint64()}
		}
		if policy == OverflowSkip {
			return arithResult{raw: cur, skipped: true}
		}
		return arithResult{raw: hi.Uint64()} // 饱和到最大值
	}
}

// unsignedSub 无符号减法。
func unsignedSub(cur, delta, w uint64, policy OverflowPolicy) arithResult {
	switch policy {
	case OverflowWrap:
		return arithResult{raw: lowBits(cur-delta, w)}
	default:
		diff := new(big.Int).Sub(new(big.Int).SetUint64(cur), new(big.Int).SetUint64(delta))
		lo, _ := unsignedBounds(w)
		if diff.Cmp(lo) >= 0 {
			return arithResult{raw: diff.Uint64()}
		}
		if policy == OverflowSkip {
			return arithResult{raw: cur, skipped: true}
		}
		return arithResult{raw: lo.Uint64()} // 饱和到最小值(0)
	}
}

// signedAdd 有符号加法。cur/delta 都是字段宽度下的原始位模式,
// delta 由 EncodeSigned 产生。
func signedAdd(cur, delta, w uint64, policy OverflowPolicy) arithResult {
	curV := big.NewInt(signExtend(cur, w))
	deltaV := big.NewInt(signExtend(delta, w))
	sum := new(big.Int).Add(curV, deltaV)
	return signedClampOrWrap(sum, cur, w, policy)
}

// signedSub 有符号减法。
func signedSub(cur, delta, w uint64, policy OverflowPolicy) arithResult {
	curV := big.NewInt(signExtend(cur, w))
	deltaV := big.NewInt(signExtend(delta, w))
	diff := new(big.Int).Sub(curV, deltaV)
	return signedClampOrWrap(diff, cur, w, policy)
}

// signedClampOrWrap 把有符号精确结果按策略落到 w 位字段上。
func signedClampOrWrap(exact *big.Int, curRaw, w uint64, policy OverflowPolicy) arithResult {
	lo, hi := signedBounds(w)
	if exact.Cmp(lo) >= 0 && exact.Cmp(hi) <= 0 {
		// 区间内:直接转位模式。负数取补码。
		return arithResult{raw: signedToRaw(exact, w)}
	}
	switch policy {
	case OverflowWrap:
		// 模 2^w 后按补码解释。Mod 对负数返回非负余数,正是补码位模式;
		// 但 w<64 时必须再掩码一次,去掉字段宽度之外的进位残留。
		mod := new(big.Int).Mod(new(big.Int).Set(exact), new(big.Int).Lsh(bigTwo, uint(w)))
		raw := mod.Uint64()
		if w < 64 {
			raw &= (uint64(1) << w) - 1
		}
		return arithResult{raw: raw}
	case OverflowSkip:
		return arithResult{raw: curRaw, skipped: true}
	default: // OverflowSaturate
		if exact.Cmp(hi) > 0 {
			return arithResult{raw: signedToRaw(hi, w)}
		}
		return arithResult{raw: signedToRaw(lo, w)}
	}
}

// signedToRaw 把保证落在有符号区间内的 *big.Int 转成 w 位补码原始值。
func signedToRaw(v *big.Int, w uint64) uint64 {
	if v.Sign() >= 0 {
		return v.Uint64()
	}
	// 负数补码 = 2^w + v
	mod := new(big.Int).Lsh(bigOne, uint(w))
	return new(big.Int).Add(mod, v).Uint64()
}

// lowBits 保留 v 的低 w 位。w == 64 时不能执行 1<<64(Go 中未定义),直接返回原值。
func lowBits(v uint64, w uint64) uint64 {
	if w >= 64 {
		return v
	}
	return v & (uint64(1)<<w - 1)
}
