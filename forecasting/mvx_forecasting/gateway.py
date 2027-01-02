"""The Forecasting Engine's connection to the gateway.

The engine has no database and no sealing key: it holds one address and one
token (docs/ADVISOR_FORECASTING_PLAN.md, "Live data, no copy"). It asks the
gateway for the next job, reads the job's data through the gateway as the
person the job runs for, and gives the result back. Every request of a run
carries the run grant the claim answered, renewed with the lease.
"""

from __future__ import annotations

import json
import time
from dataclasses import dataclass
from typing import Any

import httpx

API = "/v1"


class GatewayError(Exception):
    """A request the gateway refused or could not answer."""

    def __init__(self, status: int, message: str):
        super().__init__(f"{status}: {message}")
        self.status = status
        self.message = message


class JobLost(GatewayError):
    """The worker does not hold the job any more: its lease ran out and
    another worker took it, or it was finished. The run stops without a
    result; the holder's is the one kept."""


@dataclass
class Claimed:
    job: dict[str, Any]
    grant: str
    lease_seconds: int

    @property
    def id(self) -> str:
        return self.job["id"]


class Gateway:
    """One worker's client of the gateway's service API."""

    def __init__(self, base_url: str, token: str, *, timeout: float = 330.0):
        if not base_url or not token:
            raise ValueError("the gateway's address and the service token are both needed")
        self._client = httpx.Client(
            base_url=base_url.rstrip("/") + API,
            headers={"Authorization": f"Bearer {token}", "User-Agent": "mavericks-forecasting"},
            timeout=httpx.Timeout(timeout, connect=10.0),
        )

    def close(self) -> None:
        self._client.close()

    def _post(self, path: str, body: Any, grant: str | None = None, timeout: float | None = None) -> httpx.Response:
        headers = {"X-Run-Grant": grant} if grant else {}
        extra = {"timeout": timeout} if timeout else {}
        resp = self._client.post(path, content=json.dumps(body), headers={**headers, "Content-Type": "application/json"}, **extra)
        if resp.status_code in (200, 201, 204):
            return resp
        try:
            message = resp.json().get("error", resp.text)
        except ValueError:
            message = resp.text
        if resp.status_code == 409:
            raise JobLost(resp.status_code, message)
        raise GatewayError(resp.status_code, message)

    def health(self) -> bool:
        return self._client.get("/health").status_code == 200

    def claim(self, worker_id: str, version: str, info: dict[str, Any], wait_seconds: int = 25,
              catalogue: dict[str, Any] | None = None) -> Claimed | None:
        body: dict[str, Any] = {"worker_id": worker_id, "version": version, "info": info, "wait_seconds": wait_seconds}
        if catalogue is not None:
            body["catalogue"] = catalogue
        resp = self._post("/claim", body)
        if resp.status_code == 204:
            return None
        data = resp.json()
        return Claimed(job=data["job"], grant=data["grant"], lease_seconds=int(data["lease_seconds"]))

    def lease(self, job_id: str, grant: str, progress: dict[str, Any] | None = None) -> tuple[str, bool]:
        """Keeps holding the job; answers a fresh grant and whether to stop."""
        data = self._post(f"/jobs/{job_id}/lease", {"progress": progress}, grant).json()
        return data["grant"], bool(data.get("cancel"))

    def read(self, job_id: str, grant: str, spec: dict[str, Any]) -> dict[str, Any]:
        """Every series the spec names, in one read, as the job's person."""
        return self._post(f"/jobs/{job_id}/read", spec, grant).json()

    def remote(self, job_id: str, grant: str, method: str, payload: dict[str, Any]) -> dict[str, Any]:
        """A remote method's answer to payload: the gateway calls it with the
        credential it keeps, and logs the call (stage 5c)."""
        return self._post(f"/jobs/{job_id}/remote/{method}", payload, grant).json()

    def provider(self, job_id: str, grant: str, method: str, payload: dict[str, Any]) -> dict[str, Any]:
        """A batch forecast by a custom method in the AI provider's sandbox: the
        gateway runs it there with the AI Advisor's key and logs the call (D19)."""
        return self._post(f"/jobs/{job_id}/provider/{method}", payload, grant, timeout=330).json()

    def changes(self, job_id: str, grant: str, spec: dict[str, Any], etag: str, wait_seconds: int = 25) -> dict[str, Any]:
        """Whether anything a read answers for changed since it was made,
        waiting up to wait_seconds for it."""
        return self._post(
            f"/jobs/{job_id}/changes", {"spec": spec, "etag": etag, "wait_seconds": wait_seconds}, grant
        ).json()

    def finish(
        self,
        job_id: str,
        grant: str,
        status: str,
        result: dict[str, Any] | None = None,
        error_code: str = "",
        error: str = "",
    ) -> None:
        body = {"status": status, "result": result, "error_code": error_code, "error": error[:2000]}
        # An answer lost on its way back is sent again: the gateway keeps the
        # first and accepts the same outcome twice.
        for attempt in range(3):
            try:
                self._post(f"/jobs/{job_id}/finish", body, grant)
                return
            except httpx.TransportError:
                if attempt == 2:
                    raise
                time.sleep(1 + attempt)
