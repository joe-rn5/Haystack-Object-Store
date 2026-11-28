#!/usr/bin/env python3
"""Contract checks against the front end (stdlib only). Usage: python3 tests/smoke.py --base http://localhost:8080"""
import argparse
import json
import random
import re
import struct
import sys
import time
import urllib.request
import urllib.error
import zlib
from concurrent.futures import ThreadPoolExecutor


def make_png(w=200, h=150, seed=0):
    rnd = random.Random(seed)
    raw = b"".join(b"\x00" + rnd.randbytes(w * 3) for _ in range(h))

    def chunk(t, d):
        c = struct.pack(">I", len(d)) + t + d
        return c + struct.pack(">I", zlib.crc32(t + d))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b""))


def http(method, url, body=None, headers=None, timeout=15):
    req = urllib.request.Request(url, data=body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, dict(r.headers), r.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()


def upload(base, png):
    st, _, body = http("POST", f"{base}/photos", png, {"Content-Type": "image/png"})
    assert st == 201, f"upload status {st}"
    return json.loads(body)["id"]


def metric(base, name):
    text = http("GET", f"{base}/metrics")[2].decode()
    m = re.search(rf"^{re.escape(name)}(?:\{{[^}}]*\}})? ([0-9.eE+-]+)$", text, re.M)
    return float(m.group(1)) if m else 0.0


def run(base):
    results = []

    def check(name, fn):
        try:
            fn()
            results.append((name, True, ""))
            print(f"PASS  {name}")
        except Exception as e:
            results.append((name, False, repr(e)))
            print(f"FAIL  {name}: {e!r}")

    state = {}

    def health():
        assert http("GET", f"{base}/healthz")[0] == 200

    def upload_read():
        pid = upload(base, make_png(seed=1))
        state["id"] = pid
        s1, h1, full = http("GET", f"{base}/photos/{pid}?size=full")
        s2, h2, thumb = http("GET", f"{base}/photos/{pid}?size=thumb")
        assert s1 == s2 == 200
        assert h1["Content-Type"].startswith("image/") and h2["Content-Type"].startswith("image/")
        assert len(thumb) < len(full), (len(thumb), len(full))

    def unknown():
        assert http("GET", f"{base}/photos/{'0' * 32}?size=full")[0] == 404
        assert http("GET", f"{base}/photos/nope?size=thumb")[0] == 404

    def bulk():
        ids = [upload(base, make_png(80, 60, seed=100 + i)) for i in range(50)]
        assert len(set(ids)) == 50
        for _ in range(2):
            first = [http("GET", f"{base}/photos/{i}?size=full")[2] for i in ids]
            state.setdefault("bulk", first)
            assert first == state["bulk"]

    def cache_hits():
        pid = state["id"]
        http("GET", f"{base}/photos/{pid}?size=full")
        before = metric(base, "haystack_cache_hits_total")
        for _ in range(3):
            http("GET", f"{base}/photos/{pid}?size=full")
        assert metric(base, "haystack_cache_hits_total") > before

    def concurrent():
        pid = state["id"]
        want = http("GET", f"{base}/photos/{pid}?size=full")[2]
        lat = []

        def one(_):
            t = time.time()
            st, _, b = http("GET", f"{base}/photos/{pid}?size=full")
            lat.append(time.time() - t)
            assert st == 200 and b == want
        with ThreadPoolExecutor(16) as ex:
            list(ex.map(one, range(200)))
        lat.sort()
        print(f"      p50={lat[100] * 1000:.1f} ms  p99={lat[197] * 1000:.1f} ms")

    def delete():
        pid = upload(base, make_png(seed=7))
        for size in ("full", "thumb"):
            assert http("GET", f"{base}/photos/{pid}?size={size}")[0] == 200     # warm the cache
        assert http("DELETE", f"{base}/photos/{pid}")[0] in (200, 204)
        for size in ("full", "thumb"):
            assert http("GET", f"{base}/photos/{pid}?size={size}")[0] == 404

    for name, fn in [("health", health), ("upload and read", upload_read), ("unknown id", unknown),
                     ("bulk upload", bulk), ("cache hits", cache_hits), ("concurrent reads", concurrent),
                     ("delete", delete)]:
        check(name, fn)
    return results


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default="http://localhost:8080")
    ap.add_argument("--json")
    a = ap.parse_args()
    res = run(a.base)
    if a.json:
        json.dump([{"check": n, "ok": ok, "error": e} for n, ok, e in res], open(a.json, "w"), indent=2)
    sys.exit(0 if all(ok for _, ok, _ in res) else 1)
