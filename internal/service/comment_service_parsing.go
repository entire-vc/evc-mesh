package service

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// blockingMarkerRegex matches the "❓ **Blocking @<user>**" workflow marker
// (per workspace human-gate policy) anchored to the start of a line. It tolerates the optional
// ❓ emoji and markdown bold (`**`), and is case-insensitive/multiline.
//   - The slug subpattern is identical to mentionRegex (and the username/slug DB
//     constraint): starts/ends with alnum, hyphens allowed in the middle, no underscore.
//   - "ℹ️ **FYI @user**" has no "Blocking" keyword → never matches (FYI is a no-op).
//   - A quoted line ("> ❓ **Blocking @x**") is NOT matched: after `^\s*`, the `>` is
//     neither whitespace nor one of ❓/`*`/`Blocking`, so the anchor fails.
//   - The fleet outcome line "⏳ WAIT decision:@<person>" is the SAME ask:
//     it arms only as the LAST non-empty line of a comment — stripQuotedSpans blanks any
//     other occurrence — and only when the handle resolves to a user, never an agent.
var blockingMarkerRegex = regexp.MustCompile(`(?im)^\s*(?:(?:❓\s*)?\*{0,2}\s*Blocking\s+|⏳\s*WAIT\s+decision:\s*)@([a-z0-9][a-z0-9-]{0,38}[a-z0-9])\b`)

// waitDecisionLineRegex finds a "⏳ WAIT decision:@x" line for the tail-only filter.
var waitDecisionLineRegex = regexp.MustCompile(`(?i)^\s*⏳\s*WAIT\s+decision:`)

// hasBlockingMarker reports whether body contains a "❓ **Blocking @user**" marker.
//
// The body is passed through stripQuotedSpans first, so a marker that only appears
// inside inline code, a fenced block, or a blockquote does NOT count — quoting the
// template while explaining the mechanism must not arm a gate. The regex is already
// line-anchored (which excluded `> `-quoted markers by accident); the strip makes
// that property deliberate and extends it to code spans and fences.
func hasBlockingMarker(body string) bool {
	return blockingMarkerRegex.MatchString(stripQuotedSpans(body))
}

// stripQuotedSpans blanks out the parts of a markdown body that are QUOTATION rather
// than assertion: fenced code blocks (``` / ~~~), blockquote lines (`>`), and inline
// code spans (`…`). Everything else is preserved verbatim, and every input line yields
// exactly one output line — so line-anchored regexes keep their meaning on the residue.
//
// Why this exists: both the blocking marker and
// the triage-exit negator vocabulary are matched against the whole comment body, the
// negators as bare substrings. A comment that DESCRIBES the mechanism — a post-mortem
// quoting `не нужен` in backticks — therefore performed it: a live human_gate was
// released 11 ms after a summary comment that had no intent to withdraw anything, and
// the real, intentional withdrawal 1.75 s later became a no-op. Documenting the gate
// disarmed the gate. The same root cause silently moved ask OWNERSHIP when a marker
// comment quoted negators further down its own body.
//
// Ambiguity fails CLOSED (keeps the gate): an unterminated fence swallows the rest of
// the body, an unterminated inline-code run swallows the rest of its line. A negator
// hidden behind malformed markdown is not counted, so the gate stays up — the safe
// direction for a mechanism whose whole job is to say "a human is still needed here".
func stripQuotedSpans(body string) string {
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")

		if inFence {
			// A closing fence is a run of >= fenceLen of the SAME char, per CommonMark.
			if c, n := fenceRun(trimmed); c == fenceChar && n >= fenceLen {
				inFence = false
			}
			out = append(out, "")
			continue
		}
		if c, n := fenceRun(trimmed); n >= 3 {
			inFence = true
			fenceChar = c
			fenceLen = n
			out = append(out, "")
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			out = append(out, "")
			continue
		}
		out = append(out, stripInlineCode(line))
	}

	// A "⏳ WAIT decision:@x" line is an ask only as the LAST non-empty line (the
	// fleet's outcome-line position); anywhere earlier it is prose and is blanked.
	last := len(out) - 1
	for last >= 0 && strings.TrimSpace(out[last]) == "" {
		last--
	}
	for i := 0; i < last; i++ {
		if waitDecisionLineRegex.MatchString(out[i]) {
			out[i] = ""
		}
	}

	return strings.Join(out, "\n")
}

// fenceRun returns the fence character and the length of the leading run of it, for a
// line already left-trimmed. length == 0 means the line does not begin with a fence char.
func fenceRun(trimmed string) (char byte, length int) {
	if trimmed == "" {
		return 0, 0
	}
	c := trimmed[0]
	if c != '`' && c != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == c {
		n++
	}
	return c, n
}

// stripInlineCode removes every `…`-delimited code span from a single line, delimiters
// included. A span opened by a run of N backticks closes at the next run of exactly N
// (CommonMark), which is what lets a double-backtick span carry a single backtick
// inside it. An unterminated run drops the rest of the line — see the fail-closed
// note on stripQuotedSpans.
func stripInlineCode(line string) string {
	var out strings.Builder
	for i := 0; i < len(line); {
		if line[i] != '`' {
			out.WriteByte(line[i])
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		n := j - i

		closed := -1
		for k := j; k < len(line); {
			if line[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == n {
				closed = m
				break
			}
			k = m
		}
		if closed == -1 {
			return out.String() // unterminated → fail closed
		}
		i = closed
	}
	return out.String()
}

// isAutoGeneratedComment returns true when the body contains an automation marker.
func isAutoGeneratedComment(body string) bool {
	lower := strings.ToLower(body)
	for _, m := range autoMarkerSubstrings {
		if strings.Contains(lower, strings.ToLower(m)) {
			return true
		}
	}
	return false
}

// suppressHumanCommentNotifications recognizes housekeeping only when both
// its origin and its explicit leading marker identify automation. Human text,
// quotations and ordinary triage discussion must keep their notifications.
// Keep this separate from isAutoGeneratedComment: triage has its own rules.
func suppressHumanCommentNotifications(comment *domain.Comment) bool {
	if comment == nil || (comment.AuthorType != domain.ActorTypeAgent && comment.AuthorType != domain.ActorTypeSystem) {
		return false
	}
	body := strings.ToLower(strings.TrimSpace(comment.Body))
	return strings.HasPrefix(body, "[fiddler]") || strings.HasPrefix(body, "🤖 auto:")
}

// rawArmMarkerSubstringEN is the same comment in the English wording the server
// writes since i18n L3.2d; the Russian form stays for the comments already stored.
const rawArmMarkerSubstringEN = "human_gate armed directly"

// hasRawArmMarker reports whether a comment IS task_handler.go's raw PATCH/UI
// arm system comment. See rawArmMarkerSubstring for why this exists.
//
// Fixed 2026-07-31 (found in cross-verification of #486): the
// original version matched on body substring alone, with no author check.
// task_handler.go's Create/comment_handler.go always derives a comment's
// AuthorType from the caller's OWN authenticated identity (agent or user) for
// anything posted through the public API — AuthorType=system is never
// assignable that way. So requiring authorType == ActorTypeSystem here is the
// one check that makes this unforgeable: without it, ANY agent could post an
// ordinary comment containing this substring before a real ask ever existed,
// permanently pinning lastRawArmAt in the past and stripping every future
// legitimate sole-owner withdrawal on that task of its zero-gap fast path —
// pure griefing (it can only ADD friction, never remove a live gate early,
// so it was never an ownership bypass), but real and worth closing.
func hasRawArmMarker(body string, authorType domain.ActorType) bool {
	if authorType != domain.ActorTypeSystem {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, rawArmMarkerSubstringEN) ||
		strings.Contains(lower, strings.ToLower(rawArmMarkerSubstring))
}

// explicitRefusalInBody reports whether an already-lower-cased, already-
// stripQuotedSpans'd BODY (not scope — see explicitNonWithdrawalMarkers doc
// comment for why the whole body and not negatorScope) asserts one of
// explicitNonWithdrawalMarkers.
func explicitRefusalInBody(lowerStrippedBody string) bool {
	for _, m := range explicitNonWithdrawalMarkers {
		if containsNegatorWholeWord(lowerStrippedBody, m) {
			return true
		}
	}
	return false
}

// repeatPingWindowBytes bounds the proximity check in isRepeatPingNegation.
const repeatPingWindowBytes = 60

// isRepeatPingNegation reports whether the text around a triageExitNegators
// match — [start,end) in haystack — is talking about not repeating a PING/ask
// ("повторный ask здесь не нужен") rather than withdrawing the underlying
// blocker. Fixed 2026-08-10 (live incident,
// found by Bill): workspace human-gate policy tells agents not to re-ping the workspace owner
// about a state he's already seen, so a compliant agent writes exactly this
// phrase — and the same "не нужен" that means "don't ask again" was read by
// hasNegatorInScope as "the ask itself is no longer needed", silently
// releasing a live money-critical gate. The rule and the mechanism
// contradicted each other; this closes the mechanism side by refusing to
// count a negator that sits next to both a "repeat" word and an "ask" word.
func isRepeatPingNegation(haystack string, start, end int) bool {
	winStart := start - repeatPingWindowBytes
	if winStart < 0 {
		winStart = 0
	}
	winEnd := end + repeatPingWindowBytes
	if winEnd > len(haystack) {
		winEnd = len(haystack)
	}
	window := haystack[winStart:winEnd]
	hasRepeat := false
	for _, w := range repeatPingWords {
		if strings.Contains(window, w) {
			hasRepeat = true
			break
		}
	}
	if !hasRepeat {
		return false
	}
	for _, w := range askWords {
		if strings.Contains(window, w) {
			return true
		}
	}
	return false
}

// negatorScope returns the region of an already-stripQuotedSpans'd body that
// hasNegatorInScope searches: from the LAST blocking marker onward if the body
// carries one, else the body's own last paragraph. Split out of
// hasNegatorInScope 2026-08-20 so the DIAGNOSIS of a withdrawal
// that did not count (diagnoseNegatorMiss) computes the boundary with the same
// code as the DECISION, rather than a second copy of it — two copies of "where
// does the server look" would drift, and drift here means the server explains
// its refusal by a rule it is no longer applying.
func negatorScope(stripped string) string {
	if matches := blockingMarkerRegex.FindAllStringIndex(stripped, -1); len(matches) > 0 {
		return stripped[matches[len(matches)-1][0]:]
	}
	return lastParagraph(stripped)
}

// blockerStillOpenInScope reports whether an already-lower-cased scope asserts
// that the blocker itself is still live (see blockerStillOpenMarkers).
func blockerStillOpenInScope(lowerScope string) bool {
	for _, m := range blockerStillOpenMarkers {
		if containsNegatorWholeWord(lowerScope, m) {
			return true
		}
	}
	return false
}

// negatorAsserted reports whether an already-lower-cased scope asserts a
// withdrawal negator that survives the isRepeatPingNegation filter. It does
// NOT consider blockerStillOpenInScope — that veto is applied by the caller,
// so a diagnosis can tell "no negator here at all" apart from "a negator that
// this body's own words overrode".
func negatorAsserted(lowerScope string) bool {
	for _, n := range triageExitNegators {
		for _, start := range wholeWordMatches(lowerScope, n) {
			if !isRepeatPingNegation(lowerScope, start, start+len(n)) {
				return true
			}
		}
	}
	return false
}

func hasNegatorInScope(body string) bool {
	stripped := stripQuotedSpans(body)
	if explicitRefusalInBody(strings.ToLower(stripped)) {
		return false
	}
	lower := strings.ToLower(negatorScope(stripped))
	if blockerStillOpenInScope(lower) {
		return false
	}
	return negatorAsserted(lower)
}

// negatorMissReason names why a body that DOES mention a withdrawal negator was
// nevertheless not read as a withdrawal. Empty means "nothing to explain" —
// either the negator counted, or the body never asserted one at all (an
// ordinary comment, which must stay silent).
type negatorMissReason string

const (
	// negatorMissOutOfScope: the body asserts a negator, but only outside the
	// region negatorScope searches. This is the shape an internal ticket was filed for.
	negatorMissOutOfScope negatorMissReason = "negator-outside-searched-scope"
	// negatorMissBlockerStillOpen: a negator IS in scope, but so is a
	// blockerStillOpenMarkers phrase, which overrides it. A
	// thorough withdrawal that also says what is "не закрыт" kills its own
	// negator this way. NOTE an internal ticket named this as the second cause of the
	// Failure; measuring it showed otherwise — the phrase there was
	// "не закрытая", and containsNegatorWholeWord needs a word boundary, so no
	// veto ran and paragraph scope alone explains that miss. The trap is real
	// but only for the short forms. See TestDiagnoseNegatorMiss.
	negatorMissBlockerStillOpen negatorMissReason = "blocker-still-open-marker-in-same-scope"
	// negatorMissOnlyQuoted: the negator sits in inline code, a fenced block or
	// a blockquote, so stripQuotedSpans removed it. Deliberate —
	// quoting is not asserting — but indistinguishable from success to the
	// author, so it is reported when the citation sits where an ASSERTION would
	// have counted. Quoted anywhere else it is not reported at all; see
	// diagnoseNegatorMiss for why (pasted logs match "resolved").
	negatorMissOnlyQuoted negatorMissReason = "negator-only-inside-quoted-span"
	// negatorMissExplicitRefusal: the body asserts a negator IN scope, but
	// somewhere else in the same body it also asserts one of
	// explicitNonWithdrawalMarkers ("not withdrawing", "гейт остаётся", …),
	// which overrides it regardless of which paragraph either lands in
	// Checked before out-of-scope/blocker-still-open below —
	// an explicit refusal is the most specific explanation available and
	// should not be shadowed by a narrower one.
	negatorMissExplicitRefusal negatorMissReason = "explicit-non-withdrawal-stated-elsewhere"
)

// diagnoseNegatorMiss explains why hasNegatorInScope(body) came back false on a
// body that nevertheless talks about withdrawing. Returns "" when there is
// genuinely nothing to say.
//
// Added 2026-08-20. The rejection branch it feeds used to be a bare
// `return` with not one line of log: a withdrawal that missed the scope and a
// withdrawal that was never written produced byte-identical outcomes, and so did
// a withdrawal that WORKED — the author sees their comment published either way.
// Silence in the direction of "the gate stays up forever" is the exact failure
// releaseHumanGateOnWithdrawal exists to prevent (an internal ticket sat gated 20 days),
// and our own rules push agents toward the thorough comment shape that fails.
//
// Deliberately NOT reported: a negator filtered by isRepeatPingNegation
// ("повторный ask здесь не нужен"). That phrase is what workspace human-gate policy
// TELLS agents to write when declining to re-ping, so it appears constantly on
// gated cards with no withdrawal intended; announcing a non-withdrawal there
// would be pure noise. See an internal ticket for why it stopped counting.
func diagnoseNegatorMiss(body string) negatorMissReason {
	stripped := stripQuotedSpans(body)
	lowerStripped := strings.ToLower(stripped)
	lowerScope := strings.ToLower(negatorScope(stripped))

	// Checked before scope/blocker-still-open below: an explicit refusal
	// elsewhere in the body is the most specific explanation available, and a
	// body carrying one is reported this way even when the negator itself DID
	// land in scope — hasNegatorInScope vetoes on explicitRefusalInBody first,
	// so this must match it or the two would disagree about the same comment.
	if explicitRefusalInBody(lowerStripped) && (negatorAsserted(lowerScope) || negatorAsserted(lowerStripped)) {
		return negatorMissExplicitRefusal
	}

	if negatorAsserted(lowerScope) {
		if blockerStillOpenInScope(lowerScope) {
			return negatorMissBlockerStillOpen
		}
		return "" // it counted — hasNegatorInScope returned true; caller should not be here
	}
	if negatorAsserted(lowerStripped) {
		return negatorMissOutOfScope
	}
	// The quoted case is scoped on the RAW body deliberately: report it only when
	// the citation sits where an ASSERTION would have counted — i.e. the author
	// put the right words in the right place and merely formatted them as a
	// quote. A negator quoted anywhere else is overwhelmingly a paste, not a
	// withdrawal: triageExitNegators contains "resolved", so a fenced CI log or a
	// JSON status field matches, and reporting those would put a gate notice on
	// every log paste. That noise is the failure mode this whole task is the
	// mirror image of — see the anti-noise controls in the tests.
	if negatorAsserted(strings.ToLower(negatorScope(body))) {
		return negatorMissOnlyQuoted
	}
	return ""
}

// withdrawalMissHint is the agent-facing explanation posted for each
// negatorMissReason. Negator vocabulary inside these strings is deliberately
// wrapped in backticks: stripQuotedSpans drops code spans, so this system
// comment cannot itself be read as a withdrawal by any later scan.
var withdrawalMissHint = map[negatorMissReason]string{
	negatorMissOutOfScope: "withdrawal words are present but outside the area the server reads — " +
		"for a comment without a blocking marker that area is the **last paragraph** " +
		"(not counting a closing signature such as \"— Name\" or a closing routing line such as `↻ NEXT:` / `⏳ WAIT`) and nothing else.",
	negatorMissBlockerStillOpen: "withdrawal words are in the area, but the same area also states " +
		"that the blocker is still alive (`still blocked` / `not closed` / `not forgotten`) — that overrides the withdrawal in the same area.",
	negatorMissOnlyQuoted: "withdrawal words appear only inside code, a quote or a block — " +
		"a quoted withdrawal does not count as declared.",
	negatorMissExplicitRefusal: "the same comment says elsewhere that the gate/marker STAYS " +
		"(`not withdrawing` / `stays as-is` / `gate stays` etc.) — that overrides the withdrawal, " +
		"even if the withdrawal words are in the right place.",
}

// paragraphBreakRegex matches one or more consecutive blank (or whitespace-only)
// lines — the boundary lastParagraph splits on.
var paragraphBreakRegex = regexp.MustCompile(`\n[ \t]*\n`)

// signatureLineRegex matches a paragraph that is nothing but a sign-off: a
// dash (hyphen or em/en dash) followed by one to three short word-tokens and
// nothing else — "— Robert", "- Harper", "— The Fleet". Deliberately does not
// match anything carrying real punctuation or more than a few words, so an
// actual dash-bulleted sentence ("- Fixed the bug and verified live") is
// never mistaken for a signature.
var signatureLineRegex = regexp.MustCompile(`^[-—–]\s*\p{L}[\p{L}'-]*(?:\s+\p{L}[\p{L}'-]*){0,2}$`)

func isSignatureOnlyParagraph(p string) bool {
	return signatureLineRegex.MatchString(p)
}

// routingLinePrefixes open a handoff/route line of the agent protocol: every
// agent comment is required to END with one (`↻ NEXT: …`, `⏳ WAIT …`), because
// fleet drivers read it. It says where the card goes next, never whether a
// question is withdrawn.
var routingLinePrefixes = []string{"↻ NEXT:", "⏳ WAIT", "→ NEXT"}

func isRoutingLine(line string) bool {
	line = strings.TrimSpace(line)
	for _, p := range routingLinePrefixes {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

// stripRoutingTail cuts a paragraph at its first routing line: that line and
// everything after it in the same paragraph (a routing line may wrap onto
// several lines) is the handoff, not the paragraph's statement. A paragraph
// that is nothing but routing returns "".
func stripRoutingTail(p string) string {
	lines := strings.Split(p, "\n")
	for i, l := range lines {
		if isRoutingLine(l) {
			return strings.TrimSpace(strings.Join(lines[:i], "\n"))
		}
	}
	return p
}

// lastParagraph returns the final SUBSTANTIVE paragraph of body, trimmed of
// surrounding whitespace. Paragraphs are separated by one or more blank
// lines. A body with no blank line at all is itself a single paragraph and
// is returned unchanged (trimmed) — this keeps every existing short,
// single-paragraph withdrawal comment (the documented ordinary shape)
// behaving exactly as before.
//
// Fixed 2026-08-24: a genuine
// withdrawal — "Гейт на владельца снят ... нового решения от него не требуется."
// — sat in the SECOND-to-last paragraph of a comment that closed with a
// trailing "— Name" sign-off on its own line. This function returned the
// signature (zero negators), the gate stayed up, and the system said
// nothing wrong had happened because nothing had — by the old rule, the
// signature genuinely was the last paragraph. This convention shows up
// routinely in real withdrawal attempts, so it was never a one-off: any
// withdrawal ending in a sign-off line was silently unreachable through the
// marker-less path. A bare signature asserts nothing, so skipping it to
// reach the paragraph that actually says something is the same "final SAY,
// not an earlier one"
// reasoning an internal ticket already established for markerless scoping — not a
// loosening of it. Trailing signature paragraphs are skipped; a body that is
// ONLY a signature (or only blank) still correctly returns "".
func lastParagraph(body string) string {
	trimmed := strings.TrimRight(body, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	parts := paragraphBreakRegex.Split(trimmed, -1)
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.TrimSpace(parts[i])
		if p == "" || isSignatureOnlyParagraph(p) {
			continue
		}
		// Fixed 2026-10-14 (live): the protocol makes
		// the LAST paragraph of an agent comment a routing line (`↻ NEXT: …`,
		// `⏳ WAIT …`), so a withdrawal written by the book ended in a paragraph that
		// can never hold the withdrawal word and the gate stayed up
		// (gate_still_raised) — two rules that could not both be obeyed. Routing
		// lines are skipped the way a signature is, and the nearest paragraph
		// before them is read instead. Only a comment WITHOUT its own blocking
		// marker gets here (negatorScope); a marker paragraph carrying a routing
		// line is a new ask and is scoped from the marker, untouched by this.
		if p = stripRoutingTail(p); p == "" || isSignatureOnlyParagraph(p) {
			continue
		}
		return p
	}
	return ""
}

// containsNegatorWholeWord reports whether needle occurs in haystack as a
// standalone word/phrase: the rune immediately before the match (if any) and
// the rune immediately after it (if any) must not themselves be a letter or
// digit. This is deliberately NOT regexp \b — Go's RE2 defines \w (and hence
// \b) as [0-9A-Za-z_] only, so it never recognises a boundary next to a
// Cyrillic letter; a haystack of "мне нужно" would look, to \b, identical
// mid-word and at a real word edge. Scanning runes directly sidesteps that.
func containsNegatorWholeWord(haystack, needle string) bool {
	return len(wholeWordMatches(haystack, needle)) > 0
}

// wholeWordMatches returns the start byte offset of every standalone
// whole-word/phrase occurrence of needle in haystack, using the same
// boundary rule as containsNegatorWholeWord (see its doc comment for why
// this is hand-rolled rather than regexp \b).
func wholeWordMatches(haystack, needle string) []int {
	if needle == "" {
		return nil
	}
	var out []int
	searchFrom := 0
	for {
		rel := strings.Index(haystack[searchFrom:], needle)
		if rel == -1 {
			return out
		}
		start := searchFrom + rel
		end := start + len(needle)
		if !isWordRuneBefore(haystack, start) && !isWordRuneAfter(haystack, end) {
			out = append(out, start)
		}
		searchFrom = start + 1
	}
}

// isWordRuneBefore reports whether the rune ending exactly at byte offset pos
// (i.e. the last rune of haystack[:pos]) is a letter or digit. pos<=0 (start
// of string) is never a word rune.
func isWordRuneBefore(haystack string, pos int) bool {
	if pos <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(haystack[:pos])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isWordRuneAfter reports whether the rune starting exactly at byte offset pos
// is a letter or digit. pos at or past the end of string is never a word rune.
func isWordRuneAfter(haystack string, pos int) bool {
	if pos < 0 || pos >= len(haystack) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(haystack[pos:])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// blockingMarkerClassRegex matches an optional "[soft]" class tag (contract
// docs/human-gate-decision-recorded.md §5). Case-insensitive, independent of the
// marker's own anchor so every existing "❓ **Blocking @user**: …" marker keeps working
// unchanged with the implicit default (hard) — a soft class must be requested
// explicitly by whoever asks the question, never inferred.
var blockingMarkerClassRegex = regexp.MustCompile(`(?i)\[\s*soft\s*\]`)

// blockingMarkerClassForSlug returns the human_gate_class the "Blocking @slug" marker
// naming slug requests: soft if THAT marker's own line also carries a "[soft]" tag,
// hard otherwise (fail-closed default — a card is never softened by omission).
//
// Scoped to the specific marker line that names slug, not the whole comment body: a
// body may legitimately carry unrelated bracketed text elsewhere (an aside, a quoted
// example) that must not reclassify a marker it doesn't belong to — same attribution
// hazard blockingMarkerSlugs' own doc calls out for slug resolution.
func blockingMarkerClassForSlug(body, slug string) domain.HumanGateClass {
	stripped := stripQuotedSpans(body)
	for _, line := range strings.Split(stripped, "\n") {
		m := blockingMarkerRegex.FindStringSubmatch(line)
		if len(m) < 2 || strings.ToLower(m[1]) != slug {
			continue
		}
		if blockingMarkerClassRegex.MatchString(line) {
			return domain.HumanGateClassSoft
		}
		return domain.HumanGateClassHard
	}
	return domain.HumanGateClassHard
}

// blockingMarkerSlugs returns unique lowercase slugs captured by blockingMarkerRegex —
// i.e. only the @-mention that directly follows the "Blocking" keyword on each marker
// line, NOT every @-mention anywhere in the comment body. A body can legitimately carry
// unrelated @-mentions (cc'ing someone, referencing an agent) before or after the marker;
// resolving against those via extractMentionSlugs would mis-attribute the triage target
// to whichever mention happens to resolve first, rather than to who "Blocking" actually names.
func blockingMarkerSlugs(body string) []string {
	// Same stripQuotedSpans discipline as hasBlockingMarker: without it a body that
	// carries BOTH a quoted template and a real marker resolves the QUOTED slug first
	// (matches are returned in source order), so firstResolvedUserSlug would triage
	// against whoever the documentation example happened to name.
	matches := blockingMarkerRegex.FindAllStringSubmatch(stripQuotedSpans(body), -1)
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		slug := strings.ToLower(m[1])
		if !seen[slug] {
			seen[slug] = true
			out = append(out, slug)
		}
	}
	return out
}
