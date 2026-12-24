package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// CommentFilter defines filtering options for listing comments.
type CommentFilter struct {
	IncludeInternal bool
}

// CommentViewFilter defines filtering options for enriched comment view queries (activity feed).
type CommentViewFilter struct {
	Limit       int
	Before      *time.Time // cursor: return items created before this timestamp
	BeforeID    *uuid.UUID // cursor tie-breaker, paired with Before: (created_at, id) < (Before, BeforeID). Optional — a lone Before still applies the old strict-timestamp comparison, for backward compat with cursors issued before this field existed.
	WorkspaceID *uuid.UUID // optional workspace scope (used by ListByAuthor)
	ProjectID   *uuid.UUID // optional project scope (used by ListByAuthor)
	// IncludeInternal, when true, drops the default `is_internal = false`
	// predicate on ListRecentByWorkspace. Not honored by
	// ListByAuthor (a caller's own comments aren't the internal-mentions
	// corpus this exists for). Defaults to false: excluded, same as before
	// this field existed.
	IncludeInternal bool
	// Viewer is who the list is served to. Only comments on projects the
	// viewer may open are returned; the zero viewer gets none. On
	// ListRecentByWorkspace it is the project viewer of the request's
	// workspace; on ListByAuthor (no workspace in the request) a UserID viewer
	// also passes on rows of a workspace where that user is owner/admin.
	Viewer domain.ProjectViewer
}

// CommentRepository manages persistence for comments.
type CommentRepository interface {
	Create(ctx context.Context, comment *domain.Comment) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Comment, error)
	Update(ctx context.Context, comment *domain.Comment) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID, filter CommentFilter, pg pagination.Params) (*pagination.Page[domain.Comment], error)
	ListReplies(ctx context.Context, parentCommentID uuid.UUID) ([]domain.Comment, error)
	ListByAuthor(ctx context.Context, authorID uuid.UUID, filter CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error)
	ListRecentByWorkspace(ctx context.Context, wsID uuid.UUID, filter CommentViewFilter) ([]domain.CommentView, *domain.CommentCursor, error)
	// HasAnyComment returns true when the task has at least one comment.
	HasAnyComment(ctx context.Context, taskID uuid.UUID) (bool, error)
	// HasCommentWithURL returns true when the task has at least one comment whose
	// body carries an http(s) URL. Evidence arm of the strict review gate.
	HasCommentWithURL(ctx context.Context, taskID uuid.UUID) (bool, error)
	// HasRecentCommentBy returns true when the task has a non-internal comment by authorID
	// created on or after `since` whose body is at least minLength characters long.
	HasRecentCommentBy(ctx context.Context, taskID, authorID uuid.UUID, since time.Time, minLength int) (bool, error)
	// HasSubstantiveComment returns false when every comment on the task is an
	// exact duplicate of the others (2+ comments, one distinct body) — the
	// signature of an automated nudge reposting the same line on a timer.
	// Zero comments is also false; a single comment of any content is true.
	HasSubstantiveComment(ctx context.Context, taskID uuid.UUID) (bool, error)
}

// HumanGateDecisionRepository persists the append-only ledger backing the
// third human_gate exit — "the question was answered, the answer arrived
// through another channel" (docs/human-gate-decision-recorded.md).
type HumanGateDecisionRepository interface {
	// Create inserts a new decision row (RevokesID nil) or revocation row
	// (RevokesID set). The append-only DB trigger rejects any UPDATE, so
	// there is deliberately no Update method on this interface.
	Create(ctx context.Context, d *domain.HumanGateDecision) error
	// GetByID returns one row with RevokedAt populated from a later
	// revocation row if one targets it (always nil on a revocation row
	// itself — a revocation cannot itself be revoked).
	GetByID(ctx context.Context, id uuid.UUID) (*domain.HumanGateDecision, error)
	// FindLiveByRef returns the most recent UNREVOKED decision on taskID
	// matching questionRef or canonicalKey (either argument may be nil, but
	// not both), or nil if none exists. This is the exact query
	// enforceBlockingTriage's repeat-check (contract §6) runs before arming
	// human_gate.
	FindLiveByRef(ctx context.Context, taskID uuid.UUID, questionRef *uuid.UUID, canonicalKey *string) (*domain.HumanGateDecision, error)
	// ListByTask returns every row (decisions and revocations) for a task,
	// newest first.
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.HumanGateDecision, error)
}

// ArtifactRepository manages persistence for artifacts.
type ArtifactRepository interface {
	Create(ctx context.Context, artifact *domain.Artifact) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Artifact, error)
	// GetByIDInWorkspace is like GetByID but returns nil when the artifact's task
	// does not belong to workspaceID — used as a defense-in-depth ownership check.
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error)
	// ReserveTaskBytes atomically holds size bytes on the task for an upload in
	// flight, only when the task's artifacts, live reservations and size stay
	// within maxTaskBytes; it returns false and the bytes already held when
	// they do not. The reservation stops counting after ttl.
	ReserveTaskBytes(ctx context.Context, reservationID, taskID uuid.UUID, size, maxTaskBytes int64, ttl time.Duration) (bool, int64, error)
	// CreateFromReservation inserts the artifact and drops its reservation
	// atomically, only while the reservation is live; otherwise it writes
	// nothing and returns ErrArtifactReservationExpired.
	CreateFromReservation(ctx context.Context, reservationID uuid.UUID, artifact *domain.Artifact) error
	// ReleaseReservation drops a reservation whose upload did not land.
	ReleaseReservation(ctx context.Context, reservationID uuid.UUID) error
	// UpdateMetadata overwrites the JSONB metadata column for a single artifact.
	UpdateMetadata(ctx context.Context, id uuid.UUID, metadata json.RawMessage) error
}

// ErrArtifactReservationExpired reports that an upload finished after its
// reservation stopped counting against the task's limit, so the artifact was
// not recorded: another upload may already have been granted that room.
var ErrArtifactReservationExpired = errors.New("artifact reservation expired")

// DocumentRepository manages persistence for project documents. Every read here
// hides soft-deleted rows; only Create and Update write.
type DocumentRepository interface {
	Create(ctx context.Context, doc *domain.Document) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Document, error)
	// GetByIDInWorkspace is like GetByID but returns nil when the document's
	// project does not belong to workspaceID — the defense-in-depth ownership
	// check behind the /documents/:doc_id routes.
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Document, error)
	// GetByPathInProject resolves a slug path — ["architecture", "adr", "adr-004"]
	// — to the document it names, walking down from the project's top level. It
	// returns the document, or nil with the number of segments that did resolve so
	// the caller can say where the path went wrong instead of only that it did.
	//
	// Live rows only, at every level: a soft-deleted document is not a step you can
	// walk through, and its slug is free for a sibling to take.
	GetByPathInProject(ctx context.Context, projectID uuid.UUID, segments []string) (doc *domain.Document, resolvedDepth int, err error)
	// GetByPathAlias returns the live document a former path was recorded for
	// when that document (or an ancestor) was moved, or nil when the path was
	// never vacated or its document has since been deleted. path is the
	// normalized slash-joined slug path. It does NOT check the live tree: callers
	// walk that first, because a live document at a path always wins.
	GetByPathAlias(ctx context.Context, projectID uuid.UUID, path string) (*domain.Document, error)
	// FindLiveBySlug lists up to limit live documents in the project whose own
	// slug is slug, at any depth, each with its current full slug path, ordered
	// by path.
	FindLiveBySlug(ctx context.Context, projectID uuid.UUID, slug string, limit int) ([]DocumentPathHit, error)
	// PathOf returns the current full slug path ("specs/threat-model") of a live
	// document, or "" when there is no live document with that id.
	PathOf(ctx context.Context, id uuid.UUID) (string, error)
	// Update writes title, parent_id, position, updated_at and the updated_by
	// pair. Nothing else on a document is mutable: the body is in object storage,
	// and project_id and slug are what its siblings are unique against.
	//
	// expectedVersion, when non-nil, makes the write conditional: the UPDATE only
	// matches a row still at that version, and a row that has moved on is left
	// untouched and reported as ErrDocumentVersionMismatch. The compare and the
	// write are one statement on purpose — a service that read the version and
	// then wrote would leave open exactly the window the check exists to close.
	//
	// bumpVersion sets version = version + 1 in the same statement. It is passed
	// rather than inferred because only the caller knows whether this write
	// touched the document's content: a move in the tree must not bump.
	//
	// When the write changes parent_id, the old full slug path of the document
	// and of every live descendant is recorded as a path alias pointing at that
	// document, in the same transaction as the UPDATE — see GetByPathAlias. A
	// write that leaves parent_id as it was records nothing.
	//
	// Returns the version the row now carries. On ErrDocumentVersionMismatch that
	// is the version actually stored, which is what the caller has to be told to
	// be able to retry.
	Update(ctx context.Context, doc *domain.Document, expectedVersion *int, bumpVersion bool) (version int, err error)
	// SoftDelete stamps deleted_at, freeing the slug for a new sibling, and
	// records who did it: a delete is a change to the row, and "last updated by"
	// has to survive a restore to be worth anything.
	SoftDelete(ctx context.Context, id uuid.UUID, at time.Time, by uuid.UUID, byType domain.ActorType) error
	ListByProject(ctx context.Context, projectID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Document], error)
	// HasAncestor reports whether ancestorID appears above docID in the parent
	// chain. Re-parenting uses it to refuse the cycles that would otherwise
	// detach a subtree from every listing that walks down from the roots.
	HasAncestor(ctx context.Context, docID, ancestorID uuid.UUID) (bool, error)
	// SubtreeInProject returns rootID and its live descendants within
	// projectID, in deterministic depth-first order: preorder, siblings by
	// Position with the same (position, created_at, id) tiebreak
	// ListByProject uses. Two calls against an unchanged tree return the same
	// order — export.WalkExportTree relies on that for a stable export.
	//
	// project_id is checked on every row the walk considers, not only the
	// root: a document whose parent_id merely points into this tree but whose
	// own project_id differs (a row written directly to the table — the
	// API's own requireParentInProject already refuses this on write) cannot
	// enter the result by riding along on that pointer.
	//
	// Returns nil, nil (not an error) when rootID does not exist, is
	// soft-deleted, or does not belong to projectID.
	SubtreeInProject(ctx context.Context, rootID, projectID uuid.UUID) ([]domain.Document, error)
	// GetBySourceInProject finds a copy by its origin — (project_id, source_share,
	// source_path), the partial unique index migration 20260820110 enforces for
	// every non-'own' row (uq_documents_source). Nil, nil when no such copy
	// exists. This is what makes mounting a share idempotent: a re-run only
	// creates the files-index entries that have no row yet, instead of walking
	// the whole share into duplicates every time it runs.
	GetBySourceInProject(ctx context.Context, projectID uuid.UUID, sourceShare, sourcePath string) (*domain.Document, error)
	// ListLiveCopiesByShare returns every live copy in projectID that came from
	// sourceShare, regardless of path — SyncMount's archive pass walks this list
	// against a fresh files-index to find copies whose source file no longer
	// exists. Deliberately NOT filtered by path here: which paths are gone is a
	// decision about one index snapshot, not a property of the rows, so it stays
	// with the caller that holds the snapshot.
	ListLiveCopiesByShare(ctx context.Context, projectID uuid.UUID, sourceShare string) ([]domain.Document, error)
	// CreateExternalCopy inserts a document whose source_kind is not 'own'.
	// Create's own INSERT list omits source_kind and its four companions on
	// purpose — see DocumentRepo.Create — relying on the column's DEFAULT 'own'
	// for the only kind that method ever produces. A copy has to write all five
	// explicitly (the CHECK constraint requires it), so it needs a distinct
	// INSERT rather than a branch inside Create.
	CreateExternalCopy(ctx context.Context, doc *domain.Document) error
	// RefreshSyncedCopy stamps a copy as checked-against-its-source as of
	// syncedAt, recording the hash observed at that check. bumpVersion is true
	// only when the body was actually rewritten alongside this call — the
	// caller already knows whether the hash changed (that decision is made once,
	// by whoever calls this, and is not re-derived here from the two hashes).
	RefreshSyncedCopy(ctx context.Context, id uuid.UUID, sourceSHA256 string, syncedAt time.Time, bumpVersion bool) (version int, err error)
	// SetEmbedSyncedSHA256 stamps the embed pass's dedup marker: the source hash
	// of the body whose image embeds have been imported as attachments. Refused
	// on an own document for the same reason RefreshSyncedCopy is.
	SetEmbedSyncedSHA256(ctx context.Context, id uuid.UUID, sha256 string) error
	// SetSearchText stores the copy of the body that the full-text index is built
	// from. Called after the body reaches object storage, never instead of it —
	// S3 stays canonical and this is only what makes the row findable.
	//
	// Its own method rather than a column on Update: the text can be megabytes,
	// and threading it through the row struct would put it in every read that
	// scans one.
	SetSearchText(ctx context.Context, documentID uuid.UUID, text string) error
	// SearchInProject ranks the project's live documents against a query, over
	// title AND content. workspaceID is the tenancy check, the same one
	// GetByIDInWorkspace applies: a project id alone is not proof of ownership.
	SearchInProject(ctx context.Context, projectID, workspaceID uuid.UUID, query string, limit int) ([]domain.DocumentSearchHit, error)
}

// DocumentPathHit is a live document id with its current full slug path.
type DocumentPathHit struct {
	ID   uuid.UUID `db:"id"`
	Path string    `db:"path"`
}

// ErrDocumentVersionMismatch reports that a conditional document write found the
// row at a version other than the one the caller expected, so nothing was
// written. DocumentRepository.Update returns the version actually stored
// alongside it.
//
// A sentinel rather than a typed error carrying the number, because the number is
// already in the other return value and two copies of it could disagree.
var ErrDocumentVersionMismatch = errors.New("document version mismatch")

// DocumentAttachmentRepository manages persistence for the files uploaded into a
// document. Every read here hides soft-deleted rows; only Create writes.
//
// There is no Update: nothing about an attachment is mutable. The name is what was
// uploaded, and the storage key is derived from the immutable id — a rename that
// moved the key would orphan the object it used to name.
type DocumentAttachmentRepository interface {
	Create(ctx context.Context, att *domain.DocumentAttachment) error
	// GetByIDInWorkspace returns nil when the attachment's document belongs to a
	// project outside workspaceID, or when either row is soft-deleted. Callers
	// answer 404 on nil, so a stranger's id and a nonexistent one look the same.
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.DocumentAttachment, error)
	ListByDocument(ctx context.Context, documentID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.DocumentAttachment], error)
	// ListLiveByDocument is ListByDocument unpaginated: the embed sync's
	// currency pass reads a document's imported attachments (a handful) every
	// mount sync, and paging a bounded set it always fully consumes is a
	// pagination neither side means.
	ListLiveByDocument(ctx context.Context, documentID uuid.UUID) ([]domain.DocumentAttachment, error)
	// GetLiveBySourcePath returns the one live attachment imported from
	// sourcePath into documentID, or nil — the read side of the
	// uq_document_attachments_source partial unique index.
	GetLiveBySourcePath(ctx context.Context, documentID uuid.UUID, sourcePath string) (*domain.DocumentAttachment, error)
	// SoftDelete stamps deleted_at. The stored object is deliberately left alone —
	// see documentAttachmentService.Delete.
	SoftDelete(ctx context.Context, id uuid.UUID, at time.Time) error
	// Replace retires the live attachment oldID and inserts att in ONE
	// transaction: either the document ends up with the new live row, or the old
	// one is untouched. Two separate writes left a window where the retire had
	// landed and the insert had not, and a failed compensating insert then left
	// the document with no live attachment at all.
	Replace(ctx context.Context, oldID uuid.UUID, att *domain.DocumentAttachment, at time.Time) error
}

// DocumentCommentFilter narrows a document's comment listing.
type DocumentCommentFilter struct {
	// IncludeResolved keeps resolved threads in the result. It defaults to false
	// — a resolved thread is one somebody deliberately put away, and the reading
	// view is the default one — and it filters by THREAD, not by comment: a
	// resolved root takes its replies with it, or a listing would show answers to
	// a question that is no longer there.
	//
	// Same shape and same default as CommentFilter.IncludeInternal.
	IncludeResolved bool
}

// DocumentCommentRepository manages persistence for comments anchored to a
// document's text. Every read here hides soft-deleted rows.
type DocumentCommentRepository interface {
	Create(ctx context.Context, comment *domain.DocumentComment) error
	// GetByID ignores tenancy and is only for the checks that already have a
	// tenant-scoped object in hand — validating that a reply's parent lives on
	// the same document. Never call it with an id straight off the wire.
	GetByID(ctx context.Context, id uuid.UUID) (*domain.DocumentComment, error)
	// GetByIDInWorkspace returns nil when the comment's document belongs to a
	// project outside workspaceID, or when any row in that chain is soft-deleted.
	// Callers answer 404 on nil, so a stranger's id and a nonexistent one look
	// the same.
	GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.DocumentComment, error)
	// Update writes body, the resolution triple and updated_at — the whole of
	// what is mutable. The anchor is not: it records what the comment was written
	// about, and rewriting it would relabel the past.
	Update(ctx context.Context, comment *domain.DocumentComment) error
	// SoftDelete stamps deleted_at on the comment and, when it is a thread root,
	// on its replies in the same statement: a reply that outlived the comment it
	// answers is an answer to nothing.
	SoftDelete(ctx context.Context, id uuid.UUID, at time.Time) error
	ListByDocument(ctx context.Context, documentID uuid.UUID, filter DocumentCommentFilter, pg pagination.Params) (*pagination.Page[domain.DocumentComment], error)
	// ListAnchorsByDocument returns the anchor of every live comment on the
	// document that has one, resolved threads included. It is the input to the
	// re-anchoring pass that runs after the body is rewritten, so it is not
	// paginated and not filtered: an anchor left out of the pass is an anchor
	// left pointing at whatever now occupies its old offsets, and "resolved"
	// describes a conversation, not whether its offsets may lie.
	ListAnchorsByDocument(ctx context.Context, documentID uuid.UUID) ([]DocumentCommentAnchorRow, error)
	// UpdateAnchorPositions moves each listed comment's offsets to where its
	// quote now sits, or nulls them when it no longer sits anywhere. One
	// statement for the whole document: a per-row loop could be interrupted
	// half-way and leave some rows describing the new body and some the old,
	// which is worse than either, and impossible to tell apart from both.
	UpdateAnchorPositions(ctx context.Context, positions []DocumentCommentAnchorPosition) error
}

// DocumentCommentAnchorRow is one comment's anchor, with the id needed to write
// it back. Just the anchor: the re-anchoring pass has no use for the body, the
// author or the resolution triple, and a document with a hundred comments should
// not pull a hundred bodies through to move five offsets.
type DocumentCommentAnchorRow struct {
	ID     uuid.UUID `db:"id"`
	Exact  string    `db:"anchor_exact"`
	Prefix *string   `db:"anchor_prefix"`
	Suffix *string   `db:"anchor_suffix"`
	Start  *int      `db:"anchor_start"`
	End    *int      `db:"anchor_end"`
}

// DocumentCommentAnchorPosition is where one comment's anchor should now sit.
//
// Start and End are nil together to orphan it. The pair is nil-or-both by the
// same schema check that governs the columns, so a caller cannot express
// "orphaned, and here are the offsets" — the state the flag-shaped design would
// have allowed and this one cannot.
type DocumentCommentAnchorPosition struct {
	ID     uuid.UUID
	Prefix string
	Suffix string
	Start  *int
	End    *int
}

// MentionFilter holds filtering options for listing mention records.
type MentionFilter struct {
	Seen      *bool
	Since     *time.Time
	ProjectID *uuid.UUID
	// WorkspaceID scopes the result to one workspace, joined in through the
	// mention's task/document -> project -> workspace chain. A pointer, like
	// the other optional fields, but the handler-level parseMentionFilter
	// never leaves it nil: an optional workspace_id would let the caller keep
	// not sending it, and the defect this exists to fix would survive the
	// query-layer change unnoticed.
	WorkspaceID *uuid.UUID
	Limit       int
	// Viewer is who the inbox is served to: only mentions on projects the
	// viewer may still open are listed (the same per-row rule as
	// CommentViewFilter.Viewer on ListByAuthor). The zero viewer gets none.
	Viewer domain.ProjectViewer
}

// CommentMentionRepository manages persistence for comment_mentions rows.
type CommentMentionRepository interface {
	InsertBatch(ctx context.Context, mentions []domain.CommentMention) error
	List(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, filter MentionFilter) ([]domain.CommentMentionView, error)
	MarkSeen(ctx context.Context, commentID, mentionedID uuid.UUID) error
	// CountUnseen is scoped to one workspace, the same join List uses for
	// WorkspaceID — the badge and the list must agree on which workspace they
	// are counting, or a caller viewing an empty workspace sees a nonzero
	// badge for mentions the list on the same page never shows.
	CountUnseen(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, workspaceID uuid.UUID, viewer domain.ProjectViewer) (int64, error)
}

// CommentDeliveryOutcomeRepository manages persistence for
// comment_delivery_outcomes rows — one verdict per @-addressed handle on a
// comment, including handles that resolved to nobody.
//
// Separate from CommentMentionRepository on purpose. That one is the Mention
// feed and is keyed on a resolved recipient id; this one is the delivery
// record and is keyed on the handle as written, which is the only key that
// survives a handle resolving to nothing.
type CommentDeliveryOutcomeRepository interface {
	InsertBatch(ctx context.Context, rows []domain.CommentDeliveryOutcome) error
	MarkFailed(ctx context.Context, commentID uuid.UUID, slug, kind, reason string) error
	ListByCommentIDs(ctx context.Context, commentIDs []uuid.UUID) (map[uuid.UUID][]domain.CommentDeliveryOutcome, error)
}

// DocumentCommentMentionRepository manages persistence for
// document_comment_mentions rows.
//
// Deliberately the same four operations as CommentMentionRepository, over the
// same MentionFilter: a mention on a document page and a mention on a task are
// the same thing to whoever was named, and the read side should not be two
// different shapes because the write side has two parent tables.
type DocumentCommentMentionRepository interface {
	InsertBatch(ctx context.Context, mentions []domain.DocumentCommentMention) error
	List(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, filter MentionFilter) ([]domain.DocumentCommentMentionView, error)
	MarkSeen(ctx context.Context, commentID, mentionedID uuid.UUID) error
	CountUnseen(ctx context.Context, mentionedID uuid.UUID, mentionedKind string, workspaceID uuid.UUID) (int64, error)
}

// DocumentWatchRepository manages document subscriptions and the pending
// change-notices that make coalescing possible.
//
// The two live behind one interface because they are one feature: a notice is
// only ever created for a document somebody might be watching, and it is only
// ever read in order to find out who.
type DocumentWatchRepository interface {
	// Subscribe records a subscription. An automatic source (author, commenter)
	// must not resurrect a muted row — that is what makes unsubscribing stick —
	// so `force` is set only by the explicit Watch button.
	Subscribe(ctx context.Context, w domain.DocumentWatcher, force bool) error

	// Unsubscribe mutes the caller's subscription, creating the tombstone row if
	// none existed. Reports whether anything is now muted for this principal.
	Unsubscribe(ctx context.Context, documentID, watcherID uuid.UUID, watcherKind string) error

	// GetState answers "am I watching this, and how many others are".
	GetState(ctx context.Context, documentID, watcherID uuid.UUID, watcherKind string) (*domain.DocumentWatchState, error)

	// ListLiveWatchers returns the document's non-muted watchers.
	ListLiveWatchers(ctx context.Context, documentID uuid.UUID) ([]domain.DocumentWatcher, error)

	// RecordChange folds one edit into the open notice for (document, actor),
	// opening one if there is none. This is the write that a hundred autosaves
	// collapse into a hundred UPDATEs of a single row.
	RecordChange(ctx context.Context, n domain.DocumentChangeNotice) error

	// ClaimPendingNotices atomically takes ownership of the notices whose actor
	// has been quiet since `quietBefore` and that nobody else has claimed.
	//
	// Atomic claim rather than select-then-update: two API replicas run this
	// sweeper, and a non-atomic read would let both dispatch the same notice.
	ClaimPendingNotices(ctx context.Context, quietBefore time.Time, limit int) ([]domain.DocumentChangeNotice, error)

	// FinishNotice records the outcome of a dispatch: how many principals were
	// told, and why nobody was if that is the answer.
	FinishNotice(ctx context.Context, id uuid.UUID, recipients int, dispatchErr string) error
}

// GatePredicateLogRepository is the append-only record of gate-arming predicate
// evaluations. No Update, no Delete: a refusal must not be editable
// into an allow after the fact.
type GatePredicateLogRepository interface {
	Record(ctx context.Context, entry *domain.GatePredicateLogEntry) error
	CountByOutcome(ctx context.Context, since time.Time) (map[domain.GatePredicateOutcome]int, error)
}

// DocumentChunkRepository is the recall index over Mesh Docs (table
// document_chunks). Search methods return doc chunks shaped as
// ScoredMemory with SourceType=doc so they can join the recall pipeline.
type DocumentChunkRepository interface {
	// ReplaceChunks swaps a document's chunk set in one transaction. A write
	// carrying a version older than the stored one is a no-op (an out-of-order
	// async index must not overwrite a newer one).
	ReplaceChunks(ctx context.Context, documentID, projectID uuid.UUID, version int, chunks []domain.DocumentChunk) error
	DeleteByDocument(ctx context.Context, documentID uuid.UUID) error
	// PurgeDeleted removes chunks of soft-deleted documents; returns rows removed.
	PurgeDeleted(ctx context.Context) (int64, error)
	// FullTextSearch and VectorSearch return only chunks the viewer may see (member of
	// the document's project, or AllProjects) and never chunks of a project excluded
	// from the index. Both are predicates in SQL, not a post-filter, so the arm's
	// truncation budget is spent on eligible rows.
	FullTextSearch(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, query string, viewer domain.DocViewer, limit int) ([]domain.ScoredMemory, error)
	VectorSearch(ctx context.Context, queryVec []float32, wsID uuid.UUID, projID *uuid.UUID, viewer domain.DocViewer, limit int) ([]domain.ScoredMemory, error)
	// ProjectIndexable reports whether the project's documents belong in the recall
	// index at all (false for scratch/probe projects).
	ProjectIndexable(ctx context.Context, projectID uuid.UUID) (bool, error)
	// ListStale returns live documents of the workspace (optionally one project)
	// with no chunk set at their current version.
	ListStale(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, limit int) ([]domain.Document, error)
	Status(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID) (domain.DocIndexStatus, error)
}
