package privateadmission

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	ProdInstallAuthMarker = "PRIVATE_BOOTSTRAP_INSTALL: GO"
	TestInstallAuthMarker = "PRIVATE_BOOTSTRAP_TEST: GO"

	MaxReportAge      = 60 * time.Second
	MaxClockSkew      = 5 * time.Second
	PreflightTTL      = 30 * time.Second
	BeginSwitchWindow = 30 * time.Second
	ReconcileWindow   = 600 * time.Second
)

// CommentDigest hashes comment identity, modification time, and exact body so
// post-admission edits to canonical review/GO comments are detected fail-closed.
func CommentDigest(commentID, authorID uuid.UUID, updatedAt time.Time, body string) string {
	h := sha256.New()
	for _, part := range []string{
		commentID.String(),
		authorID.String(),
		updatedAt.UTC().Format(time.RFC3339Nano),
		body,
	} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SourceReviewDigest pins the canonical source card as well as the exact review
// comment. Moving an unchanged comment together with its MR/assignment evidence
// must not silently rebind an issued admission to a different source card.
func SourceReviewDigest(sourceCardID, commentID, authorID uuid.UUID, updatedAt time.Time, body string) string {
	commentDigest := CommentDigest(commentID, authorID, updatedAt, body)
	sum := sha256.Sum256([]byte("runner-private-admission-source-card-v1\x00" + sourceCardID.String() + "\x00" + commentDigest))
	return hex.EncodeToString(sum[:])
}

// VerifySourceReviewComment checks that body contains an exact
// "Verify: SHIP @<headSHA>" verdict line and no superseding DO-NOT-SHIP/BLOCKED line.
func VerifySourceReviewComment(body, headSHA string) error {
	want := "Verify: SHIP @" + headSHA
	matched := false
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "Verify: DO-NOT-SHIP") || strings.HasPrefix(line, "Verify: BLOCKED") {
			return PinMismatch("source review comment carries a blocking verdict")
		}
		if line == want || strings.HasPrefix(line, want+" ") || strings.HasPrefix(line, want+"\t") {
			matched = true
		}
	}
	if !matched {
		return PinMismatch("source review comment does not carry exact Verify: SHIP @%s", headSHA)
	}
	return nil
}

// isLeftPinDelimiter reports whether b can immediately precede an exact pin
// token in an authorization comment (e.g. whitespace, quotes, brackets, or =).
func isLeftPinDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '`', '"', '\'', '(', '[', '{', '<', ',', ';', '=':
		return true
	default:
		return false
	}
}

// isRightPinDelimiter reports whether the slice tail starting immediately after
// a matched pin token terminates the token cleanly (never mid-identifier,
// mid-version, mid-hostname, or mid-path).
func isRightPinDelimiter(tail string) bool {
	if tail == "" {
		return true
	}
	switch tail[0] {
	case ' ', '\t', '\r', '\n', '`', '"', '\'', ')', ']', '}', '>', ',', ';':
		return true
	case '.':
		// A sentence-ending period is a delimiter only when followed by EOF or
		// whitespace/closing delimiter, never when continuing a version/host
		// such as 0.2.170-rc1 or instance.other.
		if len(tail) == 1 {
			return true
		}
		switch tail[1] {
		case ' ', '\t', '\r', '\n', ')', ']', '}', '"', '\'', '`':
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// containsExactPinToken reports whether body contains token as a standalone
// delimited value rather than as a substring of a longer version, controller
// ref, instance binding, marker, or receipt reference.
func containsExactPinToken(body, token string) bool {
	if token == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(body[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || isLeftPinDelimiter(body[start-1])
		rightOK := isRightPinDelimiter(body[end:])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// ParseAPIReadyReference accepts only a canonical HTTPS Mesh task-comment link.
// The link is an identity, never a fetch target: the repository resolves both
// UUIDs against its own canonical database, regardless of the configured host.
func ParseAPIReadyReference(ref string) (taskID, commentID uuid.UUID, err error) {
	u, err := url.Parse(ref)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawPath != "" {
		return uuid.Nil, uuid.Nil, InstallAuthMissing("expected_api_ready_ref must be a canonical HTTPS task-comment link")
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 3 || parts[0] != "" || parts[1] != "t" {
		return uuid.Nil, uuid.Nil, InstallAuthMissing("API-ready reference must point to a task comment")
	}
	taskID, err = ParseCanonicalUUID("API-ready task", parts[2])
	if err != nil {
		return uuid.Nil, uuid.Nil, InstallAuthMissing("API-ready reference task UUID is invalid")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 1 || len(query["comment"]) != 1 {
		return uuid.Nil, uuid.Nil, InstallAuthMissing("API-ready reference must identify exactly one comment")
	}
	commentID, err = ParseCanonicalUUID("API-ready comment", query.Get("comment"))
	if err != nil || ref != "https://"+u.Host+"/t/"+taskID.String()+"?comment="+commentID.String() {
		return uuid.Nil, uuid.Nil, InstallAuthMissing("API-ready reference must use canonical task and comment UUIDs")
	}
	return taskID, commentID, nil
}

// VerifyAPIReadyComment checks the named receipt marker. Publication authority
// and card binding are checked against the canonical DB by the repository.
func VerifyAPIReadyComment(body string) error {
	upper := strings.ToUpper(body)
	if !containsExactPinToken(body, "runner-private-admission-api-ready") ||
		strings.Contains(upper, "REVOKE") || strings.Contains(upper, "NO-GO") || strings.Contains(upper, "DO-NOT-SHIP") {
		return InstallAuthMissing("canonical API-ready receipt is missing or revoked")
	}
	return nil
}

// VerifyInstallAuthorizationComment validates the pin-bound GO comment against
// the policy mode (prod requires PRIVATE_BOOTSTRAP_INSTALL: GO and refuses
// PRIVATE_BOOTSTRAP_TEST: GO; test requires PRIVATE_BOOTSTRAP_TEST: GO).
func VerifyInstallAuthorizationComment(body, mode, version, sourceCommit, archiveSHA256, controllerRef, instanceBinding, expectedAPIReadyRef string) error {
	upper := strings.ToUpper(body)
	if strings.Contains(upper, "PRIVATE_BOOTSTRAP_INSTALL: REVOKE") ||
		strings.Contains(upper, "PRIVATE_BOOTSTRAP_TEST: REVOKE") ||
		strings.Contains(upper, "PRIVATE_BOOTSTRAP_INSTALL: NO-GO") ||
		strings.Contains(upper, "PRIVATE_BOOTSTRAP_TEST: NO-GO") {
		return AdmissionRevoked("install authorization comment has been revoked")
	}

	hasProd := containsExactPinToken(body, ProdInstallAuthMarker)
	hasTest := containsExactPinToken(body, TestInstallAuthMarker)

	switch mode {
	case PolicyModeProd:
		if hasTest || strings.Contains(body, TestInstallAuthMarker) {
			return InstallAuthMissing("production policy refuses PRIVATE_BOOTSTRAP_TEST authorization")
		}
		if !hasProd {
			return InstallAuthMissing("missing required PRIVATE_BOOTSTRAP_INSTALL: GO authorization")
		}
		if _, _, err := ParseAPIReadyReference(expectedAPIReadyRef); err != nil {
			return err
		}
		if !containsExactPinToken(body, expectedAPIReadyRef) {
			return InstallAuthMissing("install authorization is missing required API-ready receipt reference")
		}
	case PolicyModeTest:
		if !hasTest {
			return InstallAuthMissing("missing required PRIVATE_BOOTSTRAP_TEST: GO authorization for test policy")
		}
	default:
		return Unavailable("unsupported admission policy mode")
	}

	pins := []struct {
		name  string
		value string
	}{
		{"version", version},
		{"source_commit", sourceCommit},
		{"archive_sha256", archiveSHA256},
		{"controller_ref", controllerRef},
		{"instance_binding", instanceBinding},
	}
	for _, p := range pins {
		if !containsExactPinToken(body, p.value) {
			return PinMismatch("install authorization comment does not bind exact %s", p.name)
		}
	}
	return nil
}

// ValidateInstallerReceiptSemantics validates all semantic pin equalities,
// runtime_evidence invariants, and freshness bounds from Mesh Doc 0111f020.
func ValidateInstallerReceiptSemantics(
	env InstallerReceiptEnvelope,
	wantKind string,
	ownerCardID, admissionID uuid.UUID,
	admissionSHA256 string,
	operationID uuid.UUID,
	sourceCommit, archiveSHA256, rollbackAnchorSHA256 string,
	reqObserved, wantObserved ObservedRuntime,
	beginCreatedAt, serverNow time.Time,
) error {
	if env.ReceiptKind != wantKind {
		return PinMismatch("installer receipt_kind %q does not match expected %q", env.ReceiptKind, wantKind)
	}
	if env.OwnerCardID != ownerCardID {
		return PinMismatch("installer receipt owner_card_id mismatch")
	}
	if env.AdmissionID != admissionID {
		return PinMismatch("installer receipt admission_id mismatch")
	}
	if env.AdmissionSHA256 != admissionSHA256 {
		return PinMismatch("installer receipt admission_sha256 mismatch")
	}
	if env.OperationID != operationID {
		return PinMismatch("installer receipt operation_id mismatch")
	}
	if env.SourceCommit != sourceCommit {
		return PinMismatch("installer receipt source_commit mismatch")
	}
	if env.ArchiveSHA256 != archiveSHA256 {
		return PinMismatch("installer receipt archive_sha256 mismatch")
	}
	if env.RollbackAnchorSHA256 != rollbackAnchorSHA256 {
		return PinMismatch("installer receipt rollback_anchor_sha256 mismatch")
	}
	if env.ObservedRuntime != reqObserved || env.ObservedRuntime != wantObserved {
		return PinMismatch("installer receipt observed_runtime does not match expected runtime pins")
	}
	if env.RuntimeEvidence.PID != env.RuntimeEvidence.ReceiptPID {
		return PinMismatch("installer receipt runtime_evidence.pid does not equal receipt_pid")
	}
	if env.RuntimeEvidence.ReceiptVersion != env.ObservedRuntime.Version {
		return PinMismatch("installer receipt runtime_evidence.receipt_version does not match observed_runtime.version")
	}
	if env.RuntimeEvidence.ReceiptConfigSHA256 != env.RuntimeEvidence.ConfigSHA256 {
		return PinMismatch("installer receipt runtime_evidence.receipt_config_sha256 does not match config_sha256")
	}
	if env.RuntimeEvidence.ReceiptAgeSeconds < 0 || env.RuntimeEvidence.ReceiptAgeSeconds >= 60 {
		return ReportMismatch("installer receipt runtime_evidence.receipt_age_seconds out of [0, 60) range")
	}
	if env.CheckedAt.Before(beginCreatedAt) {
		return ReportMismatch("installer receipt checked_at precedes operation begin timestamp")
	}
	age := serverNow.UTC().Sub(env.CheckedAt.UTC())
	if age < 0 || age >= MaxReportAge {
		return ReportMismatch("installer receipt checked_at is stale or in the future")
	}
	return nil
}
