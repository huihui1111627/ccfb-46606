package bitstore

import (
	"sort"
)

// Pages 返回所有数据页的占用情况,按页号升序。
func (s *Store) Pages() ([]PageInfo, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	limit := s.nextPage
	freeSet := make(map[uint32]bool, len(s.freePages))
	for _, id := range s.freePages {
		freeSet[id] = true
	}
	s.mu.Unlock()

	out := make([]PageInfo, 0, limit-1)
	for id := uint32(1); id < limit; id++ {
		page, err := s.getPage(id)
		if err != nil {
			return nil, err
		}
		info := PageInfo{
			ID:          id,
			Used:        pageUsed(page),
			Capacity:    s.pagePayloadCap(),
			LiveRecords: int(pageLive(page)),
			DeadRecords: int(pageDead(page)),
			Free:        freeSet[id],
		}
		out = append(out, info)
	}
	return out, nil
}

// Records 返回全部存活记录的定位信息,按键排序。
func (s *Store) Records() ([]RecordInfo, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	keys := make([]string, 0, len(s.index))
	locs := make(map[string]loc, len(s.index))
	for k, l := range s.index {
		keys = append(keys, k)
		locs[k] = l
	}
	s.mu.Unlock()
	sort.Strings(keys)

	out := make([]RecordInfo, 0, len(keys))
	for _, k := range keys {
		l := locs[k]
		cp, err := s.pinPage(l.page)
		if err != nil {
			return nil, err
		}
		view, _, err := readRecordAt(cp.data, l.offset)
		s.unpinPage(cp)
		if err != nil {
			return nil, err
		}
		out = append(out, RecordInfo{
			Key:     k,
			PageID:  l.page,
			BitLen:  uint64(view.bitLen),
			ByteLen: len(view.payload),
		})
	}
	return out, nil
}

// Stats 返回存储整体统计。
func (s *Store) Stats() (Stats, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Stats{}, ErrClosed
	}
	limit := s.nextPage
	freeCount := len(s.freePages)
	openedAt := s.stats.openedAt
	walFile := s.walFile
	pageSize := s.pageSize
	s.mu.Unlock()

	// 实时扫描所有数据页汇总,避免增量计数在整页回收/复用时产生漂移。
	var liveBytes, deadBytes int64
	for id := uint32(1); id < limit; id++ {
		page, err := s.getPage(id)
		if err != nil {
			return Stats{}, err
		}
		if pageUsed(page) == 0 {
			continue // 空白/已回收页
		}
		// 墓碑字节直接扫描求和;存活字节 = 已用 - 墓碑。
		dead := sumTombstoneBytes(page)
		deadBytes += dead
		liveBytes += int64(pageUsed(page)) - dead
	}
	var walSize int64
	if fi, err := walFile.Stat(); err == nil {
		walSize = fi.Size()
	}
	return Stats{
		PageSize:       pageSize,
		NumPages:       limit,
		FreePages:      freeCount,
		NumRecords:     s.recordCount(),
		TotalLiveBytes: liveBytes,
		TotalDeadBytes: deadBytes,
		WALBytes:       walSize,
		OpenedAt:       openedAt,
	}, nil
}

// recordCount 在锁内返回存活记录数。
func (s *Store) recordCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.index)
}

// MaxBits 返回配置的最大位长。
func (s *Store) MaxBits() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxBits
}
