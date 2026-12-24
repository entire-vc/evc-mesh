package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

type opsPrechangeCompletionTest struct {
	t                    *testing.T
	f                    *runtimeHTTP
	ship, record, verify string
	owner                map[string]string
	admin                map[string]string
	reviewer             map[string]string
	wrongReviewerGrant   map[string]string
	protected            map[string]string
	writerGrant          uuid.UUID
	claim                domain.RuntimeOpsPrechangeCompletionInput
}

func newOpsPrechangeCompletionTest(t *testing.T, f *runtimeHTTP, route, query string, owner map[string]string, reserved domain.RuntimeReservation, admin map[string]string, reviewerKey string) *opsPrechangeCompletionTest {
	t.Helper()
	_, grant, writerKey := registerRuntimeTestAgent(t, f, "Protected completion writer")
	f.runtimeRepo.WithOpsPrechangeCompletionWriter(grant.String())
	return &opsPrechangeCompletionTest{
		t: t, f: f, ship: route + "/ops-prechange-ship" + query, record: route + "/ops-prechange-completion" + query,
		verify: route + "/ops-prechange-completion/verify" + query, owner: owner, admin: admin,
		reviewer:           map[string]string{"X-Agent-Key": reviewerKey},
		wrongReviewerGrant: map[string]string{"X-Test-Agent": reserved.AgentID.String(), "X-Test-Agent-Workspace": f.receiver.String(), "X-Test-Agent-Grant": uuid.NewString()},
		protected:          map[string]string{"X-Agent-Key": writerKey}, writerGrant: grant,
		claim: domain.RuntimeOpsPrechangeCompletionInput{
			RuntimeOpsPrechangeCompletionPins: domain.RuntimeOpsPrechangeCompletionPins{
				ShipCommentID: uuid.New(),
				RuntimeOpsPrechangeReviewPins: domain.RuntimeOpsPrechangeReviewPins{
					TaskID: reserved.TaskID, RequestID: strings.Repeat("a", 64),
					PermitRequestID: *reserved.CheckoutRequestID, ReviewerID: reserved.AgentID,
					NativeSessionID: uuid.New(), CriteriaSHA256: strings.Repeat("b", 64),
					Subject: domain.RuntimeOpsPrechangeSubject{
						Commit: strings.Repeat("c", 40), BaseCommit: strings.Repeat("d", 40), DiffSHA256: strings.Repeat("e", 64),
						Files: map[string]string{"scripts/check": strings.Repeat("f", 64)},
					},
				},
			},
			GateEndSucceeded: true, ReleaseID: uuid.New(), ShipBodySHA256: strings.Repeat("1", 64),
		},
	}
}

func (c *opsPrechangeCompletionTest) call(method, route string, input any, auth map[string]string, status int, reason string) domain.RuntimeOpsPrechangeCompletion {
	c.t.Helper()
	var receipt domain.RuntimeOpsPrechangeCompletion
	wire, err := json.Marshal(input)
	require.NoError(c.t, err)
	code, _, raw := c.f.do(method, route, string(wire), auth)
	require.Equal(c.t, status, code, raw)
	if reason != "" {
		require.Contains(c.t, raw, reason)
	}
	if status == http.StatusOK {
		require.NoError(c.t, json.Unmarshal([]byte(raw), &receipt))
		require.Equal(c.t, domain.RuntimeOpsPrechangeCompletionV1, receipt.Schema)
	}
	return receipt
}

func (c *opsPrechangeCompletionTest) checkUnreleased() {
	c.t.Helper()
	c.publish(c.shipInput(c.claim), c.reviewer, http.StatusConflict, "ops_prechange_completion_terminal_release_required")
	c.call(http.MethodPut, c.record, c.claim, c.protected, http.StatusConflict, "ops_prechange_completion_terminal_release_required")
	c.call(http.MethodPost, c.verify, c.claim.RuntimeOpsPrechangeCompletionPins, c.owner, http.StatusConflict, "ops_prechange_completion_terminal_release_required")
}

func (c *opsPrechangeCompletionTest) checkReleased(released domain.RuntimeReservation) {
	c.t.Helper()
	t := c.t
	claim := c.claim
	claim.ReleaseID = released.ReleaseReceipt.ReleaseID
	taskRepo := postgres.NewTaskRepo(c.f.db)
	source, err := taskRepo.GetByID(t.Context(), claim.TaskID)
	require.NoError(t, err)
	wrongTask := *source
	wrongTask.ID = uuid.New()
	require.NoError(t, taskRepo.Create(t.Context(), &wrongTask, nil))
	publication := c.shipInput(claim)
	c.checkSHIPRefusals(publication, released.ReservationID, wrongTask.ID)
	c.checkOrdinaryComments(released.ReservationID, claim, publication)
	publication, published := c.publishCompetingSHIPs(publication)
	claim.ShipCommentID = published.ShipCommentID
	body := publication.Body
	sum := sha256.Sum256([]byte(body))
	claim.ShipBodySHA256 = hex.EncodeToString(sum[:])
	pins := claim.RuntimeOpsPrechangeCompletionPins

	c.call(http.MethodPost, c.verify, pins, c.owner, http.StatusConflict, "ops_prechange_completion_missing")
	for _, auth := range []map[string]string{c.owner, c.reviewer, c.admin} {
		c.call(http.MethodPut, c.record, claim, auth, http.StatusForbidden, "")
	}
	c.f.runtimeRepo.WithOpsPrechangeCompletionWriter("")
	c.call(http.MethodPut, c.record, claim, c.protected, http.StatusForbidden, "ops_prechange_completion_writer_required")
	c.f.runtimeRepo.WithOpsPrechangeCompletionWriter(c.writerGrant.String())
	c.call(http.MethodPut, c.record, map[string]string{"local_sqlite_state": "completed", "gate_phase": "end-done"},
		c.protected, http.StatusBadRequest, "invalid runtime request")
	badRelease := claim
	badRelease.ReleaseID = uuid.New()
	c.call(http.MethodPut, c.record, badRelease, c.protected, http.StatusConflict, "ops_prechange_completion_release_mismatch")
	noEnd := claim
	noEnd.GateEndSucceeded = false
	c.call(http.MethodPut, c.record, noEnd, c.protected, http.StatusBadRequest, "invalid ops-prechange completion")

	noSHIP := claim
	nonSHIPBody := strings.Replace(body, "Verify: SHIP", "Verify: DO-NOT-SHIP", 1)
	sum = sha256.Sum256([]byte(nonSHIPBody))
	noSHIP.ShipBodySHA256 = hex.EncodeToString(sum[:])
	_, err = c.f.db.Exec(`UPDATE comments SET body=$2 WHERE id=$1`, claim.ShipCommentID, nonSHIPBody)
	require.NoError(t, err)
	c.call(http.MethodPut, c.record, claim, c.protected, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	c.call(http.MethodPut, c.record, noSHIP, c.protected, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	_, err = c.f.db.Exec(`UPDATE comments SET body=$2 WHERE id=$1`, claim.ShipCommentID, body)
	require.NoError(t, err)

	otherAttempt := claim
	otherAttempt.Subject.BaseCommit = ""
	c.call(http.MethodPut, c.record, otherAttempt, c.protected, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	recorded := c.call(http.MethodPut, c.record, claim, c.protected, http.StatusOK, "")
	require.Equal(t, released.ReservationID, recorded.ReservationID)
	require.Equal(t, released.CheckoutGeneration, recorded.CheckoutGeneration)
	require.Equal(t, released.ConsumeReceipt.ReceiptID, recorded.ConsumeReceiptID)
	require.Equal(t, released.ReleaseReceipt.ReleasedAt, recorded.ReleasedAt)
	require.Equal(t, claim, recorded.RuntimeOpsPrechangeCompletionInput)
	require.Equal(t, recorded, c.call(http.MethodPut, c.record, claim, c.protected, http.StatusOK, ""))
	for _, auth := range []map[string]string{c.owner, c.reviewer} {
		require.Equal(t, recorded, c.call(http.MethodPost, c.verify, pins, auth, http.StatusOK, ""))
	}
	c.call(http.MethodPost, c.verify, pins, c.protected, http.StatusNotFound, "")
	c.call(http.MethodPost, c.verify, pins, c.admin, http.StatusForbidden, "")
	for _, test := range []struct {
		name   string
		change func(*domain.RuntimeOpsPrechangeCompletionPins)
	}{
		{"request", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.RequestID = strings.Repeat("2", 64) }},
		{"request", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.PermitRequestID = uuid.New() }},
		{"subject", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.Subject.Commit = strings.Repeat("2", 40) }},
		{"subject", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.Subject.BaseCommit = strings.Repeat("3", 40) }},
		{"subject", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.Subject.DiffSHA256 = strings.Repeat("4", 64) }},
		{"subject", func(p *domain.RuntimeOpsPrechangeCompletionPins) {
			p.Subject.Files = map[string]string{"scripts/check": strings.Repeat("5", 64)}
		}},
		{"criteria", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.CriteriaSHA256 = strings.Repeat("6", 64) }},
		{"reviewer", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.ReviewerID = uuid.New() }},
		{"session", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.NativeSessionID = uuid.New() }},
		{"task", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.TaskID = wrongTask.ID }},
		{"ship", func(p *domain.RuntimeOpsPrechangeCompletionPins) { p.ShipCommentID = uuid.New() }},
	} {
		expected := pins
		test.change(&expected)
		c.call(http.MethodPost, c.verify, expected, c.owner, http.StatusConflict, "ops_prechange_completion_"+test.name+"_mismatch")
	}
	c.call(http.MethodPost, c.verify, claim, c.owner, http.StatusBadRequest, "invalid runtime request")
	_, err = c.f.db.Exec(`UPDATE comments SET body='Verify: DO-NOT-SHIP' WHERE id=$1`, claim.ShipCommentID)
	require.NoError(t, err)
	c.call(http.MethodPost, c.verify, pins, c.owner, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	_, err = c.f.db.Exec(`UPDATE comments SET body=$2 WHERE id=$1`, claim.ShipCommentID, body)
	require.NoError(t, err)
	require.Equal(t, recorded, c.call(http.MethodPost, c.verify, pins, c.owner, http.StatusOK, ""))
	require.NoError(t, postgres.NewCommentRepo(c.f.db).Delete(t.Context(), claim.ShipCommentID))
	require.Equal(t, claim.ShipCommentID, c.publish(publication, c.reviewer, http.StatusOK, "").ShipCommentID)
	c.call(http.MethodPut, c.record, claim, c.protected, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	c.call(http.MethodPost, c.verify, pins, c.owner, http.StatusConflict, "ops_prechange_completion_ship_unlinked")
	t.Log("protected completion PUT and verify: 200 for exact current body, 409 for edited/deleted SHIP; publication replay still returns original UUID")
	_, err = c.f.db.Exec(`UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, c.writerGrant)
	require.NoError(t, err)
	c.call(http.MethodPut, c.record, claim, c.protected, http.StatusUnauthorized, "")
}
