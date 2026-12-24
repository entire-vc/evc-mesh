package gitlab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/netutil"
)

func TestReadRuntimeReviewMR(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	const artifactPath = "/team/mesh/-/merge_requests/12"
	head := strings.Repeat("a", 40)
	var origin string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-fixture", r.Header.Get("PRIVATE-TOKEN"))
		assert.Equal(t, "/api/v4/projects/team%2Fmesh/merge_requests/12", r.URL.EscapedPath())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project_id": 41, "source_project_id": 41, "iid": 12, "sha": head, "web_url": origin + artifactPath,
			"author": map[string]int{"id": 51}, "reviewers": []map[string]int{{"id": 52}},
		})
	}))
	defer server.Close()
	origin = server.URL
	client := NewClient(origin, "test-fixture")
	mr, err := client.ReadRuntimeReviewMR(t.Context(), origin+artifactPath)
	require.NoError(t, err)
	assert.Equal(t, head, mr.SHA)
	assert.Equal(t, 41, mr.SourceProjectID)
	assert.Equal(t, 51, mr.AuthorID)
	assert.Equal(t, []int{52}, mr.ReviewerIDs)
	for _, invalidURL := range []string{
		"http://other.example" + artifactPath,
		origin + artifactPath + "#note_42",
		origin + "/team/../mesh/-/merge_requests/12",
	} {
		_, err := client.ReadRuntimeReviewMR(t.Context(), invalidURL)
		assert.Error(t, err, invalidURL)
	}
}

func TestRequireRuntimeRepositoryRead(t *testing.T) {
	t.Setenv(netutil.AllowCIDRsEnv, "127.0.0.1/32,::1/128")
	for _, test := range []struct {
		name        string
		projectPath string
		repository  string
		status      int
		member      string
		wantErr     bool
	}{
		{"reporter", "team/mesh", "private", 200, `{"id":52,"state":"active","access_level":20,"expires_at":null}`, false},
		{"future expiry", "team/mesh", "enabled", 200, `{"id":52,"state":"active","access_level":40,"expires_at":"2026-12-09"}`, false},
		{"unpinned project path", "other/mesh", "private", 200, "", true},
		{"disabled repository", "team/mesh", "disabled", 200, "", true},
		{"invisible membership", "team/mesh", "private", 404, "", true},
		{"wrong identity", "team/mesh", "private", 200, `{"id":51,"state":"active","access_level":40,"expires_at":null}`, true},
		{"guest", "team/mesh", "private", 200, `{"id":52,"state":"active","access_level":10,"expires_at":null}`, true},
		{"blocked", "team/mesh", "private", 200, `{"id":52,"state":"blocked","access_level":40,"expires_at":null}`, true},
		{"pending membership", "team/mesh", "private", 200, `{"id":52,"state":"active","membership_state":"awaiting","access_level":40,"expires_at":null}`, true},
		{"expired", "team/mesh", "private", 200, `{"id":52,"state":"active","access_level":40,"expires_at":"2026-12-08"}`, true},
		{"missing expiry", "team/mesh", "private", 200, `{"id":52,"state":"active","access_level":40}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "test-fixture", r.Header.Get("PRIVATE-TOKEN"))
				switch r.URL.Path {
				case "/api/v4/projects/41":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": 41, "path_with_namespace": test.projectPath, "repository_access_level": test.repository,
					})
				case "/api/v4/projects/41/members/all/52":
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.member))
				default:
					t.Errorf("unexpected GitLab request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
			client := NewClient(server.URL, "test-fixture")
			repo := domain.RepositoryRef{Provider: "gitlab", Host: strings.TrimPrefix(server.URL, "http://"), ProjectPath: "team/mesh"}
			err := client.RequireRuntimeRepositoryRead(t.Context(), repo, 41, 52, now)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRuntimeReview_NilOrUnreadyClientFailsClosed(t *testing.T) {
	var nilClient *Client
	_, err := nilClient.ReadRuntimeReviewMR(t.Context(), "https://gitlab.example.com/team/mesh/-/merge_requests/1")
	require.Error(t, err)
	err = nilClient.RequireRuntimeRepositoryRead(t.Context(), domain.RepositoryRef{Provider: "gitlab", Host: "gitlab.example.com", ProjectPath: "team/mesh"}, 1, 1, time.Now())
	require.Error(t, err)

	badClient := NewClient("file:///etc/passwd", "tok")
	_, err = badClient.ReadRuntimeReviewMR(t.Context(), "file:///etc/passwd/team/mesh/-/merge_requests/1")
	require.Error(t, err)
	err = badClient.RequireRuntimeRepositoryRead(t.Context(), domain.RepositoryRef{Provider: "gitlab", Host: "gitlab.example.com", ProjectPath: "team/mesh"}, 1, 1, time.Now())
	require.Error(t, err)
}
