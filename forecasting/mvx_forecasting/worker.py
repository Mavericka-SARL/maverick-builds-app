"""The worker: asks the gateway for jobs and runs each in a process of its own.

While a job runs, the worker keeps its lease, writes each renewed grant where
the job reads it, and passes the job's progress on. It stops the job's
process when the gateway says the job was cancelled, or that another worker
holds it now (its lease ran out). A job's process that stops without an
answer, killed by its memory limit for instance, ends the job as failed with
that said, never with a result filled in.
"""

from __future__ import annotations

import logging
import multiprocessing as mp
import os
import queue
import resource
import shutil
import signal
import socket
import tempfile
import threading
import time
import traceback
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import httpx

from . import __version__
from .gateway import Claimed, Gateway, GatewayError, JobLost

log = logging.getLogger("mvx_forecasting")


@dataclass
class Config:
    gateway_url: str
    token: str
    worker_id: str = field(default_factory=socket.gethostname)
    concurrency: int = 1
    job_memory_mb: int = 1536
    wait_seconds: int = 25

    @classmethod
    def from_env(cls) -> "Config":
        return cls(
            gateway_url=os.environ.get("GATEWAY_SERVICE_URL", ""),
            token=os.environ.get("FORECASTING_TOKEN", ""),
            worker_id=os.environ.get("WORKER_ID") or socket.gethostname(),
            concurrency=max(1, int(os.environ.get("WORKER_CONCURRENCY", "1"))),
            job_memory_mb=max(0, int(os.environ.get("JOB_MEMORY_MB", "1536"))),
        )


@dataclass
class State:
    """What the health endpoint reports."""

    started_at: float = field(default_factory=time.time)
    gateway_ok: bool = False
    last_contact: float | None = None
    last_error: str = ""
    running: dict[str, str] = field(default_factory=dict)  # job id → kind
    finished: int = 0
    lock: threading.Lock = field(default_factory=threading.Lock)

    def snapshot(self) -> dict[str, Any]:
        with self.lock:
            return {
                "gateway_ok": self.gateway_ok,
                "seconds_since_contact": None if self.last_contact is None else round(time.time() - self.last_contact),
                "last_error": self.last_error,
                "jobs_running": len(self.running),
                "jobs_finished": self.finished,
                "uptime_seconds": round(time.time() - self.started_at),
            }


def _out_of_memory(e: BaseException) -> bool:
    """A failure that is the job's memory limit, whatever its type."""
    text = str(e).lower()
    return isinstance(e, MemoryError) or any(sign in text for sign in (
        "bad_alloc", "cannot allocate memory", "unable to allocate", "failed to map segment", "out of memory"))


def _memory_message(memory_mb: int) -> str:
    return (f"the job needed more than its {memory_mb} MB of memory (JOB_MEMORY_MB; the packages alone take about 400 MB of it): "
            "forecast fewer combinations or algorithms, or give jobs more memory")


def _child(job: dict[str, Any], gateway_url: str, token: str, grant_file: str, out: mp.Queue, memory_mb: int) -> None:
    """A job's own process."""
    if memory_mb > 0:
        limit = memory_mb * 1024 * 1024
        resource.setrlimit(resource.RLIMIT_DATA, (limit, limit))
    from .jobs import KINDS, JobError, Run

    gw = Gateway(gateway_url, token)
    try:
        fn = KINDS.get(job["kind"])
        if fn is None:
            out.put(("error", "unsupported_kind", f"this engine does not run {job['kind']!r} jobs"))
            return
        run = Run(job, gw, Path(grant_file), lambda p: out.put(("progress", p)))
        out.put(("result", fn(run)))
    except JobError as e:
        out.put(("error", e.code, e.message))
    except JobLost:
        out.put(("lost",))
    except GatewayError as e:
        out.put(("error", "gateway_refused", f"the gateway refused a request of the job: {e.message}"))
    except MemoryError:
        out.put(("error", "out_of_memory", _memory_message(memory_mb)))
    except Exception as e:  # noqa: BLE001 - every failure becomes the job's outcome
        if _out_of_memory(e):
            # Refused by the limit inside a package's own code, or while
            # loading one (a shared library that cannot be mapped).
            out.put(("error", "out_of_memory", _memory_message(memory_mb) + f" ({type(e).__name__}: {str(e)[:200]})"))
            return
        log.error("job %s failed: %s", job.get("id"), traceback.format_exc())
        out.put(("error", "job_failed", f"{type(e).__name__}: {e}"))
    finally:
        gw.close()


class Worker:
    def __init__(self, cfg: Config, state: State | None = None):
        self.cfg = cfg
        self.state = state or State()
        self.stop = threading.Event()
        self._mp = mp.get_context("spawn")
        from .library import catalogue

        # The library, sent with every claim; the gateway keeps it once.
        self.catalogue = catalogue()

    def info(self) -> dict[str, Any]:
        from .jobs import KINDS

        return {"concurrency": self.cfg.concurrency, "job_memory_mb": self.cfg.job_memory_mb, "kinds": sorted(KINDS)}

    def run(self, slot: int) -> None:
        """One slot's loop: claim, run, repeat, until stopped."""
        gw = Gateway(self.cfg.gateway_url, self.cfg.token)
        worker_id = self.cfg.worker_id if self.cfg.concurrency == 1 else f"{self.cfg.worker_id}.{slot}"
        backoff = 2.0
        try:
            while not self.stop.is_set():
                try:
                    claimed = gw.claim(worker_id, __version__, self.info(), self.cfg.wait_seconds, self.catalogue)
                except (GatewayError, httpx.TransportError) as e:
                    with self.state.lock:
                        self.state.gateway_ok = False
                        self.state.last_error = str(e)
                    log.warning("the gateway did not answer a claim (%s); trying again in %.0f s", e, backoff)
                    self.stop.wait(backoff)
                    backoff = min(backoff * 2, 30.0)
                    continue
                backoff = 2.0
                with self.state.lock:
                    self.state.gateway_ok = True
                    self.state.last_contact = time.time()
                    self.state.last_error = ""
                if claimed is not None:
                    try:
                        self.execute(gw, worker_id, claimed)
                    except Exception:  # noqa: BLE001 - the worker goes on; the job's lease runs out and it is retried
                        log.error("job %s: its outcome could not be given back: %s", claimed.id, traceback.format_exc())
        finally:
            gw.close()

    def execute(self, gw: Gateway, worker_id: str, claimed: Claimed) -> None:
        job_id = claimed.id
        log.info("job %s (%s) claimed, attempt %s", job_id, claimed.job.get("kind"), claimed.job.get("attempt_count"))
        with self.state.lock:
            self.state.running[job_id] = claimed.job.get("kind", "")
        tmp = Path(tempfile.mkdtemp(prefix="job-"))
        grant_file = tmp / "grant"
        grant = claimed.grant
        grant_file.write_text(grant)
        out: mp.Queue = self._mp.Queue()
        proc = self._mp.Process(
            target=_child,
            args=(claimed.job, self.cfg.gateway_url, self.cfg.token, str(grant_file), out, self.cfg.job_memory_mb),
            daemon=True,
        )
        proc.start()
        renew_every = max(5.0, claimed.lease_seconds / 3)
        next_renew = time.monotonic() + renew_every
        progress: dict[str, Any] | None = None
        answer: tuple | None = None
        try:
            while True:
                try:
                    msg = out.get(timeout=0.5)
                    if msg[0] == "progress":
                        progress = msg[1]
                    else:
                        answer = msg
                except queue.Empty:
                    pass
                if answer is not None or not proc.is_alive():
                    if answer is None:
                        try:  # the last message may arrive with the exit
                            answer = out.get(timeout=1.0)
                        except queue.Empty:
                            answer = None
                    break
                if time.monotonic() >= next_renew:
                    try:
                        grant, cancel = gw.lease(job_id, grant, progress)
                        grant_file.write_text(grant)
                    except JobLost:
                        log.warning("job %s: another worker holds it now; stopping it here", job_id)
                        proc.kill()
                        return
                    except (GatewayError, httpx.TransportError) as e:
                        log.warning("job %s: the lease could not be renewed (%s)", job_id, e)
                        cancel = False
                    if cancel:
                        proc.kill()
                        proc.join(5)
                        gw.finish(job_id, grant, "cancelled", None, "cancelled", "the job was cancelled")
                        log.info("job %s cancelled", job_id)
                        return
                    next_renew = time.monotonic() + renew_every
            proc.join(5)
            self.report(gw, job_id, grant, answer, proc.exitcode)
        except JobLost:
            log.warning("job %s: another worker holds it now; its outcome here is dropped", job_id)
        finally:
            if proc.is_alive():
                proc.kill()
            with self.state.lock:
                self.state.running.pop(job_id, None)
                self.state.finished += 1
            shutil.rmtree(tmp, ignore_errors=True)

    def report(self, gw: Gateway, job_id: str, grant: str, answer: tuple | None, exitcode: int | None) -> None:
        if answer is None:
            if exitcode is not None and exitcode < 0:
                code = "out_of_memory" if exitcode == -signal.SIGKILL else "process_stopped"
                how = (f"was stopped by the system (signal {-exitcode}), as a process that runs out of memory is: "
                       f"jobs have {self.cfg.job_memory_mb} MB (JOB_MEMORY_MB) within the container's own limit"
                       if exitcode == -signal.SIGKILL else f"was stopped by signal {-exitcode}")
            else:
                code, how = "process_stopped", f"stopped with code {exitcode}"
            gw.finish(job_id, grant, "failed", None, code, f"the job's process {how}, without an answer")
            log.warning("job %s: its process %s", job_id, how)
            return
        if answer[0] == "result":
            gw.finish(job_id, grant, "succeeded", answer[1])
            log.info("job %s succeeded", job_id)
        elif answer[0] == "lost":
            log.warning("job %s: another worker holds it now", job_id)
        else:
            gw.finish(job_id, grant, "failed", None, answer[1], answer[2])
            log.info("job %s failed: %s", job_id, answer[2])

    def start(self) -> list[threading.Thread]:
        threads = []
        for slot in range(self.cfg.concurrency):
            t = threading.Thread(target=self.run, args=(slot,), name=f"worker-{slot}", daemon=True)
            t.start()
            threads.append(t)
        return threads
