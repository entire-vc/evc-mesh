#!/usr/bin/env python3
"""OSS leak & layering lint gate (blocking CI gate).

Scans the tracked repository tree fail-closed for:
  p0-host-path               personal macOS home path, host name, or private issuer references
  p0-review-entry            deleted one-shot review-entry symbols or scope UUID
  p0-rls-autocommit          dead autocommit set_config('app.current_workspace_id', ..., true)
  oss-domain                 hardcoded internal domains outside frozen Wave 1/2 baseline
  oss-user-path              local /Users/<name> paths outside frozen Wave 1/2 baseline
  oss-operator-name          operator names outside frozen Wave 1/2 baseline
  migration-uuid             non-nil UUID literals in migrations with version > 20261213100
  layering-postgres-import   handler/service non-test imports of internal/repository/postgres
                             beyond the frozen Wave 1/2 baseline

Exceptions live strictly in .oss-leak-lint-allowlist.txt (full-repo mode only;
--diff-base <rev> scans added diff lines in <rev>...HEAD without allowlist bypass):
  path <exact-path> <rule>  # wave1|wave2: rationale

Exit codes:
  0  clean
  1  findings detected
  2  configuration, allowlist, or git diff-base error (fail-closed)
"""
from __future__ import annotations

import argparse
import fnmatch
import os
import re
import subprocess
import sys
from pathlib import Path

ALLOW_DEFAULT = ".oss-leak-lint-allowlist.txt"
MIGRATION_BASELINE_VERSION = 20261213100
NIL_UUID = "00000000-0000-0000-0000-000000000000"

RULES = (
    "p0-host-path",
    "p0-review-entry",
    "p0-rls-autocommit",
    "oss-domain",
    "oss-user-path",
    "oss-operator-name",
    "migration-uuid",
    "layering-postgres-import",
)

# Patterns are constructed dynamically so this script does not self-match.
P0_HOST_PATH_RE = re.compile(
    r"(?:"
    + r"/Users/"
    + r"ro"
    + r"gozhin"
    + r"|MacBook-"
    + r"Pro-8"
    + r"|iss"
    + r"uer183"
    + r")",
    re.I,
)
P0_REVIEW_ENTRY_RE = re.compile(
    r"(?:"
    + r"billing_"
    + r"review_entry"
    + r"|Review"
    + r"Entry"
    + r"|typed-a1-"
    + r"review-entry"
    + r"|33ca"
    + r"26ed-d1c1-4eea-bdc7-6d5f45a0ccae"
    + r")"
)
P0_RLS_AUTOCOMMIT_RE = re.compile(
    r"set_con"
    + r"fig\s*\(\s*'app\.current_work"
    + r"space_id'\s*,[^)]*,\s*true\s*\)",
    re.I,
)
OSS_DOMAIN_RE = re.compile(r"(?:entire" + r"\.host|entire" + r"\.vc)", re.I)
OSS_USER_PATH_RE = re.compile(r"/Users/[A-Za-z0-9._-]+")
OSS_OPERATOR_NAME_RE = re.compile(
    r"(?:(?<![A-Za-z0-9])(?:pa"
    + r"vel|rogo"
    + r"zhin)(?![A-Za-z0-9])|(?<![\u0410-\u044f\u0401\u0451])(?:\u043f\u0430\u0432\u0435\u043b|\u043f\u0430\u0432\u043b(?:\u0430|\u0443|\u043e\u043c|\u0435))(?![\u0410-\u044f\u0401\u0451]))",
    re.I,
)
MIGRATION_FILE_RE = re.compile(r"^migrations/(\d+)_.*\.sql$")
UUID_RE = re.compile(r"\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b", re.I)
PG_IMPORT_RE = re.compile(r'"github\.com/entire-' + r'vc/evc-mesh/internal/repository/postgres"')
HUNK_HEADER_RE = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")

_GIT_C_ESCAPES = {
    "a": 0x07,
    "b": 0x08,
    "t": 0x09,
    "n": 0x0A,
    "v": 0x0B,
    "f": 0x0C,
    "r": 0x0D,
    '"': 0x22,
    "\\": 0x5C,
}


class ConfigError(Exception):
    pass


def _load_allowlist_with_lines(path: Path) -> list[tuple[int, str, str, str]]:
    if not path.is_file():
        raise ConfigError(f"allowlist missing: {path} (fail-closed)")
    try:
        lines = path.read_text(encoding="utf-8").splitlines()
    except (OSError, UnicodeDecodeError) as exc:
        raise ConfigError(f"allowlist unreadable: {exc} (fail-closed)") from None

    entries: list[tuple[int, str, str, str]] = []
    for lineno, raw in enumerate(lines, 1):
        body, sep, reason = raw.partition("#")
        body = body.strip()
        if not body:
            continue
        if not sep or not reason.strip():
            raise ConfigError(f"allowlist line {lineno}: entry without '# reason'")
        parts = body.split()
        if len(parts) != 3 or parts[0] != "path" or (parts[2] != "*" and parts[2] not in RULES):
            raise ConfigError(f"allowlist line {lineno}: expected 'path <glob> <rule|*>'")
        glob_pat, rule = parts[1], parts[2]
        if rule == "layering-postgres-import" and ("*" in glob_pat or "?" in glob_pat):
            raise ConfigError(f"allowlist line {lineno}: wildcards disallowed for layering-postgres-import")
        entries.append((lineno, glob_pat, rule, reason.strip()))
    return entries


def load_allowlist(path: Path) -> list[tuple[str, str, str]]:
    return [(glob_pat, rule, reason) for _, glob_pat, rule, reason in _load_allowlist_with_lines(path)]


def is_allowlisted(entries: list[tuple[str, str, str]], rel_path: str, rule: str) -> bool:
    for glob_pat, entry_rule, _ in entries:
        if entry_rule in ("*", rule) and fnmatch.fnmatch(rel_path, glob_pat):
            return True
    return False


def tracked_files(root: Path, use_git: bool = True) -> list[str]:
    if use_git and (root / ".git").exists():
        res = subprocess.run(
            ["git", "-C", str(root), "ls-files", "-z"],
            capture_output=True,
            check=True,
        )
        raw = res.stdout.decode("utf-8", errors="surrogateescape")
        return [p for p in raw.split("\x00") if p]
    out: list[str] = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in (".git", "node_modules"))
        for fname in sorted(filenames):
            if fname == ".git":
                continue
            rel = (Path(dirpath) / fname).relative_to(root).as_posix()
            out.append(rel)
    return out


TEXT_RULES = (
    ("p0-host-path", P0_HOST_PATH_RE, True),
    ("p0-review-entry", P0_REVIEW_ENTRY_RE, True),
    ("oss-domain", OSS_DOMAIN_RE, True),
    ("oss-user-path", OSS_USER_PATH_RE, False),
    ("oss-operator-name", OSS_OPERATOR_NAME_RE, True),
)


def _find_first_line(lines: list[str], pattern: re.Pattern[str]) -> int:
    for idx, line in enumerate(lines, 1):
        if pattern.search(line):
            return idx
    return 1


def _is_middleware_go(rel_path: str) -> bool:
    return rel_path.startswith("internal/middleware/") and rel_path.endswith(".go") and not rel_path.endswith("_test.go")


def _is_post_baseline_migration(rel_path: str) -> bool:
    m = MIGRATION_FILE_RE.match(rel_path)
    return bool(m and int(m.group(1)) > MIGRATION_BASELINE_VERSION)


def _is_layering_go(rel_path: str) -> bool:
    return (
        (rel_path.startswith("internal/handler/") or rel_path.startswith("internal/service/"))
        and rel_path.endswith(".go")
        and not rel_path.endswith("_test.go")
    )


def _line_has_non_nil_uuid(line: str) -> bool:
    return any(um.group(0).lower() != NIL_UUID for um in UUID_RE.finditer(line))


def _scan_file_raw(rel_path: str, text: str) -> list[tuple[int, str]]:
    findings: list[tuple[int, str]] = []
    lines = text.splitlines()

    for rule, pattern, check_rel_path in TEXT_RULES:
        if pattern.search(text):
            findings.append((_find_first_line(lines, pattern), rule))
        elif check_rel_path and pattern.search(rel_path):
            findings.append((1, rule))

    if _is_middleware_go(rel_path) and P0_RLS_AUTOCOMMIT_RE.search(text):
        findings.append((_find_first_line(lines, P0_RLS_AUTOCOMMIT_RE), "p0-rls-autocommit"))

    if _is_post_baseline_migration(rel_path):
        for idx, line in enumerate(lines, 1):
            if _line_has_non_nil_uuid(line):
                findings.append((idx, "migration-uuid"))
                break

    if _is_layering_go(rel_path) and PG_IMPORT_RE.search(text):
        findings.append((_find_first_line(lines, PG_IMPORT_RE), "layering-postgres-import"))

    return findings


def check_file(rel_path: str, text: str, entries: list[tuple[str, str, str]]) -> list[tuple[str, int, str]]:
    return [
        (rel_path, lineno, rule)
        for lineno, rule in _scan_file_raw(rel_path, text)
        if not is_allowlisted(entries, rel_path, rule)
    ]


def check_new_rel_path(rel_path: str) -> list[tuple[str, int, str]]:
    """Check filename rules for a newly added file (without allowlist bypass)."""
    findings: list[tuple[str, int, str]] = []
    for rule, pattern, check_rel_path in TEXT_RULES:
        if check_rel_path and pattern.search(rel_path):
            findings.append((rel_path, 1, rule))
    return findings


def check_added_line(rel_path: str, lineno: int, line: str) -> list[tuple[str, int, str]]:
    """Check a single added diff line against all rules (without allowlist bypass)."""
    findings: list[tuple[str, int, str]] = []
    for rule, pattern, _ in TEXT_RULES:
        if pattern.search(line):
            findings.append((rel_path, lineno, rule))

    if _is_middleware_go(rel_path) and P0_RLS_AUTOCOMMIT_RE.search(line):
        findings.append((rel_path, lineno, "p0-rls-autocommit"))

    if _is_post_baseline_migration(rel_path) and _line_has_non_nil_uuid(line):
        findings.append((rel_path, lineno, "migration-uuid"))

    if _is_layering_go(rel_path) and PG_IMPORT_RE.search(line):
        findings.append((rel_path, lineno, "layering-postgres-import"))

    return findings


def _run_git(root: Path, *args: str) -> bytes:
    try:
        res = subprocess.run(
            ["git", "--literal-pathspecs", "-C", str(root), *args],
            capture_output=True,
            check=False,
        )
    except OSError as exc:
        raise ConfigError(f"git invocation failed: {exc}") from None
    if res.returncode != 0:
        msg = res.stderr.decode("utf-8", errors="replace").strip()
        detail = f": {msg}" if msg else ""
        raise ConfigError(f"git {' '.join(args)} failed (exit {res.returncode}){detail}")
    return res.stdout


def _consume_quoted_git_path(text: str, start: int = 0) -> tuple[str, int]:
    if start >= len(text) or text[start] != '"':
        raise ConfigError(f"expected quoted git path in {text!r}")
    buf = bytearray()
    i = start + 1
    n = len(text)
    while i < n:
        ch = text[i]
        if ch == '"':
            return buf.decode("utf-8", errors="surrogateescape"), i + 1
        if ch == "\\":
            i += 1
            if i >= n:
                raise ConfigError(f"unterminated C-escape in git path: {text!r}")
            esc = text[i]
            if esc in _GIT_C_ESCAPES:
                buf.append(_GIT_C_ESCAPES[esc])
                i += 1
            elif "0" <= esc <= "7":
                end = i + 1
                while end < n and end - i < 3 and "0" <= text[end] <= "7":
                    end += 1
                val = int(text[i:end], 8)
                if val > 0xFF:
                    raise ConfigError(f"invalid octal escape \\{text[i:end]} in git path: {text!r}")
                buf.append(val)
                i = end
            else:
                raise ConfigError(f"unknown C-escape \\{esc} in git path: {text!r}")
        else:
            buf.extend(ch.encode("utf-8", errors="surrogateescape"))
            i += 1
    raise ConfigError(f"unterminated quoted git path: {text!r}")


def _unquote_git_path(token: str) -> str:
    if token.startswith('"'):
        val, end = _consume_quoted_git_path(token, 0)
        if end != len(token):
            raise ConfigError(f"trailing characters after quoted git path: {token!r}")
        return val
    if '"' in token:
        raise ConfigError(f"unquoted git path contains quote: {token!r}")
    return token


def _parse_paired_paths(text: str, sep: str, label: str) -> str:
    """Parse '<left><sep><right>' where left='a/<rel>' and right='b/<rel>'."""
    if text.startswith('"'):
        left_raw, idx = _consume_quoted_git_path(text, 0)
        if not text[idx:].startswith(sep):
            raise ConfigError(f"unparseable {label} header: {text!r}")
        right_raw = _unquote_git_path(text[idx + len(sep) :])
    else:
        if '"' in text:
            raise ConfigError(f"unquoted {label} header contains quote: {text!r}")
        full_sep = f"{sep}b/"
        sep_len = len(full_sep)
        if not text.startswith("a/") or len(text) < 4 + sep_len or (len(text) - 2 - sep_len) % 2 != 0:
            raise ConfigError(f"unparseable {label} header: {text!r}")
        mid = 2 + (len(text) - 2 - sep_len) // 2
        if text[mid : mid + sep_len] != full_sep:
            raise ConfigError(f"unparseable {label} header: {text!r}")
        left_raw = text[:mid]
        right_raw = text[mid + len(sep) :]
    if not left_raw.startswith("a/") or not right_raw.startswith("b/"):
        raise ConfigError(f"unparseable {label} header: {text!r}")
    left, right = left_raw[2:], right_raw[2:]
    if not left or left != right:
        raise ConfigError(f"unparseable {label} header: {text!r}")
    return left


def _parse_diff_git_path(line: str) -> str:
    # With --no-renames, "diff --git a/<rel> b/<rel>" carries identical paths.
    return _parse_paired_paths(line[len("diff --git ") :], " ", "diff --git")


def _parse_plus_header(line: str, header_file: str | None) -> str | None:
    if line == "+++ /dev/null":
        return None
    raw = line[4:]
    if raw.endswith("\t"):
        raw = raw[:-1]
    if raw.startswith('"'):
        unquoted = _unquote_git_path(raw)
    else:
        if "\t" in raw or '"' in raw:
            raise ConfigError(f"unparseable +++ header: {line!r}")
        unquoted = raw
    if not unquoted.startswith("b/") or len(unquoted) <= 2:
        raise ConfigError(f"unparseable +++ header: {line!r}")
    rel = unquoted[2:]
    if header_file is not None and rel != header_file:
        raise ConfigError(f"mismatched +++ header {rel!r} != {header_file!r}")
    return rel


def _parse_binary_files_header(line: str, header_file: str | None) -> tuple[str, bool, bool]:
    """Parse 'Binary files <left> and <right> differ' -> (rel_path, is_new, is_deleted)."""
    if not line.startswith("Binary files ") or not line.endswith(" differ"):
        raise ConfigError(f"unparseable Binary files header: {line!r}")
    inner = line[len("Binary files ") : -len(" differ")]
    if inner.startswith("/dev/null and "):
        right = _unquote_git_path(inner[len("/dev/null and ") :])
        if not right.startswith("b/") or len(right) <= 2:
            raise ConfigError(f"unparseable Binary files header: {line!r}")
        rel = right[2:]
        is_new, is_deleted = True, False
    elif inner.endswith(" and /dev/null"):
        left = _unquote_git_path(inner[: -len(" and /dev/null")])
        if not left.startswith("a/") or len(left) <= 2:
            raise ConfigError(f"unparseable Binary files header: {line!r}")
        rel = left[2:]
        is_new, is_deleted = False, True
    else:
        rel = _parse_paired_paths(inner, " and ", "Binary files")
        is_new, is_deleted = False, False
    if header_file is not None and rel != header_file:
        raise ConfigError(f"mismatched Binary files header {rel!r} != {header_file!r}")
    return rel, is_new, is_deleted


def _parse_diff(diff_text: str) -> tuple[list[str], list[tuple[str, int, str]], list[str], list[tuple[str, bool]]]:
    """Parse unified=0 git diff into (new_files, added_lines, touched_files, binary_candidates)."""
    lines = diff_text.split("\n")
    if lines and lines[-1] == "":
        lines.pop()

    added_lines: list[tuple[str, int, str]] = []
    new_files: list[str] = []
    new_files_seen: set[str] = set()
    touched_files: list[str] = []
    touched_seen: set[str] = set()
    binary_candidates: list[tuple[str, bool]] = []
    binary_seen: set[str] = set()

    cur_file: str | None = None
    header_file: str | None = None
    is_new_file = False
    new_file_recorded = False
    old_rem = 0
    new_rem = 0
    new_lineno = 0

    def _mark_touched(path: str | None) -> None:
        if path and path not in touched_seen:
            touched_seen.add(path)
            touched_files.append(path)

    def _record_new_file(path: str | None) -> None:
        nonlocal new_file_recorded
        if path and path not in new_files_seen:
            new_files_seen.add(path)
            new_files.append(path)
        _mark_touched(path)
        if path:
            new_file_recorded = True

    def _flush_pending_new_file() -> None:
        if is_new_file and not new_file_recorded:
            _record_new_file(cur_file or header_file)

    for line in lines:
        if old_rem > 0 or new_rem > 0:
            if line.startswith("+"):
                if cur_file is None:
                    raise ConfigError("added diff line encountered without an active +++ target file (fail-closed)")
                added_lines.append((cur_file, new_lineno, line[1:]))
                _mark_touched(cur_file)
                new_lineno += 1
                new_rem -= 1
                continue
            if line.startswith("-"):
                old_rem -= 1
                continue
            if line.startswith(" "):
                old_rem -= 1
                new_rem -= 1
                new_lineno += 1
                continue
            if line.startswith("\\"):
                continue
            old_rem = 0
            new_rem = 0

        if line.startswith("diff --git "):
            _flush_pending_new_file()
            cur_file = None
            header_file = _parse_diff_git_path(line)
            is_new_file = False
            new_file_recorded = False
        elif line.startswith("new file mode "):
            is_new_file = True
        elif line.startswith("deleted file mode "):
            cur_file = None
            is_new_file = False
        elif line == "--- /dev/null":
            is_new_file = True
        elif line.startswith("+++ "):
            cur_file = _parse_plus_header(line, header_file)
            if cur_file is not None and is_new_file:
                _record_new_file(cur_file)
        elif line.startswith("Binary files "):
            rel, bin_is_new, bin_is_deleted = _parse_binary_files_header(line, header_file)
            if bin_is_new:
                _record_new_file(rel)
            if not bin_is_deleted and rel not in binary_seen:
                binary_seen.add(rel)
                binary_candidates.append((rel, bin_is_new))
            cur_file = None
        elif line == "GIT binary patch":
            cur_file = None
        else:
            m_hunk = HUNK_HEADER_RE.match(line)
            if m_hunk:
                old_rem = int(m_hunk.group(2)) if m_hunk.group(2) is not None else 1
                new_rem = int(m_hunk.group(4)) if m_hunk.group(4) is not None else 1
                new_lineno = int(m_hunk.group(3))
                if new_rem > 0 and cur_file is None:
                    raise ConfigError("diff hunk adding lines without an active +++ target file (fail-closed)")

    _flush_pending_new_file()
    return new_files, added_lines, touched_files, binary_candidates


def parse_diff(diff_text: str) -> tuple[list[str], list[tuple[str, int, str]], list[str]]:
    """Parse unified=0 git diff into (new_files, added_lines, touched_files)."""
    new_files, added_lines, touched_files, _ = _parse_diff(diff_text)
    return new_files, added_lines, touched_files


def _is_text_blob(raw: bytes) -> bool:
    """Match scan_repo's UTF-8 text criterion (including NUL-containing UTF-8 files)."""
    try:
        raw.decode("utf-8")
    except UnicodeDecodeError:
        return False
    return True


def _is_self_exempt(root: Path, rel: str, allow_file: Path, custom_allowlist: bool) -> bool:
    if not custom_allowlist and rel == ALLOW_DEFAULT:
        return True
    try:
        return (root / rel).resolve() == allow_file
    except OSError:
        return False


def _check_middleware_rls_matches(
    root: Path,
    added_lines: list[tuple[str, int, str]],
) -> list[tuple[str, int, str]]:
    """Inspect HEAD blobs for touched non-test internal/middleware/*.go files.

    Catches multi-line p0-rls-autocommit matches even on partial edits (e.g.
    changing only the trailing false) -> true) line).
    """
    added_by_file: dict[str, set[int]] = {}
    for rel, lineno, _ in added_lines:
        if _is_middleware_go(rel):
            added_by_file.setdefault(rel, set()).add(lineno)

    findings: list[tuple[str, int, str]] = []
    for rel, added_linenos in added_by_file.items():
        blob = _run_git(root, "cat-file", "blob", f"HEAD:{rel}")
        text = blob.decode("utf-8", errors="surrogateescape")
        for m in P0_RLS_AUTOCOMMIT_RE.finditer(text):
            start_line = text.count("\n", 0, m.start()) + 1
            end_line = text.count("\n", 0, max(m.start(), m.end() - 1)) + 1
            if any(start_line <= ln <= end_line for ln in added_linenos):
                findings.append((rel, start_line, "p0-rls-autocommit"))
    return findings


def scan_diff(root: Path, diff_base: str, allowlist_path: Path | None = None) -> tuple[int, list[tuple[str, int, str]]]:
    if not diff_base or not diff_base.strip() or diff_base.startswith("-"):
        raise ConfigError(f"invalid --diff-base revision: {diff_base!r} (fail-closed)")

    base_sha = _run_git(root, "rev-parse", "--verify", f"{diff_base}^{{commit}}").decode("utf-8", errors="replace").strip()
    if not base_sha:
        raise ConfigError(f"unresolvable --diff-base revision: {diff_base!r} (fail-closed)")
    _run_git(root, "rev-parse", "--verify", "HEAD^{commit}")

    diff_args = (
        "-c", "diff.noprefix=false",
        "-c", "diff.mnemonicPrefix=false",
        "-c", "core.quotePath=false",
        "-c", "diff.submodule=short",
        "diff",
        "--no-ext-diff",
        "--src-prefix=a/",
        "--dst-prefix=b/",
        "--unified=0",
        "--no-color",
        "--no-renames",
    )
    diff_bytes = _run_git(root, *diff_args, f"{base_sha}...HEAD")
    diff_text = diff_bytes.decode("utf-8", errors="surrogateescape")
    new_files, added_lines, touched_files, binary_candidates = _parse_diff(diff_text)

    allow_file = (allowlist_path if allowlist_path is not None else (root / ALLOW_DEFAULT)).resolve()
    custom_allowlist = allowlist_path is not None

    if binary_candidates:
        new_files_seen = set(new_files)
        touched_seen = set(touched_files)
        text_diff_paths: list[str] = []
        merge_base: str | None = None

        for rel, bin_is_new in binary_candidates:
            if _is_self_exempt(root, rel, allow_file, custom_allowlist):
                continue
            obj_type = _run_git(root, "cat-file", "-t", f"HEAD:{rel}").decode("utf-8", errors="replace").strip()
            if obj_type != "blob":
                continue
            head_blob = _run_git(root, "cat-file", "blob", f"HEAD:{rel}")
            if not _is_text_blob(head_blob):
                continue
            if bin_is_new:
                text_diff_paths.append(rel)
                continue
            if merge_base is None:
                merge_base = _run_git(root, "merge-base", base_sha, "HEAD").decode("utf-8", errors="replace").strip()
                if not merge_base:
                    raise ConfigError(f"cannot determine merge-base for {base_sha}...HEAD (fail-closed)")
            old_type = _run_git(root, "cat-file", "-t", f"{merge_base}:{rel}").decode("utf-8", errors="replace").strip()
            if old_type == "blob":
                old_blob = _run_git(root, "cat-file", "blob", f"{merge_base}:{rel}")
                if _is_text_blob(old_blob):
                    text_diff_paths.append(rel)
                    continue
            # Binary -> text replacement: scan all lines of the new text blob.
            head_text = head_blob.decode("utf-8")
            for lineno, line in enumerate(head_text.splitlines(), 1):
                added_lines.append((rel, lineno, line))
            if rel not in touched_seen:
                touched_seen.add(rel)
                touched_files.append(rel)

        for start in range(0, len(text_diff_paths), 100):
            batch = text_diff_paths[start : start + 100]
            fb_bytes = _run_git(root, *diff_args, "--text", f"{base_sha}...HEAD", "--", *batch)
            fb_text = fb_bytes.decode("utf-8", errors="surrogateescape")
            fb_new, fb_added, fb_touched, fb_bin = _parse_diff(fb_text)
            if fb_bin:
                raise ConfigError(f"unexpected Binary files header in --text diff fallback for {fb_bin[0][0]!r}")
            for rel in fb_new:
                if rel not in new_files_seen:
                    new_files_seen.add(rel)
                    new_files.append(rel)
            added_lines.extend(fb_added)
            for rel in fb_touched:
                if rel not in touched_seen:
                    touched_seen.add(rel)
                    touched_files.append(rel)

    findings: list[tuple[str, int, str]] = []
    seen_findings: set[tuple[str, int, str]] = set()

    def _add(item: tuple[str, int, str]) -> None:
        if item not in seen_findings:
            seen_findings.add(item)
            findings.append(item)

    for rel in new_files:
        if _is_self_exempt(root, rel, allow_file, custom_allowlist):
            continue
        for item in check_new_rel_path(rel):
            _add(item)

    exempt_added: list[tuple[str, int, str]] = []
    for rel, lineno, line in added_lines:
        if _is_self_exempt(root, rel, allow_file, custom_allowlist):
            continue
        exempt_added.append((rel, lineno, line))
        for item in check_added_line(rel, lineno, line):
            _add(item)

    for item in _check_middleware_rls_matches(root, exempt_added):
        _add(item)

    scanned_files = sum(1 for rel in touched_files if not _is_self_exempt(root, rel, allow_file, custom_allowlist))
    return scanned_files, findings


def scan_repo(root: Path, allowlist_path: Path | None = None, use_git: bool = True) -> tuple[int, list[tuple[str, int, str]]]:
    allow_file = (allowlist_path if allowlist_path is not None else (root / ALLOW_DEFAULT)).resolve()
    indexed_entries = _load_allowlist_with_lines(allow_file)
    entries = [(glob_pat, rule, reason) for _, glob_pat, rule, reason in indexed_entries]
    entry_hits = [False] * len(indexed_entries)
    files = tracked_files(root, use_git=use_git)
    all_findings: list[tuple[str, int, str]] = []
    for rel in files:
        fpath = root / rel
        if not fpath.is_file() or fpath.resolve() == allow_file:
            continue
        try:
            text = fpath.read_text(encoding="utf-8")
        except (OSError, UnicodeDecodeError):
            continue
        raw = _scan_file_raw(rel, text)
        if not raw:
            continue
        raw_rules = {rule for _, rule in raw}
        for lineno, rule in raw:
            if not is_allowlisted(entries, rel, rule):
                all_findings.append((rel, lineno, rule))
        for idx, (_, glob_pat, entry_rule, _) in enumerate(indexed_entries):
            if (entry_rule == "*" or entry_rule in raw_rules) and fnmatch.fnmatch(rel, glob_pat):
                entry_hits[idx] = True

    for idx, (lineno, glob_pat, _, _) in enumerate(indexed_entries):
        if not entry_hits[idx]:
            all_findings.append((glob_pat, lineno, "stale-allowlist"))
    return len(files), all_findings


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Check tracked files for OSS leaks and layering regressions.")
    parser.add_argument("--root", default=".", help="Repository root directory")
    parser.add_argument("--allowlist", default=None, help="Override path to .oss-leak-lint-allowlist.txt")
    parser.add_argument("--no-git", action="store_true", help="Walk filesystem instead of git ls-files")
    parser.add_argument(
        "--diff-base",
        default=None,
        help="Scan only added diff lines in <rev>...HEAD without .oss-leak-lint-allowlist.txt bypass",
    )
    args = parser.parse_args(argv)

    root = Path(args.root).resolve()
    allow = Path(args.allowlist).resolve() if args.allowlist else None
    try:
        if args.diff_base is not None:
            if args.no_git:
                raise ConfigError("--diff-base cannot be combined with --no-git (fail-closed)")
            scanned, findings = scan_diff(root, args.diff_base, allowlist_path=allow)
        else:
            scanned, findings = scan_repo(root, allowlist_path=allow, use_git=not args.no_git)
    except ConfigError as exc:
        print(f"oss-leak-lint: CONFIG ERROR: {exc}", file=sys.stderr)
        return 2

    if args.diff_base is not None:
        for rel, line, rule in findings:
            print(f"{rel}:{line}: [{rule}] violation in added diff line", file=sys.stderr)
        print(f"oss-leak-lint: scanned {scanned} changed file(s) (diff-base {args.diff_base}), {len(findings)} finding(s)")
    else:
        for rel, line, rule in findings:
            if rule == "stale-allowlist":
                print(f"{rel}:{line}: [{rule}] entry in {ALLOW_DEFAULT} matches no violation", file=sys.stderr)
            else:
                print(f"{rel}:{line}: [{rule}] violation outside .oss-leak-lint-allowlist.txt", file=sys.stderr)
        print(f"oss-leak-lint: scanned {scanned} files, {len(findings)} finding(s)")
    return 1 if findings else 0


if __name__ == "__main__":
    raise SystemExit(main())
