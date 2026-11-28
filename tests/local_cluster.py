"""Run every node as a local process (for development without Docker).
kill = SIGKILL, partition = SIGSTOP (node accepts nothing and answers nothing), heal = SIGCONT."""
import os
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request

ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
BIN = os.path.join(ROOT, "bin")
PORTS = {"directory": 19100, "dircache": 19101, "cache1": 19102, "store1": 19103, "store2": 19104, "frontend": 18080}
BINARIES = {"directory": "directory", "dircache": "cache", "cache1": "cache",
            "store1": "store", "store2": "store", "frontend": "frontend"}


class LocalCluster:
    def __init__(self):
        subprocess.run(["go", "build", "-mod=vendor", "-o", BIN + "/", "./cmd/..."], cwd=ROOT, check=True)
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
        self.procs[name] = subprocess.Popen([os.path.join(BIN, BINARIES[name])], env=self._env(name),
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
