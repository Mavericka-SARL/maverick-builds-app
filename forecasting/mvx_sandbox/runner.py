"""One call of a custom method, in a process of its own (server.py starts it
with its limits): the code is checked, the guards installed, the code run on
the series given, and its answer checked and printed as JSON.

The boundary is the container (no network, read-only, no privileges) and
this process (its time, memory and file limits, nothing kept after it ends).
What follows is a second layer: the code may import only the modules listed,
may not name the builtins that reach outside, and an audit hook refuses any
network use, file opened other than the Python libraries' own, process start
or foreign function call.
"""

from __future__ import annotations

import ast
import builtins
import json
import math
import sys
from typing import Any

ALLOWED_MODULES = {"math", "statistics", "itertools", "functools", "collections", "dataclasses", "typing", "numpy",
                   "pandas", "scipy", "statsmodels"}
FORBIDDEN_NAMES = {"__import__", "eval", "exec", "compile", "open", "input", "breakpoint", "globals", "locals", "vars",
                   "getattr", "setattr", "delattr", "__builtins__", "__loader__", "__spec__", "memoryview"}
SAFE_BUILTINS = ("abs", "all", "any", "bool", "dict", "divmod", "enumerate", "filter", "float", "frozenset", "int",
                 "isinstance", "issubclass", "iter", "len", "list", "map", "max", "min", "next", "pow", "range", "repr",
                 "reversed", "round", "set", "slice", "sorted", "str", "sum", "tuple", "zip", "Exception", "ValueError",
                 "TypeError", "ZeroDivisionError", "ArithmeticError", "IndexError", "KeyError", "StopIteration",
                 "RuntimeError", "NotImplementedError", "print", "object", "property", "staticmethod", "classmethod",
                 "super", "hasattr", "type", "callable", "hash", "id", "complex", "bytes", "format", "chr", "ord",
                 "__build_class__", "__name__")


class Refused(Exception):
    """The code may not do this."""


def check(code: str) -> None:
    """Refuses code that imports another module or names what reaches outside."""
    try:
        tree = ast.parse(code, "<custom method>")
    except SyntaxError as e:
        raise Refused(f"the code does not parse: {e.msg} (line {e.lineno})") from None
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            names = [a.name for a in node.names]
        elif isinstance(node, ast.ImportFrom):
            if node.level:
                raise Refused("relative imports are not allowed")
            names = [node.module or ""]
        else:
            names = []
        for n in names:
            if n.split(".")[0] not in ALLOWED_MODULES:
                raise Refused(f"importing {n} is not allowed; the code may import {', '.join(sorted(ALLOWED_MODULES))}")
        if isinstance(node, ast.Name) and node.id in FORBIDDEN_NAMES:
            raise Refused(f"the code may not use {node.id}")
        if isinstance(node, ast.Attribute) and node.attr.startswith("__") and node.attr not in ("__init__", "__name__"):
            raise Refused(f"the code may not reach {node.attr}")
    if not any(isinstance(n, ast.FunctionDef) and n.name == "forecast" for n in tree.body):
        raise Refused("the code defines no function forecast(series, horizon, season_length, levels)")


def guard(allowed_dirs: list[str]) -> None:
    """The audit hook: no network, no file but the libraries' own read, no
    process, no foreign function. It cannot be removed once installed."""
    def hook(event: str, args: tuple) -> None:
        if event.startswith("socket.") or event in ("urllib.Request",):
            raise PermissionError("the network is not reachable from a custom method")
        if event == "open":
            path, mode = args[0], args[1] if len(args) > 1 else "r"
            if isinstance(path, int):
                return
            p = str(path)
            writing = isinstance(mode, str) and any(c in mode for c in "wax+")
            if writing or not any(p.startswith(d) for d in allowed_dirs):
                raise PermissionError(f"a custom method may not open {p}")
        if event in ("subprocess.Popen", "os.system", "os.exec", "os.posix_spawn", "os.spawn", "os.fork", "os.forkpty",
                     "os.kill", "os.killpg", "os.remove", "os.rename", "os.rmdir", "os.mkdir", "os.chmod", "os.chown",
                     "os.symlink", "os.link", "os.truncate", "os.putenv", "os.unsetenv", "shutil.rmtree", "pty.spawn",
                     "sys.setprofile", "sys.settrace") or event.startswith("ctypes.") or event.startswith("winreg."):
            raise PermissionError(f"a custom method may not do {event}")

    sys.addaudithook(hook)


def safe_import(name: str, globals_=None, locals_=None, fromlist=(), level=0):
    if level or name.split(".")[0] not in ALLOWED_MODULES:
        raise ImportError(f"importing {name} is not allowed")
    return builtins.__import__(name, globals_, locals_, fromlist, level)


def run(req: dict[str, Any]) -> dict[str, Any]:
    code = req["code"]
    check(code)
    # The libraries load before the guard, from their own read-only files.
    import numpy  # noqa: F401
    import pandas  # noqa: F401

    dirs = sorted({p for p in sys.path if p and p.startswith("/")} | {sys.prefix, sys.base_prefix})
    guard(dirs)
    env: dict[str, Any] = {"__builtins__": {**{k: getattr(builtins, k) for k in SAFE_BUILTINS if hasattr(builtins, k)},
                                            "__import__": safe_import}, "__name__": "custom_method"}
    exec(compile(code, "<custom method>", "exec"), env)  # noqa: S102 - the point of the sandbox
    horizon, levels = int(req["horizon"]), [int(x) for x in req.get("levels") or []]
    series = req["series"]
    answer = env["forecast"]([list(map(float, s["values"])) for s in series], horizon, int(req.get("season_length") or 1), levels)
    if not isinstance(answer, (list, tuple)) or len(answer) != len(series):
        raise ValueError(f"forecast() answered {type(answer).__name__} of {len(answer) if hasattr(answer, '__len__') else '?'} "
                         f"items, want a list of {len(series)}: one per series")
    out = []
    for s, a in zip(series, answer):
        if not isinstance(a, dict) or "mean" not in a:
            raise ValueError("each item is a dict with mean (and lo and hi for each level)")
        mean = [float(v) for v in a["mean"]]
        if len(mean) != horizon or not all(math.isfinite(v) for v in mean):
            raise ValueError(f"a series' mean has {len(mean)} values, want {horizon} numbers")
        item: dict[str, Any] = {"id": s["id"], "mean": mean}
        for lv in levels:
            lo = [float(v) for v in (a.get("lo") or {}).get(lv, (a.get("lo") or {}).get(str(lv), []))]
            hi = [float(v) for v in (a.get("hi") or {}).get(lv, (a.get("hi") or {}).get(str(lv), []))]
            if len(lo) != horizon or len(hi) != horizon:
                raise ValueError(f"no {lv}% interval, which the method says it gives")
            item.setdefault("lo", {})[str(lv)] = lo
            item.setdefault("hi", {})[str(lv)] = hi
        out.append(item)
    return {"ok": True, "series": out}


def main() -> None:
    req = json.loads(sys.stdin.buffer.read())
    try:
        res = run(req)
    except Refused as e:
        res = {"ok": False, "kind": "refused", "error": str(e)}
    except MemoryError:
        res = {"ok": False, "kind": "memory", "error": "the code ran out of its memory"}
    except PermissionError as e:
        res = {"ok": False, "kind": "refused", "error": str(e)}
    except Exception as e:  # noqa: BLE001 - the code's own error, reported
        res = {"ok": False, "kind": "error", "error": f"{type(e).__name__}: {e}"[:500]}
    sys.stdout.write(json.dumps(res))
    sys.stdout.flush()


if __name__ == "__main__":
    main()
