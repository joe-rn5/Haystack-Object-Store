// Read-through in-memory LRU cache (used twice: photo cache and directory cache).
//
// GET /obj/{key}?origin=<url>&origin=<url>[&ttl=<seconds>]
//   hit  -> 200 + X-Cache: HIT
//   miss -> try the origins in order, cache the first 200, return it + X-Cache: MISS
//   404 only if every origin answered 404; otherwise 502 and X-Failed lists unreachable origins.
// DELETE /obj/{key} -> invalidate.
package main

import (
	"container/list"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"haystack/internal/common"
)

type item struct {
	key, ctype string
	data       []byte
	expires    time.Time // zero = never
}

type LRU struct {
	mu   sync.Mutex
	max  int64
	used int64
	ll   *list.List
	m    map[string]*list.Element
}

func (c *LRU) removeLocked(el *list.Element) {
	it := el.Value.(*item)
	c.ll.Remove(el)
	delete(c.m, it.key)
	c.used -= int64(len(it.data))
}

func (c *LRU) Get(key string) (*item, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		return nil, false
	}
	it := el.Value.(*item)
	if !it.expires.IsZero() && time.Now().After(it.expires) {
		c.removeLocked(el)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return it, true
}

// Put returns how many entries were evicted.
func (c *LRU) Put(key, ctype string, data []byte, ttl time.Duration) (evicted int) {
	if int64(len(data)) > c.max {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.removeLocked(el)
	}
	it := &item{key: key, ctype: ctype, data: data}
	if ttl > 0 {
		it.expires = time.Now().Add(ttl)
	}
	c.m[key] = c.ll.PushFront(it)
	c.used += int64(len(data))
	for c.used > c.max {
		c.removeLocked(c.ll.Back())
		evicted++
	}
	return evicted
}

func (c *LRU) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.removeLocked(el)
	}
}

func (c *LRU) stats() (entries int, used int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len(), c.used
}

func main() {
	common.HandleSubcommands("6000")
	maxBytes, _ := strconv.ParseInt(common.Env("CACHE_MAX_BYTES", "67108864"), 10, 64)
	originMs, _ := strconv.Atoi(common.Env("ORIGIN_TIMEOUT_MS", "1000"))
	originTimeout := time.Duration(originMs) * time.Millisecond
	cache := &LRU{max: maxBytes, ll: list.New(), m: map[string]*list.Element{}}
	stats := common.NewCounters()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { common.Text(w, 200, "ok") })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		n, used := cache.stats()
		common.Text(w, 200, stats.Render(map[string]float64{
			"haystack_cache_hits_total": 0, "haystack_cache_misses_total": 0,
			"haystack_cache_entries": float64(n), "haystack_cache_bytes": float64(used)}))
	})
	mux.HandleFunc("DELETE /obj/{key}", func(w http.ResponseWriter, r *http.Request) {
		cache.Delete(r.PathValue("key"))
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /obj/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if it, ok := cache.Get(key); ok {
			stats.Inc("haystack_cache_hits_total")
			w.Header().Set("X-Cache", "HIT")
			common.Reply(w, 200, it.ctype, it.data)
			return
		}
		stats.Inc("haystack_cache_misses_total")
		q := r.URL.Query()
		ttl, _ := strconv.Atoi(q.Get("ttl"))
		var failed []string
		notFound := 0
		for i, origin := range q["origin"] {
			status, hdr, data, err := common.Call("GET", origin, nil, originTimeout)
			if err != nil {
				failed = append(failed, strconv.Itoa(i))
				continue
			}
			switch status {
			case 200:
				ctype := hdr.Get("Content-Type")
				if n := cache.Put(key, ctype, data, time.Duration(ttl)*time.Second); n > 0 {
					stats.Add("haystack_cache_evictions_total", float64(n))
				}
				w.Header().Set("X-Cache", "MISS")
				w.Header().Set("X-Failed", strings.Join(failed, ","))
				common.Reply(w, 200, ctype, data)
				return
			case 404:
				notFound++
			default:
				failed = append(failed, strconv.Itoa(i))
			}
		}
		w.Header().Set("X-Failed", strings.Join(failed, ","))
		if len(failed) == 0 && notFound > 0 {
			common.Text(w, 404, "not found")
			return
		}
		common.Text(w, 502, "origins unavailable")
	})
	common.Serve("6000", mux)
}
