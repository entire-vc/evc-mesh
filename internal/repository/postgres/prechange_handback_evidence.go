package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// prechangeCommitBaseURL returns the configured base URL for prechange
// delivery commit links (MESH_PRECHANGE_COMMIT_BASE_URL). Returns empty when
// unconfigured so prechange handback verification fails closed.
func prechangeCommitBaseURL() string {
	return strings.TrimSpace(os.Getenv("MESH_PRECHANGE_COMMIT_BASE_URL"))
}

var (
	prechangeVerdictLine  = regexp.MustCompile(`(?i)^(?:\*\*|__)?Verify:\s*(SHIP|HOLD|DO-NOT-SHIP|BLOCKED)\b`)
	prechangeVerdictHead  = regexp.MustCompile(`(?i)^(?:\*\*|__)?Verify:[ \t]*SHIP[ \t]*@([a-f0-9]{40})(?:$|[^[:alnum:]])`)
	prechangeBlockingLine = regexp.MustCompile(`(?im)^[ \t]*(?:\*\*|__)?Verify:[ \t]*(?:HOLD|DO-NOT-SHIP|BLOCKED)\b`)
	prechangeResultLine   = regexp.MustCompile(`(?m)^Prechange-ops-review:`)
)

type prechangeComment struct {
	ID        uuid.UUID        `db:"id"`
	AuthorID  uuid.UUID        `db:"author_id"`
	ActorType domain.ActorType `db:"author_type"`
	Body      string           `db:"body"`
	ChangedAt time.Time        `db:"changed_at"`
	Row       json.RawMessage  `db:"row"`
}

func prechangeVerdict(comments []prechangeComment, reviewer uuid.UUID) (uuid.UUID, string, time.Time, bool) {
	var verdictID uuid.UUID
	var head string
	var signedAt, blockedAt time.Time
	for _, c := range comments {
		// A newer blocking verdict on the task vetoes the handback. Only
		// the reviewer requesting handback can supply the SHIP that authorizes it.
		if c.ChangedAt.After(blockedAt) && prechangeBlockingLine.MatchString(c.Body) {
			blockedAt = c.ChangedAt
		}
		if c.ActorType != domain.ActorTypeAgent || c.AuthorID != reviewer {
			continue
		}
		first, rest, _ := strings.Cut(strings.TrimSpace(c.Body), "\n")
		if strings.HasPrefix(first, "Handed over to ") && strings.HasSuffix(strings.TrimSpace(first), ".") {
			first, _, _ = strings.Cut(strings.TrimSpace(rest), "\n")
		}
		first = strings.TrimSpace(first)
		if !prechangeVerdictLine.MatchString(first) {
			continue
		}
		if verdictID != uuid.Nil {
			// A tied decision cannot establish a single active verdict.
			if c.ChangedAt.Equal(signedAt) {
				return uuid.Nil, "", time.Time{}, false
			}
			continue
		}
		match := prechangeVerdictHead.FindStringSubmatch(first)
		if match == nil {
			return uuid.Nil, "", time.Time{}, false
		}
		verdictID, head, signedAt = c.ID, strings.ToLower(match[1]), c.ChangedAt
	}
	return verdictID, head, signedAt, verdictID != uuid.Nil && blockedAt.Before(signedAt)
}

type prechangeAssignment struct {
	ID          uuid.UUID        `db:"id"`
	ActorID     uuid.UUID        `db:"actor_id"`
	ActorType   domain.ActorType `db:"actor_type"`
	WorkspaceID uuid.UUID        `db:"workspace_id"`
	CreatedAt   time.Time        `db:"created_at"`
	Changes     json.RawMessage  `db:"changes"`
	Outcome     json.RawMessage  `db:"linked_outcome"`
}

func (a prechangeAssignment) isTypedHandoff(workspace, task, from, to uuid.UUID) bool {
	if a.ActorID != from || a.ActorType != domain.ActorTypeAgent || a.WorkspaceID != workspace {
		return false
	}
	var changes struct {
		Source      string                 `json:"source"`
		Kind        domain.TurnOutcomeKind `json:"outcome"`
		Assignee    uuid.UUID              `json:"assignee_id"`
		OutcomeID   *uuid.UUID             `json:"outcome_id"`
		InitiatorID *uuid.UUID             `json:"initiated_by_user_id"`
	}
	if json.Unmarshal(a.Changes, &changes) != nil || changes.Source != "typed-outcome" ||
		changes.Kind != domain.TurnOutcomeHandoff || changes.Assignee != to || changes.InitiatorID != nil {
		return false
	}
	if changes.OutcomeID == nil && string(a.Outcome) == "null" {
		// Historically the server published this activity after commit with
		// an independent id. The authenticated audit row is its typed anchor.
		return true
	}
	var linked domain.TurnOutcome
	return json.Unmarshal(a.Outcome, &linked) == nil && linked.ID != uuid.Nil &&
		(changes.OutcomeID == nil || *changes.OutcomeID == linked.ID) &&
		linked.TaskID == task && linked.AgentID == from && linked.Kind == domain.TurnOutcomeHandoff
}

func attestPrechangeHandback(ctx context.Context, tx *sqlx.Tx, task prechangeTask, taskID, workspaceID, reviewerID uuid.UUID) (*domain.PrechangeHandbackCandidate, error) {
	// The current assignee must also be the reviewer attested by the evidence below.
	if !task.AssigneeIsAgent || task.AssigneeID == nil || *task.AssigneeID != reviewerID {
		return nil, apierror.Forbidden("only the current agent assignee may perform this handback")
	}
	if task.Blocked {
		return nil, apierror.Conflict("task is not eligible for a lease-free handback")
	}
	var comments []prechangeComment
	err := tx.SelectContext(ctx, &comments, `SELECT c.id, c.author_id, c.author_type, c.body,
		GREATEST(c.created_at,c.updated_at) AS changed_at, to_jsonb(c) AS row
		FROM comments c WHERE c.task_id=$1 ORDER BY changed_at DESC, c.id`, taskID)
	if err != nil {
		return nil, err
	}
	verdictID, head, signedAt, ok := prechangeVerdict(comments, reviewerID)
	if !ok {
		return nil, apierror.Conflict("no active exact SHIP verdict from the reviewer")
	}
	var chain []prechangeAssignment
	err = tx.SelectContext(ctx, &chain, `SELECT a.id, a.actor_id, a.actor_type, a.workspace_id, a.created_at, a.changes,
		COALESCE(to_jsonb(o),'null'::jsonb) AS linked_outcome
		FROM activity_log a LEFT JOIN turn_outcomes o ON o.id=a.id
		WHERE a.entity_type='task' AND a.entity_id=$1 AND a.action='task.assigned'
		ORDER BY a.created_at DESC, a.id LIMIT 2`, taskID)
	if err != nil {
		return nil, err
	}
	if len(chain) != 2 || !chain[0].CreatedAt.After(chain[1].CreatedAt) || !chain[1].CreatedAt.After(signedAt) {
		return nil, apierror.Conflict("missing post-verdict typed assignment history")
	}
	owner := chain[0].ActorID
	if owner == uuid.Nil || owner == reviewerID ||
		(task.OriginalOwner != nil && (!task.OwnerIsAgent || *task.OriginalOwner != owner)) ||
		!chain[0].isTypedHandoff(workspaceID, taskID, owner, reviewerID) ||
		!chain[1].isTypedHandoff(workspaceID, taskID, reviewerID, owner) {
		return nil, apierror.Conflict("typed assignment history does not identify the original owner")
	}
	var assignable bool
	err = tx.GetContext(ctx, &assignable, `SELECT EXISTS (SELECT 1 FROM agents a
		JOIN project_members m ON m.agent_id=a.id AND m.project_id=$3
		WHERE a.id=$1 AND a.deleted_at IS NULL AND a.reader_project_id IS NULL
		  AND a.accepts_from <> '[]'::jsonb AND `+workspaceAgentSQL+`)`, owner, workspaceID, task.ProjectID)
	if err != nil {
		return nil, err
	}
	if !assignable {
		return nil, apierror.Conflict("the original owner cannot take assignments")
	}
	for _, c := range comments {
		if c.AuthorID == owner && c.ActorType == domain.ActorTypeAgent &&
			!c.ChangedAt.Before(signedAt) && prechangeResultLine.MatchString(c.Body) {
			return nil, apierror.Conflict("the owner supplied new PRE-CHANGE evidence")
		}
	}
	var links []vcsLinkRow
	err = tx.SelectContext(ctx, &links, `SELECT `+vcsLinkSelectCols+` FROM vcs_links
		WHERE task_id=$1 ORDER BY created_at DESC, id`, taskID)
	if err != nil {
		return nil, err
	}
	linkID := prechangeLink(links, head, reviewerID)
	if linkID == uuid.Nil {
		return nil, apierror.Conflict("no matching server-stamped prechange commit link")
	}
	raw, err := json.Marshal([]any{taskID, workspaceID, task, comments, chain, links})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return &domain.PrechangeHandbackCandidate{
		ReviewerID: reviewerID, OwnerID: owner,
		PrechangeHandbackRequest: domain.PrechangeHandbackRequest{
			PrechangeHandbackEvidence: domain.PrechangeHandbackEvidence{HeadSHA: head, VCSLinkID: linkID, VerdictCommentID: verdictID},
			TaskVersion:               task.Version, Snapshot: hex.EncodeToString(sum[:]),
		},
	}, nil
}

func prechangeLink(links []vcsLinkRow, head string, reviewer uuid.UUID) uuid.UUID {
	baseURL := prechangeCommitBaseURL()
	if baseURL == "" {
		return uuid.Nil
	}
	var id uuid.UUID
	var createdAt time.Time
	for _, row := range links {
		link := row.toDomain()
		if link.LinkType != domain.VCSLinkTypeCommit || link.Provider != domain.VCSProviderGitLab ||
			!strings.HasPrefix(link.URL, baseURL) || link.IsReviewSubject() || link.IsRelatesTo() {
			continue
		}
		// The newest delivery link must identify this exact commit.
		// Two delivery links written at the same time have no clear order.
		if id != uuid.Nil {
			if link.CreatedAt.Equal(createdAt) {
				return uuid.Nil
			}
			break
		}
		stamp := link.ShipSet()
		var shas struct {
			Head string `json:"head_sha"`
			Ship string `json:"ship_sha"`
		}
		if json.Unmarshal(link.Metadata, &shas) != nil || link.URL != baseURL+head ||
			link.ExternalID != head || shas.Ship != head || (shas.Head != "" && shas.Head != head) ||
			stamp == nil || stamp.ByType != string(domain.ActorTypeAgent) || stamp.ByID != reviewer.String() {
			return uuid.Nil
		}
		id, createdAt = link.ID, link.CreatedAt
	}
	return id
}
