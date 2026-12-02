package bitstore

import (
	"fmt"
)

// persist 把批次工作副本落盘。三种情形:
//
//	A. 新记录:在任一现有页找连续空闲,找不到就分配新页。
//	B. 旧记录变长后原地放得下:直接覆盖同一偏移(页内 used 相应增长)。
//	C. 原地放不下:旧记录改墓碑,新记录走 A 的安置流程;旧页若因此全空则整页回收。
func (s *Store) persist(key string, st *localState, res *BatchResult) error {
	payload := st.bits[:bitLenBytes(st.bitLen)]
	newRecLen := recordLenOf(key, len(payload))
	if newRecLen > s.pagePayloadCap() {
		return fmt.Errorf("%w: record of %d bytes larger than page payload %d",
			ErrMaxLength, newRecLen, s.pagePayloadCap())
	}

	plan := newCommitPlan()
	var newLoc loc

	// 页内空间分配必须全局串行:不同键的批次可能同时看中同一页的同一段尾部空间。
	// commit 本身仍由 commitMu 串行,这里只保护"选址"这个决策窗口。
	s.allocMu.Lock()
	defer s.allocMu.Unlock()

	if !st.existed {
		// 情形 A:全新记录。
		pageID, page, err := s.findSpaceOrAlloc(plan, newRecLen)
		if err != nil {
			return err
		}
		off := pageHdrSize + pageUsed(page)
		encodeRecord(page, off, key, uint32(st.bitLen), payload)
		setPageUsed(page, pageUsed(page)+newRecLen)
		setPageLive(page, pageLive(page)+1)
		plan.pages[pageID] = page
		newLoc = loc{page: pageID, offset: off}
		res.MovedToPage = pageID
	} else {
		pageID := st.origin.page
		page, err := s.getPage(pageID)
		if err != nil {
			return err
		}
		// 解析旧记录,确认键与长度。
		old, oldRecLen, err := readRecordAt(page, st.origin.offset)
		if err != nil {
			return err
		}
		if old.key != key {
			return fmt.Errorf("%w: key mismatch on page %d", ErrCorrupt, pageID)
		}

		if newRecLen <= oldRecLen {
			// 情形 B:原地覆盖。位串变长但仍在同一字节内时,记录磁盘长度不变,
			// 但记录头里的有效位长必须刷新;只有真正占用更多字节时才推动页 used 增长。
			encodeRecord(page, st.origin.offset, key, uint32(st.bitLen), payload)
			if grow := newRecLen - oldRecLen; grow > 0 {
				setPageUsed(page, pageUsed(page)+grow)
			}
			plan.pages[pageID] = page
			newLoc = st.origin
		} else {
			// 情形 C:先看页尾剩余空间能否就地扩展(旧记录必须是当前页最后一条)。
			lastOff := pageHdrSize + pageUsed(page) - oldRecLen
			if st.origin.offset == lastOff && canFit(page, s.pageSize, newRecLen-oldRecLen) {
				encodeRecord(page, st.origin.offset, key, uint32(st.bitLen), payload)
				setPageUsed(page, pageUsed(page)+(newRecLen-oldRecLen))
				plan.pages[pageID] = page
				newLoc = st.origin
			} else {
				// 真正的跨页搬迁。
				markTomb(page, st.origin.offset)
				setPageLive(page, pageLive(page)-1)
				setPageDead(page, pageDead(page)+1)
				plan.pages[pageID] = page
				res.MovedFromPage = pageID

				newPageID, newPage, err := s.findSpaceOrAlloc(plan, newRecLen)
				if err != nil {
					return err
				}
				off := pageHdrSize + pageUsed(newPage)
				encodeRecord(newPage, off, key, uint32(st.bitLen), payload)
				setPageUsed(newPage, pageUsed(newPage)+newRecLen)
				setPageLive(newPage, pageLive(newPage)+1)
				plan.pages[newPageID] = newPage
				newLoc = loc{page: newPageID, offset: off}
				res.MovedToPage = newPageID

				// 旧页若已无存活记录,整页回收(墓碑空间一次性归零复用)。
				if pageLive(page) == 0 {
					zeroed := make([]byte, s.pageSize)
					plan.pages[pageID] = zeroed
					s.mu.Lock()
					s.freePages = append(s.freePages, pageID)
					s.mu.Unlock()
				}
			}
		}
	}

	// 分配新页可能改动 nextPage,元数据页随批次一起写 WAL。
	if plan.metaNeeded {
		meta, err := s.metaPageCopy()
		if err != nil {
			return err
		}
		s.writeMetaInto(meta)
		plan.pages[metaPageID] = meta
	}

	if err := s.commit(plan); err != nil {
		return err
	}

	s.mu.Lock()
	s.index[key] = newLoc
	s.mu.Unlock()
	return nil
}

// findSpaceOrAlloc 在现有数据页里找一段连续空闲,找不到就分配新页。
// 已在 plan 中的页(本批次刚改过)优先复用,保证一批操作不会无谓地占多页。
func (s *Store) findSpaceOrAlloc(plan *commitPlan, need uint32) (uint32, []byte, error) {
	// 1) 先看本批次已经弄脏的页。
	for id, page := range plan.pages {
		if id == metaPageID {
			continue
		}
		if canFit(page, s.pageSize, need) {
			return id, page, nil
		}
	}

	// 2) 再扫描所有已分配页,挑第一页放得下的(页号少的优先,保持文件紧凑)。
	//    空闲链上的回收页内容已作废(used=0),和全新预分配的空页一样可直接放置。
	s.mu.Lock()
	limit := s.nextPage
	s.mu.Unlock()

	for id := uint32(1); id < limit; id++ {
		if _, busy := plan.pages[id]; busy {
			continue
		}
		page, err := s.getPage(id)
		if err != nil {
			return 0, nil, err
		}
		if canFit(page, s.pageSize, need) {
			// 登记进 plan:调用方在这份副本上的修改才能随提交落盘。
			plan.pages[id] = page
			// 若选中的是空闲链上的回收页,把它从链上摘掉,避免被重复复用。
			s.mu.Lock()
			for i, fid := range s.freePages {
				if fid == id {
					s.freePages = append(s.freePages[:i], s.freePages[i+1:]...)
					break
				}
			}
			s.mu.Unlock()
			return id, page, nil
		}
	}

	// 3) 扫描都放不下,扩展文件分配新页(回收页已在上面的扫描中被优先考虑)。
	id, page, err := s.allocatePage()
	if err != nil {
		return 0, nil, err
	}
	plan.metaNeeded = true // 新页号改变了元数据页里的 nextPage
	return id, page, nil
}

// readRecordPayload 读取一条记录的位串副本与有效位长。
func (s *Store) readRecordPayload(key string, l loc) ([]byte, uint64, error) {
	cp, err := s.pinPage(l.page)
	if err != nil {
		return nil, 0, err
	}
	defer s.unpinPage(cp)
	view, _, err := readRecordAt(cp.data, l.offset)
	if err != nil {
		return nil, 0, err
	}
	if view.key != key {
		return nil, 0, fmt.Errorf("%w: key mismatch on page %d", ErrCorrupt, l.page)
	}
	out := append([]byte(nil), view.payload...)
	return out, uint64(view.bitLen), nil
}

// GetBit 读取单个位;不存在的鸽子或越界位一律按零返回。
func (s *Store) GetBit(key string, off uint64) (bool, error) {
	if len(key) == 0 || len(key) > maxKeyLen {
		return false, fmt.Errorf("%w: bad key", ErrKey)
	}
	lock := stripeLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, ErrClosed
	}
	l, ok := s.index[key]
	s.mu.Unlock()
	if !ok {
		return false, nil
	}
	payload, bitLen, err := s.readRecordPayload(key, l)
	if err != nil {
		return false, err
	}
	if off >= bitLen {
		return false, nil
	}
	return getBit(payload, off), nil
}

// GetBitString 返回一只鸽子位串的完整副本(字节数组与有效位长)。
// 不存在的鸽子返回 nil, 0, nil(语义上等同于全零空串)。
func (s *Store) GetBitString(key string) (bits []byte, bitLen uint64, err error) {
	if len(key) == 0 || len(key) > maxKeyLen {
		return nil, 0, fmt.Errorf("%w: bad key", ErrKey)
	}
	lock := stripeLockFor(key)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, ErrClosed
	}
	l, ok := s.index[key]
	s.mu.Unlock()
	if !ok {
		return nil, 0, nil
	}
	return s.readRecordPayload(key, l)
}
