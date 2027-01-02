"""The sandbox's server: on a Unix socket only (the container has no
network), one request at a time per connection, each call in a new process
of runner.py with a time limit, a memory limit, no file it may write and no
environment. Nothing of one call is left for the next."""

from __future__ import annotations

import json
import logging
import os
import resource
import socket
import socketserver
import struct
import subprocess
import sys
import time

log = logging.getLogger("mvx_sandbox")
MAX_REQUEST = 64 << 20
MAX_ANSWER = 64 << 20
# The address space numpy, pandas, scipy and statsmodels take once imported
# (about 520 MB measured, most of it reserved rather than used): a method's
# memory is what its code may use on top of it.
LIBRARIES_MB = 640


def _read(sock: socket.socket, n: int) -> bytes:
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(min(1 << 20, n - len(buf)))
        if not chunk:
            raise ConnectionError("closed")
        buf += chunk
    return buf


def read_msg(sock: socket.socket) -> dict:
    (n,) = struct.unpack(">I", _read(sock, 4))
    if n > MAX_REQUEST:
        raise ValueError("request too large")
    return json.loads(_read(sock, n))


def write_msg(sock: socket.socket, msg: dict) -> None:
    raw = json.dumps(msg).encode()
    sock.sendall(struct.pack(">I", len(raw)) + raw)


def limits(memory_mb: int, cpu_seconds: int):
    def apply() -> None:
        space = (memory_mb + LIBRARIES_MB) << 20
        resource.setrlimit(resource.RLIMIT_AS, (space, space))
        resource.setrlimit(resource.RLIMIT_CPU, (cpu_seconds, cpu_seconds + 1))
        resource.setrlimit(resource.RLIMIT_FSIZE, (0, 0))
        resource.setrlimit(resource.RLIMIT_NOFILE, (64, 64))
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        os.setsid()
    return apply


def call(req: dict) -> dict:
    timeout = max(1, min(int(req.get("timeout_seconds") or 30), 300))
    memory = max(128, min(int(req.get("memory_mb") or 512), 4096))
    started = time.monotonic()
    p = subprocess.Popen([sys.executable, "-I", "-B", "-m", "mvx_sandbox.runner"], stdin=subprocess.PIPE,
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE, cwd="/", close_fds=True,
                         env={"OMP_NUM_THREADS": "1", "OPENBLAS_NUM_THREADS": "1", "PYTHONHASHSEED": "0",
                              "PYTHONPATH": os.environ.get("PYTHONPATH", "")},
                         preexec_fn=limits(memory, timeout))
    try:
        out, err = p.communicate(json.dumps(req).encode(), timeout=timeout)
    except subprocess.TimeoutExpired:
        p.kill()
        p.communicate()
        return {"ok": False, "kind": "timeout", "error": f"the code ran past its {timeout} s", "ms": round((time.monotonic() - started) * 1000)}
    ms = round((time.monotonic() - started) * 1000)
    if len(out) > MAX_ANSWER:
        return {"ok": False, "kind": "error", "error": "the answer is too large", "ms": ms}
    try:
        res = json.loads(out)
    except ValueError:
        tail = err.decode(errors="replace").strip().splitlines()[-1:] or [f"exit {p.returncode}"]
        kind = "memory" if "MemoryError" in tail[0] or p.returncode in (-9,) else "error"
        if p.returncode == -24 or p.returncode == -9 and ms >= timeout * 1000:  # SIGXCPU / killed at the CPU limit
            kind = "timeout"
        return {"ok": False, "kind": kind, "error": f"the code stopped: {tail[0][:300]}", "ms": ms}
    res["ms"] = ms
    return res


class Handler(socketserver.BaseRequestHandler):
    def handle(self) -> None:
        try:
            req = read_msg(self.request)
            if req.get("op") == "health":
                write_msg(self.request, {"ok": True, "version": __import__("mvx_sandbox").__version__})
                return
            write_msg(self.request, call(req))
        except Exception as e:  # noqa: BLE001
            log.warning("a sandbox call failed: %s", e)
            try:
                write_msg(self.request, {"ok": False, "kind": "error", "error": f"the sandbox could not run it: {e}"[:300]})
            except OSError:
                pass


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


def serve(path: str) -> None:
    if os.path.exists(path):
        os.remove(path)
    srv = Server(path, Handler)
    os.chmod(path, 0o660)
    log.info("the sandbox listens on %s", path)
    srv.serve_forever()
