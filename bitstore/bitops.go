package bitstore

// 内部位串统一按 MSB-first(大端位序)存放:字节 i 的最高位是全局位 i*8。
// 小端字段在解释时做位镜像,不改变底层存储布局,因此同一段位可以用两种位序反复解读。

// getBit 读取位偏移 off 上的单个位(off 必须在缓冲区内)。
func getBit(buf []byte, off uint64) bool {
	return buf[off>>3]&(0x80>>(off&7)) != 0
}

// setBit 写入单个位。
func setBit(buf []byte, off uint64, b bool) {
	mask := byte(0x80 >> (off & 7))
	if b {
		buf[off>>3] |= mask
	} else {
		buf[off>>3] &^= mask
	}
}

// readFieldBE 按大端位序读取宽度 w(1..64)的无符号字段。
// 第 off 位是字段最高位,字段整体落在连续的 w 个位上。
func readFieldBE(buf []byte, off, w uint64) uint64 {
	var v uint64
	for i := uint64(0); i < w; i++ {
		if getBit(buf, off+i) {
			v |= uint64(1) << (w - 1 - i)
		}
	}
	return v
}

// writeFieldBE 按大端位序写入字段值 v 的低 w 位。
func writeFieldBE(buf []byte, off, w uint64, v uint64) {
	for i := uint64(0); i < w; i++ {
		setBit(buf, off+i, v&(uint64(1)<<(w-1-i)) != 0)
	}
}

// mirrorLowBits 取 v 的低 w 位并按位镜像(位 0 与位 w-1 交换……)。
func mirrorLowBits(v uint64, w uint64) uint64 {
	var r uint64
	for i := uint64(0); i < w; i++ {
		if v&(uint64(1)<<i) != 0 {
			r |= uint64(1) << (w - 1 - i)
		}
	}
	return r
}

// readFieldLE 按小端位序读取宽度 w 的字段:第 off 位是字段最低位,
// 等价于先按大端读出再对字段内的 w 个位做镜像。
func readFieldLE(buf []byte, off, w uint64) uint64 {
	return mirrorLowBits(readFieldBE(buf, off, w), w)
}

// writeFieldLE 按小端位序写入:把 v 低 w 位镜像后按大端落盘。
func writeFieldLE(buf []byte, off, w uint64, v uint64) {
	writeFieldBE(buf, off, w, mirrorLowBits(v, w))
}

// signExtend 把宽度 w 的无符号原始值按有符号解释成 int64。
func signExtend(raw uint64, w uint64) int64 {
	if w >= 64 {
		return int64(raw)
	}
	if raw&(uint64(1)<<(w-1)) != 0 {
		// 符号位为 1:高位补 1
		return int64(raw | (^uint64(0) << w))
	}
	return int64(raw)
}

// bitLenBytes 返回容纳 nBits 个位需要的字节数。
func bitLenBytes(nBits uint64) int {
	return int((nBits + 7) >> 3)
}
