// Haystack photo store: one binary, four services.
//
//	haystack store | cache | directory | frontend      run a node
//	haystack fetch <port> <path> [METHOD]               tiny curl (Docker healthchecks, metrics)
//
// The helpers shared by all services (counters, HTTP client, server) live in this file.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"
)

func Env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ---- counters (Prometheus text) ----

type Counters struct {
	mu sync.Mutex
	v  map[string]float64
}

func NewCounters() *Counters { return &Counters{v: map[string]float64{}} }

func (c *Counters) Inc(name string) { c.Add(name, 1) }

func (c *Counters) Add(name string, n float64) {
	c.mu.Lock()
	c.v[name] += n
	c.mu.Unlock()
}

func (c *Counters) Get(name string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v[name]
}

// Render prints counters plus extra gauges; real counters win over extra defaults.
func (c *Counters) Render(extra map[string]float64) string {
	items := map[string]float64{}
	for k, v := range extra {
		items[k] = v
	}
	c.mu.Lock()
	for k, v := range c.v {
		items[k] = v
	}
	c.mu.Unlock()
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", k, strconv.FormatFloat(items[k], 'f', -1, 64))
	}
	return b.String()
}

// ---- HTTP client ----

var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// Call returns status, headers, body. err is non-nil for connection problems and timeouts.
func Call(method, url string, body []byte, timeout time.Duration) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data, err
}

func Reply(w http.ResponseWriter, code int, ctype string, body []byte) {
	w.Header().Set("Content-Type", ctype)
	w.WriteHeader(code)
	w.Write(body)
}

func Text(w http.ResponseWriter, code int, s string) { Reply(w, code, "text/plain", []byte(s)) }

// ---- process helpers ----

func runFetch() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: haystack fetch <port> <path> [METHOD]")
		os.Exit(2)
	}
	method := "GET"
	if len(os.Args) > 4 {
		method = os.Args[4]
	}
	st, _, data, err := Call(method, "http://127.0.0.1:"+os.Args[2]+os.Args[3], nil, 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Stdout.Write(data)
	if st >= 300 {
		os.Exit(1)
	}
	os.Exit(0)
}

func main() {
	roles := map[string]func(){"store": runStore, "cache": runCache, "directory": runDirectory,
		"frontend": runFrontend, "fetch": runFetch}
	if len(os.Args) < 2 || roles[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: haystack store|cache|directory|frontend|fetch")
		os.Exit(2)
	}
	roles[os.Args[1]]()
}

func Serve(defaultPort string, h http.Handler) {
	port := Env("PORT", defaultPort)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT) // PID 1 in a container needs an explicit handler
	go func() { <-sig; os.Exit(0) }()
	srv := &http.Server{Addr: ":" + port, Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second}
	fmt.Println("listening on :" + port)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
