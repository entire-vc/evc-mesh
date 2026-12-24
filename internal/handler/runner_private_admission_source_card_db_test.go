package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/privateadmission"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

// movePASourceEvidence relocates the canonical evidence, without copying a SHIP
// or changing the installer-owned GO, archive, policy or wire subject.
func movePASourceEvidence(t *testing.T, f *paFixture) uuid.UUID {
	t.Helper()
	source := uuid.New()
	_, err := f.db.Exec(`INSERT INTO tasks (id, project_id, status_id, title, priority, task_number,
		assignee_id, assignee_type, pre_review_assignee_id, pre_review_assignee_type, created_by, created_by_type)
		VALUES ($1, $2, $3, 'Source', 'high', 3, $4, 'agent', $4, 'agent', $4, 'agent')`,
		source, f.projID, f.statusID, f.outsider)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE comments SET task_id=$1 WHERE id=$2`, source, f.srCommID)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE vcs_links SET task_id=$1 WHERE task_id=$2`, source, f.owner)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE activity_log SET entity_id=$1 WHERE entity_id=$2`, source, f.owner)
	require.NoError(t, err)
	return source
}

func paSourcePreflightBody(t *testing.T, f *paFixture, admission privateadmission.AdmissionResponse) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema_version":              1,
		"expected_admission_sha256":   admission.AdmissionSHA256,
		"expected_admission_revision": admission.Revision,
		"expected_metadata_revision":  1,
		"observed_runtime":            map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
		"rollback_anchor_sha256":      strings.Repeat("a", 64),
	})
	require.NoError(t, err)
	return string(b)
}

func paSourceBeginBody(t *testing.T, f *paFixture, admission privateadmission.AdmissionResponse, preflight uuid.UUID) string {
	t.Helper()
	var begin map[string]any
	require.NoError(t, json.Unmarshal([]byte(paSourcePreflightBody(t, f, admission)), &begin))
	begin["preflight_receipt_id"] = preflight
	body, err := json.Marshal(begin)
	require.NoError(t, err)
	return string(body)
}

func TestRunnerPrivateAdmission_SourceCardDB(t *testing.T) {
	for _, mode := range []string{privateadmission.PolicyModeTest, privateadmission.PolicyModeProd} {
		for _, assignment := range []string{"same-card", "activity", "reviewer-field", "ship-set"} {
			t.Run(mode+"/"+assignment, func(t *testing.T) {
				f := newPAFixture(t, mode)
				source := f.owner
				if assignment != "same-card" {
					source = movePASourceEvidence(t, f)
				}
				if assignment == "reviewer-field" || assignment == "ship-set" {
					_, err := f.db.Exec(`DELETE FROM activity_log WHERE entity_id=$1`, source)
					require.NoError(t, err)
					if assignment == "reviewer-field" {
						// A card currently handed to its reviewer retains the source author
						// in pre_review_assignee_id; that provenance controls independence.
						_, err = f.db.Exec(`UPDATE tasks SET assignee_id=$1,reviewer_id=$1 WHERE id=$2`, f.reviewer, source)
					} else {
						_, err = f.db.Exec(`UPDATE vcs_links SET metadata=metadata || jsonb_build_object('ship_sha',$1::text,'ship_set',jsonb_build_object('by_id',$2::text)) WHERE task_id=$3`, f.srcSHA, f.reviewer.String(), source)
					}
					require.NoError(t, err)
				}
				rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "source-submit", f.issuer, nil, nil)
				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				var admission privateadmission.AdmissionResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &admission))
				require.Equal(t, f.reviewer, admission.ReviewerID)
				require.Equal(t, f.owner, admission.Subject.OwnerCardID)
				params := map[string]string{"admission_id": admission.AdmissionID.String()}

				// Re-read durable source-card provenance from the issuance receipt.
				var pinnedSource uuid.UUID
				require.NoError(t, f.db.Get(&pinnedSource, `SELECT (evidence_snapshot->>'source_card_id')::uuid FROM runner_private_admission_receipts WHERE id=$1`, admission.ReceiptID))
				require.Equal(t, source, pinnedSource)
				// Fresh repository instance re-reads both admission and canonical evidence.
				h := NewRunnerPrivateAdmissionHandler(postgres.NewRunnerPrivateAdmissionRepo(f.db, f.policy, f.store).WithClock(f.now))
				rec = f.call(h, h.GetAdmission, http.MethodGet, "/", "", "", f.installer, params, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var got privateadmission.AdmissionGetResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.True(t, got.EvidenceStatus.Valid, rec.Body.String())
				require.Equal(t, admission.AdmissionID, got.AdmissionID)
				require.Equal(t, f.owner, got.Subject.OwnerCardID)
				require.Empty(t, got.Operations)
				rec = f.call(h, h.Preflight, http.MethodPost, "/", paSourcePreflightBody(t, f, admission), "", f.installer, params, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var preflight privateadmission.PreflightResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preflight))
				require.True(t, preflight.Ready)
				require.Equal(t, admission.AdmissionID, preflight.AdmissionID)
				var count int
				require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admission_preflights WHERE admission_id=$1`, admission.AdmissionID))
				require.Equal(t, 1, count)
			})
		}
	}
}

func TestRunnerPrivateAdmission_SourceCardGuardsDB(t *testing.T) {
	mutations := []struct {
		name string
		sql  string
	}{
		// Complete static queries keep every mutation's four fixture parameters
		// typed, including the pins that a particular mutation does not use.
		{"foreign-workspace", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid), ws AS (
			INSERT INTO workspaces (id,name,slug,owner_id) VALUES (gen_random_uuid(),'Foreign',gen_random_uuid()::text,$4) RETURNING id
		), p AS (
			INSERT INTO projects (id,workspace_id,name,slug) SELECT gen_random_uuid(),id,'Foreign',gen_random_uuid()::text FROM ws RETURNING id
		) UPDATE tasks SET project_id=(SELECT id FROM p) WHERE id=$1`},
		{"deleted-source-card", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE tasks SET deleted_at=now() WHERE id=$1`},
		{"unassigned-reviewer", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) DELETE FROM activity_log WHERE entity_id=$1`},
		{"wrong-assigned-reviewer", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE activity_log SET action='task.updated',changes=jsonb_build_object('reviewer_id',jsonb_build_object('new',(SELECT assignee_id::text FROM tasks WHERE id=$1))) WHERE entity_id=$1`},
		{"assignment-on-install-card-only", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE activity_log SET entity_id=$2 WHERE entity_id=$1`},
		{"self-review-pre-review-author", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE tasks SET pre_review_assignee_id=$3 WHERE id=$1`},
		{"self-review-current-author", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE tasks SET pre_review_assignee_id=NULL,assignee_id=$3 WHERE id=$1`},
		{"missing-source-author", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE tasks SET pre_review_assignee_id=NULL,assignee_id=NULL WHERE id=$1`},
		{"installer-as-reviewer", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE comments SET author_id=(SELECT assignee_id FROM tasks WHERE id=$2) WHERE task_id=$1`},
		{"wrong-mr", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE vcs_links SET url='https://git.example.invalid/entire-vc/evc-mesh-runner/-/merge_requests/891',external_id='891' WHERE task_id=$1`},
		{"wrong-source-sha", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE vcs_links SET metadata=jsonb_set(metadata,'{head_sha}',to_jsonb(repeat('0',40))) WHERE task_id=$1`},
		{"wrong-merged-sha", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE vcs_links SET metadata=jsonb_set(metadata,'{merged_sha}',to_jsonb(repeat('0',40))) WHERE task_id=$1`},
		{"unmerged-mr", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE vcs_links SET status='open' WHERE task_id=$1`},
		{"mr-on-install-card-only", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE vcs_links SET task_id=$2 WHERE task_id=$1`},
		{"wrong-review-head", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE comments SET body='Verify: SHIP @' || repeat('0',40) WHERE task_id=$1`},
		{"deleted-comment", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) DELETE FROM comments WHERE task_id=$1`},
		{"install-go-on-source-card", `WITH pins AS (SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid) UPDATE comments SET task_id=$1 WHERE task_id=$2`},
	}
	for _, afterIssue := range []bool{false, true} {
		phase := "submit"
		if afterIssue {
			phase = "reverify"
		}
		for _, mutation := range mutations {
			t.Run(phase+"/"+mutation.name, func(t *testing.T) {
				f := newPAFixture(t, privateadmission.PolicyModeTest)
				source := movePASourceEvidence(t, f)
				// Every refusal has its own positive control on the same DB state.
				rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "guard-submit", f.issuer, nil, nil)
				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				var admission privateadmission.AdmissionResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &admission))
				params := map[string]string{"admission_id": admission.AdmissionID.String()}
				rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", paSourcePreflightBody(t, f, admission), "", f.installer, params, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var preflight privateadmission.PreflightResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preflight))

				_, err := f.db.Exec(mutation.sql, source, f.owner, f.reviewer, f.userID)
				require.NoError(t, err)
				expectedCode := privateadmission.CodePinMismatch
				switch mutation.name {
				case "unassigned-reviewer", "wrong-assigned-reviewer", "assignment-on-install-card-only", "self-review-pre-review-author", "self-review-current-author", "missing-source-author", "installer-as-reviewer":
					expectedCode = privateadmission.CodeActorNotAllowed
				case "install-go-on-source-card":
					expectedCode = privateadmission.CodeInstallAuthorizationMissing
					if afterIssue {
						expectedCode = privateadmission.CodeAdmissionRevoked
					}
				case "foreign-workspace", "deleted-source-card", "deleted-comment":
					if afterIssue {
						expectedCode = privateadmission.CodeAdmissionRevoked
					}
				}
				if !afterIssue {
					// Different but valid GO ID makes a fresh subject, avoiding submit
					// dedup/replay and exercising issuance validation again.
					goID := uuid.New()
					_, err = f.db.Exec(`INSERT INTO comments (id,task_id,author_id,author_type,body)
						SELECT $1,task_id,author_id,author_type,body FROM comments WHERE id=$2`, goID, f.goCommID)
					require.NoError(t, err)
					rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(func(m map[string]any) {
						m["install_authorization_comment_id"] = goID.String()
					}), "guard-rejected", f.issuer, nil, nil)
					require.Contains(t, []int{http.StatusConflict, http.StatusForbidden}, rec.Code, rec.Body.String())
					require.Equal(t, expectedCode, errCodeOf(t, rec), rec.Body.String())
					var count int
					require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id=$1`, f.wsID))
					require.Equal(t, 1, count)
				} else {
					rec = f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.installer, params, nil)
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					var got privateadmission.AdmissionGetResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
					require.False(t, got.EvidenceStatus.Valid, rec.Body.String())
					rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", paSourcePreflightBody(t, f, admission), "", f.installer, params, nil)
					require.Contains(t, []int{http.StatusConflict, http.StatusForbidden, http.StatusGone}, rec.Code, rec.Body.String())
					require.Equal(t, expectedCode, errCodeOf(t, rec), rec.Body.String())
					rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", paSourceBeginBody(t, f, admission, preflight.ReceiptID), "guard-begin", f.installer, params, nil)
					require.Equal(t, expectedCode, errCodeOf(t, rec), rec.Body.String())
				}
				var pending bool
				require.NoError(t, f.db.Get(&pending, `SELECT private_pending FROM installed_extensions WHERE extension_id='agent-runner'`))
				require.False(t, pending)
				var operations int
				require.NoError(t, f.db.Get(&operations, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id=$1`, admission.AdmissionID))
				require.Zero(t, operations)
			})
		}
	}
}

func TestRunnerPrivateAdmission_SourceCardBindingDB(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, edit := range []bool{false, true} {
			name := "move"
			if edit {
				name = "edit"
			}
			if legacy {
				name += "-legacy"
			}
			t.Run(name, func(t *testing.T) {
				f := newPAFixture(t, privateadmission.PolicyModeTest)
				if !legacy {
					movePASourceEvidence(t, f)
				}
				rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "binding-submit", f.issuer, nil, nil)
				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				var admission privateadmission.AdmissionResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &admission))
				params := map[string]string{"admission_id": admission.AdmissionID.String()}
				if legacy {
					// Recreate the digest written by the released same-card code.
					var c struct {
						Body      string    `db:"body"`
						UpdatedAt time.Time `db:"updated_at"`
					}
					require.NoError(t, f.db.Get(&c, `SELECT body,updated_at FROM comments WHERE id=$1`, f.srCommID))
					digest := privateadmission.CommentDigest(f.srCommID, f.reviewer, c.UpdatedAt, c.Body)
					_, err := f.db.Exec(`UPDATE runner_private_admissions SET source_review_digest=$1 WHERE id=$2`, digest, admission.AdmissionID)
					require.NoError(t, err)
				}
				rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", paSourcePreflightBody(t, f, admission), "", f.installer, params, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var preflight privateadmission.PreflightResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preflight))
				// GET and preflight must preserve the digest of already issued
				// admissions, including legacy rows, without re-attestation.
				var issuedDigest string
				require.NoError(t, f.db.Get(&issuedDigest, `SELECT source_review_digest FROM runner_private_admissions WHERE id=$1`, admission.AdmissionID))
				rec = f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.installer, params, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var got privateadmission.AdmissionGetResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.True(t, got.EvidenceStatus.Valid, rec.Body.String())
				require.Equal(t, issuedDigest, got.EvidenceStatus.SourceReviewDigest)
				var storedDigest string
				require.NoError(t, f.db.Get(&storedDigest, `SELECT source_review_digest FROM runner_private_admissions WHERE id=$1`, admission.AdmissionID))
				require.Equal(t, issuedDigest, storedDigest)
				if edit {
					// Retain the exact-head SHIP and timestamp: bytes alone must pin.
					_, err := f.db.Exec(`UPDATE comments SET body=body || E'\nchanged' WHERE id=$1`, f.srCommID)
					require.NoError(t, err)
				} else {
					// Move the exact same bytes/time together with all MR and reviewer
					// evidence. Only the issued source-card binding can reject this.
					var oldSource uuid.UUID
					require.NoError(t, f.db.Get(&oldSource, `SELECT task_id FROM comments WHERE id=$1`, f.srCommID))
					dest := uuid.New()
					_, err := f.db.Exec(`INSERT INTO tasks (id,project_id,status_id,title,priority,task_number,
						assignee_id,assignee_type,pre_review_assignee_id,created_by,created_by_type)
						SELECT $1,project_id,status_id,'Rebound source',priority,4,assignee_id,assignee_type,pre_review_assignee_id,created_by,created_by_type
						FROM tasks WHERE id=$2`, dest, oldSource)
					require.NoError(t, err)
					for _, q := range []string{
						`UPDATE comments SET task_id=$1 WHERE task_id=$2 AND id=$3`,
						`UPDATE vcs_links SET task_id=$1 WHERE task_id=$2 AND $3::uuid IS NOT NULL`,
						`UPDATE activity_log SET entity_id=$1 WHERE entity_id=$2 AND $3::uuid IS NOT NULL`,
					} {
						_, err = f.db.Exec(q, dest, oldSource, f.srCommID)
						require.NoError(t, err)
					}
				}
				rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", paSourcePreflightBody(t, f, admission), "", f.installer, params, nil)
				require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
				require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))
				rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", paSourceBeginBody(t, f, admission, preflight.ReceiptID), "binding-begin", f.installer, params, nil)
				require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
				require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))
				var count int
				require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id=$1`, admission.AdmissionID))
				require.Zero(t, count)
			})
		}
	}
}
