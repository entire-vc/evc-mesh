package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

func TestGitLabWebhookMergeSHA_DB(t *testing.T) {
	ctx := context.Background()
	f := newMergedAtFixture(t)
	other := newMergedAtFixture(t)
	// CI runs this test twice on the same database with different workspaces.
	secret := "test-gitlab-webhook-" + f.ws.String()
	const baseURL = "https://git.example.invalid"
	const projectPath = "entire-vc/evc-mesh"
	headSHA := strings.Repeat("c", 40)
	mrURL := func(iid int) string {
		return fmt.Sprintf("%s/%s/-/merge_requests/%d", baseURL, projectPath, iid)
	}
	integrations := postgres.NewIntegrationRepo(f.db)
	require.NoError(t, integrations.Upsert(ctx, &domain.IntegrationConfig{
		ID: uuid.New(), WorkspaceID: f.ws, Provider: domain.IntegrationProviderGitLab, IsActive: true,
		Config: gitlabIntegrationCfgJSON(t, baseURL, "", secret), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}))
	resolver := service.NewVCSIntegrationResolver(integrations, service.VCSEnvFallback{})
	tasks := postgres.NewTaskRepo(f.db)
	statuses := postgres.NewTaskStatusRepo(f.db)
	activity := postgres.NewActivityLogRepo(f.db)
	svc := service.NewVCSLinkService(f.links,
		service.WithVCSTaskRepo(tasks), service.WithVCSStatusRepo(statuses),
		service.WithVCSProjectRepo(postgres.NewProjectRepo(f.db)),
		service.WithVCSTaskService(service.NewTaskService(tasks, statuses, postgres.NewTaskDependencyRepo(f.db), activity)),
		service.WithVCSCommentService(service.NewCommentService(postgres.NewCommentRepo(f.db), tasks, activity)))
	handler := NewVCSLinkHandler(svc, WithVCSIntegrationResolver(resolver))

	createLink := func(t *testing.T, taskID uuid.UUID, iid int, url string, typ domain.VCSLinkType, metadata string) uuid.UUID {
		t.Helper()
		l := &domain.VCSLink{ID: uuid.New(), TaskID: taskID, Provider: domain.VCSProviderGitLab,
			LinkType: typ, ExternalID: fmt.Sprint(iid), URL: url, Title: "MR",
			Status: domain.VCSLinkStatusMerged, Metadata: json.RawMessage(metadata), CreatedAt: time.Now()}
		require.NoError(t, f.links.Create(ctx, l))
		return l.ID
	}
	read := func(t *testing.T, id uuid.UUID) *domain.VCSLink {
		t.Helper()
		l, err := f.links.GetByID(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, l)
		return l
	}
	deliver := func(t *testing.T, h *VCSLinkHandler, token string, iid int, title, description, state, sha, url string, wantCode int) {
		t.Helper()
		attrs := &gitLabMRAttrPayload{IID: iid, Title: title, Description: description,
			State: state, Action: "update", URL: url, MergeCommitSHA: sha}
		attrs.LastCommit.ID = headSHA
		body, err := json.Marshal(GitLabWebhookPayload{ObjectKind: "merge_request",
			Project:          gitLabProjectPayload{PathWithNamespace: projectPath, WebURL: baseURL + "/" + projectPath},
			ObjectAttributes: attrs})
		require.NoError(t, err)
		req := newMergeRequestRequest(t, body, "Merge Request Hook", token)
		rec := httptest.NewRecorder()
		require.NoError(t, h.GitLabWebhook(echo.New().NewContext(req, rec)))
		require.Equal(t, wantCode, rec.Code, rec.Body.String())
	}

	mergedSHA := strings.Repeat("a", 40)
	t.Run("bound merge and retries", func(t *testing.T) {
		const iid = 2141
		primaryTask := f.task(t, f.openStatus, nil)
		secondaryTask := f.task(t, f.openStatus, nil)
		url := mrURL(iid)
		primary := createLink(t, primaryTask, iid, url, domain.VCSLinkTypePR, "{}")
		secondary := createLink(t, secondaryTask, iid, url, domain.VCSLinkTypePR, fmt.Sprintf(`{"head_sha":%q}`, headSHA))
		controls := map[string]uuid.UUID{
			"same IID in another project": createLink(t, f.task(t, f.openStatus, nil), iid,
				strings.Replace(url, projectPath, "entire-vc/another-project", 1), domain.VCSLinkTypePR, "{}"),
			"same MR in another workspace": createLink(t, other.task(t, other.openStatus, nil), iid, url, domain.VCSLinkTypePR, "{}"),
			"reference":                    createLink(t, f.task(t, f.openStatus, nil), iid, url, domain.VCSLinkTypeReference, "{}"),
			"mention":                      createLink(t, f.task(t, f.openStatus, nil), iid, url, domain.VCSLinkTypePR, `{"relation":"relates_to"}`),
			"review":                       createLink(t, f.task(t, f.openStatus, nil), iid, url, domain.VCSLinkTypePR, `{"role":"review"}`),
		}
		title := "MESH-" + primaryTask.String()
		deliver(t, handler, "wrong-token", iid, title, "", "merged", mergedSHA, url, http.StatusUnauthorized)
		assert.Empty(t, read(t, primary).Delivery().MergedSHA)
		deliver(t, handler, secret, iid, title, "", "merged", mergedSHA, url, http.StatusOK)
		for _, id := range []uuid.UUID{primary, secondary} {
			link := read(t, id)
			assert.Equal(t, headSHA, link.HeadSHA())
			assert.Equal(t, mergedSHA, link.Delivery().MergedSHA)
			assert.Equal(t, domain.DeliveryStateUnknown, link.DeliveryStates().Installed)
			assert.False(t, link.IsShipped())
		}
		for name, id := range controls {
			assert.Empty(t, read(t, id).Delivery().MergedSHA, name)
		}

		recordDeploy := func(sha string) *domain.VCSLink {
			_, err := svc.PatchMetadata(ctx, primaryTask, primary, map[string]any{
				domain.VCSLinkMetaDeployed: domain.VCSDeployed{SHA: sha, Environment: domain.VCSEnvProd},
			})
			require.NoError(t, err)
			return read(t, primary)
		}
		assert.Equal(t, domain.DeliveryStateStale, recordDeploy(strings.Repeat("b", 40)).DeliveryStates().Installed)
		verified := recordDeploy(mergedSHA)
		assert.Equal(t, domain.DeliveryStateYes, verified.DeliveryStates().Installed)
		assert.True(t, verified.IsShipped())

		for _, sha := range []string{mergedSHA, "", mergedSHA[:7], strings.Repeat("z", 40)} {
			deliver(t, handler, secret, iid, title, "", "merged", sha, url, http.StatusOK)
			link := read(t, primary)
			assert.Equal(t, mergedSHA, link.Delivery().MergedSHA)
			assert.Equal(t, verified.Deployed(), link.Deployed())
			assert.True(t, link.IsShipped())
			assert.Equal(t, mergedSHA, read(t, secondary).Delivery().MergedSHA)
		}
	})

	t.Run("ineligible receipts", func(t *testing.T) {
		for i, tc := range []struct {
			name, state                                                string
			urlMismatch, ambiguous, unauthenticated, review, reference bool
		}{
			{name: "open", state: "opened"},
			{name: "closed without merge", state: "closed"},
			{name: "project URL mismatch", state: "merged", urlMismatch: true},
			{name: "ambiguous task references", state: "merged", ambiguous: true},
			{name: "unverified webhook", state: "merged", unauthenticated: true},
			{name: "primary review subject", state: "merged", review: true},
			{name: "primary reference", state: "merged", reference: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				iid := 2200 + i
				url := mrURL(iid)
				if tc.urlMismatch {
					url = strings.Replace(url, projectPath, "entire-vc/another-project", 1)
				}
				taskID := f.task(t, f.openStatus, nil)
				title, description := "MESH-"+taskID.String(), ""
				metadata := "{}"
				if tc.review {
					metadata = `{"role":"review"}`
				}
				typ := domain.VCSLinkTypePR
				if tc.reference {
					typ = domain.VCSLinkTypeReference
				}
				id := createLink(t, taskID, iid, url, typ, metadata)
				if typ == domain.VCSLinkTypePR {
					_, err := svc.PatchMetadata(ctx, taskID, id, map[string]any{
						domain.VCSLinkMetaDeployed: domain.VCSDeployed{SHA: mergedSHA, Environment: domain.VCSEnvProd},
					})
					require.NoError(t, err)
				}
				if tc.ambiguous {
					otherTask := f.task(t, f.openStatus, nil)
					title, description = "MR", "MESH-"+taskID.String()+" MESH-"+otherTask.String()
					otherID := createLink(t, otherTask, iid, url, domain.VCSLinkTypePR, "{}")
					t.Cleanup(func() { assert.Empty(t, read(t, otherID).Delivery().MergedSHA) })
				}
				h, token := handler, secret
				if tc.unauthenticated {
					h, token = NewVCSLinkHandler(svc), ""
				}
				deliver(t, h, token, iid, title, description, tc.state, mergedSHA, url, http.StatusOK)
				link := read(t, id)
				assert.Empty(t, link.Delivery().MergedSHA)
				assert.False(t, link.IsShipped())
				assert.Equal(t, domain.DeliveryStateUnknown, link.DeliveryStates().Installed)
			})
		}
	})
}
