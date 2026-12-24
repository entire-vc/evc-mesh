// Package extensions holds the Mesh extension contract. Rules for raising
// ExtensionsAPIVersion and ExtensionsAPIMinor live in
// docs/extensions/api-version.md.
package extensions

// ExtensionsAPIVersion is the integer (major) version of the extension API
// (manifest, slots, permissions, events). Extension manifests reference this
// number, not the Mesh build version. It is raised only by a breaking change to
// that contract, decided by the Mesh lead through an ADR.
const ExtensionsAPIVersion = 1

// ExtensionsAPIMinor is the minor version of the extension API within
// ExtensionsAPIVersion. It is raised by an additive change an extension may
// need to require, so a manifest can say "mesh_api": ">=1.1 <2". A mesh_api
// comparator without a minor compares the major only.
//
//	1.1: install always carries "settings" ({} when no workspace setting is
//	     set) for a manifest that declares settings.workspace.
const ExtensionsAPIMinor = 1

// ExtensionsAPIFull is the extension API version as MAJOR.MINOR, reported as
// extensions_api_version by GET /api/v1/version.
const ExtensionsAPIFull = "1.1"
