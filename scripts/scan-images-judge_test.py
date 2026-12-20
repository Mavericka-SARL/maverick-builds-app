#!/usr/bin/env python3
"""Tests of scan-images-judge.py: python3 scripts/scan-images-judge_test.py"""
import contextlib
import datetime
import importlib.util
import io
import json
import pathlib
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("judge", HERE / "scan-images-judge.py")
judge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(judge)

TODAY = datetime.date(2026, 12, 19)


def match(name="openssl", severity="High", days=30, state="fixed", kind="apk", vuln="CVE-1"):
    available = [] if days is None else [{"version": "2", "date": str(TODAY - datetime.timedelta(days=days)), "kind": "first-observed"}]
    return {
        "vulnerability": {"id": vuln, "severity": severity, "fix": {"state": state, "versions": ["2"] if state == "fixed" else [], "available": available}},
        "artifact": {"type": kind, "name": name, "version": "1"},
    }


class Judge(unittest.TestCase):
    def run_judge(self, matches, exceptions="", image="registry.test/proxy:1", more=()):
        with tempfile.TemporaryDirectory() as d:
            d = pathlib.Path(d)
            (d / "exceptions").write_text(exceptions)
            paths = []
            for n, (i, m) in enumerate([(image, matches), *more]):
                paths.append(d / f"{n}.json")
                paths[-1].write_text(json.dumps({"source": {"target": {"userInput": i}}, "matches": m}))
            out = io.StringIO()
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
                try:
                    code = judge.main(str(d / "exceptions"), 14, str(d / "report"), [str(p) for p in paths], TODAY)
                except SystemExit as e:
                    code = e.code
            return code, out.getvalue()

    def test_nothing_found(self):
        self.assertEqual(self.run_judge([])[0], 0)

    def test_a_fix_that_is_old_enough_fails(self):
        code, out = self.run_judge([match(days=14)])
        self.assertEqual(code, 1)
        self.assertIn("UPDATE: openssl 1 (apk): 0 critical, 1 high; fixed in 2, out for 14 days", out)

    def test_a_newer_fix_warns(self):
        code, out = self.run_judge([match(days=13, severity="Critical")])
        self.assertEqual(code, 0)
        self.assertIn("- new: openssl", out)

    def test_the_oldest_fix_of_a_package_counts(self):
        self.assertEqual(self.run_judge([match(days=3), match(days=20, vuln="CVE-2")])[0], 1)

    def test_a_fix_without_a_date_counts_as_old(self):
        self.assertEqual(self.run_judge([match(days=3), match(days=None, vuln="CVE-2")])[0], 1)

    def test_what_has_no_fix_is_counted_only(self):
        code, out = self.run_judge([match(state="not-fixed", days=None), match(state="wont-fix", days=None, vuln="CVE-2")])
        self.assertEqual(code, 0)
        self.assertIn("ok, 2 without a fix", out)

    def test_lower_severities_do_not_count(self):
        self.assertEqual(self.run_judge([match(severity="Medium"), match(severity="Low"), match(severity="Negligible")])[0], 0)

    def test_an_exception_allows_its_package_in_its_image(self):
        line = "registry.test/proxy | apk:* | until 2027-01-19 | not loaded by the program"
        code, out = self.run_judge([match()], line)
        self.assertEqual(code, 0)
        self.assertIn("until 2027-01-19: not loaded by the program", out)
        self.assertEqual(self.run_judge([match(kind="go-module")], line)[0], 1)
        self.assertEqual(self.run_judge([match()], line, image="registry.test/web:1")[0], 1)

    def test_an_exception_runs_out(self):
        code, out = self.run_judge([match()], "registry.test/proxy | apk:openssl | until 2026-12-18 | waiting for upstream")
        self.assertEqual(code, 1)
        self.assertIn("its exception ran out on 2026-12-18", out)
        self.assertEqual(self.run_judge([match()], "registry.test/proxy | apk:openssl | until 2026-12-19 | waiting")[0], 0)

    def test_an_exception_needs_a_reason_and_an_end(self):
        for line in ("registry.test/proxy | apk:openssl | until 2027-01-19", "registry.test/proxy | apk:openssl | until 2027-01-19 | ",
                     "registry.test/proxy | apk:openssl | forever | no", "registry.test/proxy | apk:openssl | until 2028-01-01 | too far"):
            self.assertEqual(self.run_judge([], line)[0], 2, line)

    def test_an_exception_that_is_not_needed_is_named(self):
        line = "registry.test/proxy | apk:zlib | until 2027-01-19 | waiting"
        self.assertIn("Not needed any more", self.run_judge([], line, more=[("registry.test/web:1", [])])[1])
        # One image alone says nothing about the others' exceptions.
        self.assertNotIn("Not needed any more", self.run_judge([], line, image="registry.test/web:1")[1])

    def test_an_image_name_without_tag_digest_and_source(self):
        for image in ("registry:caddy:2.11.9-alpine", "caddy@sha256:abc", "docker:caddy", "caddy:2@sha256:abc"):
            self.assertEqual(judge.repository(image), "caddy")
        self.assertEqual(judge.repository("localhost:5000/a/b:1"), "localhost:5000/a/b")

    def test_the_exceptions_in_the_repository_can_be_read(self):
        judge.read_exceptions(HERE.parent / "deploy/image-scan-exceptions.txt", datetime.date.today())


if __name__ == "__main__":
    unittest.main()
