#!/usr/bin/env python3
"""All checks in one file (Python standard library only; matplotlib optional, for the graph).

  python3 check.py smoke   [--base http://localhost:8080]   API contract checks
  python3 check.py failure [--mode docker|local]            kill store / kill cache / partition store + graph
                                                            (local = all nodes as local processes, needs Go)
"""
import argparse
import json
import os
import random
import re
import signal
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import zlib
from concurrent.futures import ThreadPoolExecutor

ROOT = os.path.dirname(os.path.abspath(__file__))
BIN = os.path.join(ROOT, "bin", "haystack")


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


def smoke(base):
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




PORTS = {"directory": 19100, "dircache": 19101, "cache1": 19102, "store1": 19103, "store2": 19104, "frontend": 18080}
ROLES = {"directory": "directory", "dircache": "cache", "cache1": "cache",
         "store1": "store", "store2": "store", "frontend": "frontend"}


class LocalCluster:
    def __init__(self):
        subprocess.run(["go", "build", "-mod=vendor", "-o", BIN, "."], cwd=ROOT, check=True)
        self.tmp = tempfile.mkdtemp(prefix="haystack-")
        self.procs = {}
        self.stores, self.cache = ["store1", "store2"], "cache1"
        self.base = f"http://127.0.0.1:{PORTS['frontend']}"

    def _env(self, name):
        env = dict(os.environ, PORT=str(PORTS[name]), DATA_DIR=os.path.join(self.tmp, name))
        if name == "frontend":
            env.update(DIRECTORY_URL=f"http://127.0.0.1:{PORTS['directory']}",
                       DIRCACHE_URL=f"http://127.0.0.1:{PORTS['dircache']}",
                       CACHE_URL=f"http://127.0.0.1:{PORTS['cache1']}",
                       STORES=f"store1=http://127.0.0.1:{PORTS['store1']},store2=http://127.0.0.1:{PORTS['store2']}")
        return env

    def start(self, name):
        self.procs[name] = subprocess.Popen([BIN, ROLES[name]], env=self._env(name),
                                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.wait_healthy(name)

    def wait_healthy(self, name, timeout=20):
        end = time.time() + timeout
        while time.time() < end:
            try:
                urllib.request.urlopen(f"http://127.0.0.1:{PORTS[name]}/healthz", timeout=1)
                return
            except Exception:
                time.sleep(0.2)
        raise RuntimeError(f"{name} did not become healthy")

    def up(self):
        for n in ("directory", "dircache", "cache1", "store1", "store2", "frontend"):
            self.start(n)

    def down(self):
        for p in self.procs.values():
            try:
                p.send_signal(signal.SIGCONT)
                p.kill()
            except Exception:
                pass

    def kill(self, name):
        self.procs[name].kill()
        self.procs[name].wait()

    def partition(self, name):
        self.procs[name].send_signal(signal.SIGSTOP)

    def heal(self, name):
        self.procs[name].send_signal(signal.SIGCONT)

    def metrics(self, name):
        return urllib.request.urlopen(f"http://127.0.0.1:{PORTS[name]}/metrics", timeout=3).read().decode()


class DockerCluster:
    def __init__(self):
        env = dict(l.strip().split("=", 1) for l in open(os.path.join(ROOT, "haystack.env")) if "=" in l)
        self.base, self.net, self.cache = env["BASE_URL"], env["NETWORK"], env["CACHE_CONTAINER"]
        self.stores = env["STORE_CONTAINERS"].split(",")

    def sh(self, *args):
        return subprocess.run(args, check=True, capture_output=True, text=True).stdout

    def up(self): pass
    def down(self): pass
    def kill(self, n): self.sh("docker", "kill", n)
    def partition(self, n): self.sh("docker", "network", "disconnect", self.net, n)
    def heal(self, n): self.sh("docker", "network", "connect", self.net, n)

    def start(self, n):
        self.sh("docker", "start", n)
        for _ in range(60):
            if self.sh("docker", "inspect", "-f", "{{.State.Health.Status}}", n).strip() == "healthy":
                return
            time.sleep(1)
        raise RuntimeError(n + " not healthy")

    def metrics(self, n):
        return self.sh("docker", "exec", n, "/haystack", "fetch", "7000", "/metrics")


def gauge(text, name):
    m = re.search(rf"^{name} ([0-9.]+)$", text, re.M)
    return float(m.group(1)) if m else None


class Load:
    """Background readers: records (t, latency_ms, status). status 0 = connection error."""
    def __init__(self, base, ids, t0, threads=4):
        self.base, self.ids, self.t0, self.rows, self.stop = base, ids, t0, [], False
        self.threads = [threading.Thread(target=self.work, daemon=True) for _ in range(threads)]

    def work(self):
        while not self.stop:
            t = time.time()
            try:
                st = http("GET", f"{self.base}/photos/{random.choice(self.ids)}?size={random.choice(['full', 'thumb'])}", timeout=15)[0]
            except Exception:
                st = 0
            self.rows.append((t - self.t0, (time.time() - t) * 1000, st))
            time.sleep(0.03)

    def start(self):
        [t.start() for t in self.threads]

    def halt(self):
        self.stop = True


def read_all_ok(base, ids):
    return all(http("GET", f"{base}/photos/{i}?size={s}")[0] == 200 for i in ids for s in ("full", "thumb"))


def pct(vals, p):
    vals = sorted(vals)
    return round(vals[min(len(vals) - 1, int(p * len(vals)))], 1) if vals else None


def failure(a):
    os.makedirs(a.out, exist_ok=True)
    c = LocalCluster() if a.mode == "local" else DockerCluster()
    c.up()
    try:
        failure_run(c, a)
    finally:
        c.down()


def failure_run(c, a):
    base, s1, s2, cache = c.base, c.stores[0], c.stores[1], c.cache
    print("uploading photos...")
    ids = [upload(base, make_png(160, 120, seed=i)) for i in range(a.photos)]
    t0 = time.time()
    load = Load(base, ids, t0)
    load.start()
    samples, events, phases = [], [], []
    poll_stop = threading.Event()

    def poll():
        while not poll_stop.is_set():
            try:
                txt = http("GET", f"{base}/metrics", timeout=3)[2].decode()
                samples.append((time.time() - t0, gauge(txt, "haystack_cache_hits_total") or 0,
                                gauge(txt, "haystack_cache_misses_total") or 0))
            except Exception:
                pass
            time.sleep(0.5)
    threading.Thread(target=poll, daemon=True).start()

    def now(): return time.time() - t0

    def phase(name, begin, end, hold, check=None):
        """begin() injects the fault, end() removes it; zero read errors required during [begin, end+hold]."""
        start = now()
        events.append((start, name))
        begin()
        time.sleep(hold)
        end()
        events.append((now(), name + " ended"))
        time.sleep(hold / 2)
        stop = now()
        extra = check() if check else True
        rows = [r for r in load.rows if start <= r[0] <= stop]
        errs = sum(1 for r in rows if r[2] != 200)
        lat = [r[1] for r in rows]
        ok = errs == 0 and bool(extra)
        phases.append(dict(name=name, start=round(start, 1), fault_end=round(start + hold, 1), stop=round(stop, 1),
                           reads=len(rows), errors=errs, p50_ms=pct(lat, .5), p99_ms=pct(lat, .99),
                           extra_check=bool(extra), passed=ok))
        print(f"{'PASS' if ok else 'FAIL'}  {name}: {len(rows)} reads, {errs} errors, p50={pct(lat, .5)} ms, p99={pct(lat, .99)} ms")

    def cold_cache():
        c.kill(cache); c.start(cache)

    time.sleep(4)                                  # warm-up

    # 1. kill a store, reads continue from the other replica; then verify the restarted store rebuilt its index
    entries = {}
    def kill_begin():
        cold_cache()
        entries["before"] = gauge(c.metrics(s1), "haystack_store_index_entries")
        c.kill(s1)
    def only_survivor(victim, survivor_check_name):
        """Kill `victim` with a cold cache: every photo must still be served by the other store."""
        c.kill(victim); cold_cache()
        ok = read_all_ok(base, ids)
        c.start(victim)
        return ok
    def kill_check():
        after = gauge(c.metrics(s1), "haystack_store_index_entries")
        rebuilt = after == entries["before"]
        print(f"      {s1} index entries before kill={entries['before']:.0f} after restart={after:.0f}")
        return rebuilt and only_survivor(s2, "restarted store alone serves everything")
    phase(f"kill {s1} (restart, rebuild, then {s2} killed to prove it)", kill_begin, lambda: c.start(s1), a.hold, kill_check)

    # 2. kill the cache
    phase(f"kill {cache}", lambda: c.kill(cache), lambda: c.start(cache), a.hold)

    # 3. partition front end <-> store1
    def part_check():
        time.sleep(11)                              # let the 10 s "recently failed" window expire
        return only_survivor(s2, "healed store alone serves everything")
    phase(f"partition {s1}", lambda: (cold_cache(), c.partition(s1)), lambda: c.heal(s1), a.hold, part_check)

    time.sleep(3)
    load.halt(); poll_stop.set()
    result = dict(mode=a.mode, phases=phases, all_passed=all(p["passed"] for p in phases),
                  total_reads=len(load.rows), total_errors=sum(1 for r in load.rows if r[2] != 200))
    json.dump(result, open(os.path.join(a.out, "failure_results.json"), "w"), indent=2)
    plot(load.rows, samples, events, phases, os.path.join(a.out, "failure_timeline.png"), a.mode)
    print("ALL PASSED" if result["all_passed"] else "SOME FAILED")
    sys.exit(0 if result["all_passed"] else 1)


def plot(rows, samples, events, phases, path, mode):
    try:
        import matplotlib
        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
    except ImportError:
        print("matplotlib missing: skipping graph")
        return
    end = max(r[0] for r in rows)
    bins = range(0, int(end) + 1)
    p50, p99, xs = [], [], []
    for b in bins:
        lat = [r[1] for r in rows if b <= r[0] < b + 1]
        if lat:
            xs.append(b + .5); p50.append(pct(lat, .5)); p99.append(pct(lat, .99))
    hx, hr = [], []
    for (t1, h1, m1), (t2, h2, m2) in zip(samples, samples[2:]):   # ~1 s windows
        if (h2 - h1) + (m2 - m1) > 0:
            if hx and t2 - hx[-1] > 2:              # no cache traffic for a while (cache down): break the line
                hx.append(hx[-1] + 1); hr.append(float("nan"))
            hx.append(t2); hr.append(100 * (h2 - h1) / ((h2 - h1) + (m2 - m1)))
    fig, (a1, a2) = plt.subplots(2, 1, figsize=(10, 6), sharex=True)
    a1.plot(xs, p50, label="p50"); a1.plot(xs, p99, label="p99"); a1.set_yscale("log")
    errs = [r[0] for r in rows if r[2] != 200]
    if errs:
        a1.scatter(errs, [1] * len(errs), c="red", marker="x", label="failed read")
    a1.set_ylabel("read latency (ms)"); a1.legend(loc="upper right")
    a2.plot(hx, hr, color="green"); a2.set_ylabel("cache hit rate (%)"); a2.set_ylim(-5, 105)
    a2.set_xlabel("time (s)")
    for ax in (a1, a2):
        for p, col in zip(phases, ("tab:red", "tab:orange", "tab:purple")):
            ax.axvspan(p["start"], p["fault_end"], color=col, alpha=.15)
    for p, col in zip(phases, ("tab:red", "tab:orange", "tab:purple")):
        a1.text(p["start"] + .3, a1.get_ylim()[1] * .6, p["name"].split(" (")[0], fontsize=8, color=col)
    fig.suptitle(f"Reads under failure (shaded = fault active; nodes run as: {mode})")
    fig.tight_layout(); fig.savefig(path, dpi=130)




if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("smoke")
    s.add_argument("--base", default="http://localhost:8080")
    s.add_argument("--json")
    f = sub.add_parser("failure")
    f.add_argument("--mode", choices=["docker", "local"], default="docker")
    f.add_argument("--photos", type=int, default=100)
    f.add_argument("--hold", type=float, default=8, help="seconds each fault lasts")
    f.add_argument("--out", default=os.path.join(ROOT, "results"))
    a = ap.parse_args()
    if a.cmd == "failure":
        failure(a)
    else:
        res = smoke(a.base)
        if a.json:
            json.dump([{"check": n, "ok": ok, "error": e} for n, ok, e in res], open(a.json, "w"), indent=2)
        sys.exit(0 if all(ok for _, ok, _ in res) else 1)
