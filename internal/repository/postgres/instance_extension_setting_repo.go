package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions/secretstore"
	"github.com/entire-vc/evc-mesh/pkg/encryption"
)

// InstanceExtensionSettingRepo implements repository.InstanceExtensionSettingRepository.
type InstanceExtensionSettingRepo struct {
	db                       *sqlx.DB
	instanceAdminWorkspaceID uuid.UUID
}

// NewInstanceExtensionSettingRepo creates a new InstanceExtensionSettingRepo.
func NewInstanceExtensionSettingRepo(db *sqlx.DB) *InstanceExtensionSettingRepo {
	return &InstanceExtensionSettingRepo{db: db}
}

// WithInstanceAdminWorkspaceID pins instance-admin checks strictly to the
// given workspace ID (with no fallback to the oldest workspace when set).
// Leaving it as uuid.Nil preserves the legacy oldest-workspace selection.
func (r *InstanceExtensionSettingRepo) WithInstanceAdminWorkspaceID(id uuid.UUID) *InstanceExtensionSettingRepo {
	r.instanceAdminWorkspaceID = id
	return r
}

const instanceSettingCols = `extension_id, settings, enabled, source, updated_by, updated_at`

func (r *InstanceExtensionSettingRepo) Get(ctx context.Context, extensionID string) (*domain.InstanceExtensionSetting, error) {
	s, err := r.GetStored(ctx, extensionID)
	if err != nil || s == nil {
		return s, err
	}
	plain, err := decryptSettings(s.Settings)
	if err != nil {
		return nil, fmt.Errorf("instance setting %q: %w", extensionID, err)
	}
	s.Settings = plain
	return s, nil
}

// GetStored reads settings with secrets still sealed, so runtime callers can
// open only the secret they need.
func (r *InstanceExtensionSettingRepo) GetStored(ctx context.Context, extensionID string) (*domain.InstanceExtensionSetting, error) {
	var s domain.InstanceExtensionSetting
	err := r.db.GetContext(ctx, &s, `SELECT `+instanceSettingCols+` FROM instance_extension_settings WHERE extension_id = $1`, extensionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (r *InstanceExtensionSettingRepo) InsertIfAbsent(ctx context.Context, s *domain.InstanceExtensionSetting, secretKeys []string) (bool, error) {
	blob, err := encryptSettings(ctx, s.ExtensionID, s.Settings, secretKeys)
	if err != nil {
		return false, err
	}
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO instance_extension_settings (extension_id, settings, enabled, source, updated_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (extension_id) DO NOTHING`,
		s.ExtensionID, blob, s.Enabled, string(s.Source), s.UpdatedBy)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (r *InstanceExtensionSettingRepo) Upsert(ctx context.Context, s *domain.InstanceExtensionSetting, secretKeys []string) error {
	blob, err := encryptSettings(ctx, s.ExtensionID, s.Settings, secretKeys)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO instance_extension_settings (extension_id, settings, enabled, source, updated_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (extension_id) DO UPDATE SET
			settings = EXCLUDED.settings, enabled = EXCLUDED.enabled,
			source = EXCLUDED.source, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		s.ExtensionID, blob, s.Enabled, string(s.Source), s.UpdatedBy)
	return err
}

// SecretProvider reads the provider switch for new secret values: the
// secret_provider setting of the keep extension instance, "" when unset. Only
// that key is read, so the keep extension's own secrets are not opened.
func (r *InstanceExtensionSettingRepo) SecretProvider(ctx context.Context) (string, error) {
	var v string
	err := r.db.GetContext(ctx, &v, `
		SELECT COALESCE(settings->>$2, '') FROM instance_extension_settings WHERE extension_id = $1`,
		secretstore.KeepExtensionID, secretstore.SettingSecretProvider)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// encryptSettings encrypts the string values of secretKeys. An empty value is
// left empty (nothing to protect).
func encryptSettings(ctx context.Context, extensionID string, raw json.RawMessage, secretKeys []string) ([]byte, error) {
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("settings must be a JSON object: %w", err)
		}
	}
	for _, k := range secretKeys {
		v, ok := m[k].(string)
		if !ok || v == "" || encryption.IsEncrypted(v) || strings.HasPrefix(v, secretstore.KeepPrefix) {
			continue
		}
		enc, err := secretstore.Default().Put(ctx, secretstore.Ref{ExtensionID: extensionID, Field: k}, v)
		if err != nil {
			return nil, fmt.Errorf("seal %q: %w", k, err)
		}
		m[k] = enc
	}
	return json.Marshal(m)
}

// decryptSettings decrypts every encrypted-prefixed string value.
func decryptSettings(raw json.RawMessage) (json.RawMessage, error) {
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
	}
	for k, v := range m {
		str, ok := v.(string)
		if !ok || (!encryption.IsEncrypted(str) && !strings.HasPrefix(str, secretstore.KeepPrefix)) {
			continue
		}
		plain, reason := secretstore.Open(context.Background(), str)
		if reason != "" {
			return nil, fmt.Errorf("open %q: secret store degraded: %s", k, reason)
		}
		m[k] = plain
	}
	return json.Marshal(m)
}

// instanceOwnerWorkspaceSQL selects the instance's owner workspace: the oldest
// non-deleted workspace that still has a live administrator (an active owner
// or an active owner/admin member). A workspace whose owner row is gone and
// that has no admin member is skipped; otherwise the instance would be left
// with no administrator at all and nobody could install or update extensions.
const instanceOwnerWorkspaceSQL = `
	SELECT w.id, w.owner_id FROM workspaces w
	WHERE w.deleted_at IS NULL
	  AND (EXISTS (SELECT 1 FROM users u WHERE u.id = w.owner_id AND u.is_active)
	    OR mesh_workspace_has_active_admin(w.id))
	ORDER BY w.created_at ASC, w.id ASC LIMIT 1`

// IsInstanceAdmin reports whether userID is an owner/admin of the instance's
// owner workspace. When WithInstanceAdminWorkspaceID is configured with a
// non-nil UUID, only that live workspace is checked (with no fallback to the
// oldest workspace). Otherwise it uses the legacy oldest non-deleted workspace
// with a live administrator (instanceOwnerWorkspaceSQL).
func (r *InstanceExtensionSettingRepo) IsInstanceAdmin(ctx context.Context, userID uuid.UUID) (bool, error) {
	var ok bool
	if r.instanceAdminWorkspaceID != uuid.Nil {
		err := workspaceGet(ctx, r.db, r.instanceAdminWorkspaceID, &ok, `
		SELECT EXISTS (
			SELECT 1 FROM workspaces w
			WHERE w.id = $2 AND w.deleted_at IS NULL
			  AND (w.owner_id = $1 OR EXISTS (
				SELECT 1 FROM workspace_members m
				WHERE m.workspace_id = w.id AND m.user_id = $1 AND m.role IN ('owner', 'admin')))
		)`, userID, r.instanceAdminWorkspaceID)
		return ok, err
	}
	err := r.db.GetContext(ctx, &ok, `
		SELECT EXISTS (
			SELECT 1 FROM workspaces w
			WHERE w.id = (SELECT o.id FROM (`+instanceOwnerWorkspaceSQL+`) o)
			  AND (w.owner_id = $1 OR mesh_workspace_member_role(w.id, $1) IN ('owner', 'admin'))
		)`, userID)
	return ok, err
}

// InstanceAdminTargets returns the instance's owner workspace and the users who
// administer it (its owner plus members with the owner/admin role): the people
// an instance-level notice is addressed to. When WithInstanceAdminWorkspaceID
// is configured, only that live workspace is queried with no fallback; returns
// empty when missing or deleted.
func (r *InstanceExtensionSettingRepo) InstanceAdminTargets(ctx context.Context) (workspaceID uuid.UUID, adminIDs []uuid.UUID, err error) {
	var ws struct {
		ID      uuid.UUID  `db:"id"`
		OwnerID *uuid.UUID `db:"owner_id"`
	}
	if r.instanceAdminWorkspaceID != uuid.Nil {
		err = r.db.GetContext(ctx, &ws, `
			SELECT w.id, w.owner_id FROM workspaces w
			WHERE w.id = $1 AND w.deleted_at IS NULL`, r.instanceAdminWorkspaceID)
	} else {
		err = r.db.GetContext(ctx, &ws, instanceOwnerWorkspaceSQL)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil, nil
	}
	if err != nil {
		return uuid.Nil, nil, err
	}
	var ids []uuid.UUID
	if serr := workspaceSelect(ctx, r.db, ws.ID, &ids, `
		SELECT user_id FROM workspace_members
		WHERE workspace_id = $1 AND role IN ('owner', 'admin') AND user_id IS NOT NULL`, ws.ID); serr != nil {
		return uuid.Nil, nil, serr
	}
	if ws.OwnerID != nil {
		found := false
		for _, id := range ids {
			if id == *ws.OwnerID {
				found = true
			}
		}
		if !found {
			ids = append(ids, *ws.OwnerID)
		}
	}
	return ws.ID, ids, nil
}
