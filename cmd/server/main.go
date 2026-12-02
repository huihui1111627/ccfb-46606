// Command pigeonbit 启动赛鸽位存储的网页服务。
//
// 用法:
//
//	pigeonbit -dir ./data -addr :8080 -page 4096 -maxbits 1048576
package main

import (
	"flag"
	"log"
	"net/http"

	"pigeonbit/bitstore"
	"pigeonbit/web"
)

func main() {
	dir := flag.String("dir", "./pigeon-data", "数据目录(页文件与 WAL 存放位置)")
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	pageSize := flag.Uint("page", 4096, "页大小(字节),仅新建存储时生效")
	maxBits := flag.Uint64("maxbits", 1<<20, "每羽鸽子位串最大位长")
	noSync := flag.Bool("nosync", false, "关闭每次提交的 fsync(压测用,崩溃可能丢最后一批)")
	flag.Parse()

	cfg := bitstore.Config{
		PageSize: uint32(*pageSize),
		MaxBits:  *maxBits,
	}
	if *noSync {
		s := false
		cfg.Sync = &s
	}

	store, err := bitstore.Open(*dir, cfg)
	if err != nil {
		log.Fatalf("打开存储失败: %v", err)
	}
	defer store.Close()

	srv := web.NewServer(store)
	log.Printf("赛鸽位存储已启动,数据目录=%s,监听 http://localhost%s", *dir, *addr)
	if err := http.ListenAndServe(*addr, srv.Handler()); err != nil {
		log.Fatal(err)
	}
}
