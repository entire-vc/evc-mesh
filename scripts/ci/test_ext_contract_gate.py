#!/usr/bin/env python3
"""Exercise the compatibility gate on real Git baselines and schema diffs."""

import copy
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from ext_contract_gate import SCHEMAS


GATE = Path(__file__).with_name("ext_contract_gate.py").resolve()
BASELINE = {
    "type": "object",
    "required": ["name"],
    "properties": {
        "name": {"type": "string", "minLength": 1, "maxLength": 80},
        "choice": {"enum": [True, 1, "a", "b"]},
        "tags": {"type": "array", "minItems": 1, "maxItems": 4, "items": {"type": "integer"}},
        "options": {"$ref": "#/$defs/options"},
    },
    "$defs": {"options": {"type": "object"}},
}


class ExtContractGateTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo = Path(temp.name)
        self.git("init", "--quiet")
        for path in SCHEMAS:
            (self.repo / path).parent.mkdir(parents=True)
            self.write(path, BASELINE)
        self.git("add", "--", *SCHEMAS)
        self.git("commit", "--quiet", "-m", "Publish v1")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")

    def git(self, *args):
        subprocess.run(
            ["git", "-c", "core.hooksPath=" + os.devnull, "-c", "commit.gpgSign=false", *args],
            cwd=self.repo, check=True,
            env={
                **os.environ,
                "GIT_AUTHOR_NAME": "Test Contributor",
                "GIT_AUTHOR_EMAIL": "contributor@example.invalid",
                "GIT_COMMITTER_NAME": "Test Contributor",
                "GIT_COMMITTER_EMAIL": "contributor@example.invalid",
            },
        )

    def write(self, path, schema):
        (self.repo / path).write_text(json.dumps(schema), encoding="utf-8")

    def run_gate(self, base="origin/main"):
        return subprocess.run(
            [sys.executable, str(GATE), "--base", base],
            cwd=self.repo, capture_output=True, text=True,
        )

    def test_incompatible_diffs(self):
        cases = {
            "properties/choice: removed": lambda s: s["properties"].pop("choice"),
            "$defs/options: removed": lambda s: s["$defs"].pop("options"),
            "choice/enum: removed true": lambda s: s["properties"]["choice"].update(enum=[1, "a", "b"]),
            "name/type: no longer accepts string": lambda s: s["properties"]["name"].update(type="integer"),
            "required: newly requires choice": lambda s: s["required"].append("choice"),
            "options/additionalProperties": lambda s: s["$defs"]["options"].update(additionalProperties=False),
            "name/maxLength": lambda s: s["properties"]["name"].update(maxLength=79),
            "name/minLength": lambda s: s["properties"]["name"].update(minLength=2),
            "tags/maxItems": lambda s: s["properties"]["tags"].update(maxItems=3),
            "tags/minItems": lambda s: s["properties"]["tags"].update(minItems=2),
            "tags/items/type": lambda s: s["properties"]["tags"]["items"].update(type="string"),
        }
        for path in SCHEMAS:
            for expected, change in cases.items():
                with self.subTest(path=path, expected=expected):
                    schema = copy.deepcopy(BASELINE)
                    change(schema)
                    self.write(path, schema)
                    result = self.run_gate()
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(path, result.stderr)
                    self.assertIn(expected, result.stderr)
            self.write(path, BASELINE)

    def test_compatible_and_empty_diffs(self):
        result = self.run_gate(base="HEAD")
        self.assertEqual(result.returncode, 0, result.stderr)

        schema = copy.deepcopy(BASELINE)
        schema["properties"]["extra"] = {
            "type": "object",
            "properties": {"detail": {"type": "string"}},
            "required": ["detail"],
        }
        schema["properties"]["choice"]["enum"].append("c")
        schema["properties"]["name"].update(minLength=0, maxLength=100, type=["string", "null"])
        schema["properties"]["tags"].update(minItems=0, maxItems=5, items={"type": "number"})
        for path in SCHEMAS:
            self.write(path, schema)
        result = self.run_gate()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_missing_ref_or_schema_fails(self):
        result = self.run_gate(base="missing-ref")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("cannot resolve missing-ref", result.stderr)
        (self.repo / SCHEMAS[0]).unlink()
        result = self.run_gate()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(f"{SCHEMAS[0]}: cannot compare", result.stderr)


if __name__ == "__main__":
    unittest.main()
