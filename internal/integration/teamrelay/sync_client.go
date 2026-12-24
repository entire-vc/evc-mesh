package teamrelay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/entire-vc/evc-mesh/internal/netutil"
)

// Sync-protocol client (GET/POST /v1/shares/...), NOT the web-publish family
// (/v1/web/shares/...). The 2026-08-20 decision excludes web-publish from
// the Docs↔Team-Relay reintegration entirely — it never carries sha256, and
// this package's other file, content.go, exists to serve a different, older
// feature (the relay:// preview) that this file does not touch or replace.
//
// Every function here talks to shareID as a UUID (shares.id), never a slug —
// the sync protocol does not accept one. Settings.ShareID, not ShareSlug.

// Sentinel errors, distinguishable by the caller via errors.Is without
// string-matching a log line. Before this, a rejected key and an unrelated 502
// both surfaced as one opaque error, and diagnosing which had happened cost a
// live investigation that the client itself could have
// answered in its own log line — see classifySyncError.
var (
	// ErrKeyRejected means the request carried no X-Agent-Key, or a value the
	// relay does not recognize (401 — missing header or unknown key hash).
	ErrKeyRejected = errors.New("teamrelay: agent key rejected")
	// ErrForeignShare means the key is real but is not valid for the share ID
	// requested (403 — measured live on this exact protocol).
	ErrForeignShare = errors.New("teamrelay: agent key not valid for this share")
	// ErrKeyExpired means the key was once valid for this share but its TTL has
	// passed (403, body detail "Agent key has expired" — verified against the
	// Team Relay source, the exact string two call sites in
	// apps/control-plane/app/api/routers/web.py and one in
	// apps/control-plane/app/services/share_service.py raise). Distinguished from
	// ErrForeignShare by body content, not status code alone: both are 403, and
	// collapsing them was the actual defect an internal ticket's AC4 was built to catch
	// and never wired up — a caller told only "forbidden" cannot tell "your key
	// died of old age, renew it" from "this key was never valid here", and the
	// spec's whole point is that the first case gets a warning BEFORE the tree
	// goes empty, not a generic refusal after.
	ErrKeyExpired = errors.New("teamrelay: agent key has expired")
	// ErrUnreachable means the request never got a response at all — DNS,
	// connection refused, timeout. Distinct from a rejected key: this is "we
	// could not ask", not "we asked and were told no".
	ErrUnreachable = errors.New("teamrelay: relay unreachable")
	// ErrNotFound means the relay responded 404: the share or the path inside
	// it does not exist. Ordinary — the caller answers "not found", not "broken".
	ErrNotFound = errors.New("teamrelay: not found")
)

// keyExpiredMessage is the exact string Team Relay's control-plane raises for
// an expired agent key — two call sites in
// apps/control-plane/app/api/routers/web.py and one in services/share_service.py,
// all `HTTPException(status_code=403, detail="Agent key has expired")`. Match
// on this exact text, not a substring or a status code alone: 403 is also
// what a foreign-share key gets (ErrForeignShare), and a caller told only
// "forbidden" cannot tell "renew your key" from "this key was never valid
// here" — the distinction an internal ticket's AC4 exists to surface.
const keyExpiredMessage = "Agent key has expired"

// relayErrorEnvelope is Team Relay's actual error response shape
// (middleware/errors.py:http_exception_handler) — NOT FastAPI's default bare
// {"detail": "..."}. Verified against the Team Relay source directly rather
// than assumed: guessing the default shape here would have silently made
// keyExpiredMessage unmatchable against the real wire format forever, since a
// JSON field that doesn't exist just unmarshals to the zero value with no
// error.
type relayErrorEnvelope struct {
	Error struct {
		Code      int    `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	} `json:"error"`
}

// classifySyncError maps a non-200 sync-protocol response to one of the
// sentinels above and logs the distinguishing detail. This is what was missing
// on every read call before: transport() (the upload path) already logged a
// rejected key at client.go:214, but nothing on the read side did, so a log
// search for "agent key rejected" during a real incident surfaced
// only the unrelated upload-path failure while the actual read-path failure —
// a different cause, an unrelated feature — left no trace at all.
func classifySyncError(op, shareID string, statusCode int, body []byte) error {
	switch statusCode {
	case http.StatusUnauthorized:
		slog.Warn("teamrelay sync request rejected: agent key missing or unrecognized", "op", op, "share_id", shareID, "status", http.StatusUnauthorized, "body", string(body))
		return ErrKeyRejected
	case http.StatusForbidden:
		var envelope relayErrorEnvelope
		if jsonErr := json.Unmarshal(body, &envelope); jsonErr == nil && envelope.Error.Message == keyExpiredMessage {
			slog.Warn("teamrelay sync request rejected: agent key expired", "op", op, "share_id", shareID, "status", http.StatusForbidden)
			return ErrKeyExpired
		}
		slog.Warn("teamrelay sync request rejected: agent key not valid for share", "op", op, "share_id", shareID, "status", http.StatusForbidden, "body", string(body))
		return ErrForeignShare
	case http.StatusNotFound:
		return ErrNotFound
	default:
		slog.Error("teamrelay sync request unexpected status", "op", op, "share_id", shareID, "status", statusCode, "body", string(body))
		return fmt.Errorf("teamrelay: %s: unexpected status %d", op, statusCode)
	}
}

// SyncIndexEntry is one row of GET /v1/shares/{id}/files-index.
//
// Only the fields this client actually reads are declared. Go ignores unknown
// JSON fields by construction (grep confirms zero uses of DisallowUnknownFields
// anywhere in this repo) — what breaks a client is a TYPE change on a field it
// DID declare, silently or not. Declaring size/mime/source "for future use"
// would turn a harmless upstream addition into our outage; adding a field here
// is a decision to accept that risk for it, made when something actually needs
// it.
//
// files-index does not list every file in a share. It only carries rows where
// source == "sync-artifact" AND sha256 is non-empty — an attachment pushed by
// user-upload has neither, and is invisible here even though it can still be
// fetched (see RequestFileToken). "Not in this list" therefore never means
// "does not exist"; it means "not a synced document". Do not build an
// existence check on this list's contents.
type SyncIndexEntry struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
	Type      string `json:"type"`
}

// SyncFilesIndex calls GET /v1/shares/{shareID}/files-index and returns the
// share's sync-artifact rows. shareID is the share UUID (shares.id), not a
// slug.
func SyncFilesIndex(ctx context.Context, relayURL, shareID, agentKey string) ([]SyncIndexEntry, error) {
	baseURL, err := validateRelayBaseURL(relayURL)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/v1/shares/%s/files-index", baseURL, url.PathEscape(shareID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("teamrelay: build files-index request: %w", err)
	}
	req.Header.Set("X-Agent-Key", agentKey)

	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))

	if resp.StatusCode != http.StatusOK {
		return nil, classifySyncError("files-index", shareID, resp.StatusCode, body)
	}

	var entries []SyncIndexEntry
	if jsonErr := json.Unmarshal(body, &entries); jsonErr != nil {
		return nil, fmt.Errorf("teamrelay: parse files-index response: %w", jsonErr)
	}
	if entries == nil {
		entries = []SyncIndexEntry{}
	}
	return entries, nil
}

// SyncDocument is a document body read via the sync protocol, carrying the two
// fields R1's schema exists to hold: SHA256 (source_sha256) and UpdatedAt (the
// caller stamps synced_at from it at write time).
type SyncDocument struct {
	Content   []byte
	SHA256    string
	UpdatedAt string
}

// SyncDownload calls GET /v1/shares/{shareID}/download?path= and returns the
// body together with the sha256 and updated-at Team Relay attaches to it.
//
// The hash comes from the ETag response header (quoted, per HTTP convention —
// stripped here), not a second files-index call: the relay computes it from
// the same raw bytes either way (control-plane hashes the request body it
// wrote, not a normalized or re-encoded form of it), so a caller that already
// has the body from this one call never needs files-index just to learn its
// hash.
func SyncDownload(ctx context.Context, relayURL, shareID, path, agentKey string) (*SyncDocument, error) {
	baseURL, err := validateRelayBaseURL(relayURL)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/v1/shares/%s/download?path=%s",
		baseURL, url.PathEscape(shareID), url.QueryEscape(path))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("teamrelay: build download request: %w", err)
	}
	req.Header.Set("X-Agent-Key", agentKey)

	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))

	if resp.StatusCode != http.StatusOK {
		return nil, classifySyncError("download", shareID, resp.StatusCode, body)
	}

	return &SyncDocument{
		Content:   body,
		SHA256:    downloadSHA256(resp.Header.Get("ETag"), body),
		UpdatedAt: resp.Header.Get("X-Updated-At"),
	}, nil
}

// maxSHA256Len is the width of the source_sha256 columns (varchar(64)): a hex
// SHA-256, nothing longer fits.
const maxSHA256Len = 64

// downloadSHA256 reads the content hash from the download's ETag. A proxy in
// front of the relay may weaken the validator (W/"<hash>") or decorate it;
// that must not reach a varchar(64) column and abort the whole mount sync. The
// weak prefix and the quotes are not part of the hash; if what is left still
// does not fit, the hash is computed from the body — the relay hashes the
// same raw bytes, so the two agree. The body is already capped at
// maxDocumentBytes, and the hash is what change detection compares against the
// stored content, so for a capped body it describes exactly the bytes kept.
func downloadSHA256(etag string, body []byte) string {
	h := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	h = strings.Trim(h, `"`)
	if len(h) > maxSHA256Len {
		sum := sha256.Sum256(body)
		return hex.EncodeToString(sum[:])
	}
	return h
}

// fileTokenRequest is the body of POST /v1/shares/{id}/file-token.
//
// SHA256 and ContentLength are required by the request schema but NOT
// verified server-side on read: _decode_file_token (shares.py:297-327) checks
// only scope, share_id and path. Measured live, not assumed —
// this is why RequestFileToken accepts them as optional hints rather than
// mandatory arguments a caller has to somehow produce for an attachment it has
// never downloaded before.
type fileTokenRequest struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	ContentType   string `json:"content_type"`
	ContentLength int64  `json:"content_length"`
}

type fileTokenResponse struct {
	Token   string `json:"token"`
	BaseURL string `json:"base_url"`
}

// unverifiedPlaceholderSHA256 fills FileTokenRequest.SHA256 when the caller
// has no real hash for the attachment — the ordinary case for anything
// resolved through an embed link, since attachments never appear in
// files-index (see SyncIndexEntry) and so their hash is never known to us
// ahead of the request. Verified safe live, not assumed: see the doc comment
// on fileTokenRequest.
const unverifiedPlaceholderSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"

// syncWriteContentType is what a Mesh document is: markdown. The relay keys
// its storage layout off this (text/* is content-addressed and dedup'd for the
// plugin; anything else is treated as a binary asset and filed by path), so
// sending octet-stream here would file our documents where attachments live.
const syncWriteContentType = "text/markdown"

// RequestFileToken exchanges scoped access for one attachment path via
// POST /v1/shares/{shareID}/file-token (shares.py:671-726). sha256Hint and
// contentLength may be left as "" / 0 when unknown — see fileTokenRequest's
// doc comment for why that is safe on this endpoint specifically, and only
// this one.
//
// path travels in the JSON request body, never through net/url.Parse or
// url.PathUnescape — deliberately. Team Relay's OWN embed-image path (a
// browser requesting `<img src="/{slug}/_assets/{target}">`) truncates a
// target containing '#' at the fragment boundary before the request is even
// sent, and silently drops anything from '?' onward as a query string the
// router never forwards (verified live against a real browser, task
// an internal ticket) — neither happens here, because this call is server-to-server
// JSON, not a URL a browser parses. A malformed '%' escape (not followed by
// two hex bytes — legal in a filename nobody meant as a URI) would also make
// net/url.Parse/PathUnescape hard-fail where the browser's own request
// pipeline tolerates it fine. So: '#', '?' and an unescaped/malformed '%' all
// reach the relay in path exactly as parsed from the `![[...]]` token,
// matching what a byte-for-byte-identical attachment name would need — this
// is a deliberate, one-directional divergence from what Team Relay's browser
// clients can address, not an oversight.
//
// The returned baseURL is the server's own already-encoded URL
// (base_url = f"{base}/shares/{share_id}/files/{quote(path, safe='/')}",
// shares.py:725) — pass it to FetchAttachment verbatim. Do not re-derive it
// from path with url.PathEscape or url.QueryEscape: Python's
// quote(path, safe='/') does not match either one exactly (both encode
// differently for at least some of !'()* and space), and reconstructing it
// would silently diverge for the inputs where it matters.
func RequestFileToken(ctx context.Context, relayURL, shareID, path, agentKey, sha256Hint string, contentLength int64) (token, baseURL string, err error) {
	cleanRelayURL, err := validateRelayBaseURL(relayURL)
	if err != nil {
		return "", "", err
	}
	if sha256Hint == "" {
		sha256Hint = unverifiedPlaceholderSHA256
	}

	reqBody, err := json.Marshal(fileTokenRequest{
		Path:          path,
		SHA256:        sha256Hint,
		ContentType:   "application/octet-stream",
		ContentLength: contentLength,
	})
	if err != nil {
		return "", "", fmt.Errorf("teamrelay: encode file-token request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v1/shares/%s/file-token", cleanRelayURL, url.PathEscape(shareID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(reqBody)))
	if err != nil {
		return "", "", fmt.Errorf("teamrelay: build file-token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Key", agentKey)

	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))

	if resp.StatusCode != http.StatusOK {
		return "", "", classifySyncError("file-token", shareID, resp.StatusCode, body)
	}

	var parsed fileTokenResponse
	if jsonErr := json.Unmarshal(body, &parsed); jsonErr != nil {
		return "", "", fmt.Errorf("teamrelay: parse file-token response: %w", jsonErr)
	}
	if parsed.Token == "" || parsed.BaseURL == "" {
		return "", "", fmt.Errorf("teamrelay: file-token response missing token or base_url")
	}
	return parsed.Token, parsed.BaseURL, nil
}

// FetchAttachment reads an attachment's bytes given the token and baseURL
// RequestFileToken returned. Two hops: baseURL/download-url (Bearer file
// token) resolves a short-lived presigned MinIO URL, and that URL is then
// fetched with no relay credential on it at all — a presigned URL is its own
// credential, and attaching X-Agent-Key to it would be sending our key to
// whatever host it happens to point at.
func FetchAttachment(ctx context.Context, baseURL, fileToken string) ([]byte, error) {
	cleanBase, err := validateHTTPBaseURL(baseURL, "teamrelay: attachment base_url not configured", "teamrelay: invalid base_url")
	if err != nil {
		return nil, err
	}
	endpoint := cleanBase + "/download-url"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("teamrelay: build download-url request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+fileToken)

	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, classifySyncError("download-url", "", resp.StatusCode, body)
	}

	var parsed struct {
		DownloadURL string `json:"downloadUrl"`
	}
	if jsonErr := json.Unmarshal(body, &parsed); jsonErr != nil {
		return nil, fmt.Errorf("teamrelay: parse download-url response: %w", jsonErr)
	}
	if parsed.DownloadURL == "" {
		return nil, fmt.Errorf("teamrelay: download-url response missing downloadUrl")
	}
	if _, verr := netutil.ValidateHTTPURL(parsed.DownloadURL); verr != nil {
		return nil, fmt.Errorf("teamrelay: invalid downloadUrl: %w", verr)
	}

	presignedReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.DownloadURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("teamrelay: build presigned request: %w", err)
	}
	presignedResp, err := relayHTTPClient.Do(presignedReq)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer func() { _ = presignedResp.Body.Close() }()

	if presignedResp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if presignedResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("teamrelay: attachment fetch: unexpected status %d", presignedResp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(presignedResp.Body, maxDocumentBytes))
}

// ErrSyncConflict means the original changed in Team Relay since we read it:
// the If-Match sha256 no longer matches what the relay holds (412). Nothing
// was written — the relay compares and swaps inside one row lock, so a refused
// write touches neither its index nor its object store.
//
// This is the sentinel the whole of R8 exists to produce. It must never be
// swallowed into a generic error: a caller that cannot tell "the original
// moved under you" from "the relay is down" has no way to do the one correct
// thing, which is to re-read and rebuild the edit on top of the new original.
var ErrSyncConflict = errors.New("teamrelay: original changed since it was read")

// ErrSyncPreconditionMissing means the relay answered 428: the request carried
// no If-Match/If-None-Match, or carried the wildcard `If-Match: *`.
//
// Deliberately NOT retryable, and deliberately distinct from ErrSyncConflict.
// A 428 is not a race we lost — it is this client having sent an unconditional
// write, i.e. a bug in us. Retrying reproduces it forever. The relay refuses
// the wildcard for the same reason we refuse to send it: `If-Match: *` asserts
// only that *some* version exists, which is a blind overwrite wearing the
// syntax of a conditional one.
var ErrSyncPreconditionMissing = errors.New("teamrelay: conditional-write precondition missing or wildcard")

// SyncWriteResult is the relay's answer to an accepted sync-write: the state
// the document now has on their side. SHA256 is the hash OF WHAT WE JUST
// WROTE, and it is what the caller must store as the new base version — the
// next conditional write sends it back as If-Match.
type SyncWriteResult struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
}

// SyncWrite calls PUT /v1/shares/{shareID}/sync-write?path= — the ONLY write
// path in this integration, and a conditional one by construction.
//
// ifMatchSHA256 is the hash of the version this write replaces, i.e. the
// source_sha256 the copy was last synced at. It is REQUIRED and it is never a
// wildcard: passing the empty string is refused here, locally, before any
// request is made. That local refusal is not belt-and-braces for the relay's
// 428 — it is what stops a future caller from discovering that an empty hash
// happens to produce a wildcard-shaped header.
//
// Creating a path that does not exist yet is a different operation with a
// different precondition (If-None-Match: *) and is not offered here: R8 writes
// back edits to documents it has already read. A "create" that silently
// happened because the read half was skipped is the same blind write by
// another name.
//
// The relay requires the `write` scope on the agent key; keys minted as
// read-only get 403 (ErrForeignShare's sibling — classifySyncError maps it).
func SyncWrite(ctx context.Context, relayURL, shareID, path, agentKey, ifMatchSHA256 string, body []byte) (*SyncWriteResult, error) {
	baseURL, err := validateRelayBaseURL(relayURL)
	if err != nil {
		return nil, err
	}
	if ifMatchSHA256 == "" {
		// Refused here rather than sent: an empty If-Match is exactly the blind
		// overwrite this whole unit exists to make impossible, and the caller
		// that produced it has a bug we want named at its origin.
		return nil, fmt.Errorf("%w: sync-write requires the sha256 of the version being replaced", ErrSyncPreconditionMissing)
	}

	endpoint := fmt.Sprintf("%s/v1/shares/%s/sync-write?path=%s",
		baseURL, url.PathEscape(shareID), url.QueryEscape(path))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("teamrelay: build sync-write request: %w", err)
	}
	req.Header.Set("X-Agent-Key", agentKey)
	req.Header.Set("Content-Type", syncWriteContentType)
	// Quoted per HTTP convention — the relay strips the quotes and lowercases
	// before comparing, the same shape SyncDownload's ETag arrives in.
	req.Header.Set("If-Match", `"`+ifMatchSHA256+`"`)
	req.ContentLength = int64(len(body))

	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))

	switch resp.StatusCode {
	case http.StatusOK:
		// fall through to parse
	case http.StatusPreconditionFailed:
		slog.Warn("teamrelay sync-write refused: original changed since read", "share_id", shareID, "path", path, "if_match_sha256", ifMatchSHA256)
		return nil, ErrSyncConflict
	case http.StatusPreconditionRequired:
		slog.Warn("teamrelay sync-write refused: precondition missing or wildcard", "share_id", shareID, "path", path, "body", string(respBody))
		return nil, ErrSyncPreconditionMissing
	default:
		return nil, classifySyncError("sync-write", shareID, resp.StatusCode, respBody)
	}

	var result SyncWriteResult
	if jsonErr := json.Unmarshal(respBody, &result); jsonErr != nil {
		return nil, fmt.Errorf("teamrelay: parse sync-write response: %w", jsonErr)
	}
	if result.SHA256 == "" {
		// The new base version is the entire point of the response. Without it
		// the next write has no If-Match to send, and a caller that stored an
		// empty hash would be refused locally forever (see the guard above).
		// Better to fail the write here, while the caller still knows its edit
		// did land, than to return a result that poisons the next one.
		return nil, fmt.Errorf("teamrelay: sync-write returned no sha256 for %s", path)
	}
	return &result, nil
}
