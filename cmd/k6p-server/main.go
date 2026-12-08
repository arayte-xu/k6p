// k6p-server 是控制面入口。
//
// P0 阶段只提供健康检查与版本信息，编排、调度、聚合等能力按 Roadmap 逐步接入。
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"time"
)

const version = "0.1.0-dev"

func main() {
	addr := flag.String("addr", ":8080", "监听地址")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"version": version,
			"time":    time.Now().UTC().Format(time.RFC3339),
			"prod":    "disabled",
		})
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}

	log.Printf("k6p-server %s listening on %s (prod testing: disabled)", version, *addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("k6p-server: %v", err)
	}
}
