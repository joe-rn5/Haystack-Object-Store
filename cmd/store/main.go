// Haystack Store: one append-only volume file + an in-memory index.
//
// Needle on disk:  header | key | data
//   header = magic(4) keylen(2) flags(1) datalen(4) crc32(4)   (flags=1 -> tombstone)
// Memory:  key -> (data offset, data length, crc, needle size)
// Read:    index lookup in RAM + ONE pread on the volume file.
// Restart: scan the volume file once and rebuild the index (tombstones remove keys).
// Compact: copy live needles to a new file, atomically rename it over the old one.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"haystack/internal/common"
)

const (
	magic     uint32 = 0xCAFEF00D
	hdrSize          = 15
	tombstone byte   = 1
)

var keyRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,100}$`)

type entry struct {
	off   int64
	dlen  uint32
	crc   uint32
	nsize int64
}

type Volume struct {
	mu          sync.Mutex
	path        string
	f           *os.File
	index       map[string]entry
	liveBytes   int64
	size        int64
	rebuildSecs float64
}

func encode(key string, flags byte, data []byte) []byte {
	rec := make([]byte, hdrSize+len(key)+len(data))
	binary.BigEndian.PutUint32(rec[0:], magic)
	binary.BigEndian.PutUint16(rec[4:], uint16(len(key)))
	rec[6] = flags
	binary.BigEndian.PutUint32(rec[7:], uint32(len(data)))
	binary.BigEndian.PutUint32(rec[11:], crc32.ChecksumIEEE(data))
	copy(rec[hdrSize:], key)
	copy(rec[hdrSize+len(key):], data)
	return rec
}

func OpenVolume(path string) (*Volume, error) {
	os.Remove(path + ".compact") // crashed mid-compaction: the old file is still intact
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	v := &Volume{path: path, f: f, index: map[string]entry{}}
	t := time.Now()
	if err := v.rebuild(); err != nil {
		return nil, err
	}
	v.rebuildSecs = time.Since(t).Seconds()
	return v, nil
}

// rebuild scans the whole file once. A torn last needle (crash mid-write) is truncated away.
func (v *Volume) rebuild() error {
	st, err := v.f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	rf, err := os.Open(v.path)
	if err != nil {
		return err
	}
	defer rf.Close()
	r := bufio.NewReaderSize(rf, 1<<20)
	hdr := make([]byte, hdrSize)
	var pos int64
	for pos+hdrSize <= size {
		if _, err := io.ReadFull(r, hdr); err != nil {
			break
		}
		klen := int64(binary.BigEndian.Uint16(hdr[4:]))
		flags := hdr[6]
		dlen := binary.BigEndian.Uint32(hdr[7:])
		crc := binary.BigEndian.Uint32(hdr[11:])
		end := pos + hdrSize + klen + int64(dlen)
		if binary.BigEndian.Uint32(hdr[0:]) != magic || end > size {
			break
		}
		kb := make([]byte, klen)
		if _, err := io.ReadFull(r, kb); err != nil {
			break
		}
		if _, err := r.Discard(int(dlen)); err != nil {
			break
		}
		key := string(kb)
		if old, ok := v.index[key]; ok {
			v.liveBytes -= old.nsize
			delete(v.index, key)
		}
		if flags != tombstone {
			v.index[key] = entry{pos + hdrSize + klen, dlen, crc, end - pos}
			v.liveBytes += end - pos
		}
		pos = end
	}
	if pos < size {
		if err := v.f.Truncate(pos); err != nil {
			return err
		}
	}
	v.size = pos
	return nil
}

// appendLocked writes one record and fsyncs; on failure it removes any partial record.
func (v *Volume) appendLocked(rec []byte) error {
	if _, err := v.f.Write(rec); err != nil {
		v.f.Truncate(v.size)
		return err
	}
	if err := v.f.Sync(); err != nil {
		return err
	}
	return nil
}

func (v *Volume) Put(key string, data []byte) error {
	rec := encode(key, 0, data)
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.appendLocked(rec); err != nil {
		return err
	}
	if old, ok := v.index[key]; ok {
		v.liveBytes -= old.nsize
	}
	v.index[key] = entry{v.size + hdrSize + int64(len(key)), uint32(len(data)), crc32.ChecksumIEEE(data), int64(len(rec))}
	v.liveBytes += int64(len(rec))
	v.size += int64(len(rec))
	return nil
}

// Get returns (nil, nil) when the key is unknown (no disk access in that case).
func (v *Volume) Get(key string) ([]byte, error) {
	v.mu.Lock()
	e, ok := v.index[key]
	if !ok {
		v.mu.Unlock()
		return nil, nil
	}
	buf := make([]byte, e.dlen)
	_, err := v.f.ReadAt(buf, e.off) // the single disk read
	v.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(buf) != e.crc {
		return nil, fmt.Errorf("crc mismatch for %s", key)
	}
	return buf, nil
}

func (v *Volume) Delete(key string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.index[key]
	if !ok {
		return nil
	}
	rec := encode(key, tombstone, nil)
	if err := v.appendLocked(rec); err != nil {
		return err
	}
	delete(v.index, key)
	v.liveBytes -= e.nsize
	v.size += int64(len(rec))
	return nil
}

func (v *Volume) Compact() (int64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	tmp := v.path + ".compact"
	out, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	w := bufio.NewWriterSize(out, 1<<20)
	newIndex := make(map[string]entry, len(v.index))
	var pos int64
	for key, e := range v.index {
		buf := make([]byte, e.dlen)
		if _, err := v.f.ReadAt(buf, e.off); err != nil {
			out.Close()
			os.Remove(tmp)
			return 0, err
		}
		rec := encode(key, 0, buf)
		w.Write(rec)
		newIndex[key] = entry{pos + hdrSize + int64(len(key)), e.dlen, e.crc, int64(len(rec))}
		pos += int64(len(rec))
	}
	flushErr := w.Flush()
	if flushErr == nil {
		flushErr = out.Sync()
	}
	out.Close()
	if flushErr != nil {
		os.Remove(tmp)
		return 0, flushErr
	}
	if err := os.Rename(tmp, v.path); err != nil {
		return 0, err
	}
	v.f.Close()
	if v.f, err = os.OpenFile(v.path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644); err != nil {
		return 0, err
	}
	freed := v.size - pos
	v.size, v.index, v.liveBytes = pos, newIndex, pos
	return freed, nil
}

func (v *Volume) snapshot() (entries int, size, live int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.index), v.size, v.liveBytes
}

func main() {
	common.HandleSubcommands("7000")
	dir := common.Env("DATA_DIR", "/data")
	os.MkdirAll(dir, 0o755)
	vol, err := OpenVolume(filepath.Join(dir, "volume.dat"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	n, _, _ := vol.snapshot()
	fmt.Printf("rebuilt index: %d objects in %.3fs\n", n, vol.rebuildSecs)
	stats := common.NewCounters()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { common.Text(w, 200, "ok") })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		entries, size, live := vol.snapshot()
		perRead := 0.0
		if reads := stats.Get("haystack_store_reads_total"); reads > 0 {
			perRead = stats.Get("haystack_store_disk_reads_total") / reads
		}
		common.Text(w, 200, stats.Render(map[string]float64{
			"haystack_store_index_entries":     float64(entries),
			"haystack_store_volume_bytes":      float64(size),
			"haystack_store_live_bytes":        float64(live),
			"haystack_store_rebuild_seconds":   vol.rebuildSecs,
			"haystack_store_disk_ops_per_read": perRead,
		}))
	})
	mux.HandleFunc("POST /compact", func(w http.ResponseWriter, r *http.Request) {
		freed, err := vol.Compact()
		if err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		b, _ := json.Marshal(map[string]int64{"freed_bytes": freed})
		common.Reply(w, 200, "application/json", b)
	})
	mux.HandleFunc("GET /needle/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if !keyRe.MatchString(key) {
			common.Text(w, 400, "bad key")
			return
		}
		stats.Inc("haystack_store_reads_total")
		data, err := vol.Get(key)
		if err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		if data == nil {
			common.Text(w, 404, "not found")
			return
		}
		stats.Inc("haystack_store_disk_reads_total")
		common.Reply(w, 200, "application/octet-stream", data)
	})
	mux.HandleFunc("PUT /needle/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if !keyRe.MatchString(key) {
			common.Text(w, 400, "bad key")
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
		if err != nil {
			common.Text(w, 400, err.Error())
			return
		}
		if err := vol.Put(key, data); err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		stats.Inc("haystack_store_writes_total")
		common.Text(w, 201, "stored")
	})
	mux.HandleFunc("DELETE /needle/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if !keyRe.MatchString(key) {
			common.Text(w, 400, "bad key")
			return
		}
		if err := vol.Delete(key); err != nil {
			common.Text(w, 500, err.Error())
			return
		}
		stats.Inc("haystack_store_deletes_total")
		w.WriteHeader(204)
	})
	common.Serve("7000", mux)
}
