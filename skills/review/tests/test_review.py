#!/usr/bin/env python3
"""Behavior tests for scripts/review.py."""
from __future__ import annotations

import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent.parent / "scripts" / "review.py"
spec = importlib.util.spec_from_file_location("review", SCRIPT)
rv = importlib.util.module_from_spec(spec)
assert spec and spec.loader
spec.loader.exec_module(rv)


def mk_finding(sev: str, path: str, a: int, b: int, title: str) -> dict:
    return {"severity": sev, "file": path, "line_start": a, "line_end": b, "title": title, "claim": "c", "evidence": "e", "fix": "f"}


class ReviewTests(unittest.TestCase):
    ROLES = {
        "review": "gw/gpt-6.1-sol",
        "default": "gw/gemini-4-neon",
        "advisor": "gw/claude-opus-5-5:high",
        "slow": "gw/claude-fable-5-2",
    }

    def test_collect_sorts_and_validates(self):
        fenced = 'Review:\n```json\n' + json.dumps({"findings": [mk_finding("major", "./src/b.py", 10, 12, "Major B"), mk_finding("blocker", "src/a.py", 5, 5, "Blocker A")]}) + '\n```'
        rep = rv.collect_findings([("gw/gpt-6.1-sol", fenced), ("gw/gemini-4-neon", json.dumps({"findings": [mk_finding("minor", "src/c.py", 1, 1, "Minor C")]}))])
        self.assertEqual((rep["ok"], rep["valid"], rep["happy"]), (2, True, False))
        self.assertEqual([(f["severity"], f["file"]) for f in rep["findings"]], [("blocker", "src/a.py"), ("major", "src/b.py"), ("minor", "src/c.py")])
        self.assertIn("[blocker] src/a.py:5-5 (gpt-6.1-sol) Blocker A", rv.format_report(rep))

        # Minor-only is happy; <2 usable out of 2 is invalid and not happy.
        clean = rv.collect_findings([("gw/a", json.dumps({"findings": [mk_finding("minor", "a.py", 1, 1, "Nit")]})), ("gw/b", '{"findings":[]}')])
        self.assertEqual((clean["valid"], clean["happy"]), (True, True))
        bad = rv.collect_findings([("gw/a", '{"findings":[]}'), ("gw/b", "not json")])
        self.assertEqual((bad["valid"], bad["happy"], len(bad["failed"])), (False, False, 1))

    def test_noise_filter(self):
        diff = "diff --git a/go.sum b/go.sum\n+x\ndiff --git a/app.go b/app.go\n+y\ndiff --git a/x.pb.go b/x.pb.go\n+z\n"
        kept, excl = rv.filter_noise(diff)
        self.assertIn("app.go", kept)
        self.assertEqual(excl, ["go.sum", "x.pb.go"])

    def test_panel_diversity_and_exclusions(self):
        old = {k: os.environ.pop(k, None) for k in ("REVIEW_MODEL", "REVIEW_AUTHOR_MODEL")}
        try:
            no_route = lambda: []
            self.assertEqual(rv.resolve_panel("", "", False, lambda: self.ROLES, no_route), ["gw/gpt-6.1-sol:high", "gw/claude-opus-5-5:high"])
            os.environ["REVIEW_AUTHOR_MODEL"] = "claude-opus-5-5[1m]"
            self.assertEqual(rv.resolve_panel("", "", False, lambda: self.ROLES, no_route), ["gw/gpt-6.1-sol:high", "gw/gemini-4-neon:high"])
            self.assertEqual(rv.resolve_panel("", "", True, lambda: self.ROLES, no_route), ["gw/gpt-6.1-sol:high", "gw/gemini-4-neon:high", "gw/claude-opus-5-5:high"])
            self.assertEqual(rv.resolve_panel("gw/a, gw/b:low", "", False, lambda: self.ROLES, no_route), ["gw/a:high", "gw/b:low"])

            # Configured fixed.reviewer wins over advisor/slow (no Ergo or Fable on the panel).
            real_roles = {"default": "gw/gemini-4-neon", "review": "gw/gpt-6.1-sol", "advisor": "gw/amazon-ergo-1.0", "slow": "gw/claude-fable-5-2", "fast": "gw/gemini-4-helium"}
            fixed = lambda: ["gw/claude-opus-5-5", "gw/gpt-6.1-sol"]
            os.environ.pop("REVIEW_AUTHOR_MODEL", None)
            self.assertEqual(rv.resolve_panel("", "", False, lambda: real_roles, fixed), ["gw/claude-opus-5-5:high", "gw/gpt-6.1-sol:high"])
            os.environ["REVIEW_AUTHOR_MODEL"] = "claude-opus-5-5[1m]"
            self.assertEqual(rv.resolve_panel("", "", False, lambda: real_roles, fixed), ["gw/gpt-6.1-sol:high", "gw/gemini-4-neon:high"])
        finally:
            for k, v in old.items():
                if v is not None:
                    os.environ[k] = v
    def test_cli_default_scope_and_positional_pr(self):
        with tempfile.TemporaryDirectory(prefix="review-cli-") as tmp:
            root = Path(tmp)
            fake = root / "bin"
            fake.mkdir()
            (fake / "omp").write_text(f"#!/usr/bin/env bash\necho '{json.dumps(self.ROLES)}'\n")
            (fake / "gh").write_text(
                "#!/usr/bin/env bash\n"
                'if [[ "$1 $2" == "pr view" ]]; then echo \'{"number":42,"title":"T","body":"B","headRefOid":"deadbeef1234","url":"https://github.com/o/r/pull/42"}\'; fi\n'
                'if [[ "$1 $2" == "pr diff" ]]; then printf "diff --git a/a.txt b/a.txt\\n-old\\n+new\\n"; fi\n'
            )
            (fake / "omp").chmod(0o755)
            (fake / "gh").chmod(0o755)

            repo = root / "repo"
            repo.mkdir()
            env = {k: v for k, v in os.environ.items() if k not in ("REVIEW_MODEL", "REVIEW_MODELS", "REVIEW_EXCLUDE", "REVIEW_AUTHOR_MODEL", "XDG_DATA_HOME")}
            env["HOME"] = str(root)
            env["PATH"] = f"{fake}:{env['PATH']}"
            for cmd in (["git", "init", "-q", "-b", "main"], ["git", "config", "user.name", "t"], ["git", "config", "user.email", "t@e"], ["git", "config", "commit.gpgsign", "false"]):
                subprocess.run(cmd, cwd=repo, check=True)
            (repo / "a.txt").write_text("v1\n")
            subprocess.run(["git", "add", "a.txt"], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=repo, check=True)
            subprocess.run(["git", "checkout", "-q", "-b", "feat"], cwd=repo, check=True)
            (repo / "a.txt").write_text("v2\n")
            subprocess.run(["git", "add", "a.txt"], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "feat"], cwd=repo, check=True)

            p = subprocess.run([str(SCRIPT), "run", "--dry-run"], cwd=repo, env=env, text=True, capture_output=True, check=True)
            self.assertIn("gw/gpt-6.1-sol:high, gw/claude-opus-5-5:high", p.stdout)

            (repo / "a.txt").write_text("v3\n")
            p = subprocess.run([str(SCRIPT), "run", "--dry-run"], cwd=repo, env=env, text=True, capture_output=True, check=True)
            run_dir = [l.split("run dir: ", 1)[1] for l in p.stderr.splitlines() if l.startswith("run dir: ")][0]
            self.assertIn("Scope: worktree@", (Path(run_dir) / "task.md").read_text())

            p = subprocess.run([str(SCRIPT), "run", "42", "--dry-run"], cwd=repo, env=env, text=True, capture_output=True, check=True)
            run_dir = [l.split("run dir: ", 1)[1] for l in p.stderr.splitlines() if l.startswith("run dir: ")][0]
            self.assertIn("Scope: o/r#42@deadbeef", (Path(run_dir) / "task.md").read_text())


if __name__ == "__main__":
    unittest.main()
