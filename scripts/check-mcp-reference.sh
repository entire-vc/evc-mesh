#!/usr/bin/env bash
# docs/mcp-reference.md is the public catalogue of the MCP tools, but the tools live in a
# DIFFERENT repository (evc-mesh-mcp). Nothing in this repo's CI can notice when a tool is
# added there, so the page drifted to 20 undocumented tools plus 4 documented tools the
# server never registered.
#
# This compares both directions:
#   1. every "#### N. `name`" heading in the page names a tool the server registers
#   2. every tool the server registers has a heading
# and checks that the stated counts match. It fails on a mismatch in either direction.
#
# It also checks the numbers README.md states about the same catalogue — the badge is
# exactly the kind of figure that goes stale unwatched, and it was the fourth mutually
# inconsistent MCP-tool count in this repo when this check was written.
#
# The server source is read from the GitLab CANON of evc-mesh-mcp (private) with the job's
# CI_JOB_TOKEN; evc-mesh is in that project's job-token allowlist. It is NOT read from the
# GitHub showcase: the showcase is a reviewed public export (draft PR twice a day, merged by
# hand), so it trails canon by a day or more by design, and a tool added to canon went red
# on every evc-mesh MR until the next export was merged (!1486).
#
# Set MCP_SERVER_GO to a local checkout's internal/mcp/server.go to run offline.
# Set MCP_REF_SOURCE_OUT=<dir> to keep the server source read and the registered tool list
# (registered.txt) there: scripts/sync-mcp-reference.py writes the sync from them.
#
# Exit codes: 0 match, 1 mismatch (the page or README must change), 2 refusal (the source
# could not be fetched or parsed: nothing was compared). The scheduled sync job opens an MR
# on 1 only.
#
# Usage:  ./scripts/check-mcp-reference.sh [path/to/mcp-reference.md] [path/to/README.md]
set -euo pipefail

DOC="${1:-docs/mcp-reference.md}"
README="${2:-README.md}"
# Canon read: GitLab files API, project entire-vc/evc-mesh-mcp (id 23), ref main.
CANON_API="${MCP_CANON_API:-${CI_API_V4_URL:+${CI_API_V4_URL}/projects/entire-vc%2Fevc-mesh-mcp/repository/files}}"
CANON_REF="${MCP_CANON_REF:-main}"
CANON_DIR="internal%2Fmcp%2F"

[[ -f "$DOC" ]] || { echo "ERROR: $DOC not found." >&2; exit 2; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# ── the server's tool list ───────────────────────────────────────────────────
# Files declaring tool-name CONSTANTS used as NewTool(<ident>, ...), fetched next to
# server.go. The literal-only grep could not see a tool registered through a constant:
# the rename to record_owner_decision (evc-mesh-mcp, decision_tool_names.go) made
# that tool drop out of the count until constants were resolved too.
CONST_FILES=(decision_tool_names.go)

# Runtime-configured legacy alias helpers: registered only when the operator opts in
# via MESH_MCP_LEGACY_TOOL_ALIASES=1 + MESH_MCP_LEGACY_DECISION_ALIAS=<name>. The
# published binary's tools/list never shows them, so the public catalogue must not
# either. Only identifiers bound directly via `:= legacyDecisionAlias()` in server.go
# are skipped; any other unresolved NewTool(<ident>, ...) stays a hard refusal (exit 2).
LEGACY_ALIAS_FUNCS=(legacyDecisionAlias)

if [[ -n "${MCP_SERVER_GO:-}" ]]; then
    [[ -f "$MCP_SERVER_GO" ]] || { echo "ERROR: MCP_SERVER_GO='$MCP_SERVER_GO' not found." >&2; exit 2; }
    cp "$MCP_SERVER_GO" "$tmp/server.go"
    for f in "${CONST_FILES[@]}"; do
        src="$(dirname "$MCP_SERVER_GO")/$f"
        [[ -f "$src" ]] || { echo "ERROR: $src not found (expected next to MCP_SERVER_GO)." >&2; exit 2; }
        cp "$src" "$tmp/$f"
    done
else
    if [[ -z "${CI_JOB_TOKEN:-}" && -z "${MCP_CANON_TOKEN:-}" ]]; then
        echo "ERROR: no credentials for the canon repository (CI_JOB_TOKEN / MCP_CANON_TOKEN unset)." >&2
        echo "       Set MCP_SERVER_GO=/path/to/evc-mesh-mcp/internal/mcp/server.go to run offline." >&2
        exit 2
    fi
    if [[ -z "${CANON_API:-}" ]]; then
        echo "ERROR: no canon API URL (set MCP_CANON_API or CI_API_V4_URL, or use MCP_SERVER_GO)." >&2
        exit 2
    fi
    if [[ -n "${MCP_CANON_TOKEN:-}" ]]; then
        auth=(--header "PRIVATE-TOKEN: $MCP_CANON_TOKEN")
    else
        auth=(--header "JOB-TOKEN: $CI_JOB_TOKEN")
    fi
    fetch_canon() {
        # Not reachable is not "nothing to check" — refuse rather than pass silently.
        if ! curl -fsSL --max-time 30 "${auth[@]}" "$CANON_API/${CANON_DIR}$1/raw?ref=$CANON_REF" -o "$tmp/$1"; then
            echo "ERROR: could not fetch internal/mcp/$1 from canon (ref $CANON_REF)." >&2
            echo "       Set MCP_SERVER_GO=/path/to/evc-mesh-mcp/internal/mcp/server.go to run offline." >&2
            exit 2
        fi
    }
    fetch_canon server.go
    for f in "${CONST_FILES[@]}"; do fetch_canon "$f"; done
fi

# `|| true`: no match makes grep exit 1, which under `pipefail` would kill the script
# before it could say why. The count check below is what turns "no tools found" into a
# named refusal rather than a bare exit code.
grep -oE 'NewTool\("[a-z_]+"' "$tmp/server.go" | sed 's/.*"\(.*\)"/\1/' > "$tmp/registered_raw" || true

# NewTool(<ident>, ...): resolve each identifier to its string constant, except
# runtime-only legacy alias locals bound directly via LEGACY_ALIAS_FUNCS. Any other
# identifier that resolves to nothing is a hard error, never a skip — a skip is
# exactly how a registered tool silently fell out of the count.
idents=$(grep -oE 'NewTool\([A-Za-z_][A-Za-z0-9_]*[,)]' "$tmp/server.go" | sed -E 's/NewTool\(([A-Za-z0-9_]+).*/\1/' | sort -u || true)
for ident in $idents; do
    name=$(cat "$tmp"/*.go | grep -oE "(^|[^A-Za-z0-9_])${ident}[[:space:]]*=[[:space:]]*\"[a-z_]+\"" | head -1 | sed 's/.*"\(.*\)"/\1/' || true)
    if [[ -n "$name" ]]; then
        echo "$name" >> "$tmp/registered_raw"
        continue
    fi
    is_legacy_alias=0
    for fn in "${LEGACY_ALIAS_FUNCS[@]}"; do
        if grep -qE "(^|[^A-Za-z0-9_])${ident}[[:space:]]*:?=[[:space:]]*${fn}\(\)" "$tmp/server.go"; then
            is_legacy_alias=1
            break
        fi
    done
    if [[ "$is_legacy_alias" -eq 1 ]]; then
        continue
    fi
    echo "ERROR: server.go registers NewTool($ident, ...), but no '$ident = \"...\"' was found in" >&2
    echo "       server.go or ${CONST_FILES[*]}. Add the file that declares it to CONST_FILES." >&2
    exit 2
done

sort -u "$tmp/registered_raw" > "$tmp/registered"
n_registered=$(wc -l < "$tmp/registered" | tr -d ' ')

# A source we fetched but could not parse is the same failure as one we could not fetch.
if [[ "$n_registered" -lt 10 ]]; then
    echo "ERROR: found only $n_registered tools in the server source — the file is not what" >&2
    echo "       this check expects. Refusing rather than reporting a spurious mismatch." >&2
    exit 2
fi

if [[ -n "${MCP_REF_SOURCE_OUT:-}" ]]; then
    mkdir -p "$MCP_REF_SOURCE_OUT"
    cp "$tmp"/*.go "$MCP_REF_SOURCE_OUT/"
    cp "$tmp/registered" "$MCP_REF_SOURCE_OUT/registered.txt"
fi

# ── the page's catalogue ─────────────────────────────────────────────────────
grep -oE '^#### [0-9]+\. `[a-z_]+`' "$DOC" | sed 's/.*`\(.*\)`/\1/' | sort > "$tmp/documented_dup" || true
sort -u "$tmp/documented_dup" > "$tmp/documented"
n_documented=$(wc -l < "$tmp/documented" | tr -d ' ')
n_headings=$(wc -l < "$tmp/documented_dup" | tr -d ' ')

fail=0

if [[ "$n_headings" -ne "$n_documented" ]]; then
    echo "FAIL: $DOC documents the same tool twice:" >&2
    uniq -d "$tmp/documented_dup" | sed 's/^/  /' >&2
    fail=1
fi

missing=$(comm -13 "$tmp/documented" "$tmp/registered")
if [[ -n "$missing" ]]; then
    echo "FAIL: registered by the server, but not documented in $DOC:" >&2
    echo "$missing" | sed 's/^/  /' >&2
    fail=1
fi

phantom=$(comm -23 "$tmp/documented" "$tmp/registered")
if [[ -n "$phantom" ]]; then
    echo "FAIL: documented in $DOC, but the server does not register it:" >&2
    echo "$phantom" | sed 's/^/  /' >&2
    fail=1
fi

# ── the numbers the page states about itself ─────────────────────────────────
if ! grep -qF "exposes **${n_registered} MCP tools**" "$DOC"; then
    echo "FAIL: the overview does not say 'exposes **${n_registered} MCP tools**'." >&2
    echo "      Server registers $n_registered. Fix the sentence in $DOC." >&2
    fail=1
fi

# The per-category table must add up to the same number.
table_sum=$(awk '
    /^\| Category \| Tools \| Description \|/ { in_table=1; next }
    in_table && /^\|-/                        { next }
    in_table && /^\|/                         { gsub(/ /,"",$3); sum+=$3; next }
    in_table                                  { exit }
    END { print sum+0 }
' FS='|' "$DOC")
if [[ "$table_sum" -ne "$n_registered" ]]; then
    echo "FAIL: the per-category table adds up to $table_sum, server registers $n_registered." >&2
    fail=1
fi

# ── the numbers README.md states about the same catalogue ────────────────────
# Optional file, but if it is there it must not contradict the page it links to.
if [[ -f "$README" ]]; then
    badge=$(grep -oE 'badge/MCP-[0-9]+_tools' "$README" | head -1 | grep -oE '[0-9]+' || true)
    if [[ -n "$badge" && "$badge" -ne "$n_registered" ]]; then
        echo "FAIL: the $README badge says $badge tools, server registers $n_registered." >&2
        fail=1
    fi
    # Only sentences that CLAIM the current total. Deliberately narrow: the README also
    # says the removed duplicate server "was 12 tools behind", which is history, not a
    # claim, and a gate that flags it would be switched off rather than obeyed.
    while read -r stale; do
        [[ -z "$stale" ]] && continue
        echo "FAIL: $README claims a current tool count that is not $n_registered:" >&2
        echo "  $stale" >&2
        fail=1
    done < <(grep -nEi '(with|exposes|all|catalogue of) [0-9]+ (MCP )?tools|[0-9]+ of the [0-9]+ tools' "$README" \
             | grep -vEi "(with|exposes|all|catalogue of) ${n_registered} (MCP )?tools" || true)
fi

if [[ "$fail" -ne 0 ]]; then
    echo >&2
    echo "The MCP tools live in evc-mesh-mcp; this page is this repo's copy of their catalogue." >&2
    echo "A tool added or removed there is a change to $DOC as well." >&2
    echo "Fix: MCP_REF_SOURCE_OUT=/tmp/mcp-src $0 && python3 scripts/sync-mcp-reference.py /tmp/mcp-src" >&2
    echo "(on main the daily mcp-reference-sync-mr job opens that MR by itself)." >&2
    exit 1
fi

echo "OK: $DOC documents all $n_registered registered tools, no extras, counts agree."
if [[ -f "$README" ]]; then echo "OK: $README agrees on $n_registered."; fi
