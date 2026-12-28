package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/mdoc"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// documentContentType is what the body is stored and served as.
const documentContentType = "text/markdown"

// maxDocumentBodyBytes caps a single document body. The body is read into memory
// to be hashed into an object of known length, so it needs a ceiling that is not
// "whatever the client sent".
const maxDocumentBodyBytes = 5 << 20 // 5 MiB

// Default soft/hard body limits (overridable via WithDocumentBodyLimits, env
// DOC_BODY_SOFT_LIMIT_BYTES / DOC_BODY_HARD_LIMIT_BYTES). Past soft a write
// succeeds with a warning; past hard it is refused. Both hint at child
// documents via parent_id.
const (
	defaultDocBodySoftLimit = 30 << 10
	defaultDocBodyHardLimit = 120 << 10
)

// WithDocumentBodyLimits sets the soft and hard body size limits in bytes. A
// non-positive value keeps the default; hard is raised to soft if lower.
func WithDocumentBodyLimits(soft, hard int) DocumentServiceOption {
	return func(s *documentService) {
		if soft > 0 {
			s.softBodyLimit = soft
		}
		if hard > 0 {
			s.hardBodyLimit = hard
		}
		if s.hardBodyLimit < s.softBodyLimit {
			s.hardBodyLimit = s.softBodyLimit
		}
	}
}

const docSplitHint = "split sections into child documents (create_doc with parent_id) and keep this one as an index"

// binarySignaturePrefixes are magic-byte prefixes of formats a document body
// must never be — a document is stored and served as text/markdown, and
// anything else belongs in a task artifact, not here.
//
// This exists because task 3e6f8029-88e2-41b4-8dfc-e60a19ca78dc found 140
// documents whose "body" was a raw PNG's bytes: SyncMount/RefreshIfStale
// (teamrelay_mount_service.go) walk a Team Relay share's files-index and
// upload whatever bytes come back with no check that they are text at all —
// a share containing PNG screenshots got every one of them mounted as a
// document. Create and updateOnce below had the identical gap on the
// human-facing path. rejectBinaryBody is the one check both paths call.
var binarySignaturePrefixes = []struct {
	name string
	sig  []byte
}{
	{"PNG", []byte("\x89PNG\r\n\x1a\n")},
	{"GIF", []byte("GIF8")}, // covers both GIF87a and GIF89a
	{"JPEG", []byte{0xFF, 0xD8, 0xFF}},
	{"PDF", []byte("%PDF")},
}

// rejectBinaryBody refuses a body that starts with a known binary-format
// signature. A prefix check, not a full format sniff — deliberately: these
// four signatures are not valid UTF-8 and are not a realistic way for a real
// markdown document to legitimately begin, so there is no false-positive
// case worth the cost of a heavier content-sniffing library here.
func rejectBinaryBody(body []byte) error {
	for _, sig := range binarySignaturePrefixes {
		if bytes.HasPrefix(body, sig.sig) {
			return apierror.ValidationError(map[string]string{
				"body": fmt.Sprintf("body looks like a binary %s file, not markdown — upload it as a task artifact instead", sig.name),
			})
		}
	}
	return nil
}

// binaryRawSignatures is binarySignaturePrefixes' counterpart for scanning the
// RAW (still-JSON-encoded) request body — same four formats, but PNG's entry
// is trimmed to its first 4 bytes instead of the full 8-byte signature.
//
// Why it has to be shorter here specifically: RFC 8259 requires a JSON string
// to escape control characters (U+0000-U+001F). PNG's signature is
// \x89PNG\r\n\x1a\n — the \r, \n, \x1a, \n tail are all control characters, so
// ANY JSON encoder (a real one, or a hand-rolled one that is otherwise
// careless about UTF-8 validity) is going to write that tail as \r\n\x1a\n,
// never as four raw bytes. A bytes.Contains for the full 8-byte signature
// against the raw payload would miss that, which is not a hypothetical —
// verified live in the fix for AC1 of task 3e6f8029-88e2-41b4-8dfc-e60a19ca78dc:
// a payload with the control-char tail escaped and only the leading \x89
// left raw parses successfully, decodes to a body starting with U+FFFD, and
// slipped past the very first version of this raw check because it searched
// for the full signature. \x89PNG has no such problem — 0x89 is not a control
// character, so nothing requires it to be escaped, and it is already
// sufficient on its own to identify a PNG. GIF/JPEG/PDF need no trimming:
// none of their signature bytes are control characters.
var binaryRawSignatures = []struct {
	name string
	sig  []byte
}{
	{"PNG", []byte("\x89PNG")},
	{"GIF", []byte("GIF8")},
	{"JPEG", []byte{0xFF, 0xD8, 0xFF}},
	{"PDF", []byte("%PDF")},
}

// RejectBinaryBodyRawFields is rejectBinaryBody's counterpart for the RAW
// HTTP request body, checked BEFORE JSON decoding rather than after.
//
// Why a second check is needed at all: rejectBinaryBody runs on input.Body,
// which for the human-facing create_doc/update_doc handlers is a Go string
// produced by encoding/json unmarshaling the request. None of these four
// signatures is valid UTF-8, and encoding/json's string unmarshal does not
// error on that — it silently replaces the offending bytes with the Unicode
// replacement character (U+FFFD) and returns success. By the time
// rejectBinaryBody runs, the PNG/JPEG magic bytes it is looking for have
// already been overwritten, so the check never fires for a real HTTP client —
// only for the internal Go callers (SyncMount, RefreshIfStale) that hand
// rejectBinaryBody real []byte directly, never through JSON. Verified live:
// a raw PNG-bodied POST to /projects/:id/documents returned 201, not 400.
//
// The fix is to check the bytes the client actually sent, before anything
// unmarshals them, against binaryRawSignatures (not binarySignaturePrefixes —
// see that var's doc for why PNG's entry differs).
//
// It scans only the named fields' own JSON string VALUES, not the whole raw
// envelope — an earlier version of this function did a bytes.Contains over
// the entire request body, and independent review caught the consequence
// live: GIF's and PDF's signatures are plain ASCII ("GIF8", "%PDF"), so a
// document that merely MENTIONS one of those strings as ordinary text (a
// runbook about file signatures, say) got rejected — and worse, the error
// always blamed "body" even when the actual match was in title. Decoding via
// json.RawMessage per named field, instead of scanning raw as one blob,
// fixes both: only the field that is actually going to become the stored
// body can trigger this, and the error names the field that matched. A
// malformed raw payload (Unmarshal itself fails) is not this function's
// concern — it returns nil and lets the handler's own c.Bind produce its
// normal "invalid request body" 400 right after, unchanged from before this
// function existed.
func RejectBinaryBodyRawFields(raw []byte, fieldNames ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	for _, field := range fieldNames {
		val, ok := fields[field]
		if !ok {
			continue
		}
		for _, sig := range binaryRawSignatures {
			if bytes.Contains(val, sig.sig) {
				return apierror.ValidationError(map[string]string{
					field: fmt.Sprintf("%s looks like a binary %s file, not markdown — upload it as a task artifact instead", field, sig.name),
				})
			}
		}
	}
	return nil
}

// DocumentStore is the slice of object storage a document body needs.
//
// It is deliberately narrower than StorageClient: a document body is rendered by
// the API, never handed to the browser as a presigned URL, so GetPresignedURL is
// not part of the contract and the service cannot grow a dependency on it by
// accident. *storage.S3Client satisfies both.
type DocumentStore interface {
	Upload(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error
	// Download fetches the markdown. Caller must close the returned ReadCloser.
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
}

type documentService struct {
	softBodyLimit int
	hardBodyLimit int

	documentRepo repository.DocumentRepository
	storage      DocumentStore
	projectRepo  repository.ProjectRepository

	// commentRepo is what makes a body write also move the comments anchored into
	// that body. It is a required dependency rather than an option, unlike watch
	// below, and the difference is deliberate: a deployment with notifications
	// unwired simply announces nothing, which is visible and harmless, whereas a
	// deployment with re-anchoring unwired serves offsets that point at whatever
	// text has since taken their place, and says orphaned:false while doing it.
	// An optional correctness pass is a defect with a configuration flag in front
	// of it.
	commentRepo repository.DocumentCommentRepository

	// watch is optional. Without it documents behave exactly as they did before
	// subscriptions existed: nothing is recorded, nothing is announced. It is a
	// dependency of the write paths rather than the other way round because a
	// document must remain editable on a deployment where notifications are not
	// wired up at all.
	watch DocumentWatchService

	// trRefresher is optional, the same way watch is: without it a Team Relay
	// copy is served exactly as it was last synced, forever — which for a
	// deployment with no Team Relay integration wired up never differs from
	// the alternative anyway, since no document there is ever SourceKind
	// team_relay in the first place.
	trRefresher TeamRelayRefresher

	// trWriter is the R8 write-back. Unwired (the default), an edit to a Team
	// Relay copy is REFUSED rather than kept locally — see updateOnce. That is
	// the conservative direction on purpose: a copy that silently diverges from
	// its original is a copy the refresher will later reconcile by discarding
	// the local text, i.e. by losing the edit some time after the user was told
	// it was saved.
	trWriter TeamRelayWriter

	// indexer feeds the recall index over documents. Nil, or a
	// DOC_INDEX_WRITE-off indexer, makes every hook a no-op.
	indexer  *DocumentIndexer
	quotaSvc QuotaService
}

// SetQuotaService wires optional quota enforcement into document creation.
func (s *documentService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// DocumentServiceOption configures optional collaborators.
type DocumentServiceOption func(*documentService)

// WithDocumentWatch wires the subscription service into the document write
// paths: the author is subscribed on create, every edit folds into a pending
// change-notice, and a delete tells the watchers before their rows go with it.
func WithDocumentWatch(w DocumentWatchService) DocumentServiceOption {
	return func(s *documentService) { s.watch = w }
}

// WithDocumentIndexer wires the recall index into the document write paths.
func WithDocumentIndexer(x *DocumentIndexer) DocumentServiceOption {
	return func(s *documentService) { s.indexer = x }
}

// WithTeamRelayRefresher wires the R3 freshness check into GetByIDInWorkspace —
// see the call site there for what it does and does not do on failure.
func WithTeamRelayRefresher(r TeamRelayRefresher) DocumentServiceOption {
	return func(s *documentService) { s.trRefresher = r }
}

// WithTeamRelayWriter wires the R8 write-back into Update — without it, edits
// to a Team Relay copy are refused.
func WithTeamRelayWriter(w TeamRelayWriter) DocumentServiceOption {
	return func(s *documentService) { s.trWriter = w }
}

// NewDocumentService returns a DocumentService backed by the given repositories
// and object storage. A nil store is allowed and every call that needs a body
// answers 503 — same arrangement as the artifact service, so a deployment
// without object storage still serves the rest of the API.
func NewDocumentService(
	documentRepo repository.DocumentRepository,
	store DocumentStore,
	projectRepo repository.ProjectRepository,
	commentRepo repository.DocumentCommentRepository,
	opts ...DocumentServiceOption,
) DocumentService {
	svc := &documentService{
		documentRepo: documentRepo,
		storage:      store,
		projectRepo:  projectRepo,
		commentRepo:  commentRepo,

		softBodyLimit: defaultDocBodySoftLimit,
		hardBodyLimit: defaultDocBodyHardLimit,
	}
	for _, opt := range opts {
		opt(svc)
	}
	return svc
}

// documentStorageKey is the object key for a document body:
//
//	documents/<projectID>/<documentID>.md
//
// Project-scoped so that a project's bodies can be listed, copied or dropped with
// one prefix, and keyed on the immutable document id rather than on the title or
// slug — both of which are editable, and a key that moves when a document is
// renamed would orphan the object it used to name. The .md suffix is there for
// anyone reading the bucket by hand.
//
// It does NOT repeat the file name the way the artifact key does
// (<taskID>/<artifactID>/<name>/<name>); that duplication is a quirk of the
// artifact path, not a convention to copy.
func documentStorageKey(projectID, documentID uuid.UUID) string {
	return fmt.Sprintf("documents/%s/%s.md", projectID, documentID)
}

// documentBodyVersionKey is the object key for one revision of a body:
// documents/<project>/<doc>/<token>.md. The token is random, not the version
// number: two writers that read the same version would otherwise compute the
// same key, and the loser's upload would overwrite the winner's body — the very
// race the versioned key exists to close. Nothing ever overwrites it, and the
// row's storage_key says which one is current.
func documentBodyVersionKey(projectID, documentID uuid.UUID) string {
	return fmt.Sprintf("documents/%s/%s/%s.md", projectID, documentID, uuid.New())
}

// hasLetterOrDigit reports whether a mdoc.Slugify result is actually useful as a
// slug rather than a degenerate leftover. Slugify trims leading/trailing hyphens
// but keeps underscores verbatim, so a title made only of punctuation/emoji with
// an underscore among it (e.g. "🎉 _ 🎉") slugifies to a non-empty "_" that still
// names nothing — checking for "" alone misses that case.
func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// Create stores the markdown body and records the document.
func (s *documentService) Create(ctx context.Context, input CreateDocumentInput) (*domain.Document, error) {
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return nil, apierror.ValidationError(map[string]string{
			"title": "title is required",
		})
	}
	if len(input.Body) > maxDocumentBodyBytes {
		return nil, apierror.ValidationError(map[string]string{
			"body": fmt.Sprintf("body must be at most %d bytes", maxDocumentBodyBytes),
		})
	}
	if lerr := s.checkBodyLimit("body", len(input.Body)); lerr != nil {
		return nil, lerr
	}
	if verr := rejectBinaryBody([]byte(input.Body)); verr != nil {
		return nil, verr
	}
	// A "/" in the slug used to be stripped by Slugify, gluing folder and name
	// together ("reports/x" became "reportsx") — a document filed nowhere the
	// caller meant, under a name nobody would look up. The tree is expressed by
	// parent_id, so refuse the slash and say how to get what was intended.
	if strings.Contains(input.Slug, "/") {
		return nil, apierror.ValidationError(map[string]string{
			"slug": fmt.Sprintf("slug must not contain \"/\": a document's place in the tree is set with parent_id (create or find the folder first); got %q", input.Slug),
		})
	}
	if s.storage == nil {
		return nil, apierror.ServiceUnavailable("storage backend not configured; set S3_ENDPOINT, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, S3_BUCKET")
	}

	project, err := s.projectRepo.GetByID(ctx, input.ProjectID)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, apierror.NotFound("Project")
	}

	id := uuid.New()

	if input.ParentID != nil {
		if perr := s.requireParentInProject(ctx, *input.ParentID, input.ProjectID); perr != nil {
			return nil, perr
		}
	}

	// mdoc.Slugify, not the ASCII-only slugify() below (that one is for API-key
	// prefixes) — a Russian title has no ASCII letters or digits at all, and the
	// ASCII rule dropped every one of them, leaving only the hyphens the spaces
	// turned into. Two differently-worded Russian titles in the same folder both
	// slugified to "-" or "--" and collided on the (project_id, parent_id, slug)
	// uniqueness constraint, so the second document was refused outright.
	slug := mdoc.Slugify(input.Slug)
	if !hasLetterOrDigit(slug) {
		slug = mdoc.Slugify(title)
	}
	if !hasLetterOrDigit(slug) {
		// A title with no letters or digits in ANY script — pure punctuation or
		// emoji — usually slugifies to "", but not always: mdoc.Slugify trims
		// leading/trailing hyphens yet keeps underscores, so a title with an
		// underscore among otherwise-dropped characters still comes out non-empty.
		// hasLetterOrDigit is why this checks for a letter/digit rather than "".
		// Falling back to the id keeps the row addressable instead of refusing
		// the document outright.
		slug = "doc-" + id.String()[:8]
	}

	if s.quotaSvc != nil {
		if preErr := s.quotaSvc.CheckDocQuotaPrecheck(ctx, project.WorkspaceID); preErr != nil {
			return nil, preErr
		}
	}

	storageKey := documentStorageKey(input.ProjectID, id)
	if err = s.storage.Upload(ctx, storageKey, strings.NewReader(input.Body), int64(len(input.Body)), documentContentType); err != nil {
		return nil, apierror.InternalError("failed to upload document body to storage")
	}

	now := timeNow()
	// The creator is also the last editor: writing the document IS its most recent
	// change, and updated_at already says so. Leaving the pair NULL until somebody
	// edits would make "never edited" and "predates the column" the same value, and
	// the read model has to be able to tell those apart — see the migration.
	createdBy, createdByType := input.CreatedBy, input.CreatedByType
	doc := &domain.Document{
		ID:         id,
		ProjectID:  input.ProjectID,
		ParentID:   input.ParentID,
		Slug:       slug,
		Title:      title,
		StorageKey: storageKey,
		Position:   input.Position,
		// The first revision. A document that came back as version 0 would be
		// refused by its own first conditional write.
		Version:       1,
		CreatedBy:     createdBy,
		CreatedByType: createdByType,
		UpdatedBy:     &createdBy,
		UpdatedByType: &createdByType,
		CreatedAt:     now,
		UpdatedAt:     now,
		Body:          input.Body,
	}

	if s.quotaSvc != nil {
		err = s.quotaSvc.WithCreateDocQuota(ctx, project.WorkspaceID, func(txCtx context.Context) error {
			return s.documentRepo.Create(txCtx, doc)
		})
	} else {
		err = s.documentRepo.Create(ctx, doc)
	}
	if err != nil {
		// Best-effort cleanup: the row is what makes the object reachable, so an
		// object with no row is unreferenced garbage.
		_ = s.storage.Delete(ctx, storageKey)
		return nil, err
	}

	s.indexBody(ctx, doc.ID, input.Body)
	s.indexer.IndexAsync(ctx, doc, input.Body)

	// You should not learn about your own page last. Auto-subscribing the author
	// is what makes the feature useful without anybody having to discover a
	// button; it is safe to make automatic only because unsubscribing leaves a
	// tombstone that the automatic path will not overwrite.
	if s.watch != nil {
		s.watch.AutoSubscribe(ctx, doc.ID, createdBy, string(createdByType), domain.WatchSourceAuthor)
	}

	doc.Warning = s.bodyWarning(len(input.Body))
	return doc, nil
}

// GetByIDInWorkspace returns the document with its markdown body, and only when
// it belongs to workspaceID.
//
// The body is always fetched: this is the single-document read, and a caller that
// wanted metadata alone would have used the list. A body that cannot be fetched
// is an error rather than an empty string — an editor that renders "" and then
// saves would overwrite the real document with nothing.
func (s *documentService) GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Document, error) {
	doc, err := s.documentRepo.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, apierror.NotFound("Document")
	}

	// A Team Relay copy gets one chance, right here on open, to check whether
	// its TTL has elapsed and — only then — whether its source has actually
	// moved. This is the sole call site: nothing on the tree-list path
	// (ListByProject) touches the relay, which is what keeps a Docs tree read
	// from repeating the walk-the-whole-share storm §3.6 warns about.
	//
	// A refresh failure (key rejected, relay unreachable, ...) is logged, not
	// returned: the copy already on hand is still a real, readable document,
	// and refusing to serve it because the source could not be re-checked
	// would make a transient relay hiccup take down every mounted page at
	// once. The next open tries again.
	versionBeforeRefresh := doc.Version
	bodyRewrittenByRefresh := false
	if s.trRefresher != nil && doc.SourceKind == domain.DocumentSourceTeamRelay {
		if refreshErr := s.trRefresher.RefreshIfStale(ctx, doc); refreshErr != nil {
			slog.Warn("documents: team relay refresh failed, serving last synced copy", "doc_id", doc.ID, "error", refreshErr)
		} else {
			// RefreshIfStale bumps the version only on the branch where it
			// actually rewrote the body — a same-hash refresh that merely
			// stamps synced_at leaves it untouched (see the bumpVersion
			// parameter on RefreshSyncedCopy). That bump is the only signal
			// available here that the anchors stored against this document
			// now describe a body that no longer exists.
			bodyRewrittenByRefresh = doc.Version != versionBeforeRefresh
		}
	}

	if s.storage == nil {
		return nil, apierror.ServiceUnavailable("storage backend not configured")
	}
	body, err := s.downloadBody(ctx, doc.StorageKey)
	if err != nil {
		return nil, err
	}
	doc.Body = body

	if bodyRewrittenByRefresh {
		// Same reason as the Update path below: the markdown every stored
		// comment offset addresses has just been replaced, only this time by
		// a source edit the comment's author never saw happen. Without this,
		// a mounted copy that changes upstream silently detaches every
		// comment on it the moment the freshness check catches up — R4.
		s.reanchorComments(ctx, doc.ID, body)
	}

	return doc, nil
}

// maxAppendRetries bounds the re-read loop an append does when another write
// lands between reading the document and claiming its version. Three is enough
// for any realistic contention on one page; an unbounded loop under a hot writer
// is a request that never returns.
const maxAppendRetries = 3

// Update applies a partial change to a document's title, place in the tree,
// sibling position and body.
//
// ## Conditional writes, and what an absent base_version means
//
// A document is a shared mutable object with no history: the body is one object
// in storage, overwritten in place. Unconditional write over that is how two
// agents overwrote each other's work on 2026-08-19, and in prose the loss is
// silent — it does not look wrong the way a missing form field does.
//
// So a caller may send BaseVersion and get a conflict instead of a silent
// overwrite. The decision that matters is what an ABSENT BaseVersion means, and
// it means an unconditional write — the behaviour every existing caller already
// has. The alternative, making it mandatory, was rejected:
//
//   - PATCH /documents/:doc_id is live and the editor's autosave uses it. Making
//     the field required turns a shipped endpoint into a 400 for every current
//     client the moment this deploys, to fix a race those clients are not in:
//     the editor is one human in one tab, and its own last-write-wins is a
//     property of the UI, not an accident.
//   - The callers this protects are the agents, and the agent-facing surface does
//     not exist yet. It can be built to always send base_version, which is a
//     stronger guarantee than a required field enforced against a client that
//     would only send back whatever it last read anyway.
//   - The enforcement lives here, in the service, and not in the handler, so
//     every future caller — MCP included — inherits it without re-implementing
//     the compare.
//
// The cost is stated plainly: a caller who does not ask is not protected. The
// follow-up that closes it is a frontend change — send the version from the last
// read as base_version and reload on 409 — which is small precisely because
// version is now on every document the API returns.
//
// ## Why the body is written before the row, under a key of its own
//
// The conditional UPDATE is the compare-and-swap, and it must decide whether the
// write happens at all. What it swaps is storage_key: the body is uploaded first
// to a fresh, never-reused key, and the UPDATE moves the pointer and bumps the
// version in one statement.
//
// The earlier ordering was row first, body second, into the one key every
// version shared. Between the two a concurrent section-writer could read the new
// version with the old body, append its own change to that, and overwrite the
// first writer's edit — a lost update the version number was meant to prevent.
// With a pointer, there is no window: a reader holds (version, key) from one row
// read and the object behind the key never changes.
//
// A refused write is still harmless to the previous markdown, because it only
// ever wrote its own key. The failure this leaves is an orphaned object when the
// CAS loses (removed best-effort); superseded bodies are left in place. Rows that
// predate this keep their old key, which keeps resolving until their next edit.
func (s *documentService) Update(ctx context.Context, id, workspaceID uuid.UUID, input UpdateDocumentInput) (*domain.Document, error) {
	if input.Body != nil && input.AppendBody != nil {
		return nil, apierror.ValidationError(map[string]string{
			"append_body": "body and append_body cannot be sent together; replace or append, not both",
		})
	}

	if input.Section != nil && input.AppendBody != nil {
		return nil, apierror.ValidationError(map[string]string{
			"section": "section replaces a section and cannot be combined with append_body",
		})
	}

	for attempt := 0; ; attempt++ {
		doc, landed, err := s.updateOnce(ctx, id, workspaceID, input)
		if err == nil {
			return doc, nil
		}
		// The retry below re-runs the WHOLE read-modify-write, and that is only
		// sound while updateOnce has no side effect outside this database. Once
		// the edit has reached Team Relay, it does: retrying would append to the
		// already-appended text and push it a second time, using a precondition
		// that is now stale by construction (the stamp only happens after the
		// local write wins, which is exactly what just failed).
		//
		// So a landed external write ends the loop. What happened is not "nothing
		// was written" — the user's text is on the source of truth and the next
		// open pulls it back down — and saying otherwise would be the precise lie
		// this unit exists to prevent, just pointed at the other side.
		if landed != nil {
			var conflict *DocumentVersionConflictError
			if errors.As(err, &conflict) {
				return nil, &ExternalSourceWriteLandedError{
					SourcePath:     landed.sourcePath,
					SHA256:         landed.sha256,
					CurrentVersion: conflict.CurrentVersion,
				}
			}
			return nil, err
		}
		// An append or section write is a read-modify-write, so a version it loses is not a conflict
		// to report — it is a stale read to redo. Re-running it re-downloads the
		// body the winner wrote and appends to that instead, which is what the
		// caller asked for. A caller who sent BaseVersion asked to be told instead,
		// and updateOnce has already refused before reaching here.
		if (input.AppendBody == nil && input.Section == nil) || input.BaseVersion != nil || attempt >= maxAppendRetries {
			return nil, err
		}
		var conflict *DocumentVersionConflictError
		if !errors.As(err, &conflict) {
			return nil, err
		}
	}
}

// renameProtectedSlugs are never renamed and never taken as a new name: the
// state pages, the canon folders of the docs layout and the legacy folders it
// merges, which tooling and agents address by these exact names.
var renameProtectedSlugs = map[string]bool{
	"state": true, "product-state": true, "obsidian-share": true,
	"specs": true, "decisions": true, "plans": true, "research": true, "reports": true,
	"guides": true, "e2e": true, "registry": true, "archive": true,
	"adrs": true, "rnd": true, "runbooks": true, "prd": true,
}

// validateRenamedSlug returns the slug to store for a rename request, or a
// validation error. The requested slug must already be in slug form: a
// rename that silently turned "My Doc" into "my-doc" would hide what the
// caller asked for, so a request that Slugify would change is refused.
func validateRenamedSlug(current, requested string) (string, error) {
	switch {
	case strings.Contains(requested, "/"):
		return "", apierror.ValidationError(map[string]string{
			"slug": fmt.Sprintf("slug must not contain \"/\": a document's place in the tree is set with parent_id; got %q", requested),
		})
	case mdoc.Slugify(requested) != requested || !hasLetterOrDigit(requested):
		return "", apierror.ValidationError(map[string]string{
			"slug": fmt.Sprintf("slug %q is not in slug form (lower-case letters, digits, hyphens) or has no letter or digit", requested),
		})
	case requested == current:
		return current, nil
	case renameProtectedSlugs[current] || renameProtectedSlugs[requested]:
		return "", apierror.ValidationError(map[string]string{
			"slug": fmt.Sprintf("slug %q is reserved (state pages and canon folders are never renamed or taken)", requested),
		})
	}
	return requested, nil
}

// landedExternalWrite records that this attempt already pushed the edit to the
// document's external source. Its presence is what makes the attempt
// non-repeatable: everything else updateOnce does is confined to our own
// database and can simply be run again.
type landedExternalWrite struct {
	sourcePath string
	sha256     string
}

// updateOnce is one attempt at Update: read, validate, claim the version, write
// the body. Split out so that an append can retry the whole read-modify-write
// rather than half of it.
//
// The second return value is non-nil once the edit has reached the external
// source. The caller MUST NOT retry after that — see the loop in Update.
func (s *documentService) updateOnce(ctx context.Context, id, workspaceID uuid.UUID, input UpdateDocumentInput) (*domain.Document, *landedExternalWrite, error) {
	doc, err := s.documentRepo.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	if doc == nil {
		return nil, nil, apierror.NotFound("Document")
	}

	// Refuse a stale base_version against what we just read, before anything is
	// validated or fetched. The repository re-checks it inside the UPDATE, which is
	// what makes it race-free; this check is what makes the ordinary case cheap and
	// what stops an append's retry loop from spinning on a caller who asked to be
	// told about conflicts.
	if input.BaseVersion != nil && *input.BaseVersion != doc.Version {
		return nil, nil, &DocumentVersionConflictError{CurrentVersion: doc.Version}
	}

	// Read before anything mutates doc, so the notice can name the span it
	// covers even when several writes fold into one.
	versionBefore := doc.Version

	if input.Title != nil {
		title := strings.TrimSpace(*input.Title)
		if title == "" {
			return nil, nil, apierror.ValidationError(map[string]string{
				"title": "title cannot be empty",
			})
		}
		doc.Title = title
	}

	if input.Slug != nil {
		slug, verr := validateRenamedSlug(doc.Slug, *input.Slug)
		if verr != nil {
			return nil, nil, verr
		}
		doc.Slug = slug
	}

	switch {
	case input.ClearParent:
		doc.ParentID = nil
	case input.ParentID != nil:
		if *input.ParentID == doc.ID {
			return nil, nil, apierror.ValidationError(map[string]string{
				"parent_id": "a document cannot be its own parent",
			})
		}
		if perr := s.requireParentInProject(ctx, *input.ParentID, doc.ProjectID); perr != nil {
			return nil, nil, perr
		}
		// A document moved under one of its own descendants takes the whole
		// subtree out of the tree: the cycle is reachable from nothing that walks
		// down from the roots, so it disappears from every listing at once.
		descendant, hasErr := s.documentRepo.HasAncestor(ctx, *input.ParentID, doc.ID)
		if hasErr != nil {
			return nil, nil, hasErr
		}
		if descendant {
			return nil, nil, apierror.ValidationError(map[string]string{
				"parent_id": "a document cannot be moved under one of its own descendants",
			})
		}
		parentID := *input.ParentID
		doc.ParentID = &parentID
	}

	if input.Position != nil {
		doc.Position = *input.Position
	}

	// Work out the markdown to store, if any, before anything is written. An
	// append has to read the current body to produce it, and a body that cannot be
	// read is a body that must not be appended to — concatenating onto "" would
	// replace the document with its own last paragraph.
	newBody, err := s.resolveBodyWrite(ctx, doc, input)
	if err != nil {
		return nil, nil, err
	}
	var warning string
	if newBody != nil {
		if verr := rejectBinaryBody([]byte(*newBody)); verr != nil {
			return nil, nil, verr
		}
		warning = s.bodyWarning(len(*newBody))
	}

	// ## Write-back to an external source happens BEFORE the local write
	//
	// This deliberately inverts the ordering the rest of this function argues
	// for, and the inversion is the point, so it is spelled out here rather
	// than left to be "tidied up" later.
	//
	// For an own document, the local conditional UPDATE is the authority: it
	// decides whether the write happens, so nothing may precede it. For a copy
	// of a Team Relay document, the authority is on the OTHER side — the
	// relay's If-Match compare-and-swap is what actually adjudicates this edit,
	// and our row is a cache of the answer. Writing locally first would mean
	// asking the cache for permission to change the source.
	//
	// The failure that ordering would produce is not hypothetical, and it is
	// silent. Suppose we wrote locally and only then got refused by the relay:
	// the local body now holds the user's edit, source_sha256 still names the
	// old original, and the copy has diverged. Nobody is told. The next time
	// that document is opened, RefreshIfStale sees a source hash that differs
	// from ours and does exactly what it is built to do — it pulls the original
	// down over the top. The user's edit is destroyed, minutes later, by a
	// component behaving correctly. Refusing before writing anything is what
	// keeps the copy and its original in a state the refresher can never
	// resolve by throwing away work.
	//
	// So on a refusal, nothing is written on either side, the caller gets a
	// 409, and the text is still in their editor to re-apply against the
	// original they will now be shown. That is AC-2 and AC-3 in one ordering.
	//
	// The residual race — the relay accepts, then our local UPDATE loses to a
	// concurrent Mesh editor — resolves the safe way: the bytes now in the
	// relay are the user's own, and the next open pulls them back down. It
	// trades a rare, self-healing divergence for the elimination of a silent,
	// permanent one.
	// landed stays nil until the edit is on the external source. From the moment
	// it is non-nil this attempt is no longer repeatable, and every return below
	// must carry it — otherwise Update retries a write that already happened.
	var landed *landedExternalWrite
	var newSourceSHA256 string
	if doc.SourceKind == domain.DocumentSourceTeamRelay && newBody != nil {
		if s.trWriter == nil {
			return nil, nil, apierror.ValidationError(map[string]string{
				"body": "this document is a copy of a Team Relay document and the Team Relay integration is not configured, so the edit cannot be sent to its source; editing it locally would be discarded on the next sync",
			})
		}
		pushed, writeErr := s.trWriter.WriteBack(ctx, doc, *newBody)
		if writeErr != nil {
			if errors.Is(writeErr, ErrExternalSourceConflict) {
				return nil, nil, &ExternalSourceConflictError{
					SourcePath: derefOr(doc.SourcePath, ""),
					BaseSHA256: derefOr(doc.SourceSHA256, ""),
				}
			}
			return nil, nil, writeErr
		}
		newSourceSHA256 = pushed
		landed = &landedExternalWrite{sourcePath: derefOr(doc.SourcePath, ""), sha256: pushed}
	}

	// The version tracks the document's CONTENT. A move in the tree changes where
	// the page is filed, not a word of it, and bumping there would 409 every
	// editor in the project during a reorganisation.
	contentChanged := input.Title != nil || newBody != nil

	// Stamped on every path that reaches the write, not per-field: a caller who
	// only moved the document in the tree still changed it, and "last updated by"
	// that skipped some kinds of change would name the wrong person the rest of
	// the time.
	updatedBy, updatedByType := input.UpdatedBy, input.UpdatedByType
	doc.UpdatedAt = timeNow()
	doc.UpdatedBy = &updatedBy
	doc.UpdatedByType = &updatedByType

	// An append is always conditional on the version it read, even when the caller
	// sent no base_version: that is what makes two concurrent appends serialise
	// into a retry instead of one of them disappearing. A replacement is
	// conditional only when the caller asked for it — see the doc comment.
	expected := input.BaseVersion
	// A section write is the same read-modify-write as an append: it spliced the
	// body it downloaded, so it must lose to a write that landed since.
	if input.AppendBody != nil || input.Section != nil {
		seen := doc.Version
		expected = &seen
	}

	// The body goes up under a key of its own BEFORE the row is touched, and the
	// conditional UPDATE then switches storage_key to it together with the
	// version. A reader therefore never sees a row whose version is new and whose
	// body is old (or the reverse): the pair changes in one statement, and the key
	// it points at is immutable. See "Why the row is written before the body"
	// above for what the old ordering protected; the loser of the CAS now costs an
	// orphaned object instead of a clobbered one.
	var newKey string
	if newBody != nil {
		newKey = documentBodyVersionKey(doc.ProjectID, doc.ID)
		if err = s.storage.Upload(ctx, newKey, strings.NewReader(*newBody), int64(len(*newBody)), documentContentType); err != nil {
			return nil, landed, apierror.InternalError("failed to upload document body to storage")
		}
		doc.NewStorageKey = newKey
	}
	dropOrphan := func() {
		if newKey == "" {
			return
		}
		if delErr := s.storage.Delete(ctx, newKey); delErr != nil {
			slog.Warn("documents: could not remove unreferenced body", "storage_key", newKey, "error", delErr)
		}
	}

	newVersion, upErr := s.documentRepo.Update(ctx, doc, expected, contentChanged)
	if errors.Is(upErr, repository.ErrDocumentVersionMismatch) {
		dropOrphan()
		return nil, landed, &DocumentVersionConflictError{CurrentVersion: newVersion}
	}
	if upErr != nil {
		dropOrphan()
		return nil, landed, upErr
	}
	doc.Version = newVersion
	if newBody != nil {
		doc.StorageKey = newKey
		doc.NewStorageKey = ""
		doc.Body = *newBody
	}

	// The relay accepted this text, so the version the copy now mirrors is the
	// one it just returned. Stamped without bumping the version: the local
	// UPDATE above already accounted for the content change, and bumping again
	// here would 409 the very editor that just wrote successfully.
	//
	// A failure to stamp is logged, not fatal. Both writes landed; what is lost
	// is only our record of which version we are now level with, and the next
	// open repairs it — RefreshIfStale finds a hash that differs from the stale
	// one we kept and re-downloads bytes identical to what we just sent.
	// Answering 500 here would tell the user their edit failed when it is
	// stored on both sides.
	if newSourceSHA256 != "" {
		if _, stampErr := s.documentRepo.RefreshSyncedCopy(ctx, doc.ID, newSourceSHA256, doc.UpdatedAt, false); stampErr != nil {
			slog.Warn("teamrelay: write-back landed but stamping source_sha256 failed", "doc_id", doc.ID, "error", stampErr)
		} else {
			sha := newSourceSHA256
			doc.SourceSHA256 = &sha
			syncedAt := doc.UpdatedAt
			doc.SyncedAt = &syncedAt
		}
	}

	// Only when the body actually changed. A rename or a move must not rewrite a
	// megabyte of search text to store the same bytes back. An append counts: the
	// document it produced is a different document to search.
	if newBody != nil {
		s.indexBody(ctx, doc.ID, *newBody)
		s.indexer.IndexAsync(ctx, doc, *newBody)
		// The markdown the comments are anchored into has just been replaced, so
		// every stored offset now describes a document that no longer exists.
		// Same condition as the reindex, and for the same reason: the body is
		// what both of them are about.
		s.reanchorComments(ctx, doc.ID, *newBody)
	}

	// Fold this write into the pending change-notice for its author. One row
	// UPDATE, no delivery: the editor autosaves every two seconds, and the whole
	// point of the notice is that a hundred of these produce one notification
	// once the author stops typing. A move in the tree records nothing —
	// contentChanged is false for it, and it does not even bump the version.
	if s.watch != nil && contentChanged {
		s.watch.RecordChange(ctx, RecordDocumentChangeInput{
			Document:     doc,
			WorkspaceID:  workspaceID,
			ActorID:      updatedBy,
			ActorKind:    string(updatedByType),
			FromVersion:  versionBefore,
			ToVersion:    doc.Version,
			TitleChanged: input.Title != nil,
			BodyChanged:  newBody != nil,
		})
	}

	// Re-read so the caller gets the resolved display names alongside the ids —
	// the same enrich-after-write the comment service does. A failure here is not
	// fatal: the write succeeded, and answering 500 would tell the caller their
	// edit was lost when it was not.
	if enriched, getErr := s.documentRepo.GetByIDInWorkspace(ctx, doc.ID, workspaceID); getErr == nil && enriched != nil {
		enriched.Body = doc.Body
		enriched.Warning = warning
		return enriched, landed, nil
	}

	doc.Warning = warning
	return doc, landed, nil
}

// resolveBodyWrite returns the markdown this update should store, or nil when it
// does not touch the body. It performs no writes.
func (s *documentService) resolveBodyWrite(ctx context.Context, doc *domain.Document, input UpdateDocumentInput) (*string, error) {
	if input.Body == nil && input.AppendBody == nil && input.Section == nil {
		return nil, nil
	}
	if s.storage == nil {
		return nil, apierror.ServiceUnavailable("storage backend not configured")
	}

	if input.Section != nil {
		return s.resolveSectionWrite(ctx, doc, input)
	}

	if input.Body != nil {
		if len(*input.Body) > maxDocumentBodyBytes {
			return nil, apierror.ValidationError(map[string]string{
				"body": fmt.Sprintf("body must be at most %d bytes", maxDocumentBodyBytes),
			})
		}
		if lerr := s.checkBodyLimit("body", len(*input.Body)); lerr != nil {
			return nil, lerr
		}
		if !input.AllowShrink {
			current, derr := s.downloadBody(ctx, doc.StorageKey)
			if derr != nil {
				return nil, derr
			}
			if gerr := shrinkGuard(current, *input.Body); gerr != nil {
				return nil, gerr
			}
		}
		return input.Body, nil
	}

	current, err := s.downloadBody(ctx, doc.StorageKey)
	if err != nil {
		return nil, err
	}
	if len(current)+len(*input.AppendBody) > maxDocumentBodyBytes {
		return nil, apierror.ValidationError(map[string]string{
			"append_body": fmt.Sprintf("body must be at most %d bytes; the document is already %d",
				maxDocumentBodyBytes, len(current)),
		})
	}
	if lerr := s.checkBodyLimit("append_body", len(current)+len(*input.AppendBody)); lerr != nil {
		return nil, lerr
	}
	appended := current + *input.AppendBody
	return &appended, nil
}

// resolveSectionWrite splices input.Body over the one section input.Section
// names and returns the whole new document.
func (s *documentService) resolveSectionWrite(ctx context.Context, doc *domain.Document, input UpdateDocumentInput) (*string, error) {
	if input.Body == nil {
		return nil, apierror.ValidationError(map[string]string{
			"section": "section needs body: the new text of that section",
		})
	}
	current, err := s.downloadBody(ctx, doc.StorageKey)
	if err != nil {
		return nil, err
	}
	found, ferr := mdoc.FindSection(current, *input.Section)
	if ferr != nil {
		return nil, sectionLookupError(ferr)
	}
	replacement := *input.Body
	// Keep the boundary the next heading expects: a section ends before the next
	// heading, and a replacement without a trailing newline would glue onto it.
	if found.Heading.End < len(current) && !strings.HasSuffix(replacement, "\n") {
		replacement += "\n"
	}
	spliced := current[:found.Heading.Start] + replacement + current[found.Heading.End:]
	if len(spliced) > maxDocumentBodyBytes {
		return nil, apierror.ValidationError(map[string]string{
			"body": fmt.Sprintf("document must be at most %d bytes after the section is replaced", maxDocumentBodyBytes),
		})
	}
	if lerr := s.checkBodyLimit("body", len(spliced)); lerr != nil {
		return nil, lerr
	}
	return &spliced, nil
}

// shrinkGuard refuses a whole-body replacement that is less than half the size
// of the stored body AND drops headings the stored body had. Either alone is a
// legitimate edit (a trimmed page, a rewritten section); both together is what a
// section written back as the whole document looks like. allow_shrink=true
// bypasses it.
func shrinkGuard(current, next string) error {
	if len(current) < 1024 || len(next)*2 >= len(current) {
		return nil
	}
	kept := map[string]bool{}
	for _, h := range mdoc.Outline(next) {
		kept[strings.ToLower(strings.TrimSpace(h.Text))] = true
	}
	var lost []string
	for _, h := range mdoc.Outline(current) {
		if !kept[strings.ToLower(strings.TrimSpace(h.Text))] {
			lost = append(lost, h.Text)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	// 409 with its own code rather than the generic "conflict": the editor has to
	// tell this refusal (the user cut most of the page; one confirmation lets it
	// through) from a version conflict (someone else's edit landed) and from a
	// failure (Retry). Under "conflict" it showed "This conflicts with the
	// current state" and a Retry that could only be refused again.
	return apierror.DocumentShrinkRefused(
		fmt.Sprintf(
			"body shrinks from %d to %d bytes and drops %d section(s): %s. body replaces the WHOLE document; "+
				"to change one section send section=\"<heading>\" with body, or pass allow_shrink=true if the cut is intended",
			len(current), len(next), len(lost), strings.Join(lost, " | ")),
		map[string]any{
			"current_bytes":    len(current),
			"next_bytes":       len(next),
			"dropped_sections": lost,
		},
	)
}

// downloadBody fetches a document's markdown from object storage.
func (s *documentService) downloadBody(ctx context.Context, storageKey string) (string, error) {
	rc, err := s.storage.Download(ctx, storageKey)
	if err != nil {
		return "", apierror.InternalError("failed to read document body from storage")
	}
	defer func() { _ = rc.Close() }()

	body, err := io.ReadAll(io.LimitReader(rc, maxDocumentBodyBytes))
	if err != nil {
		return "", apierror.InternalError("failed to read document body from storage")
	}
	return string(body), nil
}

// DocumentVersionConflictError is returned by DocumentService.Update when a
// conditional write's base_version no longer matches the stored one. Nothing was
// written: not the row, and not the markdown in object storage.
//
// It carries the version the document is actually at so the caller can re-read
// that exact revision and retry, rather than guessing at a number or polling.
type DocumentVersionConflictError struct {
	CurrentVersion int `json:"current_version"`
}

func (e *DocumentVersionConflictError) Error() string {
	return fmt.Sprintf("document_version_conflict: document is at version %d", e.CurrentVersion)
}

// ExternalSourceConflictError is returned when an edit to a copy of an external
// document was refused because the original changed since we read it.
//
// Distinct from DocumentVersionConflictError on purpose, even though both are
// 409s about a stale read. That one means "another Mesh editor got there
// first"; this one means "the document changed where it actually lives", and
// the recovery differs: re-reading the copy is not enough, because the copy is
// only refreshed from its source on open. Collapsing the two would tell the
// user to retry against a version Mesh cannot yet show them.
//
// Nothing was written on either side. The relay compares and swaps inside one
// row lock, so a refused write leaves its index and its object store untouched,
// and this path returns before Mesh writes anything of its own.
type ExternalSourceConflictError struct {
	SourcePath string `json:"source_path"`
	BaseSHA256 string `json:"base_sha256"`
}

func (e *ExternalSourceConflictError) Error() string {
	return fmt.Sprintf("external_source_conflict: %s changed since it was read at %s", e.SourcePath, e.BaseSHA256)
}

// ExternalSourceWriteLandedError is the honest answer to a narrow, real race:
// the edit REACHED Team Relay, and then the local write lost to a concurrent
// Mesh editor.
//
// It exists because the alternative was to report ExternalSourceConflictError
// here, whose message promises "nothing was written — your text is unsaved and
// the original is untouched". In this case every clause of that is false. The
// user's text is on the source of truth; what failed is our own copy catching
// up.
//
// ⚠️ That catching-up is TTL-gated and this path does not advance synced_at —
// the stamp only runs after a local write wins, which is exactly what failed
// here. So the copy refreshes on its next open AFTER the project's sync
// interval has elapsed (DefaultTeamRelaySyncTTL, 5 min), not instantly. The
// handler's message says so in those terms on purpose: an author told "re-open
// and it will be there" who then re-opens inside the window sees their text
// missing and pastes it again — the same misreport this type exists to remove,
// displaced by one step rather than fixed.
//
// Telling someone their work was lost when it was saved is the same defect as
// telling them it was saved when it was lost — the direction differs, the
// broken thing (a report that does not match reality) does not. This unit is
// about not lying to a writer about their text, and that obligation does not
// stop at the boundary of our own database.
type ExternalSourceWriteLandedError struct {
	SourcePath     string `json:"source_path"`
	SHA256         string `json:"sha256"`
	CurrentVersion int    `json:"current_version"`
}

func (e *ExternalSourceWriteLandedError) Error() string {
	return fmt.Sprintf(
		"external_source_write_landed: %s was written to the source (sha256 %s), but the local copy is at version %d",
		e.SourcePath, e.SHA256, e.CurrentVersion)
}

// derefOr is a nil-safe read for the optional source columns. They are
// non-nil on every copy by CHECK constraint; this exists so that building an
// error message can never be the thing that panics.
func derefOr(p *string, fallback string) string {
	if p == nil {
		return fallback
	}
	return *p
}

// Delete soft-deletes the document and its descendants.
//
// The stored object is deliberately left in place: the delete is reversible by
// design (deleted_at, not DELETE), and dropping the body would make a restored
// document an empty one — a silent data loss that the row still claims to have
// content for.
func (s *documentService) Delete(ctx context.Context, id, workspaceID, deletedBy uuid.UUID, deletedByType domain.ActorType) error {
	doc, err := s.documentRepo.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return err
	}
	if doc == nil {
		return apierror.NotFound("Document")
	}
	if delErr := s.documentRepo.SoftDelete(ctx, id, timeNow(), deletedBy, deletedByType); delErr != nil {
		return delErr
	}
	s.indexer.Remove(ctx, id)

	// Announced after the delete succeeded, never before: a notification saying
	// a page is gone, sent for a delete that then failed, is worse than no
	// notification at all.
	//
	// Only this document, not the descendants it took with it. A subtree delete
	// notifying every watcher of every page under it is a fan-out nobody asked
	// for, and the notification for the parent is the one that explains what
	// happened.
	if s.watch != nil {
		s.watch.NotifyDeleted(ctx, doc, workspaceID)
	}
	return nil
}

// ListByProject returns a paginated list of the project's live documents.
// Bodies are not fetched — see GetByIDInWorkspace.
func (s *documentService) ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error) {
	pg.Normalize()
	return s.documentRepo.ListByProject(ctx, projectID, pg)
}

// maxSearchResults caps a page of hits. A picker shows a handful; a caller that
// wants the whole project has ListByProject.
const maxSearchResults = 50

// defaultSearchResults is what a caller gets for asking without saying.
const defaultSearchResults = 20

func (s *documentService) Search(
	ctx context.Context,
	projectID, workspaceID uuid.UUID,
	query string,
	limit int,
) ([]domain.DocumentSearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		// Not "everything". An empty query through a search endpoint is a caller
		// bug or an unguarded keystroke, and answering it with the project's whole
		// document set is how a search box becomes a full-table scan on every
		// backspace.
		return nil, apierror.ValidationError(map[string]string{
			"q": "q is required",
		})
	}
	if limit <= 0 {
		limit = defaultSearchResults
	}
	if limit > maxSearchResults {
		limit = maxSearchResults
	}
	return s.documentRepo.SearchInProject(ctx, projectID, workspaceID, q, limit)
}

// indexBody records the text the search index is built from.
//
// Deliberately non-fatal. The body is already in object storage by the time this
// runs, and that is the copy that matters: failing the caller's save because the
// INDEX could not be updated would trade a working document for a working search
// box. The document stays findable by title, and the next save reindexes it.
//
// The ordering is the invariant worth keeping: upload, then row, then index. It
// means search can lag the body, and can never describe a document whose stored
// text says something else.
// reanchorComments re-locates every anchored comment on the document in the
// markdown that was just written, and orphans the ones whose text is gone.
//
// ## What was wrong without it
//
// The offsets are a TextPositionSelector into one particular revision of a body
// that is a single mutable object with no revision to pin them to. PATCH rewrote
// that object and touched nothing else, so inserting one paragraph above a
// comment left its offsets addressing the paragraph above instead — and
// `orphaned`, which is computed as "were offsets ever written" rather than "is
// the text still there", went on answering false. Measured on prod:
// three consecutive edits, three times the stored anchor pointed at somebody
// else's sentence, three times the API said it was fine.
//
// That survived review because the only client reading those offsets barely uses
// them — the web editor re-finds the quote in the rendered text itself and treats
// the position as a tie-break hint. A derived value whose one consumer ignores it
// is not working, it is unobserved, and the MCP docs surface is the consumer that
// would have believed it.
//
// ## Why it is best-effort, and what that costs
//
// The document row and the body object are already written by the time this
// runs, and they must be: a comment pass that failed must not un-write an edit
// the author saw succeed. So a failure here is logged, not returned, and the
// residue is honest — the offsets stay stale until the next write of this
// document, which is the state that existed on every write before this function
// did. Bounded and self-healing, but real; the loud log line is what makes it
// findable rather than theoretical.
//
// The whole document's rows move in one statement for the same reason, so the
// failure can only be "none of them moved" and never "some of them did".
// stringOrEmpty reads a nullable text column. NULL and ” mean the same thing
// for a neighbourhood — the repository writes ” as NULL so that "never
// anchored" stays one value in the column rather than two.
func stringOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (s *documentService) reanchorComments(ctx context.Context, documentID uuid.UUID, body string) {
	if s.commentRepo == nil {
		slog.Warn("documents: re-anchor skipped, no comment repository wired", "doc_id", documentID)
		return
	}

	anchors, err := s.commentRepo.ListAnchorsByDocument(ctx, documentID)
	if err != nil {
		slog.Warn("documents: re-anchor failed to read anchors", "doc_id", documentID, "error", err)
		return
	}
	if len(anchors) == 0 {
		return
	}

	positions := make([]repository.DocumentCommentAnchorPosition, 0, len(anchors))
	orphaned := 0
	for _, a := range anchors {
		prev := mdoc.Anchor{
			Exact:  a.Exact,
			Prefix: stringOrEmpty(a.Prefix),
			Suffix: stringOrEmpty(a.Suffix),
		}
		if a.Start != nil {
			prev.Start = *a.Start
		}

		located, ok := mdoc.Reanchor(body, prev)
		if !ok {
			// The quote is gone from the document. Null the offsets, which is how
			// this schema spells orphaned, and keep the quote and its old
			// neighbourhood: they are what the comment was about, and what a later
			// edit restoring the text would be re-found by. An already-orphaned
			// anchor takes this branch too and is written back unchanged, so a
			// quote that comes BACK is re-adopted rather than orphaned forever.
			positions = append(positions, repository.DocumentCommentAnchorPosition{
				ID:     a.ID,
				Prefix: prev.Prefix,
				Suffix: prev.Suffix,
			})
			orphaned++
			continue
		}

		start, end := located.Start, located.End
		positions = append(positions, repository.DocumentCommentAnchorPosition{
			ID: a.ID,
			// The neighbourhood is retaken from the document at the match, not
			// carried over: it exists to disambiguate this quote in THIS document,
			// and a prefix describing text that was deleted two edits ago
			// disambiguates nothing. Same rule as anchorAt on the create path.
			Prefix: located.Prefix,
			Suffix: located.Suffix,
			Start:  &start,
			End:    &end,
		})
	}

	if err := s.commentRepo.UpdateAnchorPositions(ctx, positions); err != nil {
		slog.Warn("documents: re-anchor failed to write anchors", "count", len(positions), "doc_id", documentID, "error", err)
		return
	}
	if orphaned > 0 {
		slog.Info("documents: re-anchor orphaned comments", "doc_id", documentID, "orphaned", orphaned, "total", len(positions))
	}
}

func (s *documentService) indexBody(ctx context.Context, documentID uuid.UUID, body string) {
	_ = s.documentRepo.SetSearchText(ctx, documentID, body)
}

// Outline returns the document's heading structure.
func (s *documentService) Outline(ctx context.Context, id, workspaceID uuid.UUID) (*DocumentOutline, error) {
	doc, err := s.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, err
	}
	return &DocumentOutline{
		DocumentID: doc.ID,
		Title:      doc.Title,
		Version:    doc.Version,
		Outline:    mdoc.Outline(doc.Body),
	}, nil
}

// Section returns one heading of a document and the markdown it owns.
func (s *documentService) Section(ctx context.Context, id, workspaceID uuid.UUID, ref string) (*DocumentSection, error) {
	doc, err := s.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, err
	}

	section, err := mdoc.FindSection(doc.Body, ref)
	if err != nil {
		return nil, sectionLookupError(err)
	}

	return &DocumentSection{
		DocumentID: doc.ID,
		Version:    doc.Version,
		Heading:    section.Heading,
		Content:    section.Content,
	}, nil
}

// sectionLookupError maps a heading lookup failure onto the HTTP shape it should
// have. Both answers carry the anchors, because a caller that named the wrong
// heading needs the list far more than it needs the status code.
func sectionLookupError(err error) error {
	var notFound *mdoc.HeadingNotFoundError
	if errors.As(err, &notFound) {
		return apierror.NotFoundWithDetails("Heading", err.Error())
	}
	var ambiguous *mdoc.AmbiguousHeadingError
	if errors.As(err, &ambiguous) {
		// 400, not 404: the heading exists, more than once, and it is the request
		// that is under-specified. Answering "not found" would send the caller
		// looking for a heading that is right there.
		return apierror.BadRequestWithDetails("Ambiguous heading", err.Error())
	}
	return err
}

// GetByPath resolves a slug path within a project to the document it names, with
// its body.
//
// ## What a path is, and what happens when a document moves
//
// A path is a lookup key derived from where a document currently sits. The
// document's uuid is still the stable identifier and every path lookup returns
// it, so a reference that must never break stores the id.
//
// Paths are nevertheless how documents are referenced in practice: cards and
// agents name docs by path or by bare slug ("specs/threat-model",
// "threat-model"), and a reorganisation used to turn every such mention into a
// 404 — measured on 2026-10-13, 65 of 188 candidate documents carried about 293
// such mentions. So a miss on the live tree is not the end of the lookup:
//
//  1. the live walk. A document that sits at the path right now always wins,
//     including over an alias left behind by a move;
//  2. a former path. Every move records the old full path of the moved
//     document and of its whole subtree (DocumentRepository.Update), and that
//     path keeps resolving to the document for as long as it is live and no
//     live document takes the path back;
//  3. a bare slug. A one-segment path that is not a top-level document matches
//     the single live document with that slug at any depth. Several matches are
//     a 409 listing their full paths, never a guess.
//
// A hit through 2 or 3 sets MovedTo to the document's current full path, so the
// caller learns where the page lives now and can fix the reference it holds.
func (s *documentService) GetByPath(ctx context.Context, projectID uuid.UUID, path string) (*domain.Document, error) {
	segments := splitDocumentPath(path)
	if len(segments) == 0 {
		return nil, apierror.ValidationError(map[string]string{
			"path": "path is required, as a slash-separated slug path — e.g. architecture/adr/adr-004",
		})
	}

	doc, resolved, err := s.documentRepo.GetByPathInProject(ctx, projectID, segments)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		doc, err = s.resolveMovedPath(ctx, projectID, segments)
		if err != nil {
			return nil, err
		}
	}
	if doc == nil {
		// Naming the segment that failed is the difference between an error a
		// caller can act on and one that only says no. "adr/adr-4 does not exist
		// under architecture" sends them to look at the tree; "not found" sends
		// them to re-read their own code.
		return nil, apierror.NotFoundWithDetails("Document", fmt.Sprintf(
			"path resolves as far as %q; there is no live document with slug %q under it",
			strings.Join(segments[:resolved], "/"), segments[resolved]))
	}

	if s.storage == nil {
		return nil, apierror.ServiceUnavailable("storage backend not configured")
	}
	body, err := s.downloadBody(ctx, doc.StorageKey)
	if err != nil {
		return nil, err
	}
	doc.Body = body

	return doc, nil
}

// maxAmbiguousSlugCandidates caps how many full paths an ambiguous bare-slug
// error lists. Enough to pick from; a slug shared by more is not one a caller
// should be addressing by slug at all.
const maxAmbiguousSlugCandidates = 10

// resolveMovedPath is GetByPath's fallback once the live walk has missed:
// first a former path recorded by a move, then — for a one-segment path — the
// bare slug at any depth. It returns nil, nil when neither applies, and sets
// MovedTo on whatever it does return.
func (s *documentService) resolveMovedPath(ctx context.Context, projectID uuid.UUID, segments []string) (*domain.Document, error) {
	doc, err := s.documentRepo.GetByPathAlias(ctx, projectID, strings.Join(segments, "/"))
	if err != nil {
		return nil, err
	}
	if doc != nil {
		current, perr := s.documentRepo.PathOf(ctx, doc.ID)
		if perr != nil {
			return nil, perr
		}
		doc.MovedTo = current
		return doc, nil
	}

	if len(segments) != 1 {
		return nil, nil
	}
	hits, err := s.documentRepo.FindLiveBySlug(ctx, projectID, segments[0], maxAmbiguousSlugCandidates+1)
	if err != nil {
		return nil, err
	}
	switch {
	case len(hits) == 0:
		return nil, nil
	case len(hits) > 1:
		paths := make([]string, 0, maxAmbiguousSlugCandidates)
		for i, h := range hits {
			if i == maxAmbiguousSlugCandidates {
				break
			}
			paths = append(paths, h.Path)
		}
		more := ""
		if len(hits) > maxAmbiguousSlugCandidates {
			more = fmt.Sprintf(" (first %d shown)", maxAmbiguousSlugCandidates)
		}
		conflict := apierror.Conflict("Ambiguous document slug")
		conflict.Details = fmt.Sprintf(
			"slug %q names several live documents; address one by its full path or id%s: %s",
			segments[0], more, strings.Join(paths, ", "))
		return nil, conflict
	}

	doc, err = s.documentRepo.GetByID(ctx, hits[0].ID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		// Deleted between the two reads: a plain miss.
		return nil, nil
	}
	doc.MovedTo = hits[0].Path
	return doc, nil
}

// splitDocumentPath turns "/architecture/adr/adr-004/" into its slugs, dropping
// the empty segments a leading, trailing or doubled slash produces. A path is
// typed by hand and by agents; refusing it over a stray slash would be pedantry
// with no safety behind it.
func splitDocumentPath(path string) []string {
	parts := strings.Split(path, "/")
	segments := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			segments = append(segments, p)
		}
	}
	return segments
}

// ResolveAnchor locates a quotation in the document's current body and returns
// the anchor for it — see pkg/mdoc for why this is computed here and not by the
// caller.
func (s *documentService) ResolveAnchor(ctx context.Context, id, workspaceID uuid.UUID, input ResolveAnchorInput) (*mdoc.Anchor, error) {
	doc, err := s.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, err
	}

	anchor, err := mdoc.ResolveQuote(doc.Body, input.Quote, input.Prefix, input.Suffix)
	if err != nil {
		return nil, anchorResolveError(err)
	}
	return anchor, nil
}

// anchorResolveError maps a resolution failure onto its HTTP shape. The ambiguous
// case is passed through untouched: the handler renders the match count, and
// flattening it into a string here would throw away the one number the caller
// needs to decide what to do next.
func anchorResolveError(err error) error {
	var empty *mdoc.EmptyQuoteError
	if errors.As(err, &empty) {
		return apierror.ValidationError(map[string]string{"quote": "quote is required"})
	}
	var tooLong *mdoc.QuoteTooLongError
	if errors.As(err, &tooLong) {
		return apierror.ValidationError(map[string]string{"quote": err.Error()})
	}
	var notFound *mdoc.QuoteNotFoundError
	if errors.As(err, &notFound) {
		// 400 rather than 404: the document was found, and it is the quote — a
		// value in the request — that does not match anything in it.
		return apierror.BadRequestWithDetails("No such quote in this document", err.Error())
	}
	return err
}

// requireParentInProject refuses a parent that does not exist or belongs to a
// different project. Without the project check, a caller could hang their
// document off another tenant's document and inherit its place in that tree.
func (s *documentService) requireParentInProject(ctx context.Context, parentID, projectID uuid.UUID) error {
	parent, err := s.documentRepo.GetByID(ctx, parentID)
	if err != nil {
		return err
	}
	if parent == nil || parent.ProjectID != projectID {
		return apierror.ValidationError(map[string]string{
			"parent_id": "parent document not found in this project",
		})
	}
	return nil
}

// checkBodyLimit refuses a body over the hard limit. field names the JSON field.
func (s *documentService) checkBodyLimit(field string, size int) error {
	if size > s.hardBodyLimit {
		return apierror.ValidationError(map[string]string{
			field: fmt.Sprintf("document body is %d bytes, over the %d byte limit: %s", size, s.hardBodyLimit, docSplitHint),
		})
	}
	return nil
}

// bodyWarning returns the soft-limit warning for a stored body of size bytes.
func (s *documentService) bodyWarning(size int) string {
	if size > s.softBodyLimit {
		return fmt.Sprintf("document body is %d bytes, over the soft limit of %d: %s", size, s.softBodyLimit, docSplitHint)
	}
	return ""
}
