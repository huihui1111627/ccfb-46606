package bitstore

import (
	"errors"
	"time"
)

// 常见错误。库内其他错误用 fmt.Errorf 包装这些哨兵错误,调用方可用 errors.Is 判断。
var (
	// ErrMaxLength 位串扩展后超过允许的最大长度。
	ErrMaxLength = errors.New("bitstore: bit string exceeds maximum allowed length")
	// ErrWidth 字段宽度非法(无符号允许 1..63,有符号允许 1..64)。
	ErrWidth = errors.New("bitstore: invalid field width")
	// ErrOffset 偏移非法或超出最大长度。
	ErrOffset = errors.New("bitstore: invalid offset")
	// ErrOverflow 子操作因 OverflowSkip 策略而未执行。
	ErrOverflow = errors.New("bitstore: operation skipped due to overflow")
	// ErrRange find 的范围非法(例如起始点落在位串之外)。
	ErrRange = errors.New("bitstore: invalid find range")
	// ErrKey 键为空或超过页内容纳上限。
	ErrKey = errors.New("bitstore: invalid key")
	// ErrCorrupt 页文件或日志内容损坏。
	ErrCorrupt = errors.New("bitstore: corrupt data or log file")
	// ErrClosed 存储已关闭。
	ErrClosed = errors.New("bitstore: store closed")
	// ErrPolicy 溢出策略等枚举值非法。
	ErrPolicy = errors.New("bitstore: invalid overflow policy")
)

// Endian 字段位序。同一段位用两种位序读出的值按各自定义都成立。
type Endian uint8

const (
	// BigEndian 大端位序:字段第一位(最低位偏移处)是数值最高位(MSB)。
	BigEndian Endian = iota
	// LittleEndian 小端位序:字段第一位是数值最低位(LSB)。
	LittleEndian
)

func (e Endian) valid() bool { return e <= LittleEndian }

// OverflowPolicy 加减溢出时的处理方式,每个子操作可单独指定。
type OverflowPolicy uint8

const (
	// OverflowWrap 回绕:按 2^w 取模(有符号则回绕到另一端)。
	OverflowWrap OverflowPolicy = iota
	// OverflowSaturate 饱和:超过上限截到最大值,低于下限截到最小值。
	OverflowSaturate
	// OverflowSkip 本次不执行:该子操作返回 ErrOverflow,不影响同批后续子操作。
	OverflowSkip
)

func (p OverflowPolicy) valid() bool { return p <= OverflowSkip }

// OffsetUnit 整数子操作偏移的计量单位。
type OffsetUnit uint8

const (
	// OffsetBits 偏移直接以位为单位。
	OffsetBits OffsetUnit = iota
	// OffsetFieldWidth 偏移以字段宽度为单位(给定值会乘以宽度),便于取第 N 个同宽字段。
	OffsetFieldWidth
)

func (u OffsetUnit) valid() bool { return u <= OffsetFieldWidth }

// OpType 子操作类型。
type OpType uint8

const (
	OpReadBit  OpType = iota // 读单个位
	OpWriteBit               // 写单个位
	OpRead                   // 读整数字段
	OpWrite                  // 写整数字段
	OpAdd                    // 加法
	OpSub                    // 减法
)

// Op 是一次批量调用中的一个子操作。同一批子操作按书写顺序执行,
// 后面的子操作能看到前面子操作的修改。
type Op struct {
	Type OpType

	// 所有操作通用
	Offset     uint64         // 位偏移(按 OffsetUnit 解释;位操作只按位解释)
	OffsetUnit OffsetUnit     // 仅整数字段操作使用
	Endian     Endian         // 字段位序,默认 BigEndian
	Signed     bool           // true=有符号整数(宽 1..64),false=无符号(宽 1..63)
	Width      uint64         // 字段位宽
	Policy     OverflowPolicy // 仅 Add/Sub 使用,默认 OverflowWrap

	// WriteBit: Value 取最低位;Write: Value 按字段宽度截断/校验;
	// Add/Sub: Value 是加数/减数。无符号字段直接放 uint64;
	// 有符号字段把 int64 转成 uint64 位模式传入(用 EncodeSigned)。
	Value uint64
}

// OpResult 是单个子操作的执行结果,顺序与入参 Op 一一对应。
type OpResult struct {
	// Value 是读出的数值(ReadBit/Read);写与加减返回"写入后"的字段原始值。
	Value uint64
	// SignedValue 是把 Value 按字段宽度做有符号解释的结果(无符号字段同样填充,便于网页展示)。
	SignedValue int64
	// Skipped 为 true 时表示因 OverflowSkip 未执行,Err 为 ErrOverflow,Value 保持字段原值。
	Skipped bool
	// Bit 是 ReadBit/WriteBit 的位结果,使用更直观。
	Bit bool
	// BitOffset/BitWidth 是该子操作实际触达的绝对位区间(网页画高亮用)。
	BitOffset uint64
	BitWidth  uint64
	// Err 本子操作的错误;非空时其他子操作照常执行。
	Err error
}

// BatchResult 是一次 Batch 调用的整体结果。
type BatchResult struct {
	Results []OpResult
	// Touched 记录本批实际读写过的位区间(按绝对位偏移合并),网页按位高亮用。
	Touched []BitRange
	// Allocated 为 true 时本批为这羽鸽子新建了位串。
	Allocated bool
	// MovedFromPage/MovedToPage 记录跨页搬迁;0 表示未搬迁。
	MovedFromPage uint32
	MovedToPage   uint32
	// FinalBitLen 执行后该鸽子位串的总位长。
	FinalBitLen uint64
}

// BitRange 一段闭开位区间 [Start, Start+Width)。
type BitRange struct {
	Start uint64
	Width uint64
}

// FindRange 描述 find 操作的搜索范围。
type FindRange struct {
	// Start/End 为相对位偏移;负值表示从位串末尾往前数(-1 是最后一位)。
	// End 为 nil 表示不给结尾:搜索一直延伸到位串当前末尾。
	Start int64
	End   *int64
	// Unit 为 true 时 Start/End 的数值按字节(乘 8)计量。
	UnitByte bool
}

// FindResult 是 find 操作的结果。
type FindResult struct {
	// Found 是否找到。
	Found bool
	// Position 找到的绝对位偏移(未找到时为规则规定的返回位)。
	Position uint64
	// SearchStart/SearchEnd 实际搜索的闭开位区间,网页高亮用。
	SearchStart uint64
	SearchEnd   uint64
	// RanOffEnd 未给结尾且没找到零的场景下为 true,此时 Position = 位串位长。
	RanOffEnd bool
}

// EncodeSigned 把 int64 转成 Op.Value 需要的 uint64 位模式。
func EncodeSigned(v int64) uint64 { return uint64(v) }

// Config 打开存储时的参数。零值可用(全部有默认值)。
type Config struct {
	// PageSize 页大小(字节),默认 4096。新建存储时生效,已存在文件以文件头记录为准。
	PageSize uint32
	// MaxBits 每羽鸽子位串最大位长,默认 1<<20(约 128KiB)。
	MaxBits uint64
	// Sync 每次提交是否 fsync 日志,默认 true。压测可关闭。
	Sync *bool
	// MaxCachedPages 干净页缓存上限,默认 256。
	MaxCachedPages int
}

// PageInfo 一页的占用情况。
type PageInfo struct {
	ID          uint32 `json:"id"`
	Used        uint32 `json:"used"`        // 已分配字节(含记录头)
	Capacity    uint32 `json:"capacity"`    // 可用净容量(页头之外)
	LiveRecords int    `json:"liveRecords"` // 存活记录数
	DeadRecords int    `json:"deadRecords"` // 墓碑数
	Free        bool   `json:"free"`        // 是否在空闲页链上(整页可复用)
}

// RecordInfo 一条鸽子记录的定位信息。
type RecordInfo struct {
	Key     string `json:"key"`
	PageID  uint32 `json:"pageId"`
	BitLen  uint64 `json:"bitLen"`
	ByteLen int    `json:"byteLen"`
}

// Stats 存储整体统计。
type Stats struct {
	PageSize       uint32
	NumPages       uint32
	FreePages      int
	NumRecords     int
	TotalLiveBytes int64
	TotalDeadBytes int64
	WALBytes       int64
	OpenedAt       time.Time
}
