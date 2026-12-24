package repoinstall

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/schema"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Stable error codes the interface translates.
const (
	CodeManifestInvalid = "extension_manifest_invalid"
	CodeBuiltinRuntime  = "extension_builtin_runtime"
	CodeIncompatible    = "extension_incompatible"
	CodeIDConflict      = "extension_id_conflict"
	CodeRepoUnavailable = "extension_repo_unavailable"
	CodeConsentRequired = "consent_required"
)

func apiErr(status int, code, msg string) *apierror.Error {
	return &apierror.Error{Code: status, ErrorCode: code, Message: msg}
}

var (
	schemaOnce sync.Once
	schemaVal  *jsonschema.Schema
	schemaErr  error
)

func manifestSchema() (*jsonschema.Schema, error) {
	schemaOnce.Do(func() {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema.ManifestV1()))
		if err != nil {
			schemaErr = err
			return
		}
		c := jsonschema.NewCompiler()
		c.DefaultDraft(jsonschema.Draft2020)
		if err = c.AddResource("manifest.v1.json", doc); err != nil {
			schemaErr = err
			return
		}
		schemaVal, schemaErr = c.Compile("manifest.v1.json")
	})
	return schemaVal, schemaErr
}

// ValidateManifest parses and checks a manifest read from a repository: JSON
// Schema, not builtin, compatible with this Mesh's extension API version.
func ValidateManifest(raw []byte) (extensions.Manifest, error) {
	m, err := extensions.ParseManifest(raw)
	if err != nil {
		return m, apiErr(400, CodeManifestInvalid, "mesh-extension.json is not a valid manifest: "+err.Error())
	}
	// A theme is the one kind whose runtime is "builtin" by schema: Mesh itself
	// stores and serves its assets, there is no process to run.
	if m.Runtime == "builtin" && m.Kind != "theme" {
		return m, apiErr(400, CodeBuiltinRuntime, "builtin extensions ship with Mesh and cannot be installed from a repository")
	}
	sch, err := manifestSchema()
	if err != nil {
		return m, fmt.Errorf("compile manifest schema: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return m, apiErr(400, CodeManifestInvalid, "mesh-extension.json is not valid JSON")
	}
	if verr := sch.Validate(inst); verr != nil {
		return m, apiErr(400, CodeManifestInvalid, "mesh-extension.json does not match the manifest schema: "+firstLine(verr.Error()))
	}
	if !MeshAPICompatibleHere(m.MeshAPI) {
		return m, apiErr(400, CodeIncompatible, fmt.Sprintf("incompatible: extension needs mesh_api %q, this Mesh provides %s", m.MeshAPI, extensions.ExtensionsAPIFull))
	}
	return m, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// MeshAPICompatible reports whether the extension API version major.minor
// satisfies expr: space-separated comparators (>=, <=, >, <, =, bare = equal),
// all of which must hold. A comparator without a minor ("<2", "=1") compares
// the major only, so 1.1 satisfies ">=1 <2" and "=1" but not ">1"; one with a
// minor (">=1.1") compares (major, minor), so ">=1.1 <2" holds on 1.1 and not
// on 1.0 or 2.0.
func MeshAPICompatible(expr string, major, minor int) bool {
	fields := strings.Fields(expr)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		op := "="
		for _, p := range []string{">=", "<=", ">", "<", "="} {
			if strings.HasPrefix(f, p) {
				op, f = p, strings.TrimPrefix(f, p)
				break
			}
		}
		wantMajor, wantMinor, hasMinor, ok := parseMeshAPI(f)
		if !ok {
			return false
		}
		c := cmpInt(major, wantMajor)
		if hasMinor && c == 0 {
			c = cmpInt(minor, wantMinor)
		}
		switch op {
		case ">=":
			ok = c >= 0
		case "<=":
			ok = c <= 0
		case ">":
			ok = c > 0
		case "<":
			ok = c < 0
		default:
			ok = c == 0
		}
		if !ok {
			return false
		}
	}
	return true
}

// MeshAPICompatibleHere is MeshAPICompatible against this Mesh's extension API.
func MeshAPICompatibleHere(expr string) bool {
	return MeshAPICompatible(expr, extensions.ExtensionsAPIVersion, extensions.ExtensionsAPIMinor)
}

// parseMeshAPI reads "MAJOR" or "MAJOR.MINOR" (non-negative decimal integers).
func parseMeshAPI(s string) (major, minor int, hasMinor, ok bool) {
	majS, minS, hasMinor := strings.Cut(s, ".")
	major, err := strconv.Atoi(majS)
	if err != nil || major < 0 || majS == "" || majS[0] == '+' || majS[0] == '-' {
		return 0, 0, false, false
	}
	if hasMinor {
		minor, err = strconv.Atoi(minS)
		if err != nil || minor < 0 || minS == "" || minS[0] == '+' || minS[0] == '-' {
			return 0, 0, false, false
		}
	}
	return major, minor, hasMinor, true
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Capabilities flattens the declared permissions into "<group>:<value>" strings,
// the same shape as consented_capabilities.
func Capabilities(m extensions.Manifest) []string {
	var out []string
	add := func(group string, vals []string) {
		for _, v := range vals {
			out = append(out, group+":"+v)
		}
	}
	add("api", m.Capabilities.API)
	add("events", m.Capabilities.Events)
	add("webhooks_in", m.Capabilities.WebhooksIn)
	add("ui", m.Capabilities.UI)
	add("secrets", m.Capabilities.Secrets)
	sort.Strings(out)
	return out
}

// NewCapabilities returns what next asks for beyond prev.
func NewCapabilities(prev, next []string) []string {
	have := make(map[string]bool, len(prev))
	for _, p := range prev {
		have[p] = true
	}
	out := []string{}
	for _, n := range next {
		if !have[n] {
			out = append(out, n)
		}
	}
	return out
}

// semver is a parsed vX.Y.Z tag; pre-release tags sort below the release.
type semver struct {
	major, minor, patch int
	pre                 string
}

func parseSemver(tag string) (semver, bool) {
	t := strings.TrimPrefix(tag, "v")
	pre := ""
	if i := strings.IndexByte(t, '-'); i >= 0 {
		t, pre = t[:i], t[i+1:]
	}
	parts := strings.Split(t, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return semver{}, false
		}
		n[i] = v
	}
	return semver{n[0], n[1], n[2], pre}, true
}

// less reports a < b.
func (a semver) less(b semver) bool {
	if a.major != b.major {
		return a.major < b.major
	}
	if a.minor != b.minor {
		return a.minor < b.minor
	}
	if a.patch != b.patch {
		return a.patch < b.patch
	}
	if a.pre == b.pre {
		return false
	}
	if a.pre == "" {
		return false
	}
	if b.pre == "" {
		return true
	}
	return a.pre < b.pre
}

// NewestTag returns the highest semver tag, if any.
func NewestTag(tags []Ref) (Ref, bool) {
	var best Ref
	var bv semver
	found := false
	for _, t := range tags {
		v, ok := parseSemver(t.Name)
		if !ok {
			continue
		}
		if !found || bv.less(v) {
			best, bv, found = t, v, true
		}
	}
	return best, found
}

// IsNewerTag reports whether tag a is a higher semver than b.
func IsNewerTag(a, b string) bool {
	av, aok := parseSemver(a)
	bv, bok := parseSemver(b)
	return aok && bok && bv.less(av)
}
