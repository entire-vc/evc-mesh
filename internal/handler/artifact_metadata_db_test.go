package handler

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// Exercise the HTTP handler, upload service and PostgreSQL INSERT together.
// newUploadHTTP substitutes only S3, the external storage boundary.
func TestArtifactUploadMetadataDB(t *testing.T) {
	const metadata = `{"mesh_named_result":{"version":1,"outcome":"rejected","head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","preview_ref":"preview-v1","source_url":"https://example.com/receipt"},"custom":"preserved"}`
	for _, transport := range []string{"json", "multipart"} {
		t.Run(transport, func(t *testing.T) {
			f := newUploadHTTP(t)
			repo := postgres.NewArtifactRepo(f.db)
			svc := service.NewArtifactService(repo, f.store, postgres.NewActivityLogRepo(f.db))
			h := NewArtifactHandler(svc, nil)
			path := "/tasks/" + f.task.String() + "/artifacts"
			var req *http.Request
			if transport == "json" {
				body, err := json.Marshal(map[string]any{
					"name": "receipt.txt", "artifact_type": "data", "mime_type": "text/plain",
					"content": "synthetic rejected receipt", "encoding": "text",
					"metadata": json.RawMessage(metadata),
				})
				require.NoError(t, err)
				req = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			} else {
				var body bytes.Buffer
				w := multipart.NewWriter(&body)
				require.NoError(t, w.WriteField("name", "receipt.txt"))
				require.NoError(t, w.WriteField("artifact_type", "data"))
				require.NoError(t, w.WriteField("metadata", metadata))
				file, err := w.CreateFormFile("file", "receipt.txt")
				require.NoError(t, err)
				_, err = file.Write([]byte("synthetic rejected receipt"))
				require.NoError(t, err)
				require.NoError(t, w.Close())
				req = httptest.NewRequest(http.MethodPost, path, &body)
				req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
			}
			c, rec := newArtifactUploadContext(f.e, req, f.task)
			c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
			c.Set(mw.ContextKeyAgentID, f.agent)
			require.NoError(t, h.Upload(c))
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var uploaded domain.Artifact
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uploaded))
			assert.JSONEq(t, metadata, string(uploaded.Metadata))

			stored, err := repo.GetByID(t.Context(), uploaded.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.JSONEq(t, metadata, string(stored.Metadata))
			assert.Equal(t, f.agent, stored.UploadedBy)
			assert.Equal(t, domain.UploaderTypeAgent, stored.UploadedByType)
			assert.Equal(t, f.task, stored.TaskID)
			assert.Equal(t, domain.ArtifactTypeData, stored.ArtifactType)
			// The reserved envelope has to exist at INSERT: retrofitting it is
			// forbidden. Ordinary publisher enrichment must remain possible.
			enriched := strings.TrimSuffix(metadata, "}") + `,"tr_published":true}`
			require.NoError(t, repo.UpdateMetadata(t.Context(), uploaded.ID, json.RawMessage(enriched)))
			err = repo.UpdateMetadata(t.Context(), uploaded.ID, json.RawMessage(`{"custom":"preserved"}`))
			require.ErrorContains(t, err, "immutable")
			stored, err = repo.GetByID(t.Context(), uploaded.ID)
			require.NoError(t, err)
			assert.JSONEq(t, enriched, string(stored.Metadata))
		})
	}
}

func TestArtifactUploadOptionalMetadataDB(t *testing.T) {
	for _, includeEmptyField := range []bool{false, true} {
		name := "absent"
		if includeEmptyField {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			f := newUploadHTTP(t)
			repo := postgres.NewArtifactRepo(f.db)
			svc := service.NewArtifactService(repo, f.store, postgres.NewActivityLogRepo(f.db))
			h := NewArtifactHandler(svc, nil)
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			require.NoError(t, w.WriteField("name", "ordinary.txt"))
			if includeEmptyField {
				require.NoError(t, w.WriteField("metadata", ""))
			}
			file, err := w.CreateFormFile("file", "ordinary.txt")
			require.NoError(t, err)
			_, err = file.Write([]byte("ordinary upload without metadata"))
			require.NoError(t, err)
			require.NoError(t, w.Close())
			req := httptest.NewRequest(http.MethodPost, "/tasks/"+f.task.String()+"/artifacts", &body)
			req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
			c, rec := newArtifactUploadContext(f.e, req, f.task)
			c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
			c.Set(mw.ContextKeyAgentID, f.agent)
			require.NoError(t, h.Upload(c))
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var uploaded domain.Artifact
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uploaded))
			stored, err := repo.GetByID(t.Context(), uploaded.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.JSONEq(t, `{}`, string(stored.Metadata))
			assert.Equal(t, f.agent, stored.UploadedBy)
			assert.Equal(t, f.task, stored.TaskID)
		})
	}
}
