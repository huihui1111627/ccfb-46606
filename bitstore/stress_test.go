package bitstore

import (
	"fmt"
	"math/rand"
	"testing"
)

// TestStressScale 更大规模的随机差分:1000 羽 × 100000 次操作,
// 中途重开多次,终验与 math/big 模型逐位一致。作为重量级用例默认跳过,-stress 开启。
func TestStressScale(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping stress test in -short mode")
	}
	const (
		numKeys  = 1000
		numOps   = 100000
		maxBits  = uint64(7000) // 875B 载荷,保证单记录放得进 1024B 页的净容量
		pageSize = uint32(1024)
		seed     = int64(987654321)
	)
	dir := t.TempDir()
	syncOff := false
	open := func() *Store {
		st, err := Open(dir, Config{PageSize: pageSize, MaxBits: maxBits, Sync: &syncOff, MaxCachedPages: 64})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	s := open()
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

	for step := 0; step < numOps; step++ {
		key := fmt.Sprintf("p-%05d", rng.Intn(numKeys))
		m := getModel(key)
		signed := rng.Intn(2) == 0
		w := uint64(1 + rng.Intn(64))
		if !signed && w > 63 {
			w = 63
		}
		off := rng.Uint64() % (maxBits - w + 1)
		le := rng.Intn(2) == 1
		e := BigEndian
		if le {
			e = LittleEndian
		}
		pol := OverflowPolicy(rng.Intn(3))
		var val uint64
		if signed {
			half := uint64(1) << (w - 1)
			val = EncodeSigned(int64(rng.Uint64()%half) - int64(half/2))
		} else {
			val = rng.Uint64() % (uint64(1) << w)
		}
		typ := []OpType{OpWrite, OpAdd, OpSub}[rng.Intn(3)]

		res, err := s.Batch(key, []Op{{
			Type: typ, Signed: signed, Width: w, Offset: off,
			Endian: e, Policy: pol, Value: val,
		}})
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		rr := res.Results[0]
		if rr.Skipped {
			continue
		}
		if typ == OpWrite {
			// 写值超出字段范围时产品拒绝(子操作错误、字段不变),模型也不推进。
			if rr.Err != nil {
				continue
			}
			raw := lowBits(val, w)
			if rr.Value != raw {
				t.Fatalf("step %d write mismatch: store=%x want=%x", step, rr.Value, raw)
			}
			m.writeField(off, w, le, raw)
			continue
		}
		if rr.Err != nil {
			t.Fatalf("step %d sub-op err: %v", step, rr.Err)
		}
		wantRaw, _ := m.arith(off, w, signed, le, val, typ == OpSub, pol)
		if rr.Value != wantRaw {
			t.Fatalf("step %d mismatch: store=%x model=%x (typ=%v w=%d signed=%v)",
				step, rr.Value, wantRaw, typ, w, signed)
		}
		m.writeField(off, w, le, wantRaw)

		if step > 0 && step%25000 == 0 {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = open()
		}
	}

	// 终验:抽样 100 羽逐位核对。
	checked := 0
	for key, m := range models {
		if checked >= 100 {
			break
		}
		payload, bitLen, err := s.GetBitString(key)
		if err != nil {
			t.Fatal(err)
		}
		if bitLen != m.bitLen {
			t.Fatalf("%s bitLen store=%d model=%d", key, bitLen, m.bitLen)
		}
		for i := uint64(0); i < bitLen; i++ {
			if getBit(payload, i) != m.getBit(i) {
				t.Fatalf("%s bit %d diverged", key, i)
			}
		}
		checked++
	}
	stats, _ := s.Stats()
	t.Logf("stress done: pages=%d records=%d deadBytes=%d", stats.NumPages, stats.NumRecords, stats.TotalDeadBytes)
	_ = s.Close()
}
