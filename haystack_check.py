#!/usr/bin/env python3
"""Black-box checker for Project 3 (Haystack object store).

Works against any submission that follows the shared HTTP interface:
  POST   /photos                      body = PNG bytes -> 201 {"id": "..."}
  GET    /photos/{id}?size=full|thumb -> 200 image bytes, 404 if unknown/deleted
  DELETE /photos/{id}                 -> 204 (or 200)
  GET    /healthz                     -> 200 when reads can be served
  GET    /metrics                     -> Prometheus text with
                                        haystack_cache_hits_total and
                                        haystack_cache_misses_total

Fault tests use the docker CLI and are skipped unless --stores / --cache /
--network are given. Standard library only, Python 3.9+.

Example:
  python3 haystack_check.py --base http://localhost:8080 \
      --stores store1,store2 --cache cache1 --network haystack_net \
      --json result.json
"""
import argparse
import hashlib
import json
import random
import re
import statistics
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request
import zlib
from concurrent.futures import ThreadPoolExecutor


# ---------- helpers ----------

def make_png(w, h, seed):
    """Noisy RGB PNG: incompressible, so a thumbnail is clearly smaller."""
    rnd = random.Random(seed)
    raw = b"".join(b"\x00" + rnd.randbytes(w * 3) for _ in range(h))

    def chunk(tag, data):
        body = tag + data
        return struct.pack(">I", len(data)) + body + struct.pack(">I", zlib.crc32(body) & 0xFFFFFFFF)

    return (b"\x89PNG\r\n\x1a\n"
            + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw, 1))
            + chunk(b"IEND", b""))


def http(method, url, body=None, headers=None, timeout=15):
    req = urllib.request.Request(url, data=body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read(), dict(r.headers)
    except urllib.error.HTTPError as e:
        return e.code, e.read(), dict(e.headers)
    except Exception as e:  # connection refused, timeout, ...
        return 0, str(e).encode(), {}


def sha(b):
    return hashlib.sha256(b).hexdigest()


def docker(*args):
    p = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=120)
    if p.returncode != 0:
        raise AssertionError(f"docker {' '.join(args)} failed: {p.stderr.strip()[:200]}")
    return p.stdout


class Ctx:
    def __init__(self, a):
        self.a = a
        self.base = a.base.rstrip("/")
        self.stores = [s for s in a.stores.split(",") if s]
        self.cache = a.cache
        self.network = a.network
        self.hashes = {}      # id -> sha256 of full-size read
        self.deleted_id = None

    def upload(self, png):
        s, b, _ = http("POST", f"{self.base}/photos", png, {"Content-Type": "image/png"})
        assert s == 201, f"upload returned {s}, expected 201: {b[:120]!r}"
        pid = json.loads(b).get("id")
        assert isinstance(pid, str) and pid, "upload response has no string 'id'"
        return pid

    def read(self, pid, size="full", retries=0):
        for i in range(retries + 1):
            s, b, h = http("GET", f"{self.base}/photos/{pid}?size={size}")
            if s == 200 or i == retries:
                return s, b, h
            time.sleep(1)

    def metric(self, name):
        s, b, _ = http("GET", f"{self.base}/metrics")
        if s != 200:
            return None
        total, found = 0.0, False
        for line in b.decode(errors="replace").splitlines():
            m = re.match(r"^%s(\{[^}]*\})?\s+([0-9.eE+-]+)" % re.escape(name), line)
            if m:
                total += float(m.group(2))
                found = True
        return total if found else None

    def wait_healthy(self, timeout=60):
        end = time.time() + timeout
        while time.time() < end:
            if http("GET", f"{self.base}/healthz", timeout=3)[0] == 200:
                return
            time.sleep(1)
        raise AssertionError(f"/healthz not 200 after {timeout}s")

    def read_all_ok(self, retries=3):
        """Every recorded photo must still be readable with identical bytes."""
        bad = []
        with ThreadPoolExecutor(8) as ex:
            res = list(ex.map(lambda p: (p, self.read(p, retries=retries)), self.hashes))
        for pid, (s, b, _) in res:
            if s != 200 or sha(b) != self.hashes[pid]:
                bad.append((pid, s))
        assert not bad, f"{len(bad)}/{len(res)} photos unreadable or changed, e.g. {bad[:3]}"


# ---------- checks ----------

def t_health(c):
    s, _, _ = http("GET", f"{c.base}/healthz")
    assert s == 200, f"/healthz returned {s}"


def t_roundtrip(c):
    pid = c.upload(make_png(256, 256, 1))
    s, full, h = c.read(pid, "full")
    assert s == 200 and full, f"full read returned {s}"
    ctype = {k.lower(): v for k, v in h.items()}.get("content-type", "")
    assert ctype.startswith("image/"), f"Content-Type is {ctype!r}, expected image/*"
    s, thumb, _ = c.read(pid, "thumb")
    assert s == 200 and thumb, f"thumb read returned {s}"
    assert len(thumb) < len(full), f"thumb ({len(thumb)} B) not smaller than full ({len(full)} B)"


def t_unknown(c):
    s, _, _ = c.read("no-such-photo-%d" % random.randrange(10**9))
    assert s == 404, f"unknown id returned {s}, expected 404"


def t_bulk(c):
    n = c.a.photos
    pngs = [make_png(128, 128, 100 + i) for i in range(n)]
    with ThreadPoolExecutor(8) as ex:
        ids = list(ex.map(c.upload, pngs))
    assert len(set(ids)) == n, "duplicate ids returned by upload"
    with ThreadPoolExecutor(8) as ex:
        first = list(ex.map(lambda p: c.read(p), ids))
        second = list(ex.map(lambda p: c.read(p), ids))
    for pid, (s1, b1, _), (s2, b2, _) in zip(ids, first, second):
        assert s1 == 200 and s2 == 200, f"read of {pid} returned {s1}/{s2}"
        assert sha(b1) == sha(b2), f"two reads of {pid} returned different bytes"
        c.hashes[pid] = sha(b1)
    return f"{n} photos uploaded and read back twice"


def t_cache_hits(c):
    pid = next(iter(c.hashes))
    c.read(pid)
    before = c.metric("haystack_cache_hits_total")
    assert before is not None, "/metrics missing haystack_cache_hits_total"
    assert c.metric("haystack_cache_misses_total") is not None, "/metrics missing haystack_cache_misses_total"
    for _ in range(5):
        c.read(pid)
    after = c.metric("haystack_cache_hits_total")
    assert after >= before + 5, f"cache hits went {before} -> {after} after 5 repeat reads"


def t_concurrent(c):
    ids = list(c.hashes)
    work = [ids[i % len(ids)] for i in range(200)]

    def one(pid):
        t = time.time()
        s, b, _ = c.read(pid)
        return time.time() - t, s, sha(b) if s == 200 else None, pid

    with ThreadPoolExecutor(16) as ex:
        res = list(ex.map(one, work))
    bad = [r for r in res if r[1] != 200 or r[2] != c.hashes[r[3]]]
    assert not bad, f"{len(bad)}/200 concurrent reads failed or returned wrong bytes"
    lat = sorted(r[0] * 1000 for r in res)
    return f"p50 {statistics.median(lat):.0f} ms, p99 {lat[int(len(lat) * .99) - 1]:.0f} ms"


def t_delete(c):
    pid = c.upload(make_png(128, 128, 999))
    assert c.read(pid)[0] == 200, "fresh photo not readable"
    c.read(pid)  # warm the cache
    s, _, _ = http("DELETE", f"{c.base}/photos/{pid}")
    assert s in (200, 204), f"DELETE returned {s}"
    for size in ("full", "thumb"):
        s = c.read(pid, size)[0]
        assert s == 404, f"deleted photo ({size}) returned {s}, expected 404 (stale cache?)"
    c.deleted_id = pid


def t_restart_stores(c):
    for name in c.stores:
        docker("restart", name)
    c.wait_healthy()
    c.read_all_ok(retries=10)
    if c.deleted_id:
        s = c.read(c.deleted_id)[0]
        assert s == 404, f"deleted photo came back after store restart (got {s})"


def t_store_kill(c):
    victim = c.stores[0]
    docker("kill", victim)
    try:
        time.sleep(2)
        c.read_all_ok(retries=5)  # served from another replica
    finally:
        docker("start", victim)
    c.wait_healthy()
    c.read_all_ok(retries=10)


def t_cache_kill(c):
    docker("kill", c.cache)
    try:
        time.sleep(2)
        c.read_all_ok(retries=5)  # must fall through to the store
    finally:
        docker("start", c.cache)
    c.wait_healthy()
    c.read_all_ok(retries=10)


def t_partition(c):
    victim = c.stores[0]
    docker("network", "disconnect", c.network, victim)
    try:
        time.sleep(2)
        c.read_all_ok(retries=5)
    finally:
        docker("network", "connect", c.network, victim)
    c.wait_healthy()
    c.read_all_ok(retries=10)


CHECKS = [
    # (name, function, needs) where needs is a tuple of Ctx attributes that must be set
    ("health", t_health, ()),
    ("upload + read full/thumb", t_roundtrip, ()),
    ("unknown id -> 404", t_unknown, ()),
    ("bulk upload + consistent reads", t_bulk, ()),
    ("cache hits counted in /metrics", t_cache_hits, ()),
    ("200 concurrent reads", t_concurrent, ()),
    ("delete (incl. warm cache)", t_delete, ()),
    ("restart all stores", t_restart_stores, ("stores",)),
    ("kill one store", t_store_kill, ("stores",)),
    ("kill cache", t_cache_kill, ("cache",)),
    ("partition one store", t_partition, ("stores", "network")),
]


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--base", default="http://localhost:8080")
    ap.add_argument("--stores", default="", help="comma-separated photo store container names")
    ap.add_argument("--cache", default="", help="cache container name")
    ap.add_argument("--network", default="", help="docker network shared by the nodes")
    ap.add_argument("--photos", type=int, default=50)
    ap.add_argument("--json", default="", help="write results to this file")
    ap.add_argument("--only", default="", help="run only checks whose name contains this text")
    a = ap.parse_args()
    c = Ctx(a)

    results = []
    for name, fn, needs in CHECKS:
        if a.only and a.only not in name:
            continue
        t0 = time.time()
        missing = [n for n in needs if not getattr(c, n)]
        if missing:
            status, detail = "SKIP", "needs --" + ", --".join(missing)
        elif name != "health" and not c.hashes and name not in ("upload + read full/thumb", "unknown id -> 404", "bulk upload + consistent reads", "delete (incl. warm cache)"):
            status, detail = "SKIP", "needs the bulk upload check to pass first"
        else:
            try:
                detail = fn(c) or ""
                status = "PASS"
            except AssertionError as e:
                status, detail = "FAIL", str(e)
            except Exception as e:
                status, detail = "FAIL", f"{type(e).__name__}: {e}"
        results.append({"name": name, "status": status, "detail": detail, "seconds": round(time.time() - t0, 1)})
        print(f"{status:5} {name}  ({results[-1]['seconds']}s)  {detail}", flush=True)

    summary = {s: sum(r["status"] == s for r in results) for s in ("PASS", "FAIL", "SKIP")}
    print(f"\n{summary['PASS']} passed, {summary['FAIL']} failed, {summary['SKIP']} skipped")
    if a.json:
        with open(a.json, "w") as f:
            json.dump({"summary": summary, "results": results}, f, indent=2)
    sys.exit(1 if summary["FAIL"] else 0)


if __name__ == "__main__":
    main()
