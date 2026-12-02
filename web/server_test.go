package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"pigeonbit/bitstore"
)

func newTestServer(t *testing.T) (*Server, func()) {
	t.Helper()
	syncOff := false
	store, err := bitstore.Open(t.TempDir(), bitstore.Config{
		PageSize: 512, MaxBits: 1 << 16, Sync: &syncOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(store), func() { _ = store.Close() }
}

func do(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Buffer
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewBuffer(b)
	} else {
		rdr = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	// 数组型响应会让 Unmarshal 报错,此时 out 保持 nil,调用方改用 doRaw。
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func doRaw(t *testing.T, h http.Handler, method, path string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestBatchAndBitstringAPI(t *testing.T) {
	srv, closeFn := newTestServer(t)
	defer closeFn()
	h := srv.Handler()

	// 写一个 8 位大端值 200(0b11001000)。
	code, resp := do(t, h, "POST", "/api/batch", batchReq{
		Key: "p1",
		Ops: []opDTO{{Type: "write", Width: 8, Value: 200, HasValue: true, Endian: "big"}},
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("batch failed: code=%d resp=%v", code, resp)
	}
	bs := resp["bitString"].(map[string]any)
	bits := bs["bits"].([]any)
	if len(bits) != 8 {
		t.Fatalf("bit len = %d want 8", len(bits))
	}
	want := []int{1, 1, 0, 0, 1, 0, 0, 0}
	for i, w := range want {
		if int(bits[i].(float64)) != w {
			t.Fatalf("bit %d = %v want %d", i, bits[i], w)
		}
	}
	// 大端 hex = c8;小端解释 = 字节镜像 0x13。
	if bs["bigEndianHex"] != "0xc8" {
		t.Fatalf("BE hex = %v", bs["bigEndianHex"])
	}
	if bs["littleEndianHex"] != "0x13" {
		t.Fatalf("LE hex = %v want 0x13", bs["littleEndianHex"])
	}

	// 溢出跳过:4 位字段写 15 后再加 1,skip 策略应返回 skipped。
	_, resp = do(t, h, "POST", "/api/batch", batchReq{
		Key: "p2",
		Ops: []opDTO{
			{Type: "write", Width: 4, Value: 15, HasValue: true},
			{Type: "add", Width: 4, Value: 1, Policy: "skip", HasValue: true},
		},
	})
	results := resp["results"].([]any)
	second := results[1].(map[string]any)
	if second["skipped"] != true {
		t.Fatalf("expected skipped, got %v", second)
	}
	if second["err"] == nil {
		t.Fatal("skipped op should carry error text")
	}

	// 页面与记录接口(均为数组型 JSON)。
	pcode, praw := doRaw(t, h, "GET", "/api/pages")
	if pcode != 200 {
		t.Fatalf("pages code=%d", pcode)
	}
	var pages []map[string]any
	if err := json.Unmarshal(praw, &pages); err != nil || len(pages) == 0 {
		t.Fatalf("pages should be non-empty JSON array: %v", err)
	}
	code, raw := doRaw(t, h, "GET", "/api/records")
	if code != 200 {
		t.Fatalf("records code=%d", code)
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil || len(arr) == 0 {
		t.Fatalf("records should be non-empty JSON array: %v", err)
	}
}

func TestFindAPI(t *testing.T) {
	srv, closeFn := newTestServer(t)
	defer closeFn()
	h := srv.Handler()

	// 前 4 位置 1。
	for i := uint64(0); i < 4; i++ {
		_, _ = do(t, h, "POST", "/api/batch", batchReq{
			Key: "p", Ops: []opDTO{{Type: "writeBit", Offset: i, Value: 1, HasValue: true}},
		})
	}
	// 第一个零在 4,不给结尾 -> ranOffEnd。
	_, resp := do(t, h, "POST", "/api/find", findReq{
		Key: "p", WantOne: false, Start: 0, HasEnd: false,
	})
	if resp["found"] != true || uint64(resp["position"].(float64)) != 4 || resp["ranOffEnd"] != true {
		t.Fatalf("find zero: %v", resp)
	}
	// 第一个一在 0。
	_, resp = do(t, h, "POST", "/api/find", findReq{
		Key: "p", WantOne: true, Start: 0,
	})
	if uint64(resp["position"].(float64)) != 0 {
		t.Fatalf("find one: %v", resp)
	}
	// 负起点。
	_, resp = do(t, h, "POST", "/api/find", findReq{
		Key: "p", WantOne: false, Start: -4,
	})
	if uint64(resp["position"].(float64)) != 4 {
		t.Fatalf("negative start find: %v", resp)
	}
}

func TestBadRequests(t *testing.T) {
	srv, closeFn := newTestServer(t)
	defer closeFn()
	h := srv.Handler()

	// 缺 key。
	code, resp := do(t, h, "POST", "/api/batch", batchReq{Key: "", Ops: []opDTO{{Type: "read"}}})
	if code != http.StatusBadRequest || resp["ok"] != false {
		t.Fatalf("empty key: code=%d %v", code, resp)
	}
	// 非法宽度由库拒绝。
	_, resp = do(t, h, "POST", "/api/batch", batchReq{
		Key: "x", Ops: []opDTO{{Type: "read", Width: 64}},
	})
	if resp["ok"] != false || resp["error"] == nil {
		t.Fatalf("width 64 unsigned should be rejected: %v", resp)
	}
	// 首页可访问。
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("index code=%d", rec.Code)
	}
}
