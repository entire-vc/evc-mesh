#!/usr/bin/env python3
"""Check the published v1 extension schemas against a Git baseline."""

import argparse
import json
from pathlib import Path
import subprocess
import sys


SCHEMAS = (
    "internal/extensions/schema/manifest.v1.json",
    "packages/mesh-theme-sdk/schema/manifest.v1.json",
)

TYPES = {"array", "boolean", "integer", "null", "number", "object", "string"}


def accepted_types(schema):
    value = schema.get("type", list(TYPES))
    types = {value} if isinstance(value, str) else set(value)
    if "number" in types:
        types.add("integer")
    return types


def enum_values(schema):
    # JSON booleans and numbers are distinct even though True == 1 in Python.
    return {json.dumps(value, sort_keys=True) for value in schema["enum"]}


def breaking_changes(old, new, path):
    if old is False or new is True:
        return
    if new is False:
        yield f"{path}: schema now rejects every value"
        return
    if old is True:
        old = {}
    lost_types = accepted_types(old) - accepted_types(new)
    if lost_types:
        yield f"{path}/type: no longer accepts {', '.join(sorted(lost_types))}"

    if "enum" in new:
        if "enum" not in old:
            yield f"{path}/enum: added a restriction on accepted values"
        else:
            for value in sorted(enum_values(old) - enum_values(new)):
                yield f"{path}/enum: removed {value}"

    for name in sorted(set(new.get("required", [])) - set(old.get("required", []))):
        yield f"{path}/required: newly requires {name}"

    for name in ("maxLength", "maxItems", "maxProperties", "maximum", "exclusiveMaximum"):
        if new.get(name, float("inf")) < old.get(name, float("inf")):
            yield f"{path}/{name}: lowered upper bound to {new[name]}"
    for name, default in (
        ("minLength", 0), ("minItems", 0), ("minProperties", 0),
        ("minimum", float("-inf")), ("exclusiveMinimum", float("-inf")),
    ):
        if new.get(name, default) > old.get(name, default):
            yield f"{path}/{name}: raised lower bound to {new[name]}"

    for key in ("properties", "$defs", "patternProperties", "dependentSchemas"):
        before, after = old.get(key, {}), new.get(key, {})
        if key in ("properties", "$defs"):
            for name in sorted(before.keys() - after.keys()):
                yield f"{path}/{key}/{name}: removed"
        for name in sorted(before.keys() & after.keys()):
            yield from breaking_changes(before[name], after[name], f"{path}/{key}/{name}")
        if key in ("patternProperties", "dependentSchemas"):
            for name in sorted(after.keys() - before.keys()):
                yield from breaking_changes(True, after[name], f"{path}/{key}/{name}")

    for key in (
        "additionalProperties", "unevaluatedProperties", "propertyNames",
        "items", "unevaluatedItems", "then", "else",
    ):
        yield from breaking_changes(old.get(key, True), new.get(key, True), f"{path}/{key}")

    for key in ("const", "pattern", "format", "$ref", "$dynamicRef", "contains", "if", "not"):
        if key in new and (key not in old or old[key] != new[key]):
            yield f"{path}/{key}: changed an assertion whose compatibility cannot be verified"
    if new.get("uniqueItems", False) and not old.get("uniqueItems", False):
        yield f"{path}/uniqueItems: now requires unique items"

    for key in ("allOf", "anyOf", "oneOf", "prefixItems"):
        if key not in new:
            continue
        before, after = old.get(key, []), new[key]
        if (key == "anyOf" and (not before or len(after) < len(before))) or (
            key == "oneOf" and len(after) != len(before)
        ):
            yield f"{path}/{key}: changed the set of alternatives"
        for index, (previous, current) in enumerate(zip(before, after)):
            yield from breaking_changes(previous, current, f"{path}/{key}/{index}")
        if key in ("allOf", "prefixItems"):
            for index in range(len(before), len(after)):
                yield from breaking_changes(True, after[index], f"{path}/{key}/{index}")


def unique_keys(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key {key!r}")
        result[key] = value
    return result


def load_schema(raw):
    schema = json.loads(raw, object_pairs_hook=unique_keys)
    if not isinstance(schema, dict):
        raise ValueError("expected an extension manifest object schema")
    return schema


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="origin/main", help="Git ref containing the published v1 schemas")
    args = parser.parse_args()

    try:
        base = subprocess.check_output(
            ["git", "rev-parse", "--verify", "--end-of-options", f"{args.base}^{{commit}}"],
            text=True,
        ).strip()
    except (OSError, subprocess.CalledProcessError) as error:
        print(f"ext-contract-gate: cannot resolve {args.base}: {error}", file=sys.stderr)
        return 1

    issues = []
    for path in SCHEMAS:
        try:
            previous = subprocess.run(
                ["git", "show", f"{base}:{path}"],
                check=True, stdout=subprocess.PIPE,
            ).stdout
            old = load_schema(previous)
            new = load_schema(Path(path).read_bytes())
            issues.extend(breaking_changes(old, new, path))
        except (OSError, subprocess.CalledProcessError, ValueError, TypeError, AttributeError) as error:
            issues.append(f"{path}: cannot compare against {args.base}: {error}")
    if issues:
        for issue in issues:
            print(f"ext-contract-gate: {issue}", file=sys.stderr)
        return 1
    print(f"ext-contract-gate: both v1 schemas are compatible with {args.base}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
