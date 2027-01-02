"""The engine's worker against a stand-in for the gateway's service API: the
same routes and answers (internal/gateway/services.go), served in-process."""

from __future__ import annotations

import json
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from mvx_forecasting.app import create_app
from mvx_forecasting.worker import Config, Worker

TOKEN = "t0ken"


class FakeGateway:
    """Hands out queued jobs, answers reads, records outcomes."""

    def __init__(self):
        self.jobs: list[dict] = []
        self.finished: dict[str, dict] = {}
        self.leases = 0
        self.cancel: set[str] = set()
        self.lost: set[str] = set()
        self.lock = threading.Lock()

    def handler(self):
        fake = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _json(self, status, body=None):
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                if body is not None:
                    self.wfile.write(json.dumps(body).encode())

            def do_GET(self):
                self._json(200, {"ok": True})

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
                if self.headers.get("Authorization") != f"Bearer {TOKEN}":
                    return self._json(401, {"error": "unauthorized"})
                if self.path == "/v1/claim":
                    with fake.lock:
                        job = fake.jobs.pop(0) if fake.jobs else None
                    if job is None:
                        time.sleep(0.05)
                        return self._json(204)
                    return self._json(200, {"job": job, "grant": "g-" + job["id"], "lease_seconds": 15})
                job_id = self.path.split("/")[3]
                if self.headers.get("X-Run-Grant", "").split("-", 1)[-1].split("#")[0] != job_id:
                    return self._json(401, {"error": "bad grant"})
                if job_id in fake.lost:
                    return self._json(409, {"error": "this worker does not hold the job"})
                if self.path.endswith("/lease"):
                    fake.leases += 1
                    return self._json(200, {"grant": f"g-{job_id}#{fake.leases}", "lease_seconds": 15, "cancel": job_id in fake.cancel})
                if self.path.endswith("/read"):
                    return self._json(200, {"revision_id": "r", "etag": "e1", "time": {"periods": [{"code": "M1"}, {"code": "M2"}]},
                                            "series": [{"metric": "units", "key": {"geo": "UK"}, "values": [1.0, 2.5]},
                                                       {"metric": "units", "key": {"geo": "DE"}, "values": [None, 4.0], "states": ["missing", "ok"]}],
                                            "counts": {"series": 2, "values": 4, "ok": 3, "missing": 1}})
                if self.path.endswith("/changes"):
                    return self._json(200, {"changed": True, "etag": "e2"})
                if self.path.endswith("/finish"):
                    with fake.lock:
                        if job_id in fake.finished:
                            return self._json(409, {"error": "finished already"})
                        fake.finished[job_id] = body
                    return self._json(200, {"status": body["status"]})
                self._json(404, {"error": "no such route"})

        return H


@pytest.fixture
def gateway():
    fake = FakeGateway()
    srv = ThreadingHTTPServer(("127.0.0.1", 0), fake.handler())
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    yield fake, f"http://127.0.0.1:{srv.server_address[1]}"
    srv.shutdown()


def run_until(fake, worker, done, timeout=30.0):
    worker.start()
    deadline = time.time() + timeout
    while time.time() < deadline and not done():
        time.sleep(0.1)
    worker.stop.set()
    assert done(), f"not done: {fake.finished}"


def test_probe_reads_and_reports(gateway):
    fake, url = gateway
    fake.jobs.append({"id": "j1", "kind": "probe", "attempt_count": 1, "input": {"spec": {"grid_id": "g", "metric_ids": ["units"]}, "watch_seconds": 1}})
    w = Worker(Config(gateway_url=url, token=TOKEN, worker_id="test", wait_seconds=1))
    run_until(fake, w, lambda: "j1" in fake.finished)
    out = fake.finished["j1"]
    assert out["status"] == "succeeded", out
    assert out["result"]["metric_totals"] == {"units": 7.5}
    assert out["result"]["periods"] == 2 and out["result"]["changed"] is True
    assert out["result"]["after_change"]["counts"]["series"] == 2


def test_bad_input_fails_without_a_result(gateway):
    fake, url = gateway
    fake.jobs.append({"id": "j2", "kind": "probe", "attempt_count": 1, "input": {}})
    fake.jobs.append({"id": "j3", "kind": "nope", "attempt_count": 1, "input": {}})
    w = Worker(Config(gateway_url=url, token=TOKEN, worker_id="test", wait_seconds=1))
    run_until(fake, w, lambda: {"j2", "j3"} <= fake.finished.keys())
    assert fake.finished["j2"]["status"] == "failed" and fake.finished["j2"]["error_code"] == "invalid_input"
    assert fake.finished["j2"]["result"] is None
    assert fake.finished["j3"]["error_code"] == "unsupported_kind"


def test_a_wrong_token_is_reported_not_fatal(gateway):
    fake, url = gateway
    w = Worker(Config(gateway_url=url, token="wrong", worker_id="test", wait_seconds=1))
    w.start()
    time.sleep(1.0)
    w.stop.set()
    snap = w.state.snapshot()
    assert snap["gateway_ok"] is False and "401" in snap["last_error"]


# Requirements: DEP-03
def test_health_endpoint():
    from fastapi.testclient import TestClient

    client = TestClient(create_app(start_worker=False))
    body = client.get("/healthz").json()
    assert body["ok"] is True and body["jobs_running"] == 0
    assert client.get("/readyz").status_code == 503  # the gateway not yet reached
