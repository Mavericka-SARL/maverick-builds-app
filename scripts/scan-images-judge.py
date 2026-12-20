#!/usr/bin/env python3
"""Judge Grype's findings for scripts/scan-images.sh.

    scan-images-judge.py EXCEPTIONS GRACE_DAYS REPORT RESULT.json...

Exit 0: nothing to do. 1: an image needs an update, or an exception has run
out. 2: the input cannot be used. Tests: scripts/scan-images-judge_test.py.
"""
import datetime
import fnmatch
import json
import pathlib
import sys

LONGEST = 92  # days an exception may reach ahead


def fail(message):
    print(f"error: {message}", file=sys.stderr)
    sys.exit(2)


def repository(image):
    """The image's name without its source, tag and digest."""
    image = image.split("@", 1)[0]
    for source in ("registry:", "docker:"):
        image = image.removeprefix(source)
    head, _, last = image.rpartition("/")
    return (head + "/" if head else "") + last.split(":", 1)[0]


def read_exceptions(path, today):
    """Lines of `image | package | until YYYY-MM-DD | reason`."""
    found = []
    for number, line in enumerate(pathlib.Path(path).read_text(encoding="utf-8").splitlines(), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parts = [p.strip() for p in line.split("|")]
        where = f"{path}, line {number}"
        if len(parts) != 4 or not all(parts):
            fail(f"{where}: wanted `image | package | until YYYY-MM-DD | reason`")
        try:
            until = datetime.date.fromisoformat(parts[2].removeprefix("until "))
        except ValueError:
            fail(f"{where}: `{parts[2]}` is not `until YYYY-MM-DD`")
        if (until - today).days > LONGEST:
            fail(f"{where}: an exception reaches {LONGEST} days ahead at most, so that somebody looks again")
        found.append({"image": parts[0], "package": parts[1], "until": until, "reason": parts[3], "line": number})
    return found


def findings(result, today):
    """Per package of one image: its critical and high findings that have a fix, and how many have none."""
    packages, without = {}, set()
    for match in result["matches"]:
        v, artifact = match["vulnerability"], match["artifact"]
        if v["severity"] not in ("Critical", "High"):
            continue
        if v["fix"]["state"] != "fixed":
            without.add((v["id"], artifact["name"]))
            continue
        dates = [a["date"][:10] for a in v["fix"].get("available") or [] if a.get("date")]
        # No date: take it as old, rather than let it pass unseen.
        age = (today - datetime.date.fromisoformat(min(dates))).days if dates else None
        p = packages.setdefault((artifact["type"], artifact["name"], artifact["version"]), {"Critical": set(), "High": set(), "fix": set(), "age": 0})
        p[v["severity"]].add(v["id"])
        p["fix"].update(v["fix"]["versions"][:1])
        p["age"] = None if age is None or p["age"] is None else max(p["age"], age)
    return packages, len(without)


def main(exceptions_path, grace, report, results, today):
    exceptions = read_exceptions(exceptions_path, today)
    used, seen, lines, failed = set(), set(), [], False

    def say(text):
        lines.append(text)
        print(text)

    for path in results:
        result = json.loads(pathlib.Path(path).read_text(encoding="utf-8"))
        image = result["source"]["target"]["userInput"]
        seen.add(repository(image))
        packages, without = findings(result, today)
        rows = []
        for (kind, name, version), p in sorted(packages.items(), key=lambda x: (-len(x[1]["Critical"]), -len(x[1]["High"]), x[0])):
            what = f"{name} {version} ({kind}): {len(p['Critical'])} critical, {len(p['High'])} high; fixed in {', '.join(sorted(p['fix'])) or '?'}"
            what += f", out for {p['age']} days" if p["age"] is not None else ""
            allowed = next((e for e in exceptions if fnmatch.fnmatchcase(repository(image), e["image"]) and fnmatch.fnmatchcase(f"{kind}:{name}", e["package"])), None)
            if allowed:
                used.add(allowed["line"])
            if allowed and allowed["until"] >= today:
                rows.append(("allowed", f"{what} — until {allowed['until']}: {allowed['reason']}"))
            elif p["age"] is not None and p["age"] < grace:
                rows.append(("new", what))
            else:
                rows.append(("UPDATE", what + (f" — its exception ran out on {allowed['until']}" if allowed else "")))
                failed = True
        bad = sum(k == "UPDATE" for k, _ in rows)
        say(f"\n### {image}: " + (f"{bad} to update" if bad else "ok") + (f", {without} without a fix" if without else ""))
        for kind, what in sorted(rows, key=lambda r: ("UPDATE", "new", "allowed").index(r[0])):
            say(f"- {kind}: {what}")

    # One that allows nothing any more hides the next finding of that package.
    if len(results) > 1:
        for e in exceptions:
            if e["line"] not in used and any(fnmatch.fnmatchcase(i, e["image"]) for i in seen):
                say(f"\nNot needed any more, remove it: {exceptions_path}, line {e['line']} ({e['image']} | {e['package']})")
    say("\nAn image needs an update (UPDATE above)." if failed else f"\nNo critical or high finding with a fix that is {grace} days old or older.")
    if report:
        with open(report, "a", encoding="utf-8") as f:
            f.write("\n".join(lines) + "\n")
    return 1 if failed else 0


if __name__ == "__main__":
    if len(sys.argv) < 5:
        fail(__doc__)
    sys.exit(main(sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4:], datetime.date.today()))
