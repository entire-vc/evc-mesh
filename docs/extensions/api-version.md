# Extensions API version

Mesh has no semver: the only tag is `v0.1.0-alpha` and `BuildVersion` comes from
`git describe`. Extension manifests therefore reference `mesh_api`, the
`MAJOR.MINOR` version of the **extension API**, not a Mesh build version.

- Source of truth: `extensions.ExtensionsAPIVersion` (major, starts at 1) and
  `extensions.ExtensionsAPIMinor` in `internal/extensions/version.go`; current
  version `1.1` (`extensions.ExtensionsAPIFull`).
- Exposed in `GET /api/v1/version` (aliases `/api/version`, `/api/v1/healthz/version`)
  as `extensions_api` (major, integer) and `extensions_api_version` (`"1.1"`).

## `mesh_api` ranges

`mesh_api` is space-separated comparators (`>=`, `<=`, `>`, `<`, `=`, bare =
equal), all of which must hold. A comparator without a minor (`>=1`, `<2`,
`=1`) compares the major only, so `1.1` satisfies `">=1 <2"` and `"=1"` but not
`">1"`. A comparator with a minor (`>=1.1`) compares `(major, minor)`:
`">=1.1 <2"` holds on 1.1 and not on 1.0 or 2.0.

| Version | Change |
|---|---|
| 1.0 | initial extension API |
| 1.1 | install always carries `settings` for a manifest that declares `settings.workspace`, `{}` when none is set (see `extension-actor-contract.md`) |

The Spark catalog query still sends the major (`?mesh_api=1`) until Spark
accepts `MAJOR.MINOR`.

## When it is raised

Only on a breaking change to the extension contract:

- manifest schema (a field removed, renamed, or its meaning changed);
- slots (a slot removed or its props/contract changed);
- permissions (a permission removed, renamed, or narrowed);
- events (an event removed or its payload changed incompatibly).

Additive changes (new optional manifest field, new slot, new permission, new
event) that do not change existing behaviour do not raise the major. One an
extension may need to require raises the minor (`ExtensionsAPIMinor`), so a
manifest can declare `">=1.<minor> <2"`; record it in the table above.

## Who decides

The Mesh lead, through an ADR (manifest schema ADR: https://mesh.example.invalid/d/157637c7-8d63-446d-a0e0-95cb52be3560) that names the breaking change and the migration
path for existing extensions. The constant is changed in the same MR as the ADR
reference; the handler test pins the current value, so the bump is deliberate.

## Agent API contract

The `/api/v1/agents/me/*` surface used by external runners is pinned by contract
tests (`go test ./internal/handler -run Contract`); what counts as breaking is in
`agents-me-contract.md`.

## External extension contract

The calls Mesh makes to an external service, the extension actor routes and
the public event bodies are pinned by contract tests against the reference
extension in `examples/external-extension`
(`go test ./internal/... -run 'Contract|RefExt'`); what counts as breaking is
in `extension-actor-contract.md`.
