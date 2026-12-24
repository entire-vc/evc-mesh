package service

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// Parity guards for BacklogPromotionAdvisoryService. Where the server cannot
// reproduce a client sweep's comment-aware check (it has no comment repository
// here), it errs toward HOLD: a server that holds logs an advisory divergence,
// whereas promoting early would move a card that is waiting on a person.

// backlogScopeWorkspaceIDFromEnv returns the single workspace ID configured for
// backlog promotion (MESH_BACKLOG_PROMOTION_WORKSPACE_ID). Returns uuid.Nil
// (fail closed) when unset or invalid.
func backlogScopeWorkspaceIDFromEnv() uuid.UUID {
	raw := strings.TrimSpace(os.Getenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID"))
	if raw == "" {
		return uuid.Nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// backlogAbsoluteNoPromoteLabels mirrors ABSOLUTE_NO_PROMOTE_LABELS: an explicit
// human freeze or an Agent-Eval fixture. A passed due_date never overrides these;
// only an explicit wake:<type> label does.
var backlogAbsoluteNoPromoteLabels = map[string]struct{}{
	"freeze": {}, "no-intake-promote": {}, "no-promote": {},
	"golden": {}, "eval-harness": {},
}

// backlogEvalFixtureLabels mirrors EVAL_FIXTURE_LABELS.
var backlogEvalFixtureLabels = map[string]struct{}{"golden": {}, "eval-harness": {}}

func hasAnyLabel(labels []string, set map[string]struct{}) bool {
	for _, l := range labels {
		if _, ok := set[strings.ToLower(strings.TrimSpace(l))]; ok {
			return true
		}
	}
	return false
}

func (s *backlogPromotionAdvisoryService) hasAbsoluteNoPromoteLabel(labels []string) bool {
	noPromote := s.effectiveNoPromoteLabels()
	for _, l := range labels {
		if normalizedLabelMatch(l, backlogAbsoluteNoPromoteLabels, noPromote) {
			return true
		}
	}
	return false
}

// --- human gate (human_gate.py: is_human_gated, cheap path) ----------------------

var (
	labelSepRE   = regexp.MustCompile(`[\s:_/-]+`)
	codeFenceRE  = regexp.MustCompile("(?s)```.*?```")
	inlineCodeRE = regexp.MustCompile("`[^`\n]*`")
)

// normLabel normalizes label case, separators, and standalone `on` filler
// tokens so `blocked:owner` and `blocked-on-owner` collide.
func normLabel(l string) string {
	parts := labelSepRE.Split(strings.ToLower(strings.TrimSpace(l)), -1)
	var b strings.Builder
	for _, p := range parts {
		if p == "" || p == "on" {
			continue
		}
		b.WriteString(p)
	}
	return b.String()
}

// defaultHumanGateLabelsN holds neutral normalized labels that always gate a card
// without needing deployment-specific overrides.
var defaultHumanGateLabelsN = func() map[string]struct{} {
	m := map[string]struct{}{}
	for _, l := range []string{
		"decision", "blocked:owner", "blocking:owner", "needs:owner",
		"kind:decision", "kind:human-verify", "human-verify",
		"needs:human", "blocked-on-owner", "blocking-on-owner", "blocked-on-human",
	} {
		m[normLabel(l)] = struct{}{}
	}
	return m
}()

func isHumanGateLabelWithExtra(l string, extra []string) bool {
	norm := normLabel(l)
	if norm == "" {
		return false
	}
	if _, ok := defaultHumanGateLabelsN[norm]; ok {
		return true
	}
	for _, part := range extra {
		if normLabel(part) == norm {
			return true
		}
	}
	return false
}

// maskCode blanks fenced and inline code, so a marker quoted as code
// documentation does not arm a gate.
func maskCode(s string) string {
	blank := func(m string) string { return strings.Repeat(" ", len(m)) }
	return inlineCodeRE.ReplaceAllStringFunc(codeFenceRE.ReplaceAllStringFunc(s, blank), blank)
}

func humanGateAddresseePatternWithExtra(extra []string) *regexp.Regexp {
	names := []string{"owner", "human"}
	seen := map[string]struct{}{"owner": {}, "human": {}}
	for _, part := range extra {
		n := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "@"))
		if n == "" {
			continue
		}
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			names = append(names, n)
		}
	}
	escaped := make([]string, 0, len(names))
	for _, n := range names {
		escaped = append(escaped, regexp.QuoteMeta(n))
	}
	return regexp.MustCompile(`(?m)^[\s#*_❓]*blocking\s*@?\s*(?:` + strings.Join(escaped, "|") + `)\b`)
}

// hasHumanBlockingAskWithExtra detects an active Blocking marker line addressed
// to the workspace owner or configured human gate addressee outside code spans.
func hasHumanBlockingAskWithExtra(body string, extra []string) bool {
	return humanGateAddresseePatternWithExtra(extra).MatchString(maskCode(strings.ToLower(body)))
}

// humanGateReason returns why the task is waiting on a human, or "" if it is not.
// Covers the cheap (no-comments) gate signals: assignee=user, supervised,
// the server flag, a gate label, and a marker written in the description.
// Deliberately omits release tiers that read comments/decisions: the server
// errs on the side of holding where comment context is absent.
func humanGateReason(t *domain.Task) string {
	return humanGateReasonWithPolicy(
		t,
		envCommaList("MESH_BACKLOG_HUMAN_GATE_LABELS"),
		envCommaList("MESH_BACKLOG_HUMAN_GATE_ADDRESSEES"),
	)
}

func (s *backlogPromotionAdvisoryService) humanGateReason(t *domain.Task) string {
	return humanGateReasonWithPolicy(t, s.effectiveHumanGateLabels(), s.effectiveHumanGateAddressees())
}

func humanGateReasonWithPolicy(t *domain.Task, extraLabels, extraAddressees []string) string {
	if t.AssigneeType == domain.AssigneeTypeUser {
		return "human-gated: assignee=user"
	}
	if t.DelegationLevel == domain.DelegationLevelSupervised {
		return "human-gated: delegation_level=supervised"
	}
	if t.HumanGate {
		return "human-gated: human_gate armed"
	}
	for _, l := range t.Labels {
		if isHumanGateLabelWithExtra(l, extraLabels) {
			return fmt.Sprintf("human-gated: label %q", l)
		}
	}
	if hasHumanBlockingAskWithExtra(t.Description, extraAddressees) {
		return "human-gated: blocking marker in description"
	}
	return ""
}

// --- needs_source (1.15: visible work must name its source of truth) ---------------

// backlogVisualLabels mirrors VISUAL_LABELS.
var backlogVisualLabels = map[string]struct{}{
	"ui": {}, "site": {}, "landing": {}, "has-mockup": {},
	"kind:visual": {}, "design-fidelity": {},
}

// backlogSourceLineRE mirrors SOURCE_LINE. Anchored at line start on purpose: the word
// "source" in prose is not a source of truth. The value must sit on the SAME line —
// `[^\S\n]*` rather than `\s*`, otherwise a bare `source:` borrows the first word of
// the next line.
var backlogSourceLineRE = regexp.MustCompile(
	`(?im)^[^\S\n]*(?:[-*+][^\S\n]*)?(?:\*\*)?source(?:\*\*)?[^\S\n]*:[^\S\n]*\S`)

// needsSourceReason mirrors needs_source: a card carrying a visual label whose
// description has no `source:` line is held. `source: n/a — <reason>` counts. The
// sweep re-fetches the description when its paginated listing blanks it; the server
// reads the full row, so there is no such mismatch to guard.
func needsSourceReason(t *domain.Task) string {
	if !hasAnyLabel(t.Labels, backlogVisualLabels) {
		return ""
	}
	if backlogSourceLineRE.MatchString(t.Description) {
		return ""
	}
	return "visible work without a `source:` line"
}

// --- parent gate (parent_gates_children / parent_is_eval_fixture) ----------------

type parentVerdict struct {
	gatesChildren bool
	evalFixture   bool
}

// parentGatesChildren mirrors parent_gates_children: supervised, human_gate, or an
// ABSOLUTE_NO_PROMOTE label (built-in or configured) on the master freezes the whole subtree.
func (s *backlogPromotionAdvisoryService) parentGatesChildren(p *domain.Task) bool {
	if p.DelegationLevel == domain.DelegationLevelSupervised || p.HumanGate {
		return true
	}
	return s.hasAbsoluteNoPromoteLabel(p.Labels)
}

// parentOf fetches a parent once per tick. A parent that cannot be read (error or
// gone) is an error, which the caller turns into fail-closed no-promote — the sweep
// raises on the same condition.
func (s *backlogPromotionAdvisoryService) parentOf(
	ctx context.Context, id uuid.UUID, cache map[uuid.UUID]parentVerdict,
) (parentVerdict, error) {
	if v, ok := cache[id]; ok {
		return v, nil
	}
	p, err := s.taskRepo.GetByID(ctx, id)
	if err != nil {
		return parentVerdict{}, err
	}
	if p == nil {
		return parentVerdict{}, fmt.Errorf("parent %s not found", id)
	}
	v := parentVerdict{gatesChildren: s.parentGatesChildren(p), evalFixture: hasAnyLabel(p.Labels, backlogEvalFixtureLabels)}
	cache[id] = v
	return v, nil
}

// --- park labels + wake overrides (due_wake_overrides_park, wake:<type>) ---------

// wakeType mirrors wake_type(): the alphabetically-first recognised wake:<type>.
func wakeType(labels []string) string {
	known := map[string]struct{}{
		"date": {}, "all_children_closed": {}, "dependency_edges": {},
		"external_task_done": {}, "task_done": {}, "log_threshold": {},
		"delete_after": {}, "manual": {},
	}
	best := ""
	for _, l := range labels {
		suffix, ok := strings.CutPrefix(l, "wake:")
		if !ok {
			continue
		}
		if _, ok := known[suffix]; ok && (best == "" || suffix < best) {
			best = suffix
		}
	}
	return best
}

func (s *backlogPromotionAdvisoryService) dueDateArrived(t *domain.Task) bool {
	return t.DueDate != nil && !t.DueDate.After(s.now())
}

// evaluateWake decides whether the task is held by a park label after the wake
// rules, returning (hold, reason). Order mirrors sweep(): wake:delete_after /
// wake:manual never promote; a passed due_date expires a NON-absolute park
// (due_wake_overrides_park); an explicit wake:date / wake:dependency_edges licenses
// the override past an absolute label; the condition-comment wake types are held
// (their audit comment is not read server-side, fail closed).
//
// woke reports that a park label was actively overridden (due_wake in the sweep):
// the sweep's `if parked and not due_wake` then lets the same wake also lift the
// deliberate-park (demotion) guard, so the caller must not apply that guard.
//
// Not ported: the QUEUE-BEHIND override (a passive-wait label is lifted when open
// work depends on the card). It needs the dependents' statuses; the journal shows it
// as `sweep_only` on 4 cards, all on 2026-09-10 — the safe direction.
func (s *backlogPromotionAdvisoryService) evaluateWake(t *domain.Task) (hold, woke bool, reason string) {
	wt := wakeType(t.Labels)
	arrived := s.dueDateArrived(t)
	if arrived && (wt == "delete_after" || wt == "manual") {
		return true, false, fmt.Sprintf("wake:%s never promotes", wt)
	}

	passive, isPassive := s.hasBacklogParkLabel(t.Labels)
	if !isPassive {
		return false, false, ""
	}
	absolute := s.hasAbsoluteNoPromoteLabel(t.Labels)

	if !absolute && arrived {
		return false, true, "" // park expired by its own due_date
	}
	if absolute && wt != "" && arrived {
		switch wt {
		case "date", "dependency_edges":
			return false, true, "" // explicit wake licence; dependency guard below still applies
		default:
			return true, false, fmt.Sprintf("wake:%s condition not evaluated server-side (fail closed), label %q", wt, passive)
		}
	}
	return true, false, fmt.Sprintf("passive-wait label %q", passive)
}
