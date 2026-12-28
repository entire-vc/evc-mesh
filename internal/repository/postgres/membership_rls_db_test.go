package postgres

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

func TestForceRLSMembership(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires migrated TEST_DATABASE_URL")
	}
	ctx := context.Background()
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	defer admin.Close()
	password := uuid.NewString()
	_, err = admin.Exec(`CREATE ROLE mesh_runtime LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD ` + pq.QuoteLiteral(password))
	require.NoError(t, err)
	defer func() { _, dropErr := admin.Exec("DROP ROLE mesh_runtime"); require.NoError(t, dropErr) }()
	name := "membership_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pq.QuoteIdentifier(name)
	_, err = admin.Exec("CREATE DATABASE " + quoted + " OWNER mesh_runtime")
	require.NoError(t, err)
	defer func() {
		_, dropErr := admin.Exec("DROP DATABASE " + quoted + " WITH (FORCE)")
		require.NoError(t, dropErr)
	}()
	u, err := url.Parse(buildRoleDSN(t, dsn, "mesh_runtime", password))
	require.NoError(t, err)
	u.Path = "/" + name
	open := func() *sqlx.DB {
		db, connectErr := sqlx.Connect("postgres", u.String())
		require.NoError(t, connectErr)
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		var restricted bool
		require.NoError(t, db.Get(&restricted, `SELECT NOT rolsuper AND NOT rolbypassrls FROM pg_roles WHERE rolname=current_user`))
		require.True(t, restricted)
		return db
	}
	tenant, system := open(), open()
	defer tenant.Close()
	defer system.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, system.DB, os.DirFS("../../../migrations"))
	require.NoError(t, err)
	_, err = provider.Up(ctx)
	require.NoError(t, err)
	var forced int
	require.NoError(t, tenant.Get(&forced, `SELECT count(*) FROM pg_class WHERE oid IN ('workspace_members'::regclass,'user_invites'::regclass) AND relrowsecurity AND relforcerowsecurity`))
	require.Equal(t, 2, forced)
	identities := NewUserIdentityRepo(system)
	login := func() repository.OIDCProvisionInput {
		id := uuid.NewString()
		return repository.OIDCProvisionInput{
			Issuer: "https://issuer.example", Subject: id, Email: id + "@example.org", EmailVerified: true, Name: "Test " + id, Now: time.Now(), CreatePersonalWorkspace: true,
			GeneratePasswordHash: func() (string, error) { return "test", nil },
			UsernameCandidate:    func(int) string { return "user" + id[:8] },
		}
	}
	input := login()
	first, err := identities.ProvisionOIDCUser(ctx, input)
	require.NoError(t, err)
	require.True(t, first.Created)

	members := NewWorkspaceMemberRepo(tenant)
	workspaces := NewWorkspaceRepo(system)
	list, err := workspaces.ListForUser(ctx, first.User.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	a := list[0].ID
	owner, err := members.GetByWorkspaceAndUser(ctx, a, first.User.ID)
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, domain.RoleOwner, owner.Role)
	repeated, err := identities.ProvisionOIDCUser(ctx, input)
	require.NoError(t, err)
	require.False(t, repeated.Created)
	require.Equal(t, first.User.ID, repeated.User.ID)
	list, err = workspaces.ListForUser(ctx, first.User.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, a, list[0].ID)

	second, err := identities.ProvisionOIDCUser(ctx, login())
	require.NoError(t, err)
	list, err = workspaces.ListForUser(ctx, second.User.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	b := list[0].ID
	require.NotEqual(t, a, b)
	_, err = tenant.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES($1,$2,$3,'member')`, uuid.New(), a, second.User.ID)
	requireSQLState42501(t, err)
	reader := NewWorkspaceMembershipReader(tenant)
	checkMember := func(ws, who uuid.UUID, want bool) {
		ok, lookupErr := reader.IsWorkspaceMember(ctx, ws, who)
		require.NoError(t, lookupErr)
		require.Equal(t, want, ok)
	}
	checkMember(a, second.User.ID, false)
	_, err = members.GetRole(ctx, b, first.User.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	users := NewUserRepo(tenant)
	found, err := users.SearchAddableUsers(ctx, first.User.ID, second.User.Username, 10)
	require.NoError(t, err)
	require.Empty(t, found)
	invites := NewInviteRepo(tenant)
	invite := &domain.WorkspaceInvite{ID: uuid.New(), WorkspaceID: a, Email: second.User.Email, Role: domain.RoleAdmin, Token: uuid.NewString(), InvitedBy: &first.User.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, invites.Create(ctx, invite))
	pending, err := invites.ListByWorkspace(ctx, a)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, invite.ID, pending[0].ID)
	pending, err = invites.ListByWorkspace(ctx, b)
	require.NoError(t, err)
	require.Empty(t, pending)
	missing, err := invites.GetByToken(ctx, uuid.NewString())
	require.NoError(t, err)
	require.Nil(t, missing)
	loaded, err := invites.GetByToken(ctx, invite.Token)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, a, loaded.WorkspaceID)
	require.Equal(t, invite.ID, loaded.ID)
	quota := NewQuotaRepo(tenant).WithSystemDB(system)
	checkQuota := func(ws uuid.UUID, members, pending int, known bool) {
		require.NoError(t, quota.RunWithWorkspaceLock(ctx, ws, func(ctx context.Context, q repository.QuotaTxReader) error {
			m, n, quotaErr := q.CountWorkspaceUsers(ctx, ws)
			require.NoError(t, quotaErr)
			require.Equal(t, members, m)
			require.Equal(t, pending, n)
			ok, quotaErr := q.HasMemberOrPendingInvite(ctx, ws, second.User.Email)
			require.NoError(t, quotaErr)
			require.Equal(t, known, ok)
			return nil
		}))
	}
	checkQuota(a, 1, 1, true)
	checkQuota(b, 1, 0, true)
	wrong := *loaded
	wrong.WorkspaceID = b
	require.Error(t, invites.AcceptWithMembership(ctx, &wrong, second.User.ID))
	require.NoError(t, quota.RunWithWorkspaceLock(ctx, a, func(ctx context.Context, q repository.QuotaTxReader) error {
		return invites.AcceptWithMembership(ctx, loaded, second.User.ID)
	}))
	require.Error(t, invites.AcceptWithMembership(ctx, loaded, second.User.ID))
	saved, err := invites.GetByID(ctx, invite.ID)
	require.NoError(t, err)
	require.NotNil(t, saved.AcceptedAt)
	checkQuota(a, 2, 0, true)
	checkMember(a, second.User.ID, true)
	checkMember(b, first.User.ID, false)
	role, err := members.GetRole(ctx, a, second.User.ID)
	require.NoError(t, err)
	require.Equal(t, domain.RoleAdmin, role)
	// A user quota lock inherits the request context, but does not bind it in SQL.
	require.NoError(t, quota.RunWithUserLock(repository.WithWorkspaceID(ctx, b), first.User.ID, func(ctx context.Context, q repository.QuotaTxReader) error {
		role, roleErr := members.GetRole(ctx, a, first.User.ID)
		require.NoError(t, roleErr)
		require.Equal(t, domain.RoleOwner, role)
		return nil
	}))
	require.NoError(t, quota.RunWithWorkspaceLock(ctx, a, func(ctx context.Context, q repository.QuotaTxReader) error {
		_, scopeErr := members.GetRole(ctx, b, second.User.ID)
		require.ErrorIs(t, scopeErr, ErrMissingWorkspaceContext)
		return nil
	}))
	list, err = workspaces.ListForUser(ctx, second.User.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.ElementsMatch(t, []uuid.UUID{a, b}, []uuid.UUID{list[0].ID, list[1].ID})
	found, err = users.SearchAddableUsers(ctx, first.User.ID, second.User.Username, 10)
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, second.User.ID, found[0].ID)
	byName, err := users.GetByUsername(ctx, a, second.User.Username)
	require.NoError(t, err)
	require.Equal(t, second.User.ID, byName.ID)
	for _, repo := range []*InstanceExtensionSettingRepo{NewInstanceExtensionSettingRepo(system), NewInstanceExtensionSettingRepo(system).WithInstanceAdminWorkspaceID(a)} {
		ok, adminErr := repo.IsInstanceAdmin(ctx, second.User.ID)
		require.NoError(t, adminErr)
		require.True(t, ok)
		ok, adminErr = repo.IsInstanceAdmin(ctx, uuid.New())
		require.NoError(t, adminErr)
		require.False(t, ok)
		ws, ids, adminErr := repo.InstanceAdminTargets(ctx)
		require.NoError(t, adminErr)
		require.Equal(t, a, ws)
		require.ElementsMatch(t, []uuid.UUID{first.User.ID, second.User.ID}, ids)
	}
	// Legacy discovery must still find an active admin when the oldest owner is inactive.
	_, err = system.Exec(`UPDATE users SET is_active=false WHERE id=$1`, first.User.ID)
	require.NoError(t, err)
	adminRepo := NewInstanceExtensionSettingRepo(system)
	ok, err := adminRepo.IsInstanceAdmin(ctx, second.User.ID)
	require.NoError(t, err)
	require.True(t, ok)
	ws, _, err := adminRepo.InstanceAdminTargets(ctx)
	require.NoError(t, err)
	require.Equal(t, a, ws)
	require.NoError(t, members.UpdateRole(ctx, a, second.User.ID, domain.RoleMember))
	ok, err = adminRepo.IsInstanceAdmin(ctx, first.User.ID)
	require.NoError(t, err)
	require.False(t, ok)
	ws, _, err = adminRepo.InstanceAdminTargets(ctx)
	require.NoError(t, err)
	require.Equal(t, b, ws)

	expired := *invite
	expired.ID, expired.Token, expired.ExpiresAt = uuid.New(), uuid.NewString(), time.Now().Add(-time.Hour)
	require.NoError(t, invites.Create(ctx, &expired))
	require.Error(t, invites.Accept(ctx, expired.ID))
	other := expired
	other.ID, other.Token, other.WorkspaceID = uuid.New(), uuid.NewString(), b
	require.NoError(t, invites.Create(ctx, &other))
	cleaned, err := invites.DeleteExpired(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), cleaned)
	for _, id := range []uuid.UUID{expired.ID, other.ID} {
		missing, err = invites.GetByID(ctx, id)
		require.NoError(t, err)
		require.Nil(t, missing)
	}
	saved, err = invites.GetByID(ctx, invite.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.NotNil(t, saved.AcceptedAt)
	for _, db := range []*sqlx.DB{tenant, system} {
		for _, ws := range []uuid.UUID{a, b} {
			require.NoError(t, WithExplicitWorkspaceTx(ctx, db, ws, func(ctx context.Context, tx *sqlx.Tx) error {
				var ids []uuid.UUID
				require.NoError(t, tx.SelectContext(ctx, &ids, `SELECT DISTINCT workspace_id FROM workspace_members`))
				require.Equal(t, []uuid.UUID{ws}, ids)
				var otherRole string
				require.NoError(t, tx.GetContext(ctx, &otherRole, `SELECT mesh_workspace_member_role($1,$2)`, b, second.User.ID))
				require.Equal(t, domain.RoleOwner, otherRole)
				var scope string
				require.NoError(t, tx.GetContext(ctx, &scope, `SELECT current_setting('app.current_workspace_id')`))
				require.Equal(t, ws.String(), scope)
				var inviteWs uuid.UUID
				require.NoError(t, tx.GetContext(ctx, &inviteWs, `SELECT mesh_invite_workspace(NULL,$1)`, invite.Token))
				require.Equal(t, a, inviteWs)
				require.NoError(t, tx.GetContext(ctx, &scope, `SELECT current_setting('app.current_workspace_id')`))
				require.Equal(t, ws.String(), scope)
				return nil
			}))
		}
		var count int
		require.NoError(t, db.Get(&count, `SELECT (SELECT count(*) FROM workspace_members)+(SELECT count(*) FROM user_invites)`))
		require.Zero(t, count)
	}

	t.Run("Casdoor", func(t *testing.T) {
		checkCasdoorLogin(t, system)
	})
}

func checkCasdoorLogin(t *testing.T, db *sqlx.DB) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("MESH_DEFAULT_LOCALE", "ru")
	cfg := config.Load()
	require.NoError(t, cfg.Validate())
	const email = "alex@example.com"
	key, keyErr := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, keyErr)
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": idp.URL, "authorization_endpoint": idp.URL + "/authorize",
				"token_endpoint": idp.URL + "/token", "jwks_uri": idp.URL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": "test", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss": idp.URL, "aud": "mesh-client", "sub": "casdoor-user",
				"exp": time.Now().Add(time.Minute).Unix(), "nonce": r.FormValue("code"),
				"email": email, "email_verified": true, "name": email, "displayName": "Alex",
			})
			token.Header["kid"] = "test"
			signed, err := token.SignedString(key)
			if err != nil {
				http.Error(w, "signing failed", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id_token": signed})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	users := NewUserRepo(db)
	workspaces := NewWorkspaceRepo(db)
	const secret = "oidc-db-test-secret"
	svc := auth.NewService(users, NewRefreshTokenRepo(db), workspaces, NewWorkspaceMemberRepo(db), secret)
	oidc := auth.NewOIDCSSOService(auth.OIDCSSOConfig{
		Issuer: idp.URL, ClientID: "mesh-client", JWTSecret: secret,
		RedirectURL: "http://localhost:8005/api/v1/auth/oidc/callback", DefaultLocale: cfg.DefaultLocale,
	}, svc, NewUserIdentityRepo(db))
	login := func() *domain.User {
		t.Helper()
		target, cookie, err := oidc.BuildAuthorizationURL(ctx, "", "/")
		require.NoError(t, err)
		u, err := url.Parse(target)
		require.NoError(t, err)
		q := u.Query()
		user, _, _, err := oidc.CompleteLogin(ctx, q.Get("nonce"), q.Get("state"), cookie)
		require.NoError(t, err)
		stored, err := users.GetByID(ctx, user.ID)
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.Equal(t, stored.Name, user.Name)
		return stored
	}
	first := login()
	require.Equal(t, "Alex", first.Name)
	require.Equal(t, "ru", first.Locale)
	require.False(t, first.LocaleSetExplicitly)
	require.False(t, first.DisplayNameSelfSet)
	list, err := workspaces.ListForUser(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "Пространство — Alex", list[0].Name)
	require.Equal(t, first.UpdatedAt, login().UpdatedAt)
	// An email-only login must preserve the previous provider name and timestamp.
	res, err := NewUserIdentityRepo(db).ProvisionOIDCUser(ctx, repository.OIDCProvisionInput{
		Issuer: idp.URL, Subject: "casdoor-user", Email: email, Name: strings.ToUpper(email),
	})
	require.NoError(t, err)
	require.Equal(t, "Alex", res.User.Name)
	stored, err := users.GetByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, "Alex", stored.Name)
	require.Equal(t, first.UpdatedAt, stored.UpdatedAt)

	// Simulate a pre-upgrade account with an explicitly chosen language.
	first.Name, first.Locale, first.LocaleSetExplicitly = email, "en", true
	require.NoError(t, users.Update(ctx, first))
	legacy, err := users.GetByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, email, legacy.Name)
	updated := login()
	require.Equal(t, first.ID, updated.ID)
	require.Equal(t, "Alex", updated.Name)
	require.True(t, updated.UpdatedAt.After(legacy.UpdatedAt))
	require.Equal(t, "en", updated.Locale)
	require.True(t, updated.LocaleSetExplicitly)

	updated.Name, updated.DisplayNameSelfSet = "Алексей", true
	require.NoError(t, users.Update(ctx, updated))
	beforeManual, err := users.GetByID(ctx, updated.ID)
	require.NoError(t, err)
	manual := login()
	require.Equal(t, beforeManual.UpdatedAt, manual.UpdatedAt)
	require.Equal(t, "Алексей", manual.Name)
	require.True(t, manual.DisplayNameSelfSet)
	list, err = workspaces.ListForUser(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "Пространство — Alex", list[0].Name)
}
