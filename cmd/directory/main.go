// Directory: photo id -> which stores hold it + application metadata.
// Held in memory; every change is first appended (and fsynced) to a log file on the node's own volume,
// and the log is replayed when the node starts.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"haystack/internal/common"
)

type Record struct {
	ID         string   `json:"id"`
	Stores     []string `json:"stores"`
	FullBytes  int      `json:"full_bytes"`
	ThumbBytes int      `json:"thumb_bytes"`
	Created    float64  `json:"created"`
}

type logLine struct {
	Op string `json:"op"` // "put" or "del"
	Record
}

type Directory struct {
	mu      sync.Mutex
	f       *os.File
	recs    map[string]Record
	deleted int
}

func OpenDirectory(path string) (*Directory, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	d := &Directory{f: f, recs: map[string]Record{}}
	rf, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer rf.Close()
	r := bufio.NewReaderSize(rf, 1<<20)
	var good int64
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // io.EOF with a partial line = torn write: ignore it
			break
		}
		var l logLine
		if json.Unmarshal(line, &l) != nil {
			break
		}
		if l.Op == "put" {
			d.recs[l.ID] = l.Record
		} else if _, ok := d.recs[l.ID]; ok {
			delete(d.recs, l.ID)
			d.deleted++
		}
		good += int64(len(line))
	}
	if st, _ := f.Stat(); st != nil && st.Size() > good {
		f.Truncate(good)
	}
	return d, nil
}

func (d *Directory) logLocked(l logLine) error {
	b, _ := json.Marshal(l)
	if _, err := d.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return d.f.Sync()
}

func (d *Directory) Put(rec Record) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.logLocked(logLine{"put", rec}); err != nil {
		return err
	}
	d.recs[rec.ID] = rec
	return nil
}

func (d *Directory) Get(id string) (Record, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.recs[id]
	return r, ok
}

func (d *Directory) Delete(id string) (Record, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.recs[id]
	if !ok {
		return r, false, nil
	}
	if err := d.logLocked(logLine{Op: "del", Record: Record{ID: id}}); err != nil {
		return r, true, err
	}
	delete(d.recs, id)
	d.deleted++
	return r, true, nil
}

func main() {
	common.HandleSubcommands("9000")
	dir := common.Env("DATA_DIR", "/data")
	os.MkdirAll(dir, 0o755)
	d, err := OpenDirectory(filepath.Join(dir, "directory.log"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("replayed log: %d live photos\n", len(d.recs))
	stats := common.NewCounters()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { common.Text(w, 200, "ok") })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		live, dead := len(d.recs), d.deleted
		d.mu.Unlock()
		common.Text(w, 200, stats.Render(map[string]float64{
			"haystack_directory_photos_live": float64(live), "haystack_directory_photos_deleted": float64(dead)}))
	})
	mux.HandleFunc("PUT /photos/{id}", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		var rec Record
		if json.Unmarshal(body, &rec) != nil {
			common.Text(w, 400, "bad json")
			return
		}
		rec.ID = r.PathValue("id")
		rec.Created = float64(time.Now().UnixNano()) / 1e9
		if err := d.Put(rec); err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		stats.Inc("haystack_directory_writes_total")
		common.Text(w, 201, "ok")
	})
	mux.HandleFunc("GET /photos/{id}", func(w http.ResponseWriter, r *http.Request) {
		stats.Inc("haystack_directory_lookups_total")
		rec, ok := d.Get(r.PathValue("id"))
		if !ok {
			common.Text(w, 404, "not found")
			return
		}
		b, _ := json.Marshal(rec)
		common.Reply(w, 200, "application/json", b)
	})
	mux.HandleFunc("DELETE /photos/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok, err := d.Delete(r.PathValue("id"))
		if err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		if !ok {
			common.Text(w, 404, "not found")
			return
		}
		b, _ := json.Marshal(rec)
		common.Reply(w, 200, "application/json", b)
	})
	common.Serve("9000", mux)
}
