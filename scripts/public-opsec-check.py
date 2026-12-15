#!/usr/bin/env python3
"""Public repository OpSec & leak-prevention scanner.

Runs in GitHub Actions (and locally) to block internal hostnames, local paths,
secret/key paths, staging URLs, internal orchestration identifiers, and
temporary review screenshots from leaking into public repositories.

Design invariant:
  - This file is public and MUST NEVER contain plaintext internal hostnames,
    IP addresses, usernames, or private staging domains.
  - Exact internal identifiers are supplied via the PUBLIC_OPSEC_DENYLIST
    environment variable (from a GitHub Actions Secret) and matched values are
    NEVER echoed to stdout/stderr.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import urllib.request
from pathlib import Path

GENERIC_RULES: list[tuple[str, re.Pattern[str], str, set[str]]] = [
    (
        "local-user-path",
        re.compile(
            r"(?<![A-Za-z0-9_./-])(?:/Users/[A-Za-z0-9._-]+/|/home/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+/|C:\\Users\\[A-Za-z0-9._-]+\\)"
        ),
        "Remove local OS user path; use repo-relative paths instead.",
        {"metadata", "commit", "diff"},
    ),
    (
        "local-ops-path",
        re.compile(
            r"(?<![A-Za-z0-9_./-])(?:/opt/[A-Za-z0-9._-]+/|~/\.ssh/|~/orca/|~/GitHub/)"
        ),
        "Remove host/workspace path; use generic wording or repo-relative paths.",
        {"metadata", "commit", "diff"},
    ),
    (
        "private-key-or-secret-path",
        re.compile(
            r"(?:-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----|\.ssh/[A-Za-z0-9._-]+|[A-Za-z0-9._-]*secrets\.json|(?<![A-Za-z0-9_.-])\.env\.(?:local|prod|production|staging|test|ims)\b)"
        ),
        "Remove private key material, key file path, or non-public env filename.",
        {"metadata", "commit", "diff"},
    ),
    (
        "token-prefix",
        re.compile(
            r"\b(?:sk-proj-[A-Za-z0-9_-]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{16,}|0x4AAAAA[A-Za-z0-9_-]{12,})\b"
        ),
        "Remove token, API key, or test widget key; use placeholder variables.",
        {"metadata", "commit", "diff"},
    ),
    (
        "ssh-command",
        re.compile(r"(?i)\bssh\s+(?:-[pi]\s+\S+|root@|[a-z0-9._-]+@\d{1,3}(?:\.\d{1,3}){3})"),
        "Remove SSH connection details (host, port, user, or identity file).",
        {"metadata", "commit", "diff"},
    ),
    (
        "raw-ipv4-endpoint",
        re.compile(
            r"(?i)(?:https?://|@|\bhost\s*[=:]\s*)((?!127\.0\.0\.1\b|0\.0\.0\.0\b|192\.0\.2\.\d+\b|198\.51\.100\.\d+\b|203\.0\.113\.\d+\b)\d{1,3}(?:\.\d{1,3}){3})\b"
        ),
        "Remove raw IPv4 endpoint; use RFC 2606 example domains.",
        {"metadata", "commit"},
    ),
    (
        "internal-bot-or-staging-naming",
        re.compile(r"(?i)(?:\b[a-z0-9-]+-Bot\b|\bShared/wanmo\b)"),
        "Remove internal agent/orchestration references from public text.",
        {"metadata", "commit", "diff"},
    ),
]

FORBIDDEN_PATH_PATTERNS = [
    re.compile(r"^docs/review/"),
    re.compile(r"^review-screenshots/"),
    re.compile(r"^screenshots/pr-"),
]

IMAGE_EXTENSIONS = {".png", ".jpg", ".jpeg", ".webp"}


def load_private_denylist() -> list[str]:
    items: list[str] = []
    seen: set[str] = set()

    def add_lines(raw_text: str) -> None:
        for line in raw_text.splitlines():
            s = line.strip()
            if not s or s.startswith("#"):
                continue
            low = s.lower()
            if low not in seen:
                seen.add(low)
                items.append(low)

    add_lines(os.environ.get("PUBLIC_OPSEC_DENYLIST", ""))

    file_candidates: list[Path] = []
    env_file = os.environ.get("PUBLIC_OPSEC_DENYLIST_FILE", "").strip()
    if env_file:
        file_candidates.append(Path(env_file).expanduser())
    file_candidates.append(Path.home() / ".config" / "public-opsec" / "denylist.txt")

    for path in file_candidates:
        if path.is_file():
            try:
                add_lines(path.read_text(encoding="utf-8"))
            except OSError:
                pass
    return items


def scan_text(
    text: str,
    location: str,
    scope: str,
    denylist: list[str],
    skip_generic: bool = False,
) -> list[str]:
    findings: list[str] = []
    if not text:
        return findings
    for line_no, line in enumerate(text.splitlines(), 1):
        if not skip_generic:
            for rule_id, pattern, hint, scopes in GENERIC_RULES:
                if scope not in scopes:
                    continue
                if pattern.search(line):
                    findings.append(
                        f"[FAIL] rule={rule_id} location={location} line={line_no} hint={hint}"
                    )
        low = line.lower()
        for idx, needle in enumerate(denylist, 1):
            if needle in low:
                findings.append(
                    f"[FAIL] rule=private-denylist entry=#{idx} location={location} line={line_no} "
                    "hint=Remove internal host/staging/account identifier (matched value redacted)."
                )
    return findings


def fetch_pr_commits(repo: str, pr_number: int, token: str) -> list[tuple[str, str]]:
    if not token:
        return []
    url = f"https://api.github.com/repos/{repo}/pulls/{pr_number}/commits?per_page=100"
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            data = json.loads(resp.read().decode("utf-8"))
    except Exception as exc:
        print(f"[WARN] Could not fetch PR commits via API: {exc}", file=sys.stderr)
        return []
    return [(c.get("sha", "")[:9], (c.get("commit") or {}).get("message", "")) for c in data]


def run_metadata_mode(denylist: list[str]) -> list[str]:
    event_path = os.environ.get("GITHUB_EVENT_PATH")
    event_name = os.environ.get("GITHUB_EVENT_NAME", "")
    if not event_path or not os.path.exists(event_path):
        print("[WARN] GITHUB_EVENT_PATH not set; nothing to scan in metadata mode.")
        return []
    event = json.loads(Path(event_path).read_text(encoding="utf-8"))
    findings: list[str] = []

    if event_name in {"pull_request", "pull_request_target"}:
        pr = event.get("pull_request") or {}
        findings += scan_text(pr.get("title") or "", "pr.title", "metadata", denylist)
        findings += scan_text(pr.get("body") or "", "pr.body", "metadata", denylist)
        repo = (event.get("repository") or {}).get("full_name", "")
        pr_num = pr.get("number")
        token = os.environ.get("GH_TOKEN", "")
        if repo and pr_num:
            for sha, msg in fetch_pr_commits(repo, int(pr_num), token):
                findings += scan_text(msg, f"commit:{sha}", "commit", denylist)
    elif event_name == "issues":
        issue = event.get("issue") or {}
        findings += scan_text(issue.get("title") or "", "issue.title", "metadata", denylist)
        findings += scan_text(issue.get("body") or "", "issue.body", "metadata", denylist)
    elif event_name == "issue_comment":
        comment = event.get("comment") or {}
        findings += scan_text(comment.get("body") or "", "comment.body", "metadata", denylist)
    else:
        print(f"[INFO] Unhandled event_name={event_name}; skipping metadata scan.")

    return findings


def scan_image_bytes(path: Path, denylist: list[str]) -> list[str]:
    findings: list[str] = []
    if not path.is_file():
        return findings
    raw = path.read_bytes()
    if b"Exif\x00\x00" in raw:
        findings.append(
            f"[FAIL] rule=image-exif location={path.as_posix()} line=0 "
            "hint=Strip EXIF metadata from image before committing."
        )
    low = raw.lower()
    for pat in (b"/users/", b"c:\\users\\"):
        if pat in low:
            findings.append(
                f"[FAIL] rule=image-metadata-path location={path.as_posix()} line=0 "
                "hint=Image metadata contains local filesystem path; strip metadata."
            )
    for idx, needle in enumerate(denylist, 1):
        if len(needle) >= 6 and needle.encode("utf-8", errors="ignore") in low:
            findings.append(
                f"[FAIL] rule=image-private-denylist entry=#{idx} location={path.as_posix()} line=0 "
                "hint=Image bytes/metadata matched private denylist (redacted)."
            )
    return findings


def run_diff_mode(base: str, head: str, denylist: list[str]) -> list[str]:
    findings: list[str] = []

    log_proc = subprocess.run(
        ["git", "log", "--format=%H%x1f%B%x1e", f"{base}..{head}"],
        capture_output=True,
        text=True,
        errors="replace",
        check=True,
    )
    for rec in log_proc.stdout.split("\x1e"):
        rec = rec.strip()
        if not rec or "\x1f" not in rec:
            continue
        sha, msg = rec.split("\x1f", 1)
        findings += scan_text(msg, f"commit:{sha[:9]}", "commit", denylist)

    names_proc = subprocess.run(
        ["git", "diff", "--name-only", "--diff-filter=AMR", f"{base}...{head}"],
        capture_output=True,
        text=True,
        check=True,
    )
    changed_files = [f.strip() for f in names_proc.stdout.splitlines() if f.strip()]
    for rel in changed_files:
        for pat in FORBIDDEN_PATH_PATTERNS:
            if pat.search(rel):
                findings.append(
                    f"[FAIL] rule=forbidden-review-asset location={rel} line=0 "
                    "hint=Do not commit temporary PR review screenshots to public repositories."
                )
        p = Path(rel)
        if p.suffix.lower() in IMAGE_EXTENSIONS and p.exists():
            findings += scan_image_bytes(p, denylist)

    diff_proc = subprocess.run(
        ["git", "diff", "--unified=0", "--no-color", f"{base}...{head}"],
        capture_output=True,
        text=True,
        errors="replace",
        check=True,
    )
    current_file = ""
    current_line = 0
    hunk_re = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)")
    for raw_line in diff_proc.stdout.splitlines():
        if raw_line.startswith("+++ b/"):
            current_file = raw_line[6:]
            continue
        m = hunk_re.match(raw_line)
        if m:
            current_line = int(m.group(1))
            continue
        if raw_line.startswith("+") and not raw_line.startswith("+++"):
            added = raw_line[1:]
            skip_generic = current_file == "scripts/public-opsec-check.py"
            for item in scan_text(added, current_file or "diff", "diff", denylist, skip_generic=skip_generic):
                findings.append(item.replace("line=1 ", f"line={current_line} "))
            current_line += 1

    return findings


def run_self_test() -> int:
    deny = ["internal-host-alpha", "staging.internal.example"]
    bad_cases = [
        ("path", "/Users/alice/workspace/script.sh"),
        ("ssh", "ssh -p 2222 root@198.18.0.5"),
        ("pem", "-----BEGIN OPENSSH PRIVATE KEY-----"),
        ("keypath", "Use ~/.ssh/id_ed25519 to connect"),
        ("secrets", "Saved to admin.secrets.json"),
        ("denylist", "Verified on INTERNAL-HOST-ALPHA"),
    ]
    for name, sample in bad_cases:
        res = scan_text(sample, f"test:{name}", "metadata", deny)
        assert res, f"Expected failure for {name}"
        for line in res:
            assert "internal-host-alpha" not in line.lower(), "Denylist value leaked in output!"
            assert "alice" not in line.lower(), "Path value leaked in output!"

    good_cases = [
        "Modified src/components/pages/navbar/home/stats-size.ts and /home/light-metallic-ribbons.avif",
        "Tested ClickHouse 25.8.33.6 and staging.example.com",
        "Co-authored-by: OpenBot <335604065+openbotgit[bot]@users.noreply.github.com>",
    ]
    for sample in good_cases:
        res = scan_text(sample, "test:good", "metadata", deny)
        assert not res, f"Unexpected false positive on clean text: {res}"

    print("SELF_TEST_OK")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="Public repository OpSec leak scanner")
    parser.add_argument("--mode", choices=["metadata", "diff", "self-test"], required=True)
    parser.add_argument("--base", default="")
    parser.add_argument("--head", default="HEAD")
    args = parser.parse_args()

    if args.mode == "self-test":
        return run_self_test()

    denylist = load_private_denylist()
    if args.mode == "metadata":
        findings = run_metadata_mode(denylist)
    else:
        if not args.base:
            print("[ERR] --base is required for --mode diff", file=sys.stderr)
            return 2
        findings = run_diff_mode(args.base, args.head, denylist)

    if findings:
        print(f"Public OpSec Gate FAILED ({len(findings)} finding(s)):")
        for f in findings[:50]:
            print(" ", f)
        if len(findings) > 50:
            print(f"  ... and {len(findings) - 50} more.")
        return 1

    print(f"Public OpSec Gate PASSED (mode={args.mode}, private_entries={len(denylist)}).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
