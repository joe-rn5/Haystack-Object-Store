# Lab 3 – Haystack-style photo object store (Go)

Six containers on one Docker network (`haystack_net`). Each service is one static Go binary (`cmd/<name>`).

| Container | Role | Code |
|---|---|---|
| `frontend` | web proxy on :8080, resizes uploads to full + thumb WebP, orchestrates reads/writes/deletes | `cmd/frontend` |
| `dircache` | in-memory LRU cache in front of the directory (30 s TTL) | `cmd/cache` |
| `directory` | photo id -> stores + metadata (in memory + fsynced append-only log on its own volume) | `cmd/directory` |
| `cache1` | in-memory LRU read-through cache in front of the stores | `cmd/cache` |
| `store1`, `store2` | **own code**: append-only volume file + in-RAM index (the Haystack Store) | `cmd/store` |

## Run
```
docker compose up -d --build --wait
python3 tests/smoke.py --base http://localhost:8080          # API contract checks (Python, stdlib only)
python3 tests/failure_tests.py --mode docker                  # kill store / kill cache / partition store + graph
docker compose down -v                                        # stop and delete volumes
```
`haystack.env` holds `BASE_URL`, `STORE_CONTAINERS`, `CACHE_CONTAINER`, `NETWORK` for the grader.
Dependencies are vendored (`vendor/`), so the image builds without fetching Go modules.
Without Docker (needs Go 1.22): `python3 tests/failure_tests.py --mode local` builds `bin/` and runs all nodes as local processes.
The course's `haystack_check.py` can be run against `http://localhost:8080` as usual.

## API (front end :8080)
`POST /photos` (PNG body, 201 `{"id":...}`), `GET /photos/{id}?size=full|thumb`, `DELETE /photos/{id}` (204),
`GET /healthz`, `GET /metrics`.

## Metrics and maintenance
Every binary has a tiny built-in client: `/app/<binary> fetch <path> [METHOD]`.
- frontend `/metrics`: `haystack_cache_hits_total`, `haystack_cache_misses_total`, `haystack_cache_bypass_total`,
  `haystack_read_latency_seconds{quantile="0.5"|"0.99"}`, `haystack_read_errors_total`
- store metrics: `docker exec store1 /app/store fetch /metrics` (`haystack_store_disk_ops_per_read`, `haystack_store_index_entries`, `haystack_store_volume_bytes`, `haystack_store_live_bytes`)
- reclaim space from deleted photos: `docker exec store1 /app/store fetch /compact POST`

## Multi-laptop demo
Put `store2` (and optionally `cache1`) on the second laptop with Tailscale/hotspot, and point `STORES` / `CACHE_URL`
in the front end's environment at that laptop's address. The grader uses the single-machine `docker-compose.yml`.
