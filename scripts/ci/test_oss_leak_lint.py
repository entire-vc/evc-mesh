#!/usr/bin/env python3
"""Red/green tests for scripts/ci/oss_leak_lint.py.

Run: python3 scripts/ci/test_oss_leak_lint.py
"""
from __future__ import annotations

import contextlib
import io
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parent.parent
sys.path.insert(0, str(HERE))
import oss_leak_lint as lint  # noqa: E402


# Build forbidden tokens at runtime so this test file remains clean under oss-leak-lint.
def _tok(*parts: str) -> str:
    return "".join(parts)


HOST_USER_PATH = _tok("/Users/", "ro", "gozhin/work")
HOST_NAME = _tok("MacBook-", "Pro-8", ".local")
ISSUER_NAME = _tok("iss", "uer183")
REVIEW_ENTRY_SQL = _tok("billing_", "review_entry")
REVIEW_ENTRY_SYM = _tok("Review", "EntryAssignment")
REVIEW_ENTRY_UUID = _tok("33ca", "26ed-d1c1-4eea-bdc7-6d5f45a0ccae")
RLS_AUTOCOMMIT = _tok("SELECT set_con", "fig('app.current_work", "space_id', $1, true)")
DOMAIN_HOST = _tok("https://git.", "entire", ".host/org/repo")
DOMAIN_VC = _tok("https://spark.", "entire", ".vc")
GENERIC_USER_PATH = _tok("/Users/", "alice/projects")
OP_NAME_EN = _tok("Pa", "vel")
OP_NAME_SNAKE = _tok("pa", "vel_id")
OP_NAME_RU = "\u041f\u0430\u0432\u0435\u043b"
OP_NAME_RU_INFLECTIONS = (
    "\u043f\u0430\u0432\u043b\u0430",
    "\u043f\u0430\u0432\u043b\u0443",
    "\u043f\u0430\u0432\u043b\u043e\u043c",
    "\u043f\u0430\u0432\u043b\u0435",
)
PG_IMPORT = _tok('"github.com/entire-', 'vc/evc-mesh/internal/repository/postgres"')


class OSSLeakLintTest(unittest.TestCase):
    def _make_tree(self, files: dict[str, str], allow: str | None = "", git_init: bool = False) -> Path:
        root = Path(tempfile.mkdtemp(prefix="oss-leak-lint-test-"))
        self.addCleanup(lambda: subprocess.run(["rm", "-rf", str(root)], check=False))
        if allow is not None:
            (root / lint.ALLOW_DEFAULT).write_text(allow, encoding="utf-8")
        for rel, body in files.items():
            fpath = root / rel
            fpath.parent.mkdir(parents=True, exist_ok=True)
            fpath.write_text(body, encoding="utf-8")
        if git_init:
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            subprocess.run(["git", "-C", str(root), "add", "-A"], check=True)
        return root

    def _run_cli(self, root: Path, *extra: str) -> tuple[int, str, str]:
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = lint.main(["--root", str(root), *extra])
        return code, out.getvalue(), err.getvalue()

    def _git(self, root: Path, *args: str) -> str:
        res = subprocess.run(
            [
                "git",
                "-C",
                str(root),
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.com",
                "-c",
                "commit.gpgsign=false",
                *args,
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        return res.stdout.strip()

    def _write_files(self, root: Path, files: dict[str, str | bytes]) -> None:
        for rel, body in files.items():
            fpath = root / rel
            fpath.parent.mkdir(parents=True, exist_ok=True)
            if isinstance(body, bytes):
                fpath.write_bytes(body)
            else:
                fpath.write_text(body, encoding="utf-8")

    def _make_git_repo(self, files: dict[str, str | bytes], allow: str | None = "") -> tuple[Path, str]:
        root = self._make_tree({}, allow=allow, git_init=True)
        self._write_files(root, files)
        self._git(root, "add", "-A")
        self._git(root, "commit", "--allow-empty", "-qm", "base")
        return root, self._git(root, "rev-parse", "HEAD")

    def _commit_files(self, root: Path, files: dict[str, str | bytes], msg: str) -> str:
        self._write_files(root, files)
        self._git(root, "add", "-A")
        self._git(root, "commit", "-qm", msg)
        return self._git(root, "rev-parse", "HEAD")

    def test_clean_tree_passes(self):
        root = self._make_tree(
            {
                ".git": f"gitdir: {GENERIC_USER_PATH}/.git/worktrees/wt1\n",
                "README.md": "Standard OSS config using https://gitlab.example.com and /opt/app\n",
                "migrations/20261214000_clean.sql": f"SELECT '{lint.NIL_UUID}';\n",
                "internal/middleware/ws.go": "package middleware\n// SELECT set_config('app.current_workspace_id', $1, false)\n",
                "internal/handler/h_test.go": f"package handler\nimport _ {PG_IMPORT}\n",
                "internal/repository/postgres/repo.go": f"package postgres\nimport _ {PG_IMPORT}\n",
            }
        )
        code, _, err = self._run_cli(root, "--no-git")
        self.assertEqual(code, 0, msg=err)

    def test_rules_fail_closed_when_triggered(self):
        cases = [
            ("p0-host-path", {"cfg.txt": HOST_USER_PATH + "\n"}),
            ("p0-host-path", {"host.txt": HOST_NAME + "\n"}),
            ("p0-host-path", {_tok("cmd/private-", ISSUER_NAME, "/main.go"): "package main\n"}),
            ("p0-review-entry", {"internal/a.go": f"// {REVIEW_ENTRY_SYM}\n"}),
            ("p0-review-entry", {"internal/b.go": f"// {REVIEW_ENTRY_UUID}\n"}),
            ("p0-review-entry", {f"migrations/20261214001_{REVIEW_ENTRY_SQL}.sql": "-- empty\n"}),
            ("p0-rls-autocommit", {"internal/middleware/ws.go": f"package middleware\n// {RLS_AUTOCOMMIT}\n"}),
            ("oss-domain", {"web/a.ts": f"const u = '{DOMAIN_HOST}';\n"}),
            ("oss-domain", {"web/b.ts": f"const u = '{DOMAIN_VC}';\n"}),
            ("oss-user-path", {"scripts/a.sh": f"cd {GENERIC_USER_PATH}\n"}),
            ("oss-operator-name", {"internal/a.go": f"// approved by {OP_NAME_EN}\n"}),
            ("oss-operator-name", {"internal/a_snake.go": f"// {OP_NAME_SNAKE}\n"}),
            ("oss-operator-name", {"internal/b.go": f"// {OP_NAME_RU}\n"}),
            *(("oss-operator-name", {f"internal/b_{i}.go": f"// {form}\n"}) for i, form in enumerate(OP_NAME_RU_INFLECTIONS)),
            ("migration-uuid", {"migrations/20261214000_seed.sql": "SELECT '11111111-2222-3333-4444-555555555555';\n"}),
            ("layering-postgres-import", {"internal/handler/new_h.go": f"package handler\nimport {PG_IMPORT}\n"}),
            ("layering-postgres-import", {"internal/service/new_s.go": f"package service\nimport {PG_IMPORT}\n"}),
        ]
        for expected_rule, files in cases:
            with self.subTest(rule=expected_rule, files=list(files)):
                root = self._make_tree(files)
                code, _, err = self._run_cli(root, "--no-git")
                self.assertEqual(code, 1, msg=f"expected exit 1 for {expected_rule}, got {code}: {err}")
                self.assertIn(f"[{expected_rule}]", err)

    def test_historical_migration_uuid_before_baseline_allowed(self):
        root = self._make_tree(
            {
                "migrations/20261213100_legacy.sql": "SELECT '11111111-2222-3333-4444-555555555555';\n",
            }
        )
        code, _, err = self._run_cli(root, "--no-git")
        self.assertEqual(code, 0, msg=err)

    def test_missing_or_malformed_allowlist_returns_config_error(self):
        missing_root = self._make_tree({"a.txt": "ok\n"}, allow=None)
        code, _, _ = self._run_cli(missing_root, "--no-git")
        self.assertEqual(code, 2)

        bad_allow_cases = [
            "path a.txt oss-domain\n",
            "path internal/handler/*.go layering-postgres-import  # wave1: wildcard disallowed\n",
            "value x oss-domain  # wave1: wrong verb\n",
            "path a.txt unknown-rule  # wave1: bad rule\n",
        ]
        for bad in bad_allow_cases:
            with self.subTest(allow=bad):
                root = self._make_tree({"a.txt": "ok\n"}, allow=bad)
                code, _, _ = self._run_cli(root, "--no-git")
                self.assertEqual(code, 2)

    def test_allowlist_suppresses_only_declared_path_and_rule(self):
        allow = (
            f"path docs/legacy.md oss-domain  # wave2: documented example\n"
            f"path internal/handler/legacy.go layering-postgres-import  # wave1: baseline import\n"
        )
        root = self._make_tree(
            {
                "docs/legacy.md": f"see {DOMAIN_HOST}\n",
                "internal/handler/legacy.go": f"package handler\nimport {PG_IMPORT}\n",
            },
            allow=allow,
            git_init=True,
        )
        code, _, err = self._run_cli(root)
        self.assertEqual(code, 0, msg=err)

        # Adding another rule violation on the same allowlisted file still fails.
        (root / "docs/legacy.md").write_text(f"see {DOMAIN_HOST} {OP_NAME_EN}\n", encoding="utf-8")
        code, _, err = self._run_cli(root)
        self.assertEqual(code, 1)
        self.assertIn("[oss-operator-name]", err)

        # Sibling unallowlisted file fails.
        (root / "docs/legacy.md").write_text(f"see {DOMAIN_HOST}\n", encoding="utf-8")
        (root / "internal/handler/added.go").write_text(f"package handler\nimport {PG_IMPORT}\n", encoding="utf-8")
        subprocess.run(["git", "-C", str(root), "add", "internal/handler/added.go"], check=True)
        code, _, err = self._run_cli(root)
        self.assertEqual(code, 1)
        self.assertIn("[layering-postgres-import]", err)

    def test_repo_allowlist_has_only_valid_wave1_wave2_entries_and_no_wave0_paths(self):
        allow_path = REPO_ROOT / lint.ALLOW_DEFAULT
        entries = lint.load_allowlist(allow_path)
        self.assertGreater(len(entries), 0)
        self.assertLessEqual(len(entries), 26, msg="allowlist exceeded hard-immutable floor of 26 entries")

        clean_paths = {
            "internal/service/secret_rotation_gate.go",
            "internal/service/secret_rotation_gate_test.go",
            "internal/service/comment_service_secret_rotation_gate_test.go",
            "web/src/lib/runtime-state.ts",
            "web/src/components/runtime-state-badge.tsx",
            "web/src/components/__tests__/runtime-state-badge.test.tsx",
            "internal/hostlocalqa/policy.go",
            "internal/hostlocalqa/wire.go",
            "internal/netutil/ssrf.go",
            "internal/middleware/workspace.go",
            "internal/extensions/spark/catalog_config.go",
            "scripts/ci/extension-guide-sync-mr.sh",
            "scripts/ci/mcp-reference-sync-mr.sh",
            "scripts/ci/test-extension-guide-sync-mr.sh",
            "scripts/ci/test-mcp-reference-sync-mr.sh",
        }

        for pat, rule, reason in entries:
            self.assertNotIn("*", pat, msg=f"unexpected wildcard in allowlist: {pat}")
            self.assertNotIn("?", pat, msg=f"unexpected wildcard in allowlist: {pat}")
            self.assertRegex(
                reason,
                r"^wave[12]:\s+\S+",
                msg=f"allowlist entry {pat} ({rule}) must have '# wave1:' or '# wave2:' rationale",
            )
            self.assertNotIn(pat, clean_paths, msg=f"Scrubbed/clean file {pat} must not be allowlisted")
            self.assertTrue((REPO_ROOT / pat).exists(), msg=f"stale allowlist path missing on disk: {pat}")

        layering_entries = [pat for pat, rule, _ in entries if rule == "layering-postgres-import"]
        self.assertEqual(len(layering_entries), 0, msg="layering-postgres-import baseline must stay at 0")
        for pat in layering_entries:
            txt = (REPO_ROOT / pat).read_text(encoding="utf-8")
            self.assertRegex(txt, lint.PG_IMPORT_RE, msg=f"stale layering allowlist entry: {pat}")

    def test_repo_passes_oss_leak_lint(self):
        code, _, err = self._run_cli(REPO_ROOT, "--no-git")
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_untouched_legacy_leak_passes(self):
        allow = (
            "path docs/legacy.md oss-domain  # wave2: legacy doc\n"
            "path internal/handler/legacy_h.go layering-postgres-import  # wave1: baseline import\n"
            "path migrations/20261214000_legacy.sql migration-uuid  # wave2: baseline uuid\n"
        )
        root, base = self._make_git_repo(
            {
                "docs/legacy.md": f"line1 clean\nsee {DOMAIN_HOST}\n",
                "docs/unallowlisted_old.md": f"untouched {OP_NAME_EN}\n",
                "internal/handler/legacy_h.go": f"package handler\nimport {PG_IMPORT}\n\nfunc H() {{}}\n",
                "migrations/20261214000_legacy.sql": "SELECT '11111111-2222-3333-4444-555555555555';\n",
            },
            allow=allow,
        )
        self._commit_files(
            root,
            {
                "README.md": "clean change\n",
                "docs/legacy.md": f"line1 updated\nsee {DOMAIN_HOST}\n",
                "internal/handler/legacy_h.go": f"package handler\nimport {PG_IMPORT}\n\nfunc H() {{ _ = 1 }}\n",
            },
            "clean edits leaving legacy leaks untouched",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_added_leak_in_wave1_allowlisted_file_fails(self):
        allow = (
            "path docs/wave1.md oss-domain  # wave1: allowlisted in full-repo scan\n"
            "path internal/handler/wave1_h.go layering-postgres-import  # wave1: frozen baseline\n"
            "path internal/service/wave1_s.go layering-postgres-import  # wave1: frozen baseline\n"
            "path migrations/20261214001_wave1.sql migration-uuid  # wave1: baseline\n"
            "path docs/wave1_op.md oss-operator-name  # wave1: baseline\n"
        )
        root, base = self._make_git_repo(
            {
                "docs/wave1.md": f"existing {DOMAIN_HOST}\n",
                "internal/handler/wave1_h.go": f"package handler\nimport {PG_IMPORT}\n",
                "internal/service/wave1_s.go": "package service\n",
                "migrations/20261214001_wave1.sql": "SELECT '00000000-0000-0000-0000-000000000000';\n",
                "docs/wave1_op.md": f"existing {OP_NAME_EN}\n",
            },
            allow=allow,
        )

        # Adding a leak inside a Wave-1-allowlisted file still fails in --diff-base mode.
        self._commit_files(
            root,
            {"docs/wave1.md": f"existing {DOMAIN_HOST}\nnew {DOMAIN_VC}\n"},
            "add domain leak inside wave1 file",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn("[oss-domain]", err)

        # Adding a new postgres import in a Wave-1-allowlisted handler or service fails.
        for rel, expected_pkg in (
            ("internal/handler/wave1_h.go", "handler"),
            ("internal/service/wave1_s.go", "service"),
        ):
            with self.subTest(rel=rel):
                self._git(root, "checkout", "-q", "--detach", base)
                self._commit_files(
                    root,
                    {rel: f"package {expected_pkg}\nimport (\n\t{PG_IMPORT}\n)\n"},
                    f"add layering import in {rel}",
                )
                code, _, err = self._run_cli(root, "--diff-base", base)
                self.assertEqual(code, 1, msg=err)
                self.assertIn("[layering-postgres-import]", err)

        # Test files remain exempt from layering-postgres-import.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(
            root,
            {"internal/handler/h_test.go": f"package handler\nimport {PG_IMPORT}\n"},
            "test file import",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

        # Adding non-nil UUID in post-baseline migration fails even if allowlisted; <= baseline passes.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(
            root,
            {"migrations/20261214001_wave1.sql": "SELECT '11111111-2222-3333-4444-555555555555';\n"},
            "add non-nil uuid",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn("[migration-uuid]", err)

        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(
            root,
            {"migrations/20261213100_old.sql": "SELECT '11111111-2222-3333-4444-555555555555';\n"},
            "pre-baseline migration",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

        # Remaining rules + new leaky filename fail in --diff-base mode.
        more_cases = [
            ("p0-host-path", {"cfg.txt": HOST_USER_PATH + "\n"}),
            ("p0-host-path", {"host.txt": HOST_NAME + "\n"}),
            ("p0-host-path", {_tok("cmd/private-", ISSUER_NAME, "/empty.go"): ""}),
            ("p0-review-entry", {"internal/a.go": f"// {REVIEW_ENTRY_SYM}\n"}),
            ("p0-rls-autocommit", {"internal/middleware/ws.go": f"package middleware\n// {RLS_AUTOCOMMIT}\n"}),
            (
                "p0-rls-autocommit",
                {
                    "internal/middleware/ws_ml.go": _tok(
                        "package middleware\nconst q = `SELECT set_con",
                        "fig(\n    'app.current_work",
                        "space_id',\n    $1,\n    true\n)`\n",
                    )
                },
            ),
            ("oss-user-path", {"scripts/a.sh": f"cd {GENERIC_USER_PATH}\n"}),
            ("oss-operator-name", {"docs/wave1_op.md": f"existing {OP_NAME_EN}\nnew {OP_NAME_RU}\n"}),
        ]
        for expected_rule, files in more_cases:
            with self.subTest(rule=expected_rule, files=list(files)):
                self._git(root, "checkout", "-q", "--detach", base)
                self._commit_files(root, files, f"trigger {expected_rule}")
                code, _, err = self._run_cli(root, "--diff-base", base)
                self.assertEqual(code, 1, msg=f"expected exit 1 for {expected_rule}, got {code}: {err}")
                self.assertIn(f"[{expected_rule}]", err)

    def test_diff_base_deleting_leaky_line_and_file_passes(self):
        root, base = self._make_git_repo(
            {
                "docs/bad.md": f"keep clean\ndrop {DOMAIN_HOST}\n",
                "docs/remove_me.md": f"delete {OP_NAME_EN}\n",
            },
            allow="",
        )
        self._git(root, "rm", "-q", "docs/remove_me.md")
        self._commit_files(root, {"docs/bad.md": "keep clean\n"}, "delete leaky line and file")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_handles_binary_diffs_spaces_and_diff_like_hunk_lines(self):
        root, base = self._make_git_repo(
            {
                "assets/logo.bin": b"\x00\x01\x02",
                "assets/old.bin": b"\x00\xff\xfe",
                "docs/notes.md": "top\nmid\n",
            },
            allow="",
        )
        self._git(root, "rm", "-q", "assets/old.bin")
        self._commit_files(
            root,
            {
                "assets/logo.bin": b"\x00\x03\x04",
                "assets/new.png": b"\x89PNG\r\n\x1a\n\x00\x00",
                "docs/notes.md": "top\n++ b/fake.txt\n@@ -1 +1 @@\nmid\n",
                "docs/my notes.md": "clean note\n",
            },
            "binary diffs, spaces, and diff-like content",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

        # Ensure a leak after '++ b/fake.txt' in the same hunk is still attributed to docs/notes.md.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(
            root,
            {"docs/notes.md": f"top\n++ b/fake.txt\n{DOMAIN_HOST}\n"},
            "leak after fake diff header line",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn("docs/notes.md:3: [oss-domain]", err)
        self.assertNotIn("fake.txt", err)

    def test_diff_base_skips_allowlist_file_edits(self):
        root, base = self._make_git_repo({"README.md": "ok\n"}, allow="")
        entry = f"path migrations/20261214002_{REVIEW_ENTRY_SQL}.sql p0-review-entry  # wave2: historical\n"
        self._commit_files(root, {lint.ALLOW_DEFAULT: entry}, "update allowlist")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_unresolvable_or_invalid_fails_closed(self):
        root, base = self._make_git_repo({"README.md": "ok\n"}, allow="")
        for bad_rev in ("nonexistent-rev-999", "", "-badflag"):
            with self.subTest(rev=bad_rev):
                code, _, err = self._run_cli(root, f"--diff-base={bad_rev}")
                self.assertEqual(code, 2, msg=err)

        code, _, err = self._run_cli(root, "--diff-base", "HEAD", "--no-git")
        self.assertEqual(code, 2, msg=err)

        non_git = self._make_tree({"README.md": "ok\n"}, allow="")
        code, _, err = self._run_cli(non_git, "--diff-base", "HEAD")
        self.assertEqual(code, 2, msg=err)

        # Unrelated history with no merge base fails closed (exit 2).
        self._git(root, "checkout", "-q", "--orphan", "unrelated")
        self._git(root, "rm", "--cached", "-q", "README.md")
        (root / "README.md").unlink()
        self._commit_files(root, {"other.txt": "x\n"}, "orphan")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 2, msg=err)

    def test_diff_base_three_dot_ignores_diverged_base_branch_commits(self):
        root, base = self._make_git_repo({"README.md": "base\n"}, allow="")
        base_branch = self._git(root, "rev-parse", "--abbrev-ref", "HEAD")
        self._git(root, "checkout", "-qb", "feature")
        self._commit_files(root, {"feature.txt": "clean feature\n"}, "feature commit")
        # Advance base branch independently with a leaky commit not in feature HEAD.
        self._git(root, "checkout", "-q", base_branch)
        self._commit_files(root, {"main_only.txt": f"see {DOMAIN_HOST}\n"}, "base advances")
        self._git(root, "checkout", "-q", "feature")

        code, _, err = self._run_cli(root, "--diff-base", base_branch)
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_c_quoted_paths_and_binary_fallbacks(self):
        quote_clean = 'quote"name.txt'
        quote_op = _tok('quote"', OP_NAME_EN, ".txt")
        tab_quote = 'space\t"name.txt'
        space_quote = 'space "quote.txt'
        bin_op = _tok('bin"', OP_NAME_EN, ".bin")

        # 1. Clean C-quoted filenames pass.
        root, base = self._make_git_repo({"README.md": "ok\n"}, allow="")
        self._commit_files(
            root,
            {
                quote_clean: "clean text\n",
                tab_quote: "clean text\n",
                space_quote: "clean text\n",
            },
            "clean c-quoted files",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

        # 2. space\t"name.txt content leak fails at exact line.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {tab_quote: f"clean\n{DOMAIN_HOST}\n"}, "tab quote content leak")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{tab_quote}:2: [oss-domain]", err)

        # 3. space "quote.txt (quoted path with space -> trailing tab on +++) content leak fails.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {space_quote: f"{DOMAIN_HOST}\n"}, "space quote content leak")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{space_quote}:1: [oss-domain]", err)

        # 4. quote_op triggers path check when newly added (clean content) and both path+content when leaky.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {quote_op: "clean body\n"}, "quoted path leak only")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{quote_op}:1: [oss-operator-name]", err)

        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {quote_op: f"clean body\n{DOMAIN_HOST}\n"}, "quoted path and content leak")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{quote_op}:1: [oss-operator-name]", err)
        self.assertIn(f"{quote_op}:2: [oss-domain]", err)

        # 5. Editing an already-committed quote_op checks new content without re-flagging pre-existing path.
        root2, base2 = self._make_git_repo({quote_op: "initial\n"}, allow="")
        self._commit_files(root2, {quote_op: "initial\nclean edit\n"}, "clean edit to quoted path")
        code, _, err = self._run_cli(root2, "--diff-base", base2)
        self.assertEqual(code, 0, msg=err)

        self._commit_files(root2, {quote_op: f"initial\nclean edit\n{DOMAIN_HOST}\n"}, "leaky edit to quoted path")
        code, _, err = self._run_cli(root2, "--diff-base", base2)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{quote_op}:3: [oss-domain]", err)
        self.assertNotIn("[oss-operator-name]", err)

        # 6. bin_op triggers path check on new binary file.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {bin_op: b"\x89PNG\r\n\x1a\n\x00\x00"}, "new binary quoted path leak")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{bin_op}:1: [oss-operator-name]", err)

        # 7. .gitattributes -diff fallback: new -diff file + modified -diff file with untouched baseline leak.
        root3, base3 = self._make_git_repo(
            {
                ".gitattributes": "*.bin -diff\n*.nodiff -diff\n",
                "legacy.nodiff": f"{DOMAIN_HOST}\nclean\n",
                bin_op: "old clean\n",
            },
            allow="",
        )
        # Clean edit to legacy.nodiff must not flag untouched line 1.
        self._commit_files(root3, {"legacy.nodiff": f"{DOMAIN_HOST}\nclean2\n"}, "clean edit to -diff file")
        code, _, err = self._run_cli(root3, "--diff-base", base3)
        self.assertEqual(code, 0, msg=err)

        # Content leak added inside -diff bin_op is caught via --text diff fallback.
        self._git(root3, "checkout", "-q", "--detach", base3)
        self._commit_files(root3, {bin_op: f"old clean\n{DOMAIN_HOST}\n"}, "content leak in -diff binary-named text")
        code, _, err = self._run_cli(root3, "--diff-base", base3)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{bin_op}:2: [oss-domain]", err)

        # New -diff file with both path and content leaks triggers both.
        self._git(root3, "checkout", "-q", "--detach", base3)
        new_nodiff_op = _tok('new"', OP_NAME_EN, ".nodiff")
        self._commit_files(root3, {new_nodiff_op: f"ok\n{DOMAIN_VC}\n"}, "new -diff path and content leak")
        code, _, err = self._run_cli(root3, "--diff-base", base3)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{new_nodiff_op}:1: [oss-operator-name]", err)
        self.assertIn(f"{new_nodiff_op}:2: [oss-domain]", err)

        # 8. Binary -> text replacement parity with scan_repo.
        root4, base4 = self._make_git_repo(
            {bin_op: b"\x89PNG\r\n\x1a\n\x00" + DOMAIN_HOST.encode("utf-8") + b"\n"},
            allow="",
        )
        self._commit_files(root4, {bin_op: f"{DOMAIN_HOST}\n"}, "replace binary with leaky text")
        code, _, err = self._run_cli(root4, "--diff-base", base4)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{bin_op}:1: [oss-domain]", err)

        self._git(root4, "checkout", "-q", "--detach", base4)
        self._commit_files(root4, {bin_op: "clean text\n"}, "replace binary with clean text")
        code, _, err = self._run_cli(root4, "--diff-base", base4)
        self.assertEqual(code, 0, msg=err)

    def test_diff_base_nul_utf8_parity_with_scan_repo(self):
        # Valid UTF-8 containing NUL bytes is scanned by scan_repo; scan_diff must match.
        legacy_nul = "safe-href.test.ts"
        root, base = self._make_git_repo(
            {legacy_nul: f"const nul = '\\x00';\n// literal \x00\nconst legacy = '{DOMAIN_HOST}';\n"},
            allow=f"path {legacy_nul} oss-domain  # wave1: legacy NUL+UTF8 file\n",
        )

        # Clean edit to an existing NUL+UTF-8 file must not flag untouched legacy line.
        self._commit_files(
            root,
            {legacy_nul: f"const nul = '\\x00';\n// literal \x00\nconst legacy = '{DOMAIN_HOST}';\nconst ok = 1;\n"},
            "clean edit to NUL+UTF-8 file",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

        # Adding a new leak to an existing NUL+UTF-8 file must fail in --diff-base mode.
        self._commit_files(
            root,
            {legacy_nul: f"const nul = '\\x00';\n// literal \x00\nconst legacy = '{DOMAIN_HOST}';\nconst bad = '{DOMAIN_VC}';\n"},
            "leaky edit to NUL+UTF-8 file",
        )
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{legacy_nul}:4: [oss-domain]", err)

        # New NUL+UTF-8 file with a leak must fail in both scan_repo and --diff-base mode.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {"nul_leak.txt": b"ok\n\x00" + DOMAIN_HOST.encode("utf-8") + b"\n"}, "new NUL+UTF-8 leak")
        repo_code, _, repo_err = self._run_cli(root)
        diff_code, _, diff_err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(repo_code, 1, msg=repo_err)
        self.assertEqual(diff_code, 1, msg=diff_err)
        self.assertIn("nul_leak.txt:2: [oss-domain]", diff_err)

        # Replacing invalid-UTF-8 binary with NUL+UTF-8 leak must fail in both scan_repo and --diff-base.
        root2, base2 = self._make_git_repo({"blob.dat": b"\x89PNG\r\n\x1a\n\x00" + DOMAIN_HOST.encode("utf-8") + b"\n"}, allow="")
        self._commit_files(root2, {"blob.dat": b"\x00\n" + DOMAIN_HOST.encode("utf-8") + b"\n"}, "binary to NUL+UTF-8 leak")
        repo_code2, _, repo_err2 = self._run_cli(root2)
        diff_code2, _, diff_err2 = self._run_cli(root2, "--diff-base", base2)
        self.assertEqual(repo_code2, 1, msg=repo_err2)
        self.assertEqual(diff_code2, 1, msg=diff_err2)
        self.assertIn("blob.dat:2: [oss-domain]", diff_err2)

    def test_c_escape_unquoting_and_binary_header_parsing(self):
        diff_text = (
            'diff --git "a/esc\\a\\b\\f\\v\\r\\t\\\\\\"\\321\\202\\320\\265\\321\\201\\321\\202.txt" '
            '"b/esc\\a\\b\\f\\v\\r\\t\\\\\\"\\321\\202\\320\\265\\321\\201\\321\\202.txt"\n'
            "new file mode 100644\n"
            "--- /dev/null\n"
            '+++ "b/esc\\a\\b\\f\\v\\r\\t\\\\\\"\\321\\202\\320\\265\\321\\201\\321\\202.txt"\t\n'
            "@@ -0,0 +1 @@\n"
            "+line1\n"
            "diff --git a/a and b/c b/a and b/c\n"
            "new file mode 100644\n"
            "Binary files /dev/null and b/a and b/c differ\n"
            "diff --git a/foo and b/bar b/foo and b/bar\n"
            "Binary files a/foo and b/bar and b/foo and b/bar differ\n"
            'diff --git "a/del\\"file.bin" "b/del\\"file.bin"\n'
            "deleted file mode 100644\n"
            'Binary files "a/del\\"file.bin" and /dev/null differ\n'
        )
        expected = 'esc\a\b\f\v\r\t\\"тест.txt'
        new_files, added_lines, _ = lint.parse_diff(diff_text)
        self.assertEqual(new_files, [expected, "a and b/c"])
        self.assertEqual(added_lines, [(expected, 1, "line1")])

    def test_unparseable_diff_headers_fail_closed_exit_2(self):
        bad_diffs = [
            "diff --git malformed\n",
            "diff --git a/one b/two\n",
            'diff --git "a/unclosed\n',
            'diff --git "a/bad\\x" "b/bad\\x"\n',
            'diff --git "a/bad\\400" "b/bad\\400"\n',
            "diff --git a/ok.txt b/ok.txt\n+++ bad_prefix/ok.txt\n@@ -1 +1 @@\n+leak\n",
            "diff --git a/ok.txt b/ok.txt\n+++ b/other.txt\n@@ -1 +1 @@\n+leak\n",
            'diff --git a/ok.txt b/ok.txt\n+++ b/ok"bad\n',
            'diff --git a/ok.txt b/ok.txt\n+++ "b/unclosed\n',
            "diff --git a/ok.txt b/ok.txt\nBinary files bad_line\n",
            "diff --git a/ok.txt b/ok.txt\n+++ /dev/null\n@@ -1 +1 @@\n+leak\n",
        ]
        for bad in bad_diffs:
            with self.subTest(diff=bad):
                with self.assertRaises(lint.ConfigError):
                    lint.parse_diff(bad)

        root, base = self._make_git_repo({"README.md": "ok\n"}, allow="")
        for bad_diff in (
            b"diff --git malformed\n",
            b"diff --git a/ok.txt b/ok.txt\n+++ unexpected/ok.txt\n@@ -1 +1 @@\n+x\n",
        ):
            with self.subTest(cli_diff=bad_diff):
                def _fake_git(r: Path, *args: str, _payload: bytes = bad_diff) -> bytes:
                    if "diff" in args:
                        return _payload
                    return b"0123456789abcdef0123456789abcdef01234567\n"

                with mock.patch.object(lint, "_run_git", side_effect=_fake_git):
                    code, _, err = self._run_cli(root, "--diff-base", base)
                self.assertEqual(code, 2, msg=err)
                self.assertIn("CONFIG ERROR", err)

    def test_diff_base_rls_autocommit_partial_multiline_edit(self):
        ws_rel = "internal/middleware/ws.go"
        ws_test_rel = "internal/middleware/ws_test.go"
        base_body = _tok(
            "package middleware\n\nconst q = `SELECT set_con",
            "fig(\n    'app.current_work",
            "space_id',\n    $1,\n    false\n)`\n",
        )
        root, base = self._make_git_repo({ws_rel: base_body}, allow="")

        # Changing only the trailing false -> true line must still fail and report the match start line (3).
        leaky_body = _tok(
            "package middleware\n\nconst q = `SELECT set_con",
            "fig(\n    'app.current_work",
            "space_id',\n    $1,\n    true\n)`\n",
        )
        self._commit_files(root, {ws_rel: leaky_body}, "flip false to true on partial multiline edit")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{ws_rel}:3: [p0-rls-autocommit]", err)

        # Also test trailing `false)` -> `true)` on the closing line itself.
        base_body_2 = _tok(
            "package middleware\n\nconst q = `SELECT set_con",
            "fig('app.current_work",
            "space_id',\n    $1,\n    false)`\n",
        )
        root2, base2 = self._make_git_repo({ws_rel: base_body_2}, allow="")
        leaky_body_2 = _tok(
            "package middleware\n\nconst q = `SELECT set_con",
            "fig('app.current_work",
            "space_id',\n    $1,\n    true)`\n",
        )
        self._commit_files(root2, {ws_rel: leaky_body_2}, "flip trailing false) to true)")
        code, _, err = self._run_cli(root2, "--diff-base", base2)
        self.assertEqual(code, 1, msg=err)
        self.assertIn(f"{ws_rel}:3: [p0-rls-autocommit]", err)

        # Editing an unrelated line in a file that already had a pre-existing true call passes in --diff-base mode.
        root3, base3 = self._make_git_repo({ws_rel: leaky_body + "\nvar x = 1\n"}, allow="")
        self._commit_files(root3, {ws_rel: leaky_body + "\nvar x = 2\n"}, "unrelated edit below existing call")
        code, _, err = self._run_cli(root3, "--diff-base", base3)
        self.assertEqual(code, 0, msg=err)

        # *_test.go remains exempt.
        self._git(root, "checkout", "-q", "--detach", base)
        self._commit_files(root, {ws_test_rel: leaky_body}, "test file partial edit")
        code, _, err = self._run_cli(root, "--diff-base", base)
        self.assertEqual(code, 0, msg=err)

    def test_stale_allowlist_entries_fail(self):
        # 1. Clean/scrubbed file remaining in allowlist fails.
        root_clean = self._make_tree(
            {"docs/clean.md": "clean text\n"},
            allow="path docs/clean.md oss-domain  # wave2: should fail as stale\n",
        )
        code, _, err = self._run_cli(root_clean, "--no-git")
        self.assertEqual(code, 1, msg=err)
        self.assertIn("docs/clean.md:1: [stale-allowlist]", err)

        # 2. Missing path in allowlist fails.
        root_missing = self._make_tree(
            {"README.md": "clean\n"},
            allow="path docs/deleted.md oss-operator-name  # wave2: removed file\n",
        )
        code, _, err = self._run_cli(root_missing, "--no-git")
        self.assertEqual(code, 1, msg=err)
        self.assertIn("docs/deleted.md:1: [stale-allowlist]", err)

        # 3. Wrong rule for a file that triggers a different rule fails for both mismatch and stale entry.
        root_wrong_rule = self._make_tree(
            {"docs/other.md": f"see {DOMAIN_HOST}\n"},
            allow="path docs/other.md oss-operator-name  # wave2: wrong rule\n",
        )
        code, _, err = self._run_cli(root_wrong_rule, "--no-git")
        self.assertEqual(code, 1, msg=err)
        self.assertIn("docs/other.md:1: [oss-domain]", err)
        self.assertIn("docs/other.md:1: [stale-allowlist]", err)


if __name__ == "__main__":
    unittest.main()
