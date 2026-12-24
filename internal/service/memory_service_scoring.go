package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// keySlugRegex matches valid memory keys: lowercase alphanumeric with hyphens,
// starting and ending with an alphanumeric character, at least two characters long.
var keySlugRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$`)

// defaultMinImportance is the threshold applied to recall queries when the caller
// does not supply an explicit min_importance.
//
// It is 0.30 to match the LOWEST score this service itself assigns, which is
// kind:session-checkpoint (see importanceFor below). At 0.40 the default was a
// filter whose only effect was hiding that one class: measured on prod
// 2026-09-06, 89 of 2527 active memories scored below 0.40 and ALL 89 were
// session-checkpoints, every one at exactly 0.300 — no other kind ever lands
// there. So "entries below this score are noise" (the comment that used to
// stand here) described nothing but the fleet's own session hand-offs.
//
// The consequence was a default that every real caller overrode. The spawn
// prompts carried a literal `min_importance=0.3` with the note "REQUIRED:
// prior-session handoffs sit at 0.3", and the memory-eval harness passed the
// same 0.3 — i.e. the contract was documented in three prompt strings instead
// of in the code. an internal ticket (audit §4.6, the "episodic 17%" trap).
//
// Aligning the THRESHOLD rather than raising the checkpoint SCORE is deliberate:
// importance_score still has to rank a 7-day hand-off below a durable decision,
// and lifting checkpoints to 0.40 would have erased exactly that distinction to
// fix a visibility problem. Threshold and ranking are different jobs.
//
// graphMinImportance is intentionally NOT changed with it — a graph-expanded
// neighbour is a speculative addition rather than something the caller asked
// for, so a stricter bar there is a separate decision, and not this task's.
const defaultMinImportance float32 = 0.3

// reservedMemoryTags is the single source of truth for tags a normal write may
// not carry — each is gated to a specific, DB-flagged workspace via
// enforceReservedTags. A second copy (e.g. in a test asserting the set) would
// be exactly the drift class where an enforcement check and its test set
// merge-label incident): the set and the enforcement point must never
// disagree about what is reserved.
var reservedMemoryTags = map[string]struct{}{
	"lme-bench": {},
}

// entityKeywords are canonical domain terms that boost importance_score when found
// in memory content, signalling higher decision-relevance.
var entityKeywords = []string{"icp", "architecture", "license", "security", "money"}

// shortIDRegex matches lowercase hex strings of 6–12 characters (word-bounded) that may
// reference another memory by its short UUID prefix in an incident memory body.
var shortIDRegex = regexp.MustCompile(`\b([0-9a-f]{6,12})\b`)

// projectSlugAliasesFromEnv parses MESH_PROJECT_SLUG_ALIASES into a map from
// accepted project tag values to canonical project slugs used in the DB.
// Returns an empty map by default (fail-closed OSS default when unset or malformed).
func projectSlugAliasesFromEnv() map[string]string {
	aliases, err := config.ParseProjectSlugAliases(os.Getenv("MESH_PROJECT_SLUG_ALIASES"))
	if err != nil {
		return nil
	}
	return aliases
}

// computeImportanceScore derives an importance_score for a memory based on its tags
// and content. The score is in [0, 1]. Scoring rules (additive, capped at 1.0):
//
//	Base by kind: tag:
//	  kind:incident          → 0.85
//	  kind:decision          → 0.80
//	  kind:learning          → 0.70
//	  kind:fact              → 0.60
//	  kind:session-checkpoint → 0.30
//	  (no kind: tag)         → 0.50
//
//	+0.10 boost if content mentions a canonical entity keyword (icp, architecture, etc.)
//	+0.10 boost if any tag matches relevance:0.8+ (explicit agent override)
func computeImportanceScore(tags []string, content string) float32 {
	base := float32(0.5)
	isSessionCheckpoint := false
	for _, tag := range tags {
		switch tag {
		case "kind:incident":
			if base < 0.85 {
				base = 0.85
			}
		case "kind:decision":
			if base < 0.80 {
				base = 0.80
			}
		case "kind:learning":
			if base < 0.70 {
				base = 0.70
			}
		case "kind:fact":
			if base < 0.60 {
				base = 0.60
			}
		case "kind:pinned":
			if base < 1.0 {
				base = 1.0
			}
		case "kind:preference":
			if base < 0.80 {
				base = 0.80
			}
		case "kind:session-checkpoint":
			isSessionCheckpoint = true
		}
	}
	// session-checkpoint is a downgrade: overrides positive kind: tags.
	// An entry tagged session-checkpoint is low-value regardless of other kind: tags.
	if isSessionCheckpoint {
		base = 0.30
	}

	score := base
	lower := strings.ToLower(content)
	for _, kw := range entityKeywords {
		if strings.Contains(lower, kw) {
			score += 0.10
			break
		}
	}

	for _, tag := range tags {
		if strings.HasPrefix(tag, "relevance:") {
			val := strings.TrimPrefix(tag, "relevance:")
			var f float64
			if _, err := fmt.Sscanf(val, "%f", &f); err == nil && f >= 0.8 {
				score += 0.10
				break
			}
		}
	}

	if score > 1.0 {
		score = 1.0
	}
	return score
}

// genericTagPrefixes are namespace prefixes whose tags are excluded from edge-creation
// overlap checks. They appear on virtually every memory (project:X, owner:Y, kind:Z)
// so including them inflates Jaccard similarity and connects unrelated memories.
var genericTagPrefixes = []string{"kind:", "owner:", "project:", "phase:"}

// genericTagExact are single-word tags too common to carry semantic signal for edges.
var genericTagExact = map[string]struct{}{
	"fleet": {}, "infra": {}, "bug": {}, "feature": {}, "throwaway": {},
	"smoke": {}, "probe": {}, "test": {}, "wip": {},
	"p0": {}, "p1": {}, "p2": {},
}

// isGenericTag returns true for tags that should be excluded from edge-overlap checks.
func isGenericTag(t string) bool {
	if _, ok := genericTagExact[t]; ok {
		return true
	}
	for _, pfx := range genericTagPrefixes {
		if strings.HasPrefix(t, pfx) {
			return true
		}
	}
	return false
}

// filterSemanticTags returns only the tags that carry semantic signal for KG edges,
// dropping generic namespace and utility tags.
func filterSemanticTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if !isGenericTag(t) {
			out = append(out, t)
		}
	}
	return out
}

// tagOverlapRatio returns the fraction of newTags found in existingTags.
// Used for reinforcement scoring: when ≥80% of tags match, the memory is
// considered a re-assertion of the same knowledge and gets a score boost.
func tagOverlapRatio(existingTags, newTags []string) float64 {
	if len(newTags) == 0 {
		return 0
	}
	existSet := make(map[string]struct{}, len(existingTags))
	for _, t := range existingTags {
		existSet[t] = struct{}{}
	}
	matches := 0
	for _, t := range newTags {
		if _, ok := existSet[t]; ok {
			matches++
		}
	}
	return float64(matches) / float64(len(newTags))
}

// extractShortIDs scans content for short UUID references (6–12 lowercase hex chars, word-bounded).
// Returns deduplicated matches in order of first appearance.
func extractShortIDs(content string) []string {
	matches := shortIDRegex.FindAllStringSubmatch(content, -1)
	seen := make(map[string]struct{}, len(matches))
	result := make([]string, 0, len(matches))
	for _, m := range matches {
		id := m[1]
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	return result
}

// envFloatOrDefault reads a non-negative float from the environment, falling back to def
// when the variable is unset, unparseable, or negative.
//
// Zero IS accepted: `0` is the meaningful "disable this arm entirely" setting, which the
// weight sweep needs in order to measure each arm alone. That is why the guard is `< 0`
// and not `<= 0` — the half-life reader above deliberately rejects zero because a zero
// half-life is nonsense, whereas a zero weight is a legitimate configuration.
func envFloatOrDefault(name string, def float64) float64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		slog.Warn("memory recall: ignoring invalid env float, using default", "env", name, "value", v, "default", def)
		return def
	}
	return f
}

// resolveProjectSlug scans tags for project:<slug> entries, applies the configured alias
// map (MESH_PROJECT_SLUG_ALIASES), and returns the unique canonical slug when exactly one
// distinct project is named. Returns ("", false) when unconfigured, zero, or multiple
// distinct canonical slugs are found — those writes stay workspace-scoped (project_id = NULL).
func resolveProjectSlug(tags []string) (string, bool) {
	aliases := projectSlugAliasesFromEnv()
	if len(aliases) == 0 {
		return "", false
	}
	seen := make(map[string]struct{}, 2)
	for _, tag := range tags {
		val, ok := strings.CutPrefix(tag, "project:")
		if !ok {
			continue
		}
		if canonical, exists := aliases[strings.ToLower(val)]; exists {
			seen[canonical] = struct{}{}
		}
	}
	if len(seen) != 1 {
		return "", false
	}
	for slug := range seen {
		return slug, true
	}
	return "", false
}

// ResolveProjectSlugForTags exposes resolveProjectSlug to callers outside this
// package — specifically the cmd/backfill-memory-project-id batch tool, keeping one
// source of truth so backfill resolves slugs identically to live writes.
func ResolveProjectSlugForTags(tags []string) (string, bool) {
	return resolveProjectSlug(tags)
}

// enforceReservedTags refuses a write carrying a tag in reservedMemoryTags
// unless mem's workspace is flagged as the correspondingly-privileged
// workspace (today: is_bench for `lme-bench`). Called from every internal
// path that writes to the memories table: Remember (which both the `remember`
// MCP tool and a direct `POST /api/v1/memories` call go through — the MCP
// tool's own handler is itself an HTTP client of this same endpoint, so
// that's one server-side path, not two), ExtractFromEvent (an event-bus hint
// can carry caller-set tags), and ImportMemories (a wholly caller-supplied
// YAML blob). See an internal ticket (original guard, Remember only) and
// (the other two write paths + the case-sensitivity fix below).
//
// Fails CLOSED in every ambiguous case, deliberately mirroring
// enforceReservedTags's own name: a lookup error, a missing workspace repo, or
// a workspace whose is_bench flag was never set are all treated identically
// to "not privileged" — never as "skip the check". A silent pass-through here
// is exactly the regression this function exists to prevent (the July leak,
// Was a value silently failing open, not a code path with no
// guard at all).
//
// Rejects with a named error rather than stripping the tag: a stripped tag
// still upserts (now unreserved and untagged), which would break the bench
// harness's age-based GC and leave the fixture as undeletable garbage instead
// of a loud, retryable failure. Remember's caller sees this as a 400; the two
// silent-drop callers (ExtractFromEvent, ImportMemories) log it and skip the
// one item instead, matching how each already treats a sanitizer rejection —
// there's no request to answer with a 400 from an event-bus or bulk-import
// path.
func (s *memoryService) enforceReservedTags(ctx context.Context, mem *domain.Memory) error {
	var hit string
	for _, tag := range mem.Tags {
		// Case-insensitive on the lookup key only — mem.Tags itself is left
		// exactly as the caller sent it (hit keeps the original casing for the
		// error message). A caller writing `LME-Bench` gets caught exactly like
		// `lme-bench`; every other tag convention in this file (project:,
		// kind:, etc.) stays exact-match, untouched by this one entry's
		// comparison. an internal ticket — found by the acceptance pass,
		// not by the original write.
		if _, ok := reservedMemoryTags[strings.ToLower(tag)]; ok {
			hit = tag
			break
		}
	}
	if hit == "" {
		return nil
	}

	privileged := false
	if s.workspaceRepo != nil {
		if ws, err := s.workspaceRepo.GetByID(ctx, mem.WorkspaceID); err == nil && ws != nil {
			privileged = ws.IsBench
		}
		// err != nil or ws == nil: privileged stays false — fail closed, do not
		// propagate the lookup error as if it excused the check.
	}
	if !privileged {
		return apierror.ValidationError(map[string]string{
			"tags": fmt.Sprintf("tag %#q is reserved for the benchmark workspace", hit),
		})
	}
	return nil
}

// defaultExpiresAt applies the server-side TTL policy when the caller does not supply expires_at.
//
//	if 'session-checkpoint' in tags → now + 7d
//	if scope == 'agent' → now + 180d
//	if scope == 'project' → now + 180d (unless 'permanent' in tags → nil)
//	if scope == 'workspace' → nil (never expires)
func defaultExpiresAt(scope domain.MemoryScope, tags []string) *time.Time {
	hasTag := func(needle string) bool {
		for _, t := range tags {
			if t == needle {
				return true
			}
		}
		return false
	}

	if hasTag("session-checkpoint") || hasTag("kind:session-checkpoint") {
		t := time.Now().Add(7 * 24 * time.Hour)
		return &t
	}
	switch scope {
	case domain.ScopeAgent:
		t := time.Now().Add(180 * 24 * time.Hour)
		return &t
	case domain.ScopeProject:
		if hasTag("permanent") {
			return nil
		}
		t := time.Now().Add(180 * 24 * time.Hour)
		return &t
	default: // workspace — never expires
		return nil
	}
}

// trimmedOrNil returns nil for a blank string. Blank and absent are stored
// differently on purpose: the column's CHECK rejects blank, and NULL carries the
// distinct meaning "written before a reason was required".
func trimmedOrNil(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

// memorySlugify converts an arbitrary string into a valid memory key slug.
// It lowercases the input, replaces non-alphanumeric runs with a single hyphen,
// trims leading/trailing hyphens, and truncates to 100 characters.
// This is distinct from the agent-service slugify which does not collapse runs.
func memorySlugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))

	var b strings.Builder
	prevHyphen := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevHyphen = false
		} else if !prevHyphen {
			b.WriteRune('-')
			prevHyphen = true
		}
	}

	result := strings.Trim(b.String(), "-")
	if len(result) > 100 {
		result = result[:100]
		result = strings.TrimRight(result, "-")
	}
	return result
}

// parseDuration parses a Go duration string (e.g. "72h") and returns an expiry time pointer.
// Returns nil when input is empty. Returns an error for invalid formats.
func parseDuration(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return nil, err
	}
	t := time.Now().Add(d)
	return &t, nil
}

// isForeignKeyViolation reports whether err is a Postgres FK violation (SQLSTATE 23503).
// For the chunked embed path this means the memory row was deleted while its embedding
// goroutine was still running — a normal race with sweeps/deletes, not an embedder fault.
// Counting it as an embedding failure masks the real ones (34 of these appeared alongside
// the 538 genuine timeouts in the window).
func isForeignKeyViolation(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "23503"
	}
	return false
}
