// Front end / proxy. Talks to: directory (+dircache), photo cache, stores.
//
// Upload : image -> full + thumb WebP -> write both to every store (parallel) -> record in directory.
// Read   : directory lookup (via dircache) -> photo cache (read-through to stores) -> bytes.
// Delete : directory first (source of truth) -> invalidate caches -> tombstone on stores.
package main

import (
	"bytes"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HugoSmits86/nativewebp"
	xdraw "golang.org/x/image/draw"

	"haystack/internal/common"
)

const (
	storeDownFor = 10 * time.Second // a failed store is tried last for this long
	cacheDownFor = 2 * time.Second  // caches are optional and cheap to retry
)

var (
	directoryURL = common.Env("DIRECTORY_URL", "http://directory:9000")
	dircacheURL  = common.Env("DIRCACHE_URL", "http://dircache:6000")
	cacheURL     = common.Env("CACHE_URL", "http://cache1:6000")
	storeNames   []string
	storeURLs    = map[string]string{}
	stats        = common.NewCounters()
	idRe         = regexp.MustCompile(`^[0-9a-f]{32}$`)

	errNotFound    = errors.New("not found")
	errUnavailable = errors.New("unavailable")

	downMu    sync.Mutex
	downUntil = map[string]time.Time{}

	latMu     sync.Mutex
	latencies = make([]float64, 0, 2000)
	latNext   int
)

type Record struct {
	ID         string   `json:"id"`
	Stores     []string `json:"stores"`
	FullBytes  int      `json:"full_bytes"`
	ThumbBytes int      `json:"thumb_bytes"`
}

// ---- failure tracking ----

func markDown(name string) {
	d := storeDownFor
	if name == "cache" || name == "dircache" {
		d = cacheDownFor
	}
	downMu.Lock()
	downUntil[name] = time.Now().Add(d)
	downMu.Unlock()
}

func isUp(name string) bool {
	downMu.Lock()
	defer downMu.Unlock()
	return !time.Now().Before(downUntil[name])
}

// ordered: healthy stores first (shuffled for balance), recently failed ones last.
func ordered(names []string) []string {
	var up, down []string
	for _, n := range names {
		if isUp(n) {
			up = append(up, n)
		} else {
			down = append(down, n)
		}
	}
	rand.Shuffle(len(up), func(i, j int) { up[i], up[j] = up[j], up[i] })
	return append(up, down...)
}

func observe(d time.Duration) {
	latMu.Lock()
	defer latMu.Unlock()
	if len(latencies) < cap(latencies) {
		latencies = append(latencies, d.Seconds())
	} else {
		latencies[latNext%cap(latencies)] = d.Seconds()
		latNext++
	}
}

func quantile(p float64) float64 {
	latMu.Lock()
	cp := append([]float64(nil), latencies...)
	latMu.Unlock()
	if len(cp) == 0 {
		return 0
	}
	sort.Float64s(cp)
	return cp[min(len(cp)-1, int(p*float64(len(cp))))]
}

// ---- images ----

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	xdraw.Draw(dst, dst.Bounds(), src, b.Min, xdraw.Src)
	return dst
}

func scaleTo(src *image.NRGBA, maxSide int) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	m := max(w, h)
	if m <= maxSide {
		return src
	}
	dst := image.NewNRGBA(image.Rect(0, 0, max(1, w*maxSide/m), max(1, h*maxSide/m)))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
	return dst
}

func encodeWebP(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	if err := nativewebp.Encode(&b, img, nil); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// makeSizes returns the full (max 1600 px) and thumb (max 96 px, at most half the original) WebP bytes.
func makeSizes(img image.Image) (full, thumb []byte, err error) {
	src := toNRGBA(img)
	m := max(src.Bounds().Dx(), src.Bounds().Dy())
	if full, err = encodeWebP(scaleTo(src, 1600)); err != nil {
		return
	}
	thumb, err = encodeWebP(scaleTo(src, max(8, min(96, m/2))))
	return
}

// ---- reads ----

func lookup(pid string) (*Record, error) {
	if !idRe.MatchString(pid) {
		return nil, errNotFound
	}
	origin := directoryURL + "/photos/" + pid
	if isUp("dircache") {
		st, hdr, body, err := common.Call("GET", dircacheURL+"/obj/dir_"+pid+"?ttl=30&origin="+url.QueryEscape(origin), nil, 5*time.Second)
		if err != nil {
			markDown("dircache")
		} else {
			switch st {
			case 200:
				if hdr.Get("X-Cache") == "HIT" {
					stats.Inc("haystack_dircache_hits_total")
				} else {
					stats.Inc("haystack_dircache_misses_total")
				}
				return parseRecord(body)
			case 404:
				return nil, errNotFound
			}
			return nil, errUnavailable
		}
	}
	st, _, body, err := common.Call("GET", origin, nil, 3*time.Second)
	if err != nil {
		return nil, errUnavailable
	}
	switch st {
	case 200:
		return parseRecord(body)
	case 404:
		return nil, errNotFound
	}
	return nil, errUnavailable
}

func parseRecord(body []byte) (*Record, error) {
	var r Record
	if json.Unmarshal(body, &r) != nil {
		return nil, errUnavailable
	}
	return &r, nil
}

func fetchPhoto(pid, size string, rec *Record) ([]byte, error) {
	var names []string
	for _, n := range ordered(rec.Stores) {
		if _, ok := storeURLs[n]; ok {
			names = append(names, n)
		}
	}
	key := pid + "_" + size
	origins := make([]string, len(names))
	q := url.Values{}
	for i, n := range names {
		origins[i] = storeURLs[n] + "/needle/" + key
		q.Add("origin", origins[i])
	}
	if isUp("cache") {
		st, hdr, body, err := common.Call("GET", cacheURL+"/obj/"+key+"?"+q.Encode(), nil, 5*time.Second)
		if err != nil {
			markDown("cache")
		} else {
			for _, s := range strings.Split(hdr.Get("X-Failed"), ",") {
				if i, err := strconv.Atoi(s); err == nil && i < len(names) {
					markDown(names[i])
				}
			}
			switch st {
			case 200:
				if hdr.Get("X-Cache") == "HIT" {
					stats.Inc("haystack_cache_hits_total")
				} else {
					stats.Inc("haystack_cache_misses_total")
				}
				return body, nil
			case 404:
				return nil, errNotFound
			}
			return nil, errUnavailable
		}
	}
	stats.Inc("haystack_cache_bypass_total") // cache is down: go straight to the stores
	notFound := false
	for i, o := range origins {
		st, _, body, err := common.Call("GET", o, nil, 1500*time.Millisecond)
		if err != nil {
			markDown(names[i])
			continue
		}
		if st == 200 {
			return body, nil
		}
		notFound = notFound || st == 404
	}
	if notFound {
		return nil, errNotFound
	}
	return nil, errUnavailable
}

// ---- handlers ----

func handleRead(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	size := r.URL.Query().Get("size")
	if size == "" {
		size = "full"
	}
	if size != "full" && size != "thumb" {
		common.Text(w, 400, "size must be full or thumb")
		return
	}
	stats.Inc("haystack_reads_total")
	pid := r.PathValue("id")
	rec, err := lookup(pid)
	var data []byte
	if err == nil {
		data, err = fetchPhoto(pid, size, rec)
	}
	if errors.Is(err, errUnavailable) {
		stats.Inc("haystack_read_errors_total")
		common.Text(w, 503, "service unavailable")
		return
	}
	observe(time.Since(t0))
	if err != nil {
		common.Text(w, 404, "not found")
		return
	}
	common.Reply(w, 200, "image/webp", data)
}

func writeReplica(name, pid string, full, thumb []byte) bool {
	for _, p := range []struct {
		size string
		data []byte
	}{{"full", full}, {"thumb", thumb}} {
		st, _, _, err := common.Call("PUT", storeURLs[name]+"/needle/"+pid+"_"+p.size, p.data, 3*time.Second)
		if err != nil || st != 201 {
			markDown(name)
			return false
		}
	}
	return true
}

func handleUpload(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		common.Text(w, 400, "bad body")
		return
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		common.Text(w, 400, "not a valid image")
		return
	}
	full, thumb, err := makeSizes(img)
	if err != nil {
		common.Text(w, 500, "encode failed")
		return
	}
	raw := make([]byte, 16)
	crand.Read(raw)
	pid := hex.EncodeToString(raw)

	oks := make([]bool, len(storeNames))
	var wg sync.WaitGroup
	for i, n := range storeNames {
		wg.Add(1)
		go func() { defer wg.Done(); oks[i] = writeReplica(n, pid, full, thumb) }()
	}
	wg.Wait()
	var ok []string
	for i, good := range oks {
		if good {
			ok = append(ok, storeNames[i])
		}
	}
	if len(ok) == 0 {
		common.Text(w, 503, "no store accepted the write")
		return
	}
	meta, _ := json.Marshal(Record{Stores: ok, FullBytes: len(full), ThumbBytes: len(thumb)})
	st, _, _, err := common.Call("PUT", directoryURL+"/photos/"+pid, meta, 3*time.Second)
	if err != nil || st != 201 {
		common.Text(w, 503, "directory unavailable")
		return
	}
	stats.Inc("haystack_uploads_total")
	b, _ := json.Marshal(map[string]string{"id": pid})
	common.Reply(w, 201, "application/json", b)
}

func handleDelete(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	if !idRe.MatchString(pid) {
		common.Text(w, 404, "not found")
		return
	}
	st, _, body, err := common.Call("DELETE", directoryURL+"/photos/"+pid, nil, 3*time.Second)
	if err != nil {
		common.Text(w, 503, "directory unavailable")
		return
	}
	if st == 404 {
		common.Text(w, 404, "not found")
		return
	}
	rec, perr := parseRecord(body)
	if perr != nil {
		common.Text(w, 503, "directory error")
		return
	}
	// invalidate caches (a cache that is down is empty; dircache entries also expire after 30 s)
	for _, u := range []string{dircacheURL + "/obj/dir_" + pid, cacheURL + "/obj/" + pid + "_full", cacheURL + "/obj/" + pid + "_thumb"} {
		common.Call("DELETE", u, nil, time.Second)
	}
	for _, name := range rec.Stores {
		for _, size := range []string{"full", "thumb"} {
			if base, ok := storeURLs[name]; ok {
				common.Call("DELETE", base+"/needle/"+pid+"_"+size, nil, 2*time.Second) // stale replica is hidden by the directory
			}
		}
	}
	stats.Inc("haystack_deletes_total")
	w.WriteHeader(204)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	if st, _, _, err := common.Call("GET", directoryURL+"/healthz", nil, time.Second); err == nil && st == 200 {
		for _, n := range storeNames {
			if st, _, _, err := common.Call("GET", storeURLs[n]+"/healthz", nil, time.Second); err == nil && st == 200 {
				common.Text(w, 200, "ok")
				return
			}
		}
	}
	common.Text(w, 503, "cannot serve reads")
}

func handleMetrics(w http.ResponseWriter, r *http.Request) {
	common.Text(w, 200, stats.Render(map[string]float64{
		`haystack_read_latency_seconds{quantile="0.5"}`:  quantile(0.5),
		`haystack_read_latency_seconds{quantile="0.99"}`: quantile(0.99),
		"haystack_read_latency_seconds_count":             stats.Get("haystack_reads_total"),
		"haystack_cache_hits_total":                       0,
		"haystack_cache_misses_total":                     0,
		"haystack_cache_bypass_total":                     0,
	}))
}

func main() {
	common.HandleSubcommands("8080")
	for _, p := range strings.Split(common.Env("STORES", "store1=http://store1:7000,store2=http://store2:7000"), ",") {
		if name, u, ok := strings.Cut(p, "="); ok {
			storeNames = append(storeNames, name)
			storeURLs[name] = u
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /metrics", handleMetrics)
	mux.HandleFunc("POST /photos", handleUpload)
	mux.HandleFunc("GET /photos/{id}", handleRead)
	mux.HandleFunc("DELETE /photos/{id}", handleDelete)
	common.Serve("8080", mux)
}
