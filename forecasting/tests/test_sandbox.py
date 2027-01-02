"""The custom-code sandbox (stage 5d): a sound method answers; code cannot
reach the network, a file, a process or what an earlier call left; a run past
its time or memory is stopped and told so. Run in the sandbox image with no
network (docker run --network none --read-only ...); skipped elsewhere."""

from __future__ import annotations

import pytest

sandbox = pytest.importorskip("mvx_sandbox.server")

SERIES = [{"id": "s1", "values": [10, 12, 14, 11, 13, 15, 10, 12, 14, 11, 13, 15]},
          {"id": "s2", "values": [5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10]}]
GOOD = """
import numpy as np
def forecast(series, horizon, season_length, levels):
    out = []
    for y in series:
        y = np.array(y)
        m = float(y[-season_length:].mean())
        sd = float(y.std())
        out.append({"mean": [m] * horizon, "lo": {80: [m - sd] * horizon}, "hi": {80: [m + sd] * horizon}})
    return out
"""


def call(code: str, **kw) -> dict:
    req = {"code": code, "series": SERIES, "horizon": 3, "season_length": 4, "levels": [], "timeout_seconds": 5, "memory_mb": 512}
    req.update(kw)
    return sandbox.call(req)


def test_a_sound_method_answers():
    r = call(GOOD, levels=[80])
    assert r["ok"], r
    assert [s["id"] for s in r["series"]] == ["s1", "s2"]
    assert r["series"][0]["mean"] == [13.25, 13.25, 13.25] and len(r["series"][0]["lo"]["80"]) == 3


@pytest.mark.parametrize("name,code,kind,says", [
    ("another module", "import os\ndef forecast(s,h,k,l): return []", "refused", "importing os"),
    ("the network", "import pandas as pd\ndef forecast(s,h,k,l):\n    pd.read_csv('http://1.1.1.1/x')\n    return []", "refused", "network"),
    ("a file", "import pandas as pd\ndef forecast(s,h,k,l):\n    pd.read_csv('/etc/passwd')\n    return []", "refused", "/etc/passwd"),
    ("its environment", "import numpy as np\ndef forecast(s,h,k,l):\n    np.loadtxt('/proc/self/environ')\n    return []", "refused", "environ"),
    ("a file written", "import numpy as np\ndef forecast(s,h,k,l):\n    np.save('/tmp/x.npy', np.array(s[0]))\n    return []", "refused", "/tmp/x.npy"),
    ("Python's insides", "def forecast(s,h,k,l):\n    return ().__class__.__base__.__subclasses__()", "refused", "__"),
    ("eval", "def forecast(s,h,k,l):\n    return eval('1')", "refused", "eval"),
    ("endless time", "def forecast(s,h,k,l):\n    while True:\n        pass", "timeout", "5 s"),
    ("endless memory", "def forecast(s,h,k,l):\n    x = [0] * (10**10)\n    return []", "memory", "memory"),
    ("a wrong answer", "def forecast(s,h,k,l):\n    return [{'mean': [1.0]}]", "error", "want a list of 2"),
])
# Requirements: DEP-04, LIB-03
def test_what_code_may_not_do_is_refused_and_told(name, code, kind, says):
    r = call(code)
    assert not r["ok"] and r["kind"] == kind and says in r["error"], (name, r)


# Requirements: DEP-04, LIB-03
def test_nothing_of_one_call_is_left_for_the_next():
    first = call("import numpy as np\ndef forecast(s,h,k,l):\n    np.leaked = s\n    return [{'mean': [1.0]*h} for _ in s]")
    assert first["ok"], first
    second = call("import numpy as np\ndef forecast(s,h,k,l):\n    return [{'mean': [float(len(np.leaked))]*h} for _ in s]")
    assert not second["ok"] and "leaked" in second["error"]


# Requirements: DEP-04
def test_the_smallest_memory_still_loads_the_libraries():
    code = ("import numpy as np\nimport scipy.stats\nimport statsmodels.api\n"
            "def forecast(s, h, k, l):\n    return [{'mean': [float(np.mean(y))] * h} for y in s]\n")
    r = call(code, memory_mb=128, timeout_seconds=30)
    assert r["ok"], r
