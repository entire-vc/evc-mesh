#!/usr/bin/env python3
"""Independent Python canonicalization reference for shared_result wire v1.

Run with --check in CI/tests; write mode updates only the synthetic fixture.
No installed API, authorities, grants or source data are accessed.
"""

import argparse
import base64
import hashlib
import json
from pathlib import Path

FIXTURE = Path(__file__).resolve().parents[2] / "internal/domain/testdata/shared-result-v1.json"
DESIGN_SHA = "8bdace7afaaa03ca4763e0903ebf2dd5b67cda07a685d1415540f59d8fa951e9"


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def digest(text):
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def fixture():
    ids = {name: f"{i:08x}-0000-4000-8000-000000000001" for i, name in enumerate(
        ["export", "source", "project", "workspace", "publisher", "receiver", "artifact",
         "grant", "wait", "task", "intent", "event", "consent", "outcome", "comment", "decision"], 1)}
    content = "synthetic canary: разрешено\n"
    scope = {"version": 1, "purpose": "owner_result", "allowed_files": ["canary.txt"]}
    artifacts = [{"export_artifact_id": ids["artifact"], "safe_name": "canary.txt",
                  "media_type": "text/plain", "size": len(content.encode("utf-8")),
                  "content_sha256": digest(content)}]
    envelope = {
        "version": 1, "export_id": ids["export"], "source_task_id": ids["source"],
        "source_project_id": ids["project"], "workspace_id": ids["workspace"],
        "publisher_id": ids["publisher"], "source_assignee_generation": 3,
        "result_name": "Synthetic owner decision", "result_revision": 1,
        "head_sha": "a" * 40, "preview_ref": "artifact:" + ids["artifact"],
        "scope": scope, "outcome": "approved",
        "provenance": {"version": 1, "records": [
            {"kind": "review", "record_id": ids["consent"], "head_sha": "a" * 40, "outcome": "approved"}]},
        "manifest": artifacts,
    }
    binding = {
        "version": 1, "source_task_id": ids["source"], "export_id": ids["export"],
        "result_name": envelope["result_name"], "result_revision": 1,
        "head_sha": envelope["head_sha"], "preview_ref": envelope["preview_ref"],
        "scope_sha256": digest(canonical(scope)), "publisher_id": ids["publisher"],
        "receiver_id": ids["receiver"], "envelope_sha256": digest(canonical(envelope)),
    }
    snapshot = {"version": 1, "revision": 2, "state": "approved",
                "envelope_sha256": binding["envelope_sha256"], "authorization_epoch": 1}
    receipt = {
        "id": ids["wait"], "task_id": ids["task"], "agent_id": ids["receiver"], "kind": "shared_result",
        "disclosure_id": ids["grant"], "receiver_session_id": "synthetic-session-1",
        "checkout_generation": 7,
        "shared_result_binding": binding, "shared_result_snapshot": snapshot,
    }
    claim = {
        "version": 1, "disclosure_id": ids["grant"], "intent_id": ids["intent"],
        "expected_revision": 2, "receiver_session_id": receipt["receiver_session_id"],
        "checkout_generation": 7, "expected_authorization_epoch": 1, "binding": binding,
    }
    manifest = {
        "version": 1, "wait_id": ids["wait"], "receiver_task_id": ids["task"],
        "receiver_id": ids["receiver"], "receiver_session_id": receipt["receiver_session_id"],
        "checkout_generation": 7, "intent_id": ids["intent"], "binding": binding,
        "disclosure_id": ids["grant"], "export_id": ids["export"],
        "authority_generation": 4, "owner_consent_receipt_id": ids["consent"],
        "authorization_epoch": 1, "revision": 2, "outcome": "approved",
        "artifacts": [{"artifact_id": a["export_artifact_id"], "sha256": a["content_sha256"],
                       "size_bytes": a["size"]} for a in artifacts], "outbox_event_id": ids["event"],
    }
    delivery = {name: claim[name] for name in (
        "version", "intent_id", "receiver_session_id", "checkout_generation", "expected_authorization_epoch")}
    delivery["outbox_event_id"] = ids["event"]
    stage_request = {key: envelope[key] for key in (
        "version", "result_name", "result_revision", "head_sha", "preview_ref", "scope", "outcome", "provenance")}
    stage_request["files"] = [{"safe_name": "canary.txt", "media_type": "text/plain",
                                "content_base64": base64.b64encode(content.encode()).decode()}]
    staged = {"version": 1, "export_id": ids["export"],
              "envelope_sha256": binding["envelope_sha256"], "scope_sha256": binding["scope_sha256"]}
    preview = {key: staged[key] for key in ("version", "envelope_sha256", "scope_sha256")}
    preview["envelope"] = envelope
    consent_request = {"version": 1, "envelope_sha256": staged["envelope_sha256"],
                       "scope_sha256": staged["scope_sha256"], "receiver_id": ids["receiver"],
                       "receiver_task_id": ids["task"], "expected_receiver_generation": 7,
                       "owner_decision_id": ids["decision"]}
    mutation = {key: staged[key] for key in ("version", "envelope_sha256", "scope_sha256")}
    mutation["expected_authorization_epoch"] = 1
    disclosure = {key: consent_request[key] for key in (
        "version", "envelope_sha256", "scope_sha256", "receiver_id", "receiver_task_id", "expected_receiver_generation")}
    disclosure.update(disclosure_id=ids["grant"], export_id=ids["export"], state="authorized",
                      authorization_epoch=1, authority_generation=4,
                      owner_consent_receipt_id=ids["consent"], envelope=envelope)
    wait_request = {"on": "shared_result", "disclosure_id": ids["grant"],
                    "shared_result_binding": binding, "session_id": receipt["receiver_session_id"]}
    accepted_wait = {"released": True, "wait": receipt, "comment_id": ids["comment"],
                     "task": {"id": ids["task"], "status": "in_progress", "assignee_id": ids["receiver"]},
                     "outcome": {"id": ids["outcome"], "task_id": ids["task"], "agent_id": ids["receiver"],
                                 "kind": "wait", "wait_id": ids["wait"], "session_id": receipt["receiver_session_id"],
                                 "wait_server_observed": True, "note": "synthetic shared result",
                                 "created_at": "2026-12-04T00:00:00Z"}}
    activated = dict(disclosure, state="active")
    revoked = {key: value for key, value in disclosure.items() if key != "envelope"}
    revoked.update(state="revoked", authorization_epoch=2)
    inputs = [
        ' { "z": [true, null, -0], "a": {"b": 9223372036854775807,"a": -9223372036854775808} }',
        r'{"unicode":"\ud83d\ude80","html":"<>&","separator":"\u2028\u2029","normalization":["é","e\u0301"]}',
        r'{"control":"\b\f\n\r\t\u0000\u001f","slash":"/\\\""}',
        r'{"escaped\\uD800":"literal \\uD800","a":[]}',
    ]
    return {
        "version": 2, "wire_version": 1, "design_sha256": DESIGN_SHA,
        "mutation_header": {"Idempotency-Key": ids["intent"]},
        "routes": {"stage": "POST /api/v1/tasks/{source_task_id}/result-exports",
                   "preview": "GET /api/v1/result-exports/{export_id}",
                   "preview_content": "GET /api/v1/result-exports/{export_id}/preview-content/{artifact_id}",
                   "authorize": "POST /api/v1/result-exports/{export_id}/disclosures",
                   "activate": "POST /api/v1/result-disclosures/{disclosure_id}/activate",
                   "revoke": "POST /api/v1/result-disclosures/{disclosure_id}/revoke",
                   "inspect": "GET /api/v1/result-disclosures/{disclosure_id}",
                   "content": "GET /api/v1/result-disclosures/{disclosure_id}/content/{artifact_id}",
                   "capabilities": "GET /api/v1/shared-result-capabilities"},
        "stage_request": stage_request, "staged": staged, "preview": preview,
        "preview_content": {"version": 1, "artifact_id": ids["artifact"], "content_base64": base64.b64encode(content.encode()).decode(),
                            "sha256": digest(content), "size_bytes": len(content.encode())},
        "consent_request": consent_request, "grant_mutation": mutation, "disclosure": disclosure,
        "activated": activated, "revoked": revoked,
        "resolve_request": {"resolution": "met", "shared_result_claim": claim},
        "cancel_request": {"resolution": "cancelled"},
        "sealed_receipt": dict(receipt, shared_result_manifest=manifest),
        "wait_request": wait_request, "accepted_wait": accepted_wait,
        "capabilities_disabled": {"version": 1, "capability": "shared_result", "enabled": False,
                                  "canonicalization": "mesh_shared_result_v1", "max_content_bytes": 1048576, "max_files": 8},
        "canonical_cases": [{"input": text, "canonical": canonical(json.loads(text)),
                             "sha256": digest(canonical(json.loads(text)))} for text in inputs],
        "content_utf8": content, "envelope": envelope,
        "envelope_canonical": canonical(envelope), "envelope_sha256": digest(canonical(envelope)),
        "scope_sha256": digest(canonical(scope)),
        "arm": {"on": "shared_result", "disclosure_id": ids["grant"], "shared_result_binding": binding},
        "snapshot": snapshot, "receipt": receipt, "claim": claim, "manifest": manifest, "delivery_request": delivery,
        "delivery": {"version": 1, "state": "released", "delivery_event_id": ids["event"],
                     "manifest": manifest, "envelope": envelope,
                     "artifacts": [{"artifact_id": ids["artifact"],
                                    "content_base64": base64.b64encode(content.encode()).decode()}]},
        "tombstone": {"wait_id": ids["wait"], "disclosure_id": ids["grant"], "state": "revoked"},
        "nonapproval_tombstones": [{"wait_id": ids["wait"], "disclosure_id": ids["grant"], "state": state}
                                  for state in ("cancelled", "superseded", "conflict", "error")],
        "file_constraints": {"safe_name_max_unicode_codepoints": 255, "safe_name_reject_unicode_category": "Cc",
                             "safe_name_is_basename": True, "media_type_max_ascii_bytes": 255,
                             "media_type_grammar": "lowercase MIME type/subtype without parameters"},
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    text = json.dumps(fixture(), ensure_ascii=False, indent=2) + "\n"
    if args.check:
        if FIXTURE.read_text(encoding="utf-8") != text:
            raise SystemExit("shared_result fixture differs from independent Python reference")
    else:
        FIXTURE.parent.mkdir(parents=True, exist_ok=True)
        FIXTURE.write_text(text, encoding="utf-8")
    print("shared_result wire v1 fixture PASS sha256=" + digest(text))


if __name__ == "__main__":
    main()
