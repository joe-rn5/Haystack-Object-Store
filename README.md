# Haystack-style photo object store (Go)
 
A photo service modeled on Facebook's Haystack paper (Beaver et al., OSDI 2010). One Go binary, four roles,
six containers on one Docker network (`haystack_net`).
 
| Container | Role | Code |
|---|---|---|
| `frontend` | proxy on :8080: web page, resizes uploads to full + thumb WebP, writes 2 replicas, serves reads, deletes | `frontend.go`, `index.html` |
| `dircache` | in-memory LRU cache in front of the directory (30 s TTL) | `cache.go` |
| `directory` | photo id -> stores + metadata (in memory + fsynced append-only log) | `directory.go` |
| `cache1` | in-memory LRU read-through cache in front of the stores | `cache.go` |
| `store1`, `store2` | append-only volume file + in-RAM index (one disk read per photo) | `store.go` |
 
`main.go` has the shared helpers and the dispatch (`haystack store|cache|directory|frontend|fetch`).
 
## Web page
Open http://localhost:8080 : upload photos, see thumbnails, and for every read whether it was a cache **HIT** or a **MISS from storeN**,
which stores hold the photo, live hit/miss counters and latency, and delete. Reads also carry `X-Served` and `X-Replicas` headers.
 
## Run
```
docker compose up -d --build --wait
python3 check.py smoke                      # API contract checks
python3 check.py failure --mode docker      # kill store / kill cache / partition store, writes results/ graph
docker compose down -v
```
`haystack.env` holds `BASE_URL`, `STORE_CONTAINERS`, `CACHE_CONTAINER`, `NETWORK`.
`vendor/` holds the two Go libraries (WebP encoder, image scaling) so the image builds without downloads.
Without Docker (needs Go 1.22): `python3 check.py failure --mode local`.
 
## API (front end :8080)
`POST /photos` (PNG body -> 201 `{"id":...}`), `GET /photos/{id}?size=full|thumb`, `DELETE /photos/{id}` (204),
`GET /healthz`, `GET /metrics`.
 
## Metrics and maintenance
`/haystack fetch <port> <path> [METHOD]` is a tiny curl built into the binary.
- frontend `/metrics`: `haystack_cache_hits_total`, `haystack_cache_misses_total`, `haystack_cache_bypass_total`,
  `haystack_read_latency_seconds{quantile="0.5"|"0.99"}`, `haystack_read_errors_total`
- store metrics: `docker exec store1 /haystack fetch 7000 /metrics` (`haystack_store_disk_ops_per_read`, `haystack_store_index_entries`, ...)
- reclaim space from deleted photos: `docker exec store1 /haystack fetch 7000 /compact POST`
## Multi-laptop demo
Run `store2` (and optionally `cache1`) on a second laptop (Tailscale/hotspot) and point `STORES` / `CACHE_URL`
of the front end at its address.
 