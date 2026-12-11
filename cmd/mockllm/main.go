// Command mockllm runs the mock provider, so the gateway can be tried with no
// API key and no bill.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/pritichaudhariii/tollgate/internal/mock"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9101", "address to listen on")
	ttfb := flag.Duration("ttfb", 150*time.Millisecond, "time to first byte")
	perToken := flag.Duration("per-token", 8*time.Millisecond, "generation time per token")
	flag.Parse()

	provider := &mock.Server{TTFB: *ttfb, PerToken: *perToken, ChunkTokens: 4}
	server := &http.Server{Addr: *listen, Handler: provider, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("mock provider on http://%s/v1/chat/completions", *listen)
	log.Fatal(server.ListenAndServe())
}
