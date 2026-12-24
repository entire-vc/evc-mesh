package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func (c *opsPrechangeCompletionTest) shipInput(claim domain.RuntimeOpsPrechangeCompletionInput) domain.RuntimeOpsPrechangeSHIPInput {
	c.t.Helper()
	pins := claim.RuntimeOpsPrechangeReviewPins
	files, err := json.Marshal(pins.Subject.Files)
	require.NoError(c.t, err)
	return domain.RuntimeOpsPrechangeSHIPInput{
		RuntimeOpsPrechangeSHIPPins: domain.RuntimeOpsPrechangeSHIPPins{RuntimeOpsPrechangeReviewPins: pins, ReleaseID: claim.ReleaseID},
		Body: fmt.Sprintf("Verify: SHIP @%s\nPRE-CHANGE active ops; request %s; native session %s\nBase: %s; Diff SHA256: %s\nFiles: %s\nCriteria SHA256: %s; reviewer: worker-b\nChecks passed.",
			pins.Subject.Commit, pins.RequestID, pins.NativeSessionID, pins.Subject.BaseCommit, pins.Subject.DiffSHA256, files, pins.CriteriaSHA256),
	}
}

func (c *opsPrechangeCompletionTest) publish(in domain.RuntimeOpsPrechangeSHIPInput, auth map[string]string, status int, reason string) domain.RuntimeOpsPrechangeSHIP {
	c.t.Helper()
	wire, err := json.Marshal(in)
	require.NoError(c.t, err)
	code, _, raw := c.f.do(http.MethodPost, c.ship, string(wire), auth)
	require.Equal(c.t, status, code, raw)
	var receipt domain.RuntimeOpsPrechangeSHIP
	if reason != "" {
		require.Contains(c.t, raw, reason)
	}
	if status == http.StatusOK || status == http.StatusCreated {
		require.NoError(c.t, json.Unmarshal([]byte(raw), &receipt))
		require.Equal(c.t, domain.RuntimeOpsPrechangeSHIPV1, receipt.Schema)
		require.NotEqual(c.t, uuid.Nil, receipt.ShipCommentID)
		require.Equal(c.t, status == http.StatusOK, receipt.Replayed)
	}
	return receipt
}

func (c *opsPrechangeCompletionTest) checkSHIPRefusals(in domain.RuntimeOpsPrechangeSHIPInput, reservation, wrongTask uuid.UUID) {
	c.t.Helper()
	for _, auth := range []map[string]string{c.owner, c.protected, c.admin, c.wrongReviewerGrant} {
		c.publish(in, auth, http.StatusForbidden, "")
	}
	for _, tc := range []struct {
		name   string
		change func(*domain.RuntimeOpsPrechangeSHIPInput)
	}{
		{"task", func(p *domain.RuntimeOpsPrechangeSHIPInput) { p.TaskID = wrongTask }},
		{"request", func(p *domain.RuntimeOpsPrechangeSHIPInput) { p.PermitRequestID = uuid.New() }},
		{"reviewer", func(p *domain.RuntimeOpsPrechangeSHIPInput) { p.ReviewerID = uuid.New() }},
		{"release", func(p *domain.RuntimeOpsPrechangeSHIPInput) { p.ReleaseID = uuid.New() }},
	} {
		wrong := in
		tc.change(&wrong)
		c.publish(wrong, c.reviewer, http.StatusConflict, "ops_prechange_completion_"+tc.name+"_mismatch")
	}
	wire, err := json.Marshal(in)
	require.NoError(c.t, err)
	wrongRoute := strings.Replace(c.ship, "/reservations/"+reservation.String()+"/", "/reservations/"+uuid.NewString()+"/", 1)
	code, _, raw := c.f.do(http.MethodPost, wrongRoute, string(wire), c.reviewer)
	require.Equal(c.t, http.StatusNotFound, code, raw)
	invalid := in
	invalid.Body = "Verify: DO-NOT-SHIP"
	c.publish(invalid, c.reviewer, http.StatusBadRequest, "invalid ops-prechange SHIP")
	c.requireSHIPCount(in, 0, 0)
	c.t.Log("mismatched task, reviewer, permit request and release: 409, zero comments and publications")
}

func (c *opsPrechangeCompletionTest) requireSHIPCount(in domain.RuntimeOpsPrechangeSHIPInput, comments, publications int) {
	c.t.Helper()
	var got int
	require.NoError(c.t, c.f.db.Get(&got, `SELECT count(*) FROM comments
 WHERE task_id=$1 AND author_id=$2 AND body=$3`, in.TaskID, in.ReviewerID, in.Body))
	require.Equal(c.t, comments, got, "stored comments")
	require.NoError(c.t, c.f.db.Get(&got, `SELECT count(*) FROM runtime_ops_prechange_ship_publications
 WHERE task_id=$1 AND reviewer_id=$2 AND body=$3`, in.TaskID, in.ReviewerID, in.Body))
	require.Equal(c.t, publications, got, "stored SHIP publications")
}

func (c *opsPrechangeCompletionTest) checkOrdinaryComments(reservation uuid.UUID, claim domain.RuntimeOpsPrechangeCompletionInput, in domain.RuntimeOpsPrechangeSHIPInput) {
	c.t.Helper()
	db := c.f.db
	comments := postgres.NewCommentRepo(db)
	h := NewCommentHandler(service.NewCommentService(comments, postgres.NewTaskRepo(db), postgres.NewActivityLogRepo(db)), nil)
	c.f.e.POST("/tasks/:task_id/comments", h.Create, mw.Idempotency(postgres.NewIdempotencyRepo(db), 16<<20))
	for _, key := range []string{"", "separate-ordinary-key"} {
		ordinary, _, raw := c.ordinaryComment(in.TaskID, in.Body, key)
		require.Equal(c.t, http.StatusCreated, ordinary, raw)
		var comment domain.Comment
		require.NoError(c.t, json.Unmarshal([]byte(raw), &comment))
		require.Equal(c.t, in.ReviewerID, comment.AuthorID)
		claim.ShipCommentID = comment.ID
		digest := sha256.Sum256([]byte(in.Body))
		claim.ShipBodySHA256 = hex.EncodeToString(digest[:])
		c.publish(in, c.reviewer, http.StatusConflict, "ops_prechange_ship_duplicate")
		c.call(http.MethodPut, c.record, claim, c.protected, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
		c.requireSHIPCount(in, 1, 0)
		stored, err := comments.GetByID(c.t.Context(), comment.ID)
		require.NoError(c.t, err)
		require.NotNil(c.t, stored)
		require.Equal(c.t, in.Body, stored.Body)
		if key == "" {
			c.checkLegacyCompletion(reservation, claim)
		} else {
			// The ordinary keyed write really has its own durable receipt.
			var written uuid.UUID
			require.NoError(c.t, db.Get(&written, `SELECT resource_id FROM idempotency_receipts
 WHERE actor_id=$1 AND task_id=$2 AND idem_key=$3 AND route='comment.create'`, in.ReviewerID, in.TaskID, key))
			require.Equal(c.t, comment.ID, written)
		}
		c.t.Logf("existing ordinary SHIP (keyed=%t): POST 409 ops_prechange_ship_duplicate, original %s", key != "", comment.ID)
		require.NoError(c.t, comments.Delete(c.t.Context(), comment.ID))
	}
}

func (c *opsPrechangeCompletionTest) checkLegacyCompletion(reservation uuid.UUID, claim domain.RuntimeOpsPrechangeCompletionInput) {
	c.t.Helper()
	wire, err := json.Marshal(claim)
	require.NoError(c.t, err)
	// Use the original write shape, so the migration default marks this as historical.
	_, err = c.f.db.Exec(`INSERT INTO runtime_ops_prechange_completions
 (reservation_id,workspace_id,claim,recorded_by,recorded_by_grant_id)
 SELECT $1,$2,$3::jsonb,agent_id,id FROM agent_workspace_grants WHERE id=$4`,
		reservation, c.f.receiver, string(wire), c.writerGrant)
	require.NoError(c.t, err)
	verified := c.call(http.MethodPost, c.verify, claim.RuntimeOpsPrechangeCompletionPins, c.owner, http.StatusOK, "")
	require.Equal(c.t, claim, verified.RuntimeOpsPrechangeCompletionInput)
	_, err = c.f.db.Exec(`DELETE FROM runtime_ops_prechange_completions WHERE reservation_id=$1`, reservation)
	require.NoError(c.t, err)
	c.t.Log("historical completion with ordinary SHIP: verify 200")
}

func (c *opsPrechangeCompletionTest) ordinaryComment(task uuid.UUID, body, key string) (status int, payload map[string]any, raw string) {
	c.t.Helper()
	wire, err := json.Marshal(map[string]string{"body": body})
	require.NoError(c.t, err)
	auth := maps.Clone(c.reviewer)
	auth[mw.HeaderIdempotencyKey] = key
	return c.f.do(http.MethodPost, "/tasks/"+task.String()+"/comments", string(wire), auth)
}

func (c *opsPrechangeCompletionTest) publishCompetingSHIPs(in domain.RuntimeOpsPrechangeSHIPInput) (domain.RuntimeOpsPrechangeSHIPInput, domain.RuntimeOpsPrechangeSHIP) {
	c.t.Helper()
	type result struct {
		in     domain.RuntimeOpsPrechangeSHIPInput
		status int
		raw    string
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	contender := in
	contender.Body += "\nSecond publisher."
	for _, candidate := range []domain.RuntimeOpsPrechangeSHIPInput{in, contender} {
		wire, err := json.Marshal(candidate)
		require.NoError(c.t, err)
		go func() {
			<-start
			status, _, raw := c.f.do(http.MethodPost, c.ship, string(wire), c.reviewer)
			results <- result{candidate, status, raw}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.status != http.StatusCreated {
		winner, loser = loser, winner
	}
	require.Equal(c.t, http.StatusCreated, winner.status, winner.raw)
	require.Equal(c.t, http.StatusConflict, loser.status, loser.raw)
	require.Contains(c.t, loser.raw, "ops_prechange_ship_conflict")
	var receipt domain.RuntimeOpsPrechangeSHIP
	require.NoError(c.t, json.Unmarshal([]byte(winner.raw), &receipt))
	require.Equal(c.t, domain.RuntimeOpsPrechangeSHIPV1, receipt.Schema)
	require.False(c.t, receipt.Replayed)
	c.requireSHIPCount(winner.in, 1, 1)
	c.requireSHIPCount(loser.in, 0, 0)
	replay := c.publish(winner.in, c.reviewer, http.StatusOK, "")
	require.Equal(c.t, receipt.ReservationID, replay.ReservationID)
	require.Equal(c.t, receipt.ShipCommentID, replay.ShipCommentID)
	stored, err := postgres.NewCommentRepo(c.f.db).GetByID(c.t.Context(), replay.ShipCommentID)
	require.NoError(c.t, err)
	require.NotNil(c.t, stored)
	require.Equal(c.t, winner.in.Body, stored.Body)
	require.Equal(c.t, winner.in.TaskID, stored.TaskID)
	require.Equal(c.t, winner.in.ReviewerID, stored.AuthorID)
	require.False(c.t, stored.IsInternal)
	require.Nil(c.t, stored.ParentCommentID)
	c.t.Logf("competing POSTs: 201 and 409 ops_prechange_ship_conflict, replay 200 same UUID %s", replay.ShipCommentID)

	code, _, raw := c.ordinaryComment(winner.in.TaskID, winner.in.Body, "unused-ordinary-key")
	require.Equal(c.t, http.StatusConflict, code, raw)
	require.Contains(c.t, raw, "ops_prechange_ship_duplicate")
	c.requireSHIPCount(winner.in, 1, 1)
	code, ordinary, raw := c.ordinaryComment(winner.in.TaskID, "Ordinary review note", "control")
	require.Equal(c.t, http.StatusCreated, code, raw)
	require.Equal(c.t, "Ordinary review note", ordinary["body"])
	controlID := uuid.MustParse(ordinary["id"].(string))
	comments := postgres.NewCommentRepo(c.f.db)
	control, err := comments.GetByID(c.t.Context(), controlID)
	require.NoError(c.t, err)
	require.NotNil(c.t, control)
	require.Equal(c.t, "Ordinary review note", control.Body)
	control.Body = winner.in.Body
	require.ErrorContains(c.t, comments.Update(c.t.Context(), control), "runtime reservation conflict")
	control, err = comments.GetByID(c.t.Context(), controlID)
	require.NoError(c.t, err)
	require.NotNil(c.t, control)
	require.Equal(c.t, "Ordinary review note", control.Body)
	c.t.Logf("ordinary duplicate POST: 409, ordinary non-SHIP POST: 201 and read-back %s", controlID)
	return winner.in, receipt
}

func registerRuntimeTestAgent(t *testing.T, f *runtimeHTTP, name string) (agentID, grantID uuid.UUID, key string) {
	t.Helper()
	agents := service.NewAgentService(postgres.NewAgentRepo(f.db), postgres.NewActivityLogRepo(f.db),
		postgres.NewWorkspaceRepo(f.db), postgres.NewUserRepo(f.db))
	registration, err := agents.Register(t.Context(), service.RegisterAgentInput{
		WorkspaceID: f.receiver, Name: name, AgentType: domain.AgentTypeCustom,
	})
	require.NoError(t, err)
	grant, err := postgres.NewAgentWorkspaceGrantRepo(f.db).GetByAgentAndWorkspace(t.Context(), registration.Agent.ID, f.receiver)
	require.NoError(t, err)
	require.NotNil(t, grant)
	return registration.Agent.ID, grant.ID, registration.APIKey
}
