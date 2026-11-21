// Command sample-service 是一个最小的 HTTP 服务，用于调试规划器读项目的能力。
//
// 运行方式：go run . --addr :8080
// 健康检查：GET /healthz -> {"status":"ok"}
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
)

const defaultAddr = ":8080"

func main() {
	addr := flag.String("addr", envOr("SAMPLE_ADDR", defaultAddr), "监听地址")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"version": Version})
	})

	log.Printf("sample-service %s listening on %s", Version, *addr)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatalf("listen failed: %v", err)
	}
}

// Version 是服务版本，供 /version 返回。
const Version = "1.4.2"

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
