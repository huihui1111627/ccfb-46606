package web

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"pigeonbit/bitstore"
)

// Server 把 bitstore 暴露成网页与 JSON API。
type Server struct {
	store *bitstore.Store
	mux   *http.ServeMux
}

// NewServer 包装一个已打开的存储。
func NewServer(s *bitstore.Store) *Server {
	srv := &Server{store: s, mux: http.NewServeMux()}
	srv.routes()
	return srv
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /api/pages", s.handlePages)
	s.mux.HandleFunc("GET /api/records", s.handleRecords)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)
	s.mux.HandleFunc("GET /api/bitstring", s.handleBitString)
	s.mux.HandleFunc("POST /api/batch", s.handleBatch)
	s.mux.HandleFunc("POST /api/find", s.handleFind)
}

// ===== 请求/响应 DTO =====

type opDTO struct {
	Type       string `json:"type"`
	Offset     uint64 `json:"offset"`
	OffsetUnit string `json:"offsetUnit"` // "bits" | "fieldWidth"
	Endian     string `json:"endian"`     // "big" | "little"
	Signed     bool   `json:"signed"`
	Width      uint64 `json:"width"`
	Policy     string `json:"policy"` // "wrap" | "saturate" | "skip"
	Value      int64  `json:"value"`  // 有符号值直接传十进制;无符号值若超 int64 用 ValueU
	ValueU     uint64 `json:"valueU,omitempty"`
	HasValue   bool   `json:"hasValue"`
}

type batchReq struct {
	Key string  `json:"key"`
	Ops []opDTO `json:"ops"`
}

type resultDTO struct {
	Value       uint64 `json:"value"`
	ValueHex    string `json:"valueHex"`
	SignedValue int64  `json:"signedValue"`
	Bit         bool   `json:"bit"`
	Skipped     bool   `json:"skipped"`
	BitOffset   uint64 `json:"bitOffset"`
	BitWidth    uint64 `json:"bitWidth"`
	Err         string `json:"err,omitempty"`
}

type batchResp struct {
	OK            bool          `json:"ok"`
	Error         string        `json:"error,omitempty"`
	Results       []resultDTO   `json:"results"`
	Touched       []bitRangeDTO `json:"touched"`
	Allocated     bool          `json:"allocated"`
	MovedFromPage uint32        `json:"movedFromPage"`
	MovedToPage   uint32        `json:"movedToPage"`
	FinalBitLen   uint64        `json:"finalBitLen"`
	BitString     *bitStringDTO `json:"bitString,omitempty"`
}

type bitRangeDTO struct {
	Start uint64 `json:"start"`
	Width uint64 `json:"width"`
}

type bitStringDTO struct {
	Key      string `json:"key"`
	BitLen   uint64 `json:"bitLen"`
	Bytes    []byte `json:"bytes"` // base64 在 JSON 里自动处理
	BytesHex string `json:"bytesHex"`
	Bits     []int  `json:"bits"` // 逐位 0/1,大端位序
	// 两种端序对同一整段位串的并排解释(按当前位长对齐到字节)。
	BigEndianHex    string `json:"bigEndianHex"`
	LittleEndianHex string `json:"littleEndianHex"`
}

type findReq struct {
	Key      string `json:"key"`
	WantOne  bool   `json:"wantOne"`
	Start    int64  `json:"start"`
	End      *int64 `json:"end"`
	UnitByte bool   `json:"unitByte"`
	HasEnd   bool   `json:"hasEnd"`
}

type findResp struct {
	OK          bool          `json:"ok"`
	Error       string        `json:"error,omitempty"`
	Found       bool          `json:"found"`
	Position    uint64        `json:"position"`
	SearchStart uint64        `json:"searchStart"`
	SearchEnd   uint64        `json:"searchEnd"`
	RanOffEnd   bool          `json:"ranOffEnd"`
	BitString   *bitStringDTO `json:"bitString,omitempty"`
}

func mapOpType(t string) (bitstore.OpType, error) {
	switch strings.ToLower(t) {
	case "readbit":
		return bitstore.OpReadBit, nil
	case "writebit":
		return bitstore.OpWriteBit, nil
	case "read":
		return bitstore.OpRead, nil
	case "write":
		return bitstore.OpWrite, nil
	case "add":
		return bitstore.OpAdd, nil
	case "sub":
		return bitstore.OpSub, nil
	default:
		return 0, fmt.Errorf("unknown op type %q", t)
	}
}

func mapEndian(e string) bitstore.Endian {
	if strings.ToLower(e) == "little" {
		return bitstore.LittleEndian
	}
	return bitstore.BigEndian
}

func mapPolicy(p string) bitstore.OverflowPolicy {
	switch strings.ToLower(p) {
	case "saturate":
		return bitstore.OverflowSaturate
	case "skip":
		return bitstore.OverflowSkip
	default:
		return bitstore.OverflowWrap
	}
}

func mapUnit(u string) bitstore.OffsetUnit {
	if strings.ToLower(u) == "fieldwidth" {
		return bitstore.OffsetFieldWidth
	}
	return bitstore.OffsetBits
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request) {
	var req batchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, batchResp{OK: false, Error: "请求体解析失败: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Key) == "" {
		writeJSON(w, http.StatusBadRequest, batchResp{OK: false, Error: "键不能为空"})
		return
	}
	ops := make([]bitstore.Op, len(req.Ops))
	for i, dto := range req.Ops {
		typ, err := mapOpType(dto.Type)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, batchResp{OK: false, Error: fmt.Sprintf("op[%d]: %v", i, err)})
			return
		}
		// 有符号用 Value 的位模式;无符号优先取 ValueU,否则取非负 Value。
		var raw uint64
		if dto.HasValue {
			if dto.Signed {
				raw = bitstore.EncodeSigned(dto.Value)
			} else if dto.ValueU != 0 {
				raw = dto.ValueU
			} else {
				raw = uint64(dto.Value)
			}
		}
		ops[i] = bitstore.Op{
			Type:       typ,
			Offset:     dto.Offset,
			OffsetUnit: mapUnit(dto.OffsetUnit),
			Endian:     mapEndian(dto.Endian),
			Signed:     dto.Signed,
			Width:      dto.Width,
			Policy:     mapPolicy(dto.Policy),
			Value:      raw,
		}
	}

	res, err := s.store.Batch(req.Key, ops)
	if err != nil {
		// 结构性错误:整批未执行。
		writeJSON(w, http.StatusOK, batchResp{OK: false, Error: errStr(err)})
		return
	}
	out := batchResp{
		OK:            true,
		Results:       make([]resultDTO, len(res.Results)),
		Touched:       make([]bitRangeDTO, len(res.Touched)),
		Allocated:     res.Allocated,
		MovedFromPage: res.MovedFromPage,
		MovedToPage:   res.MovedToPage,
		FinalBitLen:   res.FinalBitLen,
	}
	for i, rr := range res.Results {
		out.Results[i] = resultDTO{
			Value:       rr.Value,
			ValueHex:    "0x" + strconv.FormatUint(rr.Value, 16),
			SignedValue: rr.SignedValue,
			Bit:         rr.Bit,
			Skipped:     rr.Skipped,
			BitOffset:   rr.BitOffset,
			BitWidth:    rr.BitWidth,
			Err:         errStr(rr.Err),
		}
	}
	for i, t := range res.Touched {
		out.Touched[i] = bitRangeDTO{Start: t.Start, Width: t.Width}
	}
	// 附带执行后的位串,前端直接画。
	if bs, err := s.buildBitString(req.Key); err == nil {
		out.BitString = bs
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleFind(w http.ResponseWriter, r *http.Request) {
	var req findReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, findResp{OK: false, Error: "请求体解析失败: " + err.Error()})
		return
	}
	fr := bitstore.FindRange{Start: req.Start, UnitByte: req.UnitByte}
	if req.HasEnd {
		e := req.End
		if e == nil {
			z := int64(0)
			e = &z
		}
		fr.End = e
	}
	res, err := s.store.FindFirst(req.Key, req.WantOne, fr)
	if err != nil {
		writeJSON(w, http.StatusOK, findResp{OK: false, Error: errStr(err)})
		return
	}
	out := findResp{
		OK:          true,
		Found:       res.Found,
		Position:    res.Position,
		SearchStart: res.SearchStart,
		SearchEnd:   res.SearchEnd,
		RanOffEnd:   res.RanOffEnd,
	}
	if bs, err := s.buildBitString(req.Key); err == nil {
		out.BitString = bs
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBitString(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "key required"})
		return
	}
	bs, err := s.buildBitString(key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, bs)
}

// buildBitString 组装位串展示 DTO,含两种端序的并排解释。
func (s *Server) buildBitString(key string) (*bitStringDTO, error) {
	payload, bitLen, err := s.store.GetBitString(key)
	if err != nil {
		return nil, err
	}
	dto := &bitStringDTO{
		Key:    key,
		BitLen: bitLen,
		Bytes:  payload,
	}
	if payload == nil {
		dto.Bits = []int{}
		return dto, nil
	}
	dto.BytesHex = hex.EncodeToString(payload)
	bits := make([]int, bitLen)
	for i := uint64(0); i < bitLen; i++ {
		if payload[i>>3]&(0x80>>(i&7)) != 0 {
			bits[i] = 1
		}
	}
	dto.Bits = bits
	// 大端解释:直接按字节转十六进制。
	dto.BigEndianHex = "0x" + hex.EncodeToString(payload)
	// 小端解释:对每个字节做位镜像(字段以字节为粒度的位序反转),
	// 与库内 readFieldLE 的字段内镜像定义保持一致。
	leBytes := make([]byte, len(payload))
	for i, b := range payload {
		leBytes[i] = reverseByte(b)
	}
	dto.LittleEndianHex = "0x" + hex.EncodeToString(leBytes)
	return dto, nil
}

func reverseByte(b byte) byte {
	var r byte
	for i := 0; i < 8; i++ {
		if b&(1<<i) != 0 {
			r |= 1 << (7 - i)
		}
	}
	return r
}

func (s *Server) handlePages(w http.ResponseWriter, r *http.Request) {
	pages, err := s.store.Pages()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, pages)
}

func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.Records()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, recs)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Stats()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// errIs 供外部判断错误类型(预留)。
func errIs(err, target error) bool { return errors.Is(err, target) }
