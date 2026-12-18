#!/usr/bin/env python3
"""Cross-family headless code review runner and GitHub PR thread helper."""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path

NOISE_FILES = {
    "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock",
    "poetry.lock", "uv.lock", "flake.lock", "go.sum", "Gemfile.lock", "composer.lock",
}
NOISE_RE = re.compile(
    r"\.(lock|min\.js|min\.css|map|snap|png|jpe?g|gif|webp|ico|svg|woff2?|ttf|otf|eot|"
    r"pdf|zip|tar|gz|tgz|bz2|xz|7z|jar|wasm|pb\.go|pb\.gw\.go)$"
    r"|(^|/)(__snapshots__|node_modules|vendor|third_party)/|^(dist|build|out)/"
    r"|(^|/)[^/]*(\.generated\.|_generated\.|_gen\.)"
)
SEV_RANK = {"blocker": 3, "major": 2, "minor": 1}
EFFORT_RE = re.compile(r":(off|minimal|low|medium|high|xhigh|max)$")
PR_URL_RE = re.compile(r"^https?://[^/]+/([^/]+/[^/]+)/pull/(\d+)")
SKILL_DIR = Path(__file__).resolve().parent.parent


def die(msg: str, code: int = 64) -> None:
    print(msg, file=sys.stderr)
    sys.exit(code)


def sh(argv: list[str], *, cwd: str | None = None, check: bool = True) -> str:
    p = subprocess.run(argv, cwd=cwd, text=True, capture_output=True)
    if check and p.returncode != 0:
        die(f"{' '.join(argv[:3])}: {(p.stderr or p.stdout).strip()}", p.returncode or 1)
    return p.stdout


def model_family(name: str) -> str:
    s = name.lower()
    for keys, fam in (
        (("claude", "opus", "sonnet", "fable", "anthropic"), "anthropic"),
        (("gpt", "codex", "openai"), "openai"),
        (("gemini", "google"), "google"),
        (("amazon", "ergo", "nova"), "amazon"),
        (("deepseek",), "deepseek"),
    ):
        if any(k in s for k in keys):
            return fam
    return s

def with_effort(m: str) -> str:
    return m if EFFORT_RE.search(m) else f"{m}:high"


def filter_noise(diff_text: str) -> tuple[str, list[str]]:
    kept, excluded, drop = [], [], False
    for line in diff_text.splitlines(keepends=True):
        if line.startswith("diff --git "):
            parts = line.split()
            path = parts[3][2:] if len(parts) >= 4 and parts[3].startswith("b/") else ""
            drop = path.rsplit("/", 1)[-1] in NOISE_FILES or bool(NOISE_RE.search(path))
            if drop:
                excluded.append(path)
        if not drop:
            kept.append(line)
    return "".join(kept), excluded


def default_branch() -> str:
    ref = sh(["git", "symbolic-ref", "--short", "refs/remotes/origin/HEAD"], check=False).strip()
    if ref:
        return ref.removeprefix("origin/")
    for b in ("main", "master"):
        if subprocess.run(["git", "show-ref", "--verify", "--quiet", f"refs/heads/{b}"]).returncode == 0:
            return b
    die("cannot determine default branch; pass --branch <base>")
    return ""


def route_reviewers() -> list[str]:
    xdg = os.environ.get("XDG_DATA_HOME", "")
    base = Path(xdg) / "omp" / "agent" if xdg and (Path(xdg) / "omp").is_dir() else Path.home() / ".omp" / "agent"
    try:
        data = json.loads((base / "paddock" / "route.json").read_text())
        arms = data.get("fixed", {}).get("reviewer") or []
        return [m for m in arms if isinstance(m, str) and m.strip()]
    except (OSError, ValueError, AttributeError):
        return []


def resolve_panel(models_arg: str, exclude: str, all_families: bool, roles_loader=None, reviewers_loader=None) -> list[str]:
    if models_arg:
        pool = [with_effort(m.strip()) for m in models_arg.split(",") if m.strip()]
    elif os.environ.get("REVIEW_MODEL"):
        pool = [with_effort(os.environ["REVIEW_MODEL"].strip())]
    else:
        roles = roles_loader() if roles_loader else json.loads(sh(["omp", "config", "get", "modelRoles"]))
        excl = ""
        if not all_families:
            author = exclude or os.environ.get("REVIEW_AUTHOR_MODEL", "") or roles.get("default", "")
            if author:
                excl = model_family(author)
                print(f"excluding author family: {excl}", file=sys.stderr)
        reviewers = reviewers_loader() if reviewers_loader is not None else route_reviewers()
        candidates = [*reviewers, roles.get("review") or "", roles.get("default") or ""] if reviewers else [roles.get(k) or "" for k in ("review", "default", "advisor", "slow", "fast")]
        pool, seen = [], set()
        for m in candidates:
            fam = model_family(m) if m else ""
            if m and fam != excl and fam not in seen:
                seen.add(fam)
                pool.append(with_effort(m))
    if not pool:
        die("no reviewer models resolved (check modelRoles / --models / --exclude)")
    return pool

def extract_json(text: str) -> dict | None:
    for cand in (text, *(m.group(1) for pat in (r"```(?:json)?\s*(\{.*\})\s*```", r"(\{.*\})") if (m := re.search(pat, text, re.S)))):
        try:
            obj = json.loads(cand)
            if isinstance(obj, dict):
                return obj
        except ValueError:
            pass
    return None


def collect_findings(results: list[tuple[str, str]]) -> dict:
    ok, failed, findings = 0, [], []
    for model, text in results:
        obj = extract_json(text)
        if not isinstance(obj, dict) or not isinstance(obj.get("findings"), list):
            failed.append({"model": model, "reason": "empty output" if not text.strip() else "invalid JSON"})
            continue
        ok += 1
        for f in obj["findings"]:
            if not isinstance(f, dict) or f.get("severity") not in SEV_RANK or not f.get("file") or not f.get("title"):
                continue
            try:
                a = int(f["line_start"])
                b = int(f.get("line_end") or a)
            except (KeyError, TypeError, ValueError):
                continue
            findings.append({
                "model": model.split("/")[-1],
                "severity": f["severity"],
                "file": re.sub(r"^\./", "", str(f["file"])),
                "line_start": min(a, b),
                "line_end": max(a, b),
                "rule": str(f.get("rule") or ""),
                "title": str(f["title"]),
                "claim": str(f.get("claim") or ""),
                "evidence": str(f.get("evidence") or ""),
                "fix": str(f.get("fix") or ""),
            })
    findings.sort(key=lambda x: (-SEV_RANK[x["severity"]], x["file"], x["line_start"], x["model"]))
    valid = ok >= min(2, len(results))
    blocking = sum(1 for f in findings if f["severity"] in ("blocker", "major"))
    return {"k": len(results), "ok": ok, "failed": failed, "findings": findings, "valid": valid, "happy": valid and blocking == 0}


def format_report(rep: dict) -> str:
    lines = [f"reviewers: {rep['ok']}/{rep['k']} usable, findings: {len(rep['findings'])}, happy: {str(rep['happy']).lower()}"]
    lines += [f"failed {f['model']}: {f['reason']}" for f in rep["failed"]]
    for i, f in enumerate(rep["findings"], 1):
        loc = f"{f['file']}:{f['line_start']}-{f['line_end']}"
        lines.append(f"{i}. [{f['severity']}] {loc} ({f['model']}) {f['title']}")
        if f["claim"]:
            lines.append(f"   claim: {f['claim']}")
        if f["fix"]:
            lines.append(f"   fix:   {f['fix']}")
    return "\n".join(lines)


def cmd_run(args: argparse.Namespace) -> int:
    os.environ.pop("PI_CODING_AGENT_DIR", None)
    if args.pr:
        scope, ref = "pr", args.pr
    elif args.branch:
        scope, ref = "branch", args.branch
    elif args.worktree:
        scope, ref = "worktree", ""
    elif args.target:
        if not (args.target.isdigit() or PR_URL_RE.match(args.target)):
            die(f"unrecognized target: {args.target}")
        scope, ref = "pr", args.target
    elif sh(["git", "status", "--porcelain"], check=False).strip():
        scope, ref = "worktree", ""
    else:
        scope, ref = "branch", default_branch()

    run = Path(tempfile.mkdtemp(prefix="review-run."))
    print(f"run dir: {run}", file=sys.stderr)
    cleanup_wt: Path | None = None
    try:
        if scope == "pr":
            meta = json.loads(sh(["gh", "pr", "view", ref, "--json", "number,title,body,headRefOid,url"]))
            num, head, url = str(meta["number"]), meta["headRefOid"], meta["url"]
            m = PR_URL_RE.match(url)
            repo_slug = m.group(1) if m else die(f"cannot parse PR url: {url}")
            diff_raw = sh(["gh", "pr", "diff", num, "-R", repo_slug])
            intent, label = f"PR #{num}: {meta['title']}\n\n{meta.get('body') or ''}", f"{repo_slug}#{num}@{head[:8]}"
            workdir = run / "empty"
            workdir.mkdir()
            remote = re.sub(r"^(git@[^:]+:|https?://[^/]+/)|\.git$", "", sh(["git", "remote", "get-url", "origin"], check=False).strip())
            if remote.lower() == repo_slug.lower():
                sh(["git", "fetch", "-q", "origin", f"pull/{num}/head"])
                wt = run / "wt"
                sh(["git", "worktree", "add", "-q", "--detach", str(wt), head])
                workdir = cleanup_wt = wt
        elif scope == "branch":
            mb = sh(["git", "merge-base", ref, "HEAD"]).strip()
            diff_raw, intent = sh(["git", "diff", mb, "HEAD"]), sh(["git", "log", "--format=%s%n%b", f"{mb}..HEAD"])
            label = f"{sh(['git', 'rev-parse', '--abbrev-ref', 'HEAD']).strip()}@{sh(['git', 'rev-parse', '--short', 'HEAD']).strip()} vs {ref}"
            workdir = Path(sh(["git", "rev-parse", "--show-toplevel"]).strip())
        else:
            diff_raw = sh(["git", "diff", "HEAD"])
            untracked = " ".join(sh(["git", "ls-files", "--others", "--exclude-standard"]).split())
            intent = "Uncommitted changes." + (f" Untracked: {untracked}" if untracked else "")
            label = f"worktree@{sh(['git', 'rev-parse', '--short', 'HEAD']).strip()}"
            workdir = Path(sh(["git", "rev-parse", "--show-toplevel"]).strip())

        diff_patch, excluded = filter_noise(diff_raw)
        (run / "diff.patch").write_text(diff_patch)
        if not diff_patch.strip():
            die(f"No reviewable files in scope ({label})", 3)

        parts = [f"# Review task\n\nScope: {label}\n\n## Intent\n\n{intent.strip()}"]
        if args.focus:
            parts.append(f"## Focus\n\n{args.focus}")
        if excluded:
            parts.append("## Excluded\n\n" + "\n".join(f"- {p}" for p in excluded))
        parts.append(f"## Diff\n\n```diff\n{diff_patch}\n```" if len(diff_patch.encode()) <= 60_000 else f"## Diff\n\nLarge diff: read `{run / 'diff.patch'}`.")
        parts.append("Your cwd is the repo at the reviewed revision. Emit the JSON object from the output contract.")
        (run / "task.md").write_text("\n\n".join(parts) + "\n")
        (run / "omp.yml").write_text('advisor:\n  enabled: false\nmemory:\n  backend: "off"\n')

        panel = resolve_panel(args.models, args.exclude, args.all_families)
        k = args.samples or min(5, len(panel))
        models = [panel[i % len(panel)] for i in range(k)]
        if args.dry_run:
            print(f"dry run: {k} reviewer(s) [{', '.join(models)}] -> {run / 'task.md'}")
            return 0

        print(f"reviewers: {k} [{', '.join(models)}], scope {label}", file=sys.stderr)
        t0, procs = time.monotonic(), []
        for idx, m in enumerate(models, 1):
            sp, ep = run / f"sample-{idx}.stream", run / f"sample-{idx}.err"
            with sp.open("w") as sf, ep.open("w") as ef:
                p = subprocess.Popen(
                    ["omp", "-p", "--no-session", "--mode", "json", "--model", m, "--no-extensions", "--no-skills",
                     "--no-lsp", "--no-title", "--tools", "read,grep,glob", "--config", str(run / "omp.yml"),
                     "--max-time", os.environ.get("REVIEW_MAX_TIME", "20m"),
                     "--append-system-prompt", str(SKILL_DIR / "references/reviewer-prompt.md"), f"@{run / 'task.md'}"],
                    cwd=str(workdir), stdout=sf, stderr=ef,
                )
            procs.append((idx, m, p, sp, ep))

        results = []
        for idx, m, p, sp, ep in procs:
            p.wait()
            last = ""
            for line in sp.read_text().splitlines():
                try:
                    ev = json.loads(line)
                except ValueError:
                    continue
                if ev.get("type") == "message_end" and ev.get("message", {}).get("role") == "assistant":
                    last = "".join(c.get("text", "") for c in ev["message"].get("content", []) if c.get("type") == "text")
            (run / f"sample-{idx}.out").write_text(last)
            results.append((m, last))

        print(f"done in {int(time.monotonic() - t0)}s", file=sys.stderr)
        rep = collect_findings(results)
        (run / "report.json").write_text(json.dumps(rep, indent=2) + "\n")
        print(json.dumps(rep, indent=2) if args.json else format_report(rep))
        print(f"run dir: {run}")
        return 0 if rep["valid"] else 2
    finally:
        if cleanup_wt:
            subprocess.run(["git", "worktree", "remove", "--force", str(cleanup_wt)], stderr=subprocess.DEVNULL)


def _gql(query: str, *, paginate: bool = False, ints: dict[str, int] | None = None, **fields: str):
    argv = ["gh", "api", "graphql"] + (["--paginate", "--slurp"] if paginate else [])
    for k, v in fields.items():
        argv += ["-f", f"{k}={v}"]
    for k, v in (ints or {}).items():
        argv += ["-F", f"{k}={v}"]
    return json.loads(sh(argv + ["-f", f"query={query}"]))


def cmd_pr(args: argparse.Namespace) -> int:
    if args.op == "state":
        meta = json.loads(sh(["gh", "pr", "view", args.ref, "--json", "url,number"]))
        m = PR_URL_RE.match(meta["url"]) or die(f"cannot parse PR url: {meta['url']}")
        owner, name = m.group(1).split("/", 1)
        q = """query($owner:String!,$name:String!,$n:Int!,$endCursor:String){repository(owner:$owner,name:$name){pullRequest(number:$n){
          url headRefOid commits(last:1){nodes{commit{statusCheckRollup{state}}}}
          reviewThreads(first:100,after:$endCursor){pageInfo{hasNextPage endCursor} nodes{id isResolved path line
            opener: comments(first:1){nodes{author{login} body}} latest: comments(last:1){nodes{author{login}}}}}
        }}}"""
        pages = _gql(q, paginate=True, owner=owner, name=name, ints={"n": int(meta["number"])})
        me = sh(["gh", "api", "user", "-q", ".login"]).strip()
        p = pages[0]["data"]["repository"]["pullRequest"]
        threads = [t for pg in pages for t in pg["data"]["repository"]["pullRequest"]["reviewThreads"]["nodes"] if not t["isResolved"]]
        ci = p["commits"]["nodes"]
        print(json.dumps({
            "url": p["url"], "head": p["headRefOid"][:10],
            "ci": (ci[0]["commit"]["statusCheckRollup"] or {}).get("state") if ci else None,
            "unresolved": [{
                "id": t["id"], "path": t["path"], "line": t["line"],
                "author": t["opener"]["nodes"][0]["author"]["login"],
                "last_author": t["latest"]["nodes"][0]["author"]["login"],
                "awaiting_me": t["latest"]["nodes"][0]["author"]["login"] != me,
                "gist": (t["opener"]["nodes"][0]["body"] or "").splitlines()[0][:200],
            } for t in threads],
        }, indent=2))
    elif args.op == "thread":
        q = "query($t:ID!){node(id:$t){... on PullRequestReviewThread{path line isResolved comments(first:100){nodes{author{login} createdAt body}}}}}"
        d = _gql(q, t=args.ref)["data"]["node"]
        print(f"{d['path']}:{d['line']} resolved={d['isResolved']}")
        for c in d["comments"]["nodes"]:
            print(f"--- {c['author']['login']} {c['createdAt']}\n{c['body']}")
    elif args.op == "reply":
        body = sys.stdin.read()
        if not body.strip():
            die("empty reply body on stdin", 65)
        q = "mutation($t:ID!,$b:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$t,body:$b}){comment{url}}}"
        url = _gql(q, t=args.ref, b=body)["data"]["addPullRequestReviewThreadReply"]["comment"]["url"]
        if not url:
            die(f"reply failed on {args.ref}; not resolving", 1)
        print(url)
        if args.resolve:
            rq = "mutation($t:ID!){resolveReviewThread(input:{threadId:$t}){thread{isResolved}}}"
            if not _gql(rq, t=args.ref)["data"]["resolveReviewThread"]["thread"]["isResolved"]:
                die(f"replied but resolve failed on {args.ref}", 1)
            print("resolved=true")
    return 0


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(prog="review.py")
    sub = p.add_subparsers(dest="cmd", required=True)

    r = sub.add_parser("run", help="Run cross-family reviewers")
    r.add_argument("target", nargs="?")
    g = r.add_mutually_exclusive_group()
    g.add_argument("--worktree", action="store_true")
    g.add_argument("--branch", metavar="BASE")
    g.add_argument("--pr", metavar="N|URL")
    r.add_argument("--samples", type=int, choices=range(1, 6))
    r.add_argument("--models", default=os.environ.get("REVIEW_MODELS", ""))
    r.add_argument("--exclude", default=os.environ.get("REVIEW_EXCLUDE", ""))
    r.add_argument("--all-families", action="store_true")
    r.add_argument("--focus", default="")
    r.add_argument("--dry-run", action="store_true")
    r.add_argument("--json", action="store_true")

    pr = sub.add_parser("pr", help="GitHub PR thread helpers")
    pr.add_argument("op", choices=["state", "thread", "reply"])
    pr.add_argument("ref")
    pr.add_argument("--resolve", action="store_true")

    args = p.parse_args(argv)
    return cmd_run(args) if args.cmd == "run" else cmd_pr(args)


if __name__ == "__main__":
    sys.exit(main())
