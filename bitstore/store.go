package bitstore

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ===== 磁盘格式 =====
//
// 数据文件 data.pgf 由定长页组成:
//
//	页 0(元数据页, 64 字节有效):
//	  [0:8]   magic "PIGEONB!"
//	  [8:12]  版本号 uint32(当前 1)
//	  [12:16] 页大小 uint32
//	  [16:24] 最大位长 uint64
//	  [24:32] 已分配页数 uint32(下一个新页的编号)
//
//	数据页(页号 >= 1),页头 16 字节:
//	  [0:4]   已分配字节 used(从页头之后线性增长)
//	  [4:8]   存活记录数
//	  [8:12]  墓碑记录数
//	  [12:16] 保留(0)
//	  之后依次摆放记录,墓碑与新记录混排,used 只增不减,整页回收后归零。
//
//	记录头(紧跟记录数据):
//	  [0:1]   flags: bit7 = 墓碑;bit0..6 = 键长(<= 255)
//	  [1:5]   位串有效位长 uint32
//	  [5:9]   位串字节长度 uint32
//	  [9:]    键(klen 字节),随后是位串(payloadLen 字节)
//
// 日志文件 data.wal 由帧顺序拼接,每帧:
//	  [0:8]   magic 0x57414c5042495421 ("!BITPALW" 小端读出)
//	  [8:12]  页号 uint32
//	  [12:16] 帧数据长度 uint32(恒等于页大小,全页镜像)
//	  [16:16+PageSize] 该页提交后的完整内容
//	  末尾 8 字节 crc64(对前面所有字节)
//
// 恢复时顺序重放:同一页的后帧覆盖前帧,损坏帧(CRC 不符/截断)处停止。

const (
	formatVersion = 1
	dataFileName  = "data.pgf"
	walFileName   = "data.wal"

	metaPageID   = uint32(0)
	metaSize     = 64
	pageHdrSize  = 16
	recHdrSize   = 9
	maxKeyLen    = 255
	walHdrSize   = 16
	walCRCLen    = 8
	walMagic     = uint64(0x57414c5042495421)
	defaultPages = 64 // 新建文件预分配的页数(含元数据页)
)

var fileMagic = []byte("PIGEONB!")

// loc 是一条存活记录在文件中的位置。
type loc struct {
	page   uint32
	offset uint32 // 记录头在页内的偏移
}

// cachedPage 是内存中的一页,data 长度恒等于 PageSize。
type cachedPage struct {
	id   uint32
	data []byte
	ref  int          // 固定引用(读路径借出),LRU 不淘汰被引用页
	rw   sync.RWMutex // 读路径持 RLock 读取 data;commit 换内容时持 Lock
}

// Store 是一个位存储实例,多个 goroutine 可同时调用其方法。
type Store struct {
	dir      string
	pageSize uint32
	maxBits  uint64
	sync     bool
	cacheCap int

	mu        sync.Mutex // 保护下列全部文件级状态
	dataFile  *os.File
	walFile   *os.File
	index     map[string]loc // 键 -> 位置
	pageCache map[uint32]*list.Element
	lru       *list.List // 值为 *cachedPage
	nextPage  uint32     // 下一个待分配页号
	freePages []uint32   // 整页回收后可复用的页号
	closed    bool
	stats     statsInner
	commitMu  sync.Mutex // 串行化 WAL 追加与页写回,fsync 顺序的正确性依赖它
	allocMu   sync.Mutex // 串行化页内空间分配,避免两个批次拿到同一偏移
}

type statsInner struct {
	openedAt time.Time
}

// stripeCount 是键级锁的条带数。同键串行、异键并行。
const stripeCount = 256

// Open 打开(或创建)dir 目录下的位存储。
func Open(dir string, cfg Config) (*Store, error) {
	if cfg.PageSize == 0 {
		cfg.PageSize = 4096
	}
	if cfg.PageSize < 256 || cfg.PageSize > 1<<20 {
		return nil, fmt.Errorf("%w: page size out of range", ErrCorrupt)
	}
	if cfg.MaxBits == 0 {
		cfg.MaxBits = 1 << 20
	}
	if cfg.MaxCachedPages == 0 {
		cfg.MaxCachedPages = 256
	}
	syncWAL := true
	if cfg.Sync != nil {
		syncWAL = *cfg.Sync
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	s := &Store{
		dir:       dir,
		pageSize:  cfg.PageSize,
		maxBits:   cfg.MaxBits,
		sync:      syncWAL,
		cacheCap:  cfg.MaxCachedPages,
		index:     make(map[string]loc),
		pageCache: make(map[uint32]*list.Element),
		lru:       list.New(),
		stats:     statsInner{openedAt: time.Now()},
	}

	dataPath := filepath.Join(dir, dataFileName)
	walPath := filepath.Join(dir, walFileName)

	df, err := os.OpenFile(dataPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	s.dataFile = df

	fi, err := df.Stat()
	if err != nil {
		_ = df.Close()
		return nil, err
	}
	if fi.Size() == 0 {
		// 全新存储:写元数据页并预分配。
		s.nextPage = defaultPages // 数据页编号从 1 开始,0 是元数据页
		if err := s.initializeNewFile(); err != nil {
			_ = df.Close()
			return nil, err
		}
	} else {
		if err := s.readMeta(); err != nil {
			_ = df.Close()
			return nil, err
		}
	}

	// 重放 WAL(全页镜像,幂等)。
	if err := s.replayWAL(walPath); err != nil {
		_ = df.Close()
		return nil, err
	}

	// 扫描全部数据页,重建内存索引与空闲链。
	if err := s.buildIndex(); err != nil {
		_ = df.Close()
		return nil, err
	}

	wf, err := os.OpenFile(walPath, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		_ = df.Close()
		return nil, err
	}
	s.walFile = wf
	return s, nil
}

func (s *Store) initializeNewFile() error {
	zero := make([]byte, s.pageSize)
	for i := uint32(0); i < defaultPages; i++ {
		if _, err := s.dataFile.Write(zero); err != nil {
			return err
		}
	}
	meta := make([]byte, s.pageSize)
	copy(meta[0:8], fileMagic)
	binary.LittleEndian.PutUint32(meta[8:12], formatVersion)
	binary.LittleEndian.PutUint32(meta[12:16], s.pageSize)
	binary.LittleEndian.PutUint64(meta[16:24], s.maxBits)
	binary.LittleEndian.PutUint32(meta[24:32], defaultPages)
	return s.writePageRaw(metaPageID, meta)
}

func (s *Store) readMeta() error {
	page, err := s.loadPageFromDisk(metaPageID)
	if err != nil {
		return err
	}
	if string(page[0:8]) != string(fileMagic) {
		return fmt.Errorf("%w: bad magic", ErrCorrupt)
	}
	if v := binary.LittleEndian.Uint32(page[8:12]); v != formatVersion {
		return fmt.Errorf("%w: unsupported format version %d", ErrCorrupt, v)
	}
	ps := binary.LittleEndian.Uint32(page[12:16])
	if ps != s.pageSize {
		// 以文件头为准,覆盖调用方配置。
		s.pageSize = ps
	}
	s.maxBits = binary.LittleEndian.Uint64(page[16:24])
	s.nextPage = binary.LittleEndian.Uint32(page[24:32])
	return nil
}

// loadPageFromDisk 只读盘,不走缓存(打开阶段缓存尚未就绪)。
func (s *Store) loadPageFromDisk(id uint32) ([]byte, error) {
	buf := make([]byte, s.pageSize)
	off := int64(id) * int64(s.pageSize)
	n, err := s.dataFile.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n != len(buf) {
		return nil, fmt.Errorf("%w: short read on page %d", ErrCorrupt, id)
	}
	return buf, nil
}

func (s *Store) writePageRaw(id uint32, buf []byte) error {
	if len(buf) != int(s.pageSize) {
		return fmt.Errorf("%w: page size mismatch", ErrCorrupt)
	}
	off := int64(id) * int64(s.pageSize)
	_, err := s.dataFile.WriteAt(buf, off)
	return err
}

// replayWAL 顺序重放日志帧。
func (s *Store) replayWAL(path string) error {
	// 重放过程中可能截断残缺帧并在最后清空日志,必须以可写方式打开。
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	frameSize := int64(s.pageSize) + walHdrSize + walCRCLen
	buf := make([]byte, frameSize)
	var pos int64
	for {
		n, err := io.ReadFull(f, buf)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			// 尾部残缺帧:截断到最后一个完整帧。
			if truncErr := f.Truncate(pos); truncErr != nil {
				return truncErr
			}
			break
		}
		if err != nil {
			return err
		}
		if n != len(buf) {
			break
		}
		if binary.LittleEndian.Uint64(buf[0:8]) != walMagic {
			return fmt.Errorf("%w: bad WAL magic at offset %d", ErrCorrupt, pos)
		}
		pageID := binary.LittleEndian.Uint32(buf[8:12])
		flen := binary.LittleEndian.Uint32(buf[12:16])
		if flen != s.pageSize {
			return fmt.Errorf("%w: WAL frame page size mismatch", ErrCorrupt)
		}
		wantCRC := binary.LittleEndian.Uint64(buf[frameSize-walCRCLen:])
		if gotCRC := crc64Of(buf[:frameSize-walCRCLen]); gotCRC != wantCRC {
			// CRC 不符:这一帧是崩溃中写了一半的,截断并停止重放。
			if truncErr := f.Truncate(pos); truncErr != nil {
				return truncErr
			}
			break
		}
		if err := s.writePageRaw(pageID, buf[walHdrSize:walHdrSize+s.pageSize]); err != nil {
			return err
		}
		pos += frameSize
	}
	// 重放完成后日志内容已全部落实,清空日志。
	if err := f.Truncate(0); err != nil {
		return err
	}
	return nil
}

// buildIndex 扫描数据页重建索引、统计与空闲链。
func (s *Store) buildIndex() error {
	for id := uint32(1); id < s.nextPage; id++ {
		page, err := s.loadPageFromDisk(id)
		if err != nil {
			return err
		}
		used := binary.LittleEndian.Uint32(page[0:4])
		live := binary.LittleEndian.Uint32(page[4:8])
		dead := binary.LittleEndian.Uint32(page[8:12])
		if used == 0 && live == 0 && dead == 0 {
			// 从未使用或已整页回收。
			if used == 0 {
				s.freePages = append(s.freePages, id)
			}
			continue
		}
		if int(used) > int(s.pageSize)-pageHdrSize {
			return fmt.Errorf("%w: page %d used out of range", ErrCorrupt, id)
		}
		var off uint32 = pageHdrSize
		var seenLive, seenDead uint32
		for off < pageHdrSize+used {
			if int(off)+recHdrSize > len(page) {
				return fmt.Errorf("%w: page %d record header truncated", ErrCorrupt, id)
			}
			flags := page[off]
			tomb := flags&0x80 != 0
			klen := int(flags & 0x7f)
			bitLen := binary.LittleEndian.Uint32(page[off+1 : off+5])
			payLen := binary.LittleEndian.Uint32(page[off+5 : off+9])
			recLen := uint32(recHdrSize + klen + int(payLen))
			if off+recLen > pageHdrSize+used {
				return fmt.Errorf("%w: page %d record truncated", ErrCorrupt, id)
			}
			if !tomb {
				key := string(page[off+recHdrSize : off+recHdrSize+uint32(klen)])
				if _, dup := s.index[key]; dup {
					return fmt.Errorf("%w: duplicate live key %q", ErrCorrupt, key)
				}
				s.index[key] = loc{page: id, offset: off}
				seenLive++
				_ = bitLen
			} else {
				seenDead++
			}
			off += recLen
		}
		if seenLive != live || seenDead != dead {
			return fmt.Errorf("%w: page %d record counts mismatch", ErrCorrupt, id)
		}
	}
	return nil
}

// Close 刷盘并关闭文件。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.closed = true
	var err1, err2 error
	if s.dataFile != nil {
		err1 = s.dataFile.Sync()
		if e := s.dataFile.Close(); e != nil && err1 == nil {
			err1 = e
		}
	}
	if s.walFile != nil {
		err2 = s.walFile.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

// stripeLock 挑选键对应的条带锁(固定 256 把,按 FNV 哈希取模)。
func stripeLockFor(key string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &stripes[h.Sum32()%stripeCount]
}

var stripes [stripeCount]sync.Mutex

// getPage 取一页的可写副本(调用方在自己的批次内独占修改这份副本)。
// 返回的缓冲与缓存解耦,commit 时整体写回。
func (s *Store) getPage(id uint32) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.pageCache[id]; ok {
		cp := el.Value.(*cachedPage)
		s.lru.MoveToFront(el)
		out := make([]byte, s.pageSize)
		copy(out, cp.data)
		return out, nil
	}
	buf, err := s.loadPageFromDisk(id)
	if err != nil {
		return nil, err
	}
	cp := &cachedPage{id: id, data: buf}
	el := s.lru.PushFront(cp)
	s.pageCache[id] = el
	s.evictLocked()
	out := make([]byte, s.pageSize)
	copy(out, buf)
	return out, nil
}

// evictLocked 在缓存超限时从尾部淘汰未被引用的干净页。
func (s *Store) evictLocked() {
	for s.lru.Len() > s.cacheCap {
		el := s.lru.Back()
		if el == nil {
			return
		}
		cp := el.Value.(*cachedPage)
		if cp.ref > 0 {
			return // 其余都是固定引用页,放弃本轮淘汰
		}
		s.lru.Remove(el)
		delete(s.pageCache, cp.id)
	}
}

// pinPage / unpinPage 供读路径固定页缓存,保证读到记录期间缓冲不被换出。
// pin 返回后调用方持有该页的 RLock,必须配对调用 unpinPage 释放;
// 持锁期间可安全读取 data,commit 想更新同一页会阻塞到读结束。
func (s *Store) pinPage(id uint32) (*cachedPage, error) {
	s.mu.Lock()
	if el, ok := s.pageCache[id]; ok {
		cp := el.Value.(*cachedPage)
		cp.ref++
		s.lru.MoveToFront(el)
		s.mu.Unlock()
		cp.rw.RLock()
		return cp, nil
	}
	buf, err := s.loadPageFromDisk(id)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	cp := &cachedPage{id: id, data: buf, ref: 1}
	el := s.lru.PushFront(cp)
	s.pageCache[id] = el
	s.evictLocked()
	s.mu.Unlock()
	cp.rw.RLock()
	return cp, nil
}

func (s *Store) unpinPage(cp *cachedPage) {
	cp.rw.RUnlock()
	s.mu.Lock()
	cp.ref--
	s.mu.Unlock()
}

// allocatePage 取一个可写的新页(优先复用整页回收的页),并更新元数据。
// 返回页号与空白页缓冲;元数据页的修改由调用方随批次一起进 WAL。
func (s *Store) allocatePage() (uint32, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var id uint32
	if n := len(s.freePages); n > 0 {
		id = s.freePages[n-1]
		s.freePages = s.freePages[:n-1]
	} else {
		id = s.nextPage
		s.nextPage++
		// 数据文件不够大就扩展(补零页)。
		end := int64(s.nextPage) * int64(s.pageSize)
		if fi, err := s.dataFile.Stat(); err != nil {
			return 0, nil, err
		} else if fi.Size() < end {
			zero := make([]byte, s.pageSize)
			if _, err := s.dataFile.WriteAt(zero, fi.Size()); err != nil {
				return 0, nil, err
			}
		}
	}
	// 清掉可能残留的缓存。
	if el, ok := s.pageCache[id]; ok {
		s.lru.Remove(el)
		delete(s.pageCache, id)
	}
	page := make([]byte, s.pageSize)
	return id, page, nil
}

// metaPageCopy 取元数据页的可写副本。
func (s *Store) metaPageCopy() ([]byte, error) {
	return s.getPage(metaPageID)
}

func (s *Store) writeMetaInto(buf []byte) {
	copy(buf[0:8], fileMagic)
	binary.LittleEndian.PutUint32(buf[8:12], formatVersion)
	binary.LittleEndian.PutUint32(buf[12:16], s.pageSize)
	binary.LittleEndian.PutUint64(buf[16:24], s.maxBits)
	binary.LittleEndian.PutUint32(buf[24:32], s.nextPage)
}

// sortPages 供测试与展示使用。
func sortedPageIDs(ids []uint32) []uint32 {
	out := append([]uint32(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
