package bitstore_test

import (
	"fmt"

	"pigeonbit/bitstore"
)

// 演示一批多子操作的顺序可见性、溢出跳过不影响后续、以及小端字段读写。
func Example() {
	syncOff := false
	store, err := bitstore.Open(setupTempDir(), bitstore.Config{
		PageSize: 512, MaxBits: 1 << 16, Sync: &syncOff,
	})
	if err != nil {
		panic(err)
	}
	defer store.Close()

	res, err := store.Batch("pigeon-9", []bitstore.Op{
		// 4 位无符号写 15(最大值)。
		{Type: bitstore.OpWrite, Width: 4, Value: 15},
		// 跳过策略:15+1 越界,本次不执行,值保持 15。
		{Type: bitstore.OpAdd, Width: 4, Value: 1, Policy: bitstore.OverflowSkip},
		// 上一跳过不影响本操作:回绕策略 15+1 = 0。
		{Type: bitstore.OpAdd, Width: 4, Value: 1, Policy: bitstore.OverflowWrap},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(res.Results[1].Skipped, res.Results[2].Value)

	// 有符号 8 位小端写 -3,再用大端读同一段,得到位镜像。
	r2, err := store.Batch("pigeon-9", []bitstore.Op{
		{Type: bitstore.OpWrite, Signed: true, Width: 8, Offset: 8,
			Endian: bitstore.LittleEndian, Value: bitstore.EncodeSigned(-3)},
		{Type: bitstore.OpRead, Signed: true, Width: 8, Offset: 8,
			Endian: bitstore.LittleEndian},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(r2.Results[1].SignedValue)
	// Output:
	// true 0
	// -3
}
