package bitstore

import (
	"encoding/binary"
	"hash/crc64"
)

// crcTable 使用 ISO 标准多项式,日志帧校验专用。
var crcTable = crc64.MakeTable(crc64.ISO)

func crc64Of(b []byte) uint64 { return crc64.Checksum(b, crcTable) }

// recordView 是一条记录解析后的视图,直接指向页缓冲,不要在页缓冲被回收后使用。
type recordView struct {
	key     string
	bitLen  uint32
	payload []byte // 位串字节
}

// readRecordAt 解析 page 内 off 处的记录(墓碑由调用方先判断 flags)。
func readRecordAt(page []byte, off uint32) (recordView, uint32, error) {
	if int(off)+recHdrSize > len(page) {
		return recordView{}, 0, ErrCorrupt
	}
	flags := page[off]
	klen := int(flags & 0x7f)
	bitLen := binary.LittleEndian.Uint32(page[off+1 : off+5])
	payLen := binary.LittleEndian.Uint32(page[off+5 : off+9])
	recLen := uint32(recHdrSize + klen + int(payLen))
	if int(off+recLen) > len(page) {
		return recordView{}, 0, ErrCorrupt
	}
	key := string(page[off+recHdrSize : off+recHdrSize+uint32(klen)])
	pay := page[off+recHdrSize+uint32(klen) : off+recLen]
	return recordView{key: key, bitLen: bitLen, payload: pay}, recLen, nil
}

// encodeRecord 把一条存活记录编码进 dst 的指定偏移,返回记录总长度。
// dst 必须已确认有足够空间。
func encodeRecord(dst []byte, off uint32, key string, bitLen uint32, payload []byte) uint32 {
	if len(key) > maxKeyLen {
		panic("bitstore: key too long") // Open/Batch 入口已校验,这里是防御
	}
	klen := len(key)
	recLen := uint32(recHdrSize + klen + len(payload))
	dst[off] = byte(klen) // 存活记录:墓碑位为 0
	binary.LittleEndian.PutUint32(dst[off+1:off+5], bitLen)
	binary.LittleEndian.PutUint32(dst[off+5:off+9], uint32(len(payload)))
	copy(dst[off+recHdrSize:off+recHdrSize+uint32(klen)], key)
	copy(dst[off+recHdrSize+uint32(klen):off+recLen], payload)
	return recLen
}

// markTomb 把记录头改成墓碑,键长等其余字段保留(扫描仍需知道记录边界)。
func markTomb(page []byte, off uint32) {
	page[off] |= 0x80
}

// pageUsed / pageLive / pageDead 读取页头统计。
func pageUsed(page []byte) uint32 { return binary.LittleEndian.Uint32(page[0:4]) }
func pageLive(page []byte) uint32 { return binary.LittleEndian.Uint32(page[4:8]) }
func pageDead(page []byte) uint32 { return binary.LittleEndian.Uint32(page[8:12]) }

// sumTombstoneBytes 扫描一页,累加所有墓碑记录(含记录头)占用的字节数。
// 整页回收时用它精确扣减全局墓碑统计,避免把存活/其他残留也算进去。
func sumTombstoneBytes(page []byte) int64 {
	used := pageUsed(page)
	var total, off uint32 = 0, pageHdrSize
	for off < pageHdrSize+used {
		flags := page[off]
		klen := int(flags & 0x7f)
		payLen := binary.LittleEndian.Uint32(page[off+5 : off+9])
		recLen := uint32(recHdrSize + klen + int(payLen))
		if flags&0x80 != 0 {
			total += recLen
		}
		off += recLen
	}
	return int64(total)
}

func setPageUsed(page []byte, v uint32) { binary.LittleEndian.PutUint32(page[0:4], v) }
func setPageLive(page []byte, v uint32) { binary.LittleEndian.PutUint32(page[4:8], v) }
func setPageDead(page []byte, v uint32) { binary.LittleEndian.PutUint32(page[8:12], v) }

// pagePayloadCap 是页头之外可放记录的净容量。
func (s *Store) pagePayloadCap() uint32 { return s.pageSize - pageHdrSize }

// canFit 判断 page 内能否再容纳 recLen 字节。
func canFit(page []byte, pageSize uint32, recLen uint32) bool {
	return pageHdrSize+pageUsed(page)+recLen <= pageSize
}

// recordLenOf 计算一条记录的磁盘长度。
func recordLenOf(key string, payloadLen int) uint32 {
	return uint32(recHdrSize + len(key) + payloadLen)
}

// commitPlan 收集一次批次需要落盘的页(含元数据页)。
type commitPlan struct {
	pages      map[uint32][]byte // 页号 -> 提交后的完整页内容
	metaNeeded bool              // 本批是否分配了新页号(元数据页需一起进 WAL)
}

func newCommitPlan() *commitPlan { return &commitPlan{pages: make(map[uint32][]byte)} }

// appendWAL 把一帧全页镜像追加到日志并按配置 fsync。
// commitMu 保证多批次的"写日志 -> 写数据页 -> 清日志"顺序不交叉。
func (s *Store) appendWAL(pageID uint32, page []byte) error {
	hdr := make([]byte, walHdrSize)
	binary.LittleEndian.PutUint64(hdr[0:8], walMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], pageID)
	binary.LittleEndian.PutUint32(hdr[12:16], s.pageSize)
	if _, err := s.walFile.Write(hdr); err != nil {
		return err
	}
	if _, err := s.walFile.Write(page); err != nil {
		return err
	}
	crc := crc64Of(append(append(make([]byte, 0, walHdrSize+len(page)), hdr...), page...))
	var crcBuf [walCRCLen]byte
	binary.LittleEndian.PutUint64(crcBuf[:], crc)
	if _, err := s.walFile.Write(crcBuf[:]); err != nil {
		return err
	}
	if s.sync {
		if err := s.walFile.Sync(); err != nil {
			return err
		}
	}
	return nil
}

// commit 先写日志再改页,最后清空日志。任何中途崩溃都能在 Open 时靠 WAL 重放恢复。
func (s *Store) commit(plan *commitPlan) error {
	if len(plan.pages) == 0 {
		return nil
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.mu.Unlock()

	// 1) 所有脏页按页号排序后依次进 WAL,保证日志顺序确定。
	ids := make([]uint32, 0, len(plan.pages))
	for id := range plan.pages {
		ids = append(ids, id)
	}
	ids = sortedPageIDs(ids)
	for _, id := range ids {
		if err := s.appendWAL(id, plan.pages[id]); err != nil {
			return err
		}
	}

	// 2) 日志落盘后再写数据页。
	for _, id := range ids {
		if err := s.writePageRaw(id, plan.pages[id]); err != nil {
			return err
		}
	}
	if s.sync {
		if err := s.dataFile.Sync(); err != nil {
			return err
		}
	}

	// 3) 更新缓存为提交后的内容。
	// 已缓存页:拿页级写锁后原地 copy,与 pinPage 的读锁互斥,杜绝数据竞争。
	// 新页:在 s.mu 内插入,此刻外部还拿不到它,无需加锁;后续访问统一走 pin/getPage。
	s.mu.Lock()
	for _, id := range ids {
		page := plan.pages[id]
		if el, ok := s.pageCache[id]; ok {
			cp := el.Value.(*cachedPage)
			s.mu.Unlock()
			cp.rw.Lock()
			copy(cp.data, page)
			cp.rw.Unlock()
			s.mu.Lock()
			s.lru.MoveToFront(el)
		} else {
			cp := &cachedPage{id: id, data: append([]byte(nil), page...)}
			el := s.lru.PushFront(cp)
			s.pageCache[id] = el
		}
	}
	s.evictLocked()
	s.mu.Unlock()

	// 4) 数据页已落盘,日志使命完成,截断清空。
	if err := s.walFile.Truncate(0); err != nil {
		return err
	}
	if s.sync {
		return s.walFile.Sync()
	}
	return nil
}
