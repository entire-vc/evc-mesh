package privateadmission

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

const maxJSONDepth = 8

var (
	uuidRE        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	sha256RE      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sha40RE       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	semverRE      = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	intRE         = regexp.MustCompile(`^\d{1,18}$`)
	projectPathRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)
	zeroSHA256    = strings.Repeat("0", 64)
)

// parseObject decodes one strict UTF-8 JSON object, rejecting duplicate keys at
// every depth, trailing data, and deeply nested payloads. Numbers remain
// json.Number so bool, string and float cannot be confused with integers.
func parseObject(body []byte) (map[string]any, error) {
	if !utf8.Valid(body) {
		return nil, Invalid("body must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	v, err := decodeValue(dec, 0)
	if err != nil {
		return nil, Invalid("%v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, Invalid("trailing data after JSON object")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, Invalid("a JSON object is required")
	}
	return m, nil
}

func decodeValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, errors.New("JSON nesting is too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch d {
	case '{':
		obj := map[string]any{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := kt.(string)
			if !ok {
				return nil, errors.New("object key is not a string")
			}
			if _, dup := obj[key]; dup {
				return nil, fmt.Errorf("duplicate key %q", key)
			}
			if obj[key], err = decodeValue(dec, depth+1); err != nil {
				return nil, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return obj, nil
	case '[':
		arr := []any{}
		for dec.More() {
			v, err := decodeValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return arr, nil
	}
	return nil, errors.New("unexpected JSON delimiter")
}

func exactKeys(m map[string]any, where string, keys ...string) error {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
		if _, ok := m[k]; !ok {
			return Invalid("%s.%s is required", where, k)
		}
	}
	for k := range m {
		if !want[k] {
			return Invalid("%s.%s is not allowed", where, k)
		}
	}
	return nil
}

func validBoundedString(s string, limit int) bool {
	if s == "" || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func strField(m map[string]any, key string) (string, error) {
	s, ok := m[key].(string)
	if !ok {
		return "", Invalid("%s must be a string", key)
	}
	return s, nil
}

func boundedStr(m map[string]any, key string, limit int) (string, error) {
	s, err := strField(m, key)
	if err != nil {
		return "", err
	}
	if !validBoundedString(s, limit) {
		return "", Invalid("%s must be 1..%d bytes of printable UTF-8", key, limit)
	}
	return s, nil
}

// ParseCanonicalUUID requires a full lowercase canonical non-nil UUID string.
func ParseCanonicalUUID(name, raw string) (uuid.UUID, error) {
	if !uuidRE.MatchString(raw) {
		return uuid.Nil, Invalid("%s must be a canonical lowercase UUID", name)
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, Invalid("%s must be a non-nil UUID", name)
	}
	return id, nil
}

func uuidField(m map[string]any, key string) (uuid.UUID, error) {
	s, err := strField(m, key)
	if err != nil {
		return uuid.Nil, err
	}
	return ParseCanonicalUUID(key, s)
}

func sha256Field(m map[string]any, key string) (string, error) {
	s, err := strField(m, key)
	if err != nil {
		return "", err
	}
	if !sha256RE.MatchString(s) {
		return "", Invalid("%s must be 64 lowercase hex characters", key)
	}
	return s, nil
}

func sha40Field(m map[string]any, key string) (string, error) {
	s, err := strField(m, key)
	if err != nil {
		return "", err
	}
	if !sha40RE.MatchString(s) {
		return "", Invalid("%s must be 40 lowercase hex characters", key)
	}
	return s, nil
}

func semverField(m map[string]any, key string) (string, error) {
	s, err := strField(m, key)
	if err != nil {
		return "", err
	}
	if !semverRE.MatchString(s) {
		return "", Invalid("%s must be exact semver x.y.z", key)
	}
	return s, nil
}

func nonNegIntField(m map[string]any, key string) (int64, error) {
	n, ok := m[key].(json.Number)
	if !ok || !intRE.MatchString(n.String()) {
		return 0, Invalid("%s must be a non-negative integer", key)
	}
	v, err := n.Int64()
	if err != nil {
		return 0, Invalid("%s must be a non-negative integer", key)
	}
	return v, nil
}

func posIntField(m map[string]any, key string) (int64, error) {
	v, err := nonNegIntField(m, key)
	if err != nil {
		return 0, err
	}
	if v < 1 {
		return 0, Invalid("%s must be >= 1", key)
	}
	return v, nil
}

func finiteNumberField(m map[string]any, key string) (float64, error) {
	n, ok := m[key].(json.Number)
	if !ok {
		return 0, Invalid("%s must be a JSON number", key)
	}
	v, err := strconv.ParseFloat(n.String(), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, Invalid("%s must be a finite JSON number", key)
	}
	return v, nil
}

func boolField(m map[string]any, key string) (bool, error) {
	b, ok := m[key].(bool)
	if !ok {
		return false, Invalid("%s must be a boolean", key)
	}
	return b, nil
}

func objectField(m map[string]any, key string) (map[string]any, error) {
	o, ok := m[key].(map[string]any)
	if !ok {
		return nil, Invalid("%s must be a JSON object", key)
	}
	return o, nil
}

func schemaVersionOne(m map[string]any) error {
	v, err := posIntField(m, "schema_version")
	if err != nil {
		return err
	}
	if v != SchemaVersion {
		return Invalid("schema_version must be 1")
	}
	return nil
}

func parseObservedRuntime(m map[string]any) (ObservedRuntime, error) {
	o, err := objectField(m, "observed_runtime")
	if err != nil {
		return ObservedRuntime{}, err
	}
	err = exactKeys(o, "observed_runtime", "version", "source_commit")
	if err != nil {
		return ObservedRuntime{}, err
	}
	ver, err := semverField(o, "version")
	if err != nil {
		return ObservedRuntime{}, err
	}
	sha, err := sha40Field(o, "source_commit")
	if err != nil {
		return ObservedRuntime{}, err
	}
	return ObservedRuntime{Version: ver, SourceCommit: sha}, nil
}

func canonicalDigest(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// ParseSubmitRequest strictly validates POST /runner-private-admissions body.
func ParseSubmitRequest(body []byte) (Subject, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return Subject{}, "", err
	}
	err = exactKeys(m, "admission",
		"schema_version", "contract_card_id", "owner_card_id", "extension_id",
		"controller_ref", "release", "source_review", "provenance", "baseline",
		"install_authorization_comment_id",
	)
	if err != nil {
		return Subject{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return Subject{}, "", err
	}
	contractCardID, err := uuidField(m, "contract_card_id")
	if err != nil {
		return Subject{}, "", err
	}
	ownerCardID, err := uuidField(m, "owner_card_id")
	if err != nil {
		return Subject{}, "", err
	}
	extID, err := boundedStr(m, "extension_id", 64)
	if err != nil {
		return Subject{}, "", err
	}
	if extID != domain.RunnerExtensionID {
		return Subject{}, "", Invalid("extension_id must be %q", domain.RunnerExtensionID)
	}
	controllerRef, err := boundedStr(m, "controller_ref", 128)
	if err != nil {
		return Subject{}, "", err
	}
	installAuthID, err := uuidField(m, "install_authorization_comment_id")
	if err != nil {
		return Subject{}, "", err
	}

	relObj, err := objectField(m, "release")
	if err != nil {
		return Subject{}, "", err
	}
	err = exactKeys(relObj, "release", "version", "source_commit", "project_path", "mr_iid", "merged_commit")
	if err != nil {
		return Subject{}, "", err
	}
	relVer, err := semverField(relObj, "version")
	if err != nil {
		return Subject{}, "", err
	}
	relSrc, err := sha40Field(relObj, "source_commit")
	if err != nil {
		return Subject{}, "", err
	}
	projPath, err := boundedStr(relObj, "project_path", 256)
	if err != nil || !projectPathRE.MatchString(projPath) || strings.Contains(projPath, "..") {
		return Subject{}, "", Invalid("release.project_path must be a valid group/project path")
	}
	mrIID, err := posIntField(relObj, "mr_iid")
	if err != nil {
		return Subject{}, "", err
	}
	mergedCommit, err := sha40Field(relObj, "merged_commit")
	if err != nil {
		return Subject{}, "", err
	}

	srObj, err := objectField(m, "source_review")
	if err != nil {
		return Subject{}, "", err
	}
	err = exactKeys(srObj, "source_review", "comment_id", "head_sha", "scope")
	if err != nil {
		return Subject{}, "", err
	}
	srCommentID, err := uuidField(srObj, "comment_id")
	if err != nil {
		return Subject{}, "", err
	}
	srHead, err := sha40Field(srObj, "head_sha")
	if err != nil {
		return Subject{}, "", err
	}
	srScope, err := strField(srObj, "scope")
	if err != nil || srScope != SourceReviewScopeSource {
		return Subject{}, "", Invalid("source_review.scope must be %q", SourceReviewScopeSource)
	}

	provObj, err := objectField(m, "provenance")
	if err != nil {
		return Subject{}, "", err
	}
	err = exactKeys(provObj, "provenance", "kind", "archive_artifact_id", "archive_sha256", "public_catalog_artifact_id")
	if err != nil {
		return Subject{}, "", err
	}
	provKind, err := strField(provObj, "kind")
	if err != nil || provKind != ProvenanceKindSourceArchive {
		return Subject{}, "", Invalid("provenance.kind must be %q", ProvenanceKindSourceArchive)
	}
	archArtID, err := uuidField(provObj, "archive_artifact_id")
	if err != nil {
		return Subject{}, "", err
	}
	archSHA, err := sha256Field(provObj, "archive_sha256")
	if err != nil {
		return Subject{}, "", err
	}
	if provObj["public_catalog_artifact_id"] != nil {
		return Subject{}, "", Invalid("provenance.public_catalog_artifact_id must be null")
	}

	baseObj, err := objectField(m, "baseline")
	if err != nil {
		return Subject{}, "", err
	}
	err = exactKeys(baseObj, "baseline", "version", "source_commit")
	if err != nil {
		return Subject{}, "", err
	}
	baseVer, err := semverField(baseObj, "version")
	if err != nil {
		return Subject{}, "", err
	}
	baseSrc, err := sha40Field(baseObj, "source_commit")
	if err != nil {
		return Subject{}, "", err
	}

	subj := Subject{
		SchemaVersion:  SchemaVersion,
		ContractCardID: contractCardID,
		OwnerCardID:    ownerCardID,
		ExtensionID:    extID,
		ControllerRef:  controllerRef,
		Release: ReleaseRef{
			Version:      relVer,
			SourceCommit: relSrc,
			ProjectPath:  projPath,
			MRIID:        mrIID,
			MergedCommit: mergedCommit,
		},
		SourceReview: SourceReviewRef{
			CommentID: srCommentID,
			HeadSHA:   srHead,
			Scope:     srScope,
		},
		Provenance: ProvenanceRef{
			Kind:                    provKind,
			ArchiveArtifactID:       archArtID,
			ArchiveSHA256:           archSHA,
			PublicCatalogArtifactID: nil,
		},
		Baseline: BaselineRef{
			Version:      baseVer,
			SourceCommit: baseSrc,
		},
		InstallAuthorizationCommentID: installAuthID,
	}
	if subj.SourceReview.HeadSHA != subj.Release.SourceCommit {
		return Subject{}, "", PinMismatch("source_review.head_sha does not match release.source_commit")
	}
	digest, err := canonicalDigest(subj)
	if err != nil {
		return Subject{}, "", err
	}
	return subj, digest, nil
}

// ParseRevokeRequest strictly validates POST /{id}/revoke body.
func ParseRevokeRequest(body []byte) (RevokeRequest, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return RevokeRequest{}, "", err
	}
	err = exactKeys(m, "revoke", "schema_version", "expected_admission_revision", "reason")
	if err != nil {
		return RevokeRequest{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return RevokeRequest{}, "", err
	}
	rev, err := posIntField(m, "expected_admission_revision")
	if err != nil {
		return RevokeRequest{}, "", err
	}
	reason, err := boundedStr(m, "reason", 512)
	if err != nil {
		return RevokeRequest{}, "", err
	}
	req := RevokeRequest{
		SchemaVersion:             SchemaVersion,
		ExpectedAdmissionRevision: rev,
		Reason:                    reason,
	}
	digest, err := canonicalDigest(req)
	if err != nil {
		return RevokeRequest{}, "", err
	}
	return req, digest, nil
}

// ParsePreflightRequest strictly validates POST /{id}/preflight body.
func ParsePreflightRequest(body []byte) (PreflightRequest, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return PreflightRequest{}, "", err
	}
	err = exactKeys(m, "preflight",
		"schema_version", "expected_admission_sha256", "expected_admission_revision",
		"expected_metadata_revision", "observed_runtime", "rollback_anchor_sha256",
	)
	if err != nil {
		return PreflightRequest{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return PreflightRequest{}, "", err
	}
	admSHA, err := sha256Field(m, "expected_admission_sha256")
	if err != nil {
		return PreflightRequest{}, "", err
	}
	admRev, err := posIntField(m, "expected_admission_revision")
	if err != nil {
		return PreflightRequest{}, "", err
	}
	metaRev, err := posIntField(m, "expected_metadata_revision")
	if err != nil {
		return PreflightRequest{}, "", err
	}
	obs, err := parseObservedRuntime(m)
	if err != nil {
		return PreflightRequest{}, "", err
	}
	anchor, err := sha256Field(m, "rollback_anchor_sha256")
	if err != nil {
		return PreflightRequest{}, "", err
	}
	if anchor == zeroSHA256 {
		return PreflightRequest{}, "", RollbackAnchorMissing("rollback_anchor_sha256 must be a verified non-zero digest")
	}
	req := PreflightRequest{
		SchemaVersion:             SchemaVersion,
		ExpectedAdmissionSHA256:   admSHA,
		ExpectedAdmissionRevision: admRev,
		ExpectedMetadataRevision:  metaRev,
		ObservedRuntime:           obs,
		RollbackAnchorSHA256:      anchor,
	}
	digest, err := canonicalDigest(req)
	if err != nil {
		return PreflightRequest{}, "", err
	}
	return req, digest, nil
}

// ParseBeginRequest strictly validates POST /{id}/operations body.
func ParseBeginRequest(body []byte) (BeginRequest, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return BeginRequest{}, "", err
	}
	err = exactKeys(m, "begin",
		"schema_version", "expected_admission_sha256", "expected_admission_revision",
		"expected_metadata_revision", "observed_runtime", "rollback_anchor_sha256",
		"preflight_receipt_id",
	)
	if err != nil {
		return BeginRequest{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return BeginRequest{}, "", err
	}
	admSHA, err := sha256Field(m, "expected_admission_sha256")
	if err != nil {
		return BeginRequest{}, "", err
	}
	admRev, err := posIntField(m, "expected_admission_revision")
	if err != nil {
		return BeginRequest{}, "", err
	}
	metaRev, err := posIntField(m, "expected_metadata_revision")
	if err != nil {
		return BeginRequest{}, "", err
	}
	obs, err := parseObservedRuntime(m)
	if err != nil {
		return BeginRequest{}, "", err
	}
	anchor, err := sha256Field(m, "rollback_anchor_sha256")
	if err != nil {
		return BeginRequest{}, "", err
	}
	if anchor == zeroSHA256 {
		return BeginRequest{}, "", RollbackAnchorMissing("rollback_anchor_sha256 must be a verified non-zero digest")
	}
	preflightID, err := uuidField(m, "preflight_receipt_id")
	if err != nil {
		return BeginRequest{}, "", err
	}
	req := BeginRequest{
		SchemaVersion:             SchemaVersion,
		ExpectedAdmissionSHA256:   admSHA,
		ExpectedAdmissionRevision: admRev,
		ExpectedMetadataRevision:  metaRev,
		ObservedRuntime:           obs,
		RollbackAnchorSHA256:      anchor,
		PreflightReceiptID:        preflightID,
	}
	digest, err := canonicalDigest(req)
	if err != nil {
		return BeginRequest{}, "", err
	}
	return req, digest, nil
}

// ParseReconcileRequest strictly validates POST /{id}/operations/{op}/reconcile body.
func ParseReconcileRequest(body []byte) (ReconcileRequest, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	err = exactKeys(m, "reconcile",
		"schema_version", "expected_admission_sha256", "expected_admission_revision",
		"expected_metadata_revision", "observed_runtime", "installer_receipt_artifact_id",
	)
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	admSHA, err := sha256Field(m, "expected_admission_sha256")
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	admRev, err := posIntField(m, "expected_admission_revision")
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	metaRev, err := posIntField(m, "expected_metadata_revision")
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	obs, err := parseObservedRuntime(m)
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	receiptArtID, err := uuidField(m, "installer_receipt_artifact_id")
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	req := ReconcileRequest{
		SchemaVersion:              SchemaVersion,
		ExpectedAdmissionSHA256:    admSHA,
		ExpectedAdmissionRevision:  admRev,
		ExpectedMetadataRevision:   metaRev,
		ObservedRuntime:            obs,
		InstallerReceiptArtifactID: receiptArtID,
	}
	digest, err := canonicalDigest(req)
	if err != nil {
		return ReconcileRequest{}, "", err
	}
	return req, digest, nil
}

// ParseRollbackRequest strictly validates POST /{id}/operations/{op}/rollback body.
func ParseRollbackRequest(body []byte) (RollbackRequest, string, error) {
	m, err := parseObject(body)
	if err != nil {
		return RollbackRequest{}, "", err
	}
	err = exactKeys(m, "rollback",
		"schema_version", "expected_admission_sha256", "expected_metadata_revision",
		"observed_runtime", "rollback_receipt_artifact_id",
	)
	if err != nil {
		return RollbackRequest{}, "", err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return RollbackRequest{}, "", err
	}
	admSHA, err := sha256Field(m, "expected_admission_sha256")
	if err != nil {
		return RollbackRequest{}, "", err
	}
	metaRev, err := posIntField(m, "expected_metadata_revision")
	if err != nil {
		return RollbackRequest{}, "", err
	}
	obs, err := parseObservedRuntime(m)
	if err != nil {
		return RollbackRequest{}, "", err
	}
	receiptArtID, err := uuidField(m, "rollback_receipt_artifact_id")
	if err != nil {
		return RollbackRequest{}, "", err
	}
	req := RollbackRequest{
		SchemaVersion:             SchemaVersion,
		ExpectedAdmissionSHA256:   admSHA,
		ExpectedMetadataRevision:  metaRev,
		ObservedRuntime:           obs,
		RollbackReceiptArtifactID: receiptArtID,
	}
	digest, err := canonicalDigest(req)
	if err != nil {
		return RollbackRequest{}, "", err
	}
	return req, digest, nil
}

// ParseInstallerReceipt strictly validates the frozen installer/rollback
// artifact receipt JSON envelope v1 (Mesh Doc 0111f020).
func ParseInstallerReceipt(body []byte) (InstallerReceiptEnvelope, error) {
	m, err := parseObject(body)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	err = exactKeys(m, "installer_receipt",
		"schema_version", "receipt_kind", "owner_card_id", "admission_id",
		"admission_sha256", "operation_id", "source_commit", "archive_sha256",
		"rollback_anchor_sha256", "observed_runtime", "runtime_evidence", "checked_at",
	)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	err = schemaVersionOne(m)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	kind, err := strField(m, "receipt_kind")
	if err != nil || (kind != ReceiptKindInstall && kind != ReceiptKindRollback) {
		return InstallerReceiptEnvelope{}, Invalid("receipt_kind must be %q or %q", ReceiptKindInstall, ReceiptKindRollback)
	}
	ownerCardID, err := uuidField(m, "owner_card_id")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	admissionID, err := uuidField(m, "admission_id")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	admissionSHA, err := sha256Field(m, "admission_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	operationID, err := uuidField(m, "operation_id")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	sourceCommit, err := sha40Field(m, "source_commit")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	archiveSHA, err := sha256Field(m, "archive_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	rollbackAnchor, err := sha256Field(m, "rollback_anchor_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	obs, err := parseObservedRuntime(m)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}

	evObj, err := objectField(m, "runtime_evidence")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	err = exactKeys(evObj, "runtime_evidence",
		"pid", "receipt_pid", "tree_sha256", "config_sha256", "config_raw_sha256",
		"plist_sha256", "receipt_version", "receipt_config_sha256",
		"receipt_age_seconds", "activated_release", "healthz",
	)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	pid, err := posIntField(evObj, "pid")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	receiptPID, err := posIntField(evObj, "receipt_pid")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	treeSHA, err := sha256Field(evObj, "tree_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	configSHA, err := sha256Field(evObj, "config_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	configRawSHA, err := sha256Field(evObj, "config_raw_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	plistSHA, err := sha256Field(evObj, "plist_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	receiptVer, err := boundedStr(evObj, "receipt_version", 64)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	receiptConfigSHA, err := sha256Field(evObj, "receipt_config_sha256")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	ageSeconds, err := finiteNumberField(evObj, "receipt_age_seconds")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	activatedRelease, err := validateActivatedReleasePath(evObj)
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}

	hzObj, err := objectField(evObj, "healthz")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	err = exactKeys(hzObj, "healthz", "status", "installed")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	hzStatus, err := strField(hzObj, "status")
	if err != nil || hzStatus != "ok" {
		return InstallerReceiptEnvelope{}, Invalid("runtime_evidence.healthz.status must be \"ok\"")
	}
	hzInstalled, err := boolField(hzObj, "installed")
	if err != nil || !hzInstalled {
		return InstallerReceiptEnvelope{}, Invalid("runtime_evidence.healthz.installed must be true")
	}

	checkedAtStr, err := strField(m, "checked_at")
	if err != nil {
		return InstallerReceiptEnvelope{}, err
	}
	if !strings.HasSuffix(checkedAtStr, "Z") {
		return InstallerReceiptEnvelope{}, Invalid("checked_at must be UTC RFC3339 ending with Z")
	}
	checkedAt, err := time.Parse(time.RFC3339Nano, checkedAtStr)
	if err != nil {
		return InstallerReceiptEnvelope{}, Invalid("checked_at must be valid RFC3339 UTC timestamp")
	}

	return InstallerReceiptEnvelope{
		SchemaVersion:        SchemaVersion,
		ReceiptKind:          kind,
		OwnerCardID:          ownerCardID,
		AdmissionID:          admissionID,
		AdmissionSHA256:      admissionSHA,
		OperationID:          operationID,
		SourceCommit:         sourceCommit,
		ArchiveSHA256:        archiveSHA,
		RollbackAnchorSHA256: rollbackAnchor,
		ObservedRuntime:      obs,
		RuntimeEvidence: RuntimeEvidence{
			PID:                 pid,
			ReceiptPID:          receiptPID,
			TreeSHA256:          treeSHA,
			ConfigSHA256:        configSHA,
			ConfigRawSHA256:     configRawSHA,
			PlistSHA256:         plistSHA,
			ReceiptVersion:      receiptVer,
			ReceiptConfigSHA256: receiptConfigSHA,
			ReceiptAgeSeconds:   ageSeconds,
			ActivatedRelease:    activatedRelease,
			Healthz: HealthzEvidence{
				Status:    hzStatus,
				Installed: hzInstalled,
			},
		},
		CheckedAt: checkedAt.UTC(),
	}, nil
}

// validateActivatedReleasePath checks that activated_release is a normalized,
// absolute POSIX path without NUL, control chars, or dot/dot-dot segments.
// The server never opens this path on the local filesystem or as a URL.
func validateActivatedReleasePath(evObj map[string]any) (string, error) {
	s, err := strField(evObj, "activated_release")
	if err != nil {
		return "", err
	}
	if len(s) < 2 || len(s) > 1024 || !utf8.ValidString(s) || !strings.HasPrefix(s, "/") {
		return "", Invalid("runtime_evidence.activated_release must be a normalized absolute path")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", Invalid("runtime_evidence.activated_release contains control characters")
		}
	}
	if strings.Contains(s, "//") || strings.HasSuffix(s, "/") {
		return "", Invalid("runtime_evidence.activated_release must be normalized")
	}
	for _, seg := range strings.Split(s[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", Invalid("runtime_evidence.activated_release must not contain dot segments")
		}
	}
	if path.Clean(s) != s {
		return "", Invalid("runtime_evidence.activated_release must be normalized")
	}
	return s, nil
}
