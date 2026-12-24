package external

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/extsig"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Connections finds the workspace connection (integration_configs row) of an
// extension.
type Connections interface {
	GetByProvider(ctx context.Context, ws uuid.UUID, p domain.IntegrationProvider) (*domain.IntegrationConfig, error)
}

// SecretWriter stores the per-connection signing secret.
type SecretWriter interface {
	Create(ctx context.Context, in domain.CreateSecretInput) (domain.Secret, error)
}

// SecretReader reads current workspace secret values (the same materializer
// the delivery side signs with).
type SecretReader interface {
	ResolveCurrentValues(ctx context.Context, ws uuid.UUID, project, agent *uuid.UUID) ([]domain.MaterializedSecret, error)
}

// Subscriptions is the subscription table.
type Subscriptions interface {
	Create(ctx context.Context, sub *domain.ExtensionEventSubscription) (*domain.ExtensionEventSubscription, error)
	ListByConnection(ctx context.Context, connectionID uuid.UUID) ([]domain.ExtensionEventSubscription, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

// ConsentReader reads the consent recorded on a workspace connection.
type ConsentReader interface {
	GetConsent(ctx context.Context, workspaceID uuid.UUID, extensionID string) (*domain.ExtensionConsent, error)
}

// installRequest is the body of POST {base}{install_path}. The service keeps
// signing_secret and verifies every later event with it. install_code is the
// one-time code the service issued for binding; it is sent only when the
// workspace holds it, so without one the body is unchanged.
type installRequest struct {
	ExtensionID   string    `json:"extension_id"`
	Version       string    `json:"version"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	SigningSecret string    `json:"signing_secret"`
	Events        []string  `json:"events"`
	EventsPath    string    `json:"events_path"`
	InstallCode   string    `json:"install_code,omitempty"`
	// SignatureVersion is sent only when the manifest selects v2, so a v1
	// install body is byte-for-byte what earlier Mesh versions sent. The
	// service pins to it and refuses any other version afterwards.
	SignatureVersion int `json:"signature_version,omitempty"`
	// Settings are the workspace settings the manifest declares
	// (settings.workspace), without the x-secret fields, as encoded JSON so
	// an empty set (none saved, or all reset to defaults) still goes out as
	// "settings":{} (mesh_api 1.1); nil, and so omitted, only for a manifest
	// without workspace settings, whose body stays what earlier Mesh sent.
	Settings json.RawMessage `json:"settings,omitempty"`
}

// Handshaker performs the install handshake for one workspace connection and
// makes the subscriptions match the manifest. It is idempotent: the secret is
// generated once and reused, a repeated handshake sends the same secret.
type Handshaker struct {
	Client  *http.Client
	Conns   Connections
	Secrets SecretWriter
	Reader  SecretReader
	Subs    Subscriptions
	// Tokens delivers the extension actor token to a service whose manifest
	// sets external.token_path. nil disables delivery.
	Tokens TokenStore
	// Consents is the workspace consent: the connection is subscribed only to
	// the declared events it consented to, and one without a consent record to
	// none. nil (tests of the wire format only) subscribes every declared event.
	Consents ConsentReader

	delivery tokenDelivery

	mu   sync.Mutex
	done map[string]string // ws/ext -> fingerprint of the last successful handshake
}

// SecretName is the workspace secret that signs events for an extension.
func SecretName(extensionID string) string {
	return secretPrefix(extensionID) + "_SIGNING_SECRET"
}

// InstallCodeName is the workspace secret holding the binding code the service
// issued. An admin or agent sets it through the workspace secrets API; it never
// lives in the connection settings.
func InstallCodeName(extensionID string) string {
	return secretPrefix(extensionID) + "_INSTALL_CODE"
}

func secretPrefix(extensionID string) string {
	return "EXT_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(extensionID))
}

// Sign is the documented request signature: hex HMAC-SHA256 of
// "{timestamp}.{body}" (docs/webhooks.md).
func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handshaker) key(ws uuid.UUID, ext string) string { return ws.String() + "/" + ext }

// installSettings picks what install tells the service about its workspace
// settings: the fields the manifest's settings.workspace declares and does not
// mark x-secret, with their current values. It is an allow-list over the
// schema, so a key that is not declared never leaves Mesh. nil only when the
// manifest does not declare settings.workspace (SettingFields is nil); a
// declared level, even one without properties, gets a map, empty when none is
// set, so the service tells "back to defaults" ({}) from an old Mesh that
// never sends settings.
func installSettings(m extensions.Manifest, settings map[string]any) map[string]any {
	fields := m.SettingFields(string(extensions.LevelWorkspace))
	if fields == nil {
		return nil
	}
	out := map[string]any{}
	for k, f := range fields {
		v, ok := settings[k]
		if f.Secret || !ok {
			continue
		}
		out[k] = v
	}
	return out
}

// fingerprint covers what the service was told, including the full SHA-256
// digests of the signing secret and the install code, so a rotated secret or a
// new code forces a new handshake, and of the sent settings, so a changed
// setting is delivered by the next Ensure even when its save-time POST failed.
func fingerprint(m extensions.Manifest, events []string, base, secret, code string, settings map[string]any) string {
	ev := slices.Clone(events)
	slices.Sort(ev)
	sum := sha256.Sum256([]byte(secret))
	fp := m.Version + "|" + base + "|" + strings.Join(ev, ",") + "|" + hex.EncodeToString(sum[:])
	if code != "" {
		cs := sha256.Sum256([]byte(code))
		fp += "|" + hex.EncodeToString(cs[:])
	}
	if m.External != nil && m.External.SignatureVersion >= extsig.Version {
		fp += "|sig2"
	}
	if settings != nil {
		// An empty map is hashed too, so a reset to {} differs from the
		// values it replaces and is delivered. encoding/json sorts map
		// keys, so equal settings give equal bytes.
		// A map that does not encode fails the install POST too, so it is
		// never memoised under this fingerprint.
		raw, _ := json.Marshal(settings)
		ss := sha256.Sum256(raw)
		fp += "|settings:" + hex.EncodeToString(ss[:])
	}
	return fp
}

// Forget drops the memo so the next Ensure or Run talks to the service again.
func (h *Handshaker) Forget(ws uuid.UUID, ext string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.done, h.key(ws, ext))
}

// Ensure runs the handshake unless it already succeeded for this version,
// address, event list and signing secret.
func (h *Handshaker) Ensure(ctx context.Context, p *Provider, ws uuid.UUID, settings map[string]any) error {
	base, err := p.baseURL(settings)
	if err != nil {
		return err
	}
	secret, ok, err := h.readSecret(ctx, ws, SecretName(p.Man.ID), "signing secret")
	if err != nil || !ok {
		return h.Run(ctx, p, ws, settings)
	}
	code, err := h.installCode(ctx, p, ws)
	if err != nil {
		return h.Run(ctx, p, ws, settings)
	}
	events, err := h.events(ctx, p.Man, ws)
	if err != nil {
		return h.Run(ctx, p, ws, settings)
	}
	fp := fingerprint(p.Man, events, base, secret, code, h.sentSettings(p, settings))
	h.mu.Lock()
	same := h.done[h.key(ws, p.Man.ID)] == fp
	h.mu.Unlock()
	if same {
		return nil
	}
	return h.Run(ctx, p, ws, settings)
}

// Run does the handshake now: ensure the signing secret, tell the service
// (install_path), then align subscriptions. Errors carry no secret and no
// response body.
func (h *Handshaker) Run(ctx context.Context, p *Provider, ws uuid.UUID, settings map[string]any) error {
	return h.run(ctx, p, ws, settings, true)
}

// Refresh is Run without token delivery, for a re-consent: the service learns
// the consented events and the subscriptions follow, while the actor token is
// neither issued nor rotated. A first delivery still owed (token_path, never
// delivered) stays with the next Run or Ensure, exactly as before the consent.
func (h *Handshaker) Refresh(ctx context.Context, p *Provider, ws uuid.UUID, settings map[string]any) error {
	return h.run(ctx, p, ws, settings, false)
}

func (h *Handshaker) run(ctx context.Context, p *Provider, ws uuid.UUID, settings map[string]any, deliverToken bool) error {
	m := p.Man
	h.Forget(ws, m.ID)
	base, err := p.baseURL(settings)
	if err != nil {
		return err
	}
	conn, err := h.Conns.GetByProvider(ctx, ws, domain.IntegrationProvider(m.ID))
	if err != nil {
		return fmt.Errorf("read connection: %w", err)
	}
	if conn == nil || !conn.IsActive {
		return errors.New("the extension is not connected in this workspace")
	}
	name := SecretName(m.ID)
	secret, err := h.signingSecret(ctx, ws, name)
	if err != nil {
		return err
	}
	code, err := h.installCode(ctx, p, ws)
	if err != nil {
		return err
	}
	events, err := h.events(ctx, m, ws)
	if err != nil {
		return err
	}
	sent := h.sentSettings(p, settings)
	if p.ext.InstallPath != "" {
		raw, err := settingsField(sent)
		if err != nil {
			return err
		}
		if err := h.install(ctx, p, base, installRequest{
			ExtensionID: m.ID, Version: m.Version, WorkspaceID: ws, SigningSecret: secret,
			Events: events, EventsPath: p.ext.EventsPath, InstallCode: code,
			SignatureVersion: installSignatureVersion(p.ext), Settings: raw,
		}, secret); err != nil {
			return err
		}
	}
	if err := h.alignSubscriptions(ctx, conn.ID, base, p.ext.EventsPath, name, events); err != nil {
		return err
	}
	if !deliverToken {
		if p.HasTokenPath() && h.Tokens != nil {
			// Delivery was skipped, so no memo: Ensure must still run it.
			return nil
		}
	} else if err := h.deliverOnInstall(ctx, p, ws, conn.ID, base, secret); err != nil {
		return err
	}
	h.mu.Lock()
	if h.done == nil {
		h.done = map[string]string{}
	}
	h.done[h.key(ws, m.ID)] = fingerprint(m, events, base, secret, code, sent)
	h.mu.Unlock()
	return nil
}

// sentSettings is what install carries in "settings": nothing for an extension
// without an install endpoint.
func (h *Handshaker) sentSettings(p *Provider, settings map[string]any) map[string]any {
	if p.ext.InstallPath == "" {
		return nil
	}
	return installSettings(p.Man, settings)
}

// settingsField is the install body's "settings": nil (absent) for nil, the
// encoded object (also {}) otherwise. The error names no value.
func settingsField(sent map[string]any) (json.RawMessage, error) {
	if sent == nil {
		return nil, nil
	}
	raw, err := json.Marshal(sent)
	if err != nil {
		return nil, errors.New("encode install settings")
	}
	return raw, nil
}

// installSignatureVersion is the version to announce at install: 2 when the
// manifest opts in, 0 (omitted) otherwise.
func installSignatureVersion(e extensions.External) int {
	if e.SignatureVersion >= extsig.Version {
		return extsig.Version
	}
	return 0
}

func publicDeclared(m extensions.Manifest) []string {
	var out []string
	for _, e := range m.Capabilities.Events {
		if extensions.IsPublicEvent(e) && !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// events is what the connection is subscribed to and what install announces:
// the public events the manifest declares that the workspace consented to. An
// event a newer manifest added waits for the consent (POST .../consent); a
// connection with no consent record gets none.
func (h *Handshaker) events(ctx context.Context, m extensions.Manifest, ws uuid.UUID) ([]string, error) {
	declared := publicDeclared(m)
	if h.Consents == nil {
		return declared, nil
	}
	c, err := h.Consents.GetConsent(ctx, ws, m.ID)
	if err != nil {
		return nil, errors.New("consent lookup failed")
	}
	return ConsentedEvents(declared, c), nil
}

// ConsentedEvents keeps the events of declared the consent covers
// ("events:<name>"); none for a nil consent. Never nil.
func ConsentedEvents(declared []string, c *domain.ExtensionConsent) []string {
	out := []string{}
	if c == nil {
		return out
	}
	for _, e := range declared {
		if slices.Contains(c.Capabilities, "events:"+e) {
			out = append(out, e)
		}
	}
	return out
}

// installCode reads the optional binding code; "" when none is set or the
// extension has no install endpoint to send it to.
func (h *Handshaker) installCode(ctx context.Context, p *Provider, ws uuid.UUID) (string, error) {
	if p.ext.InstallPath == "" {
		return "", nil
	}
	v, _, err := h.readSecret(ctx, ws, InstallCodeName(p.Man.ID), "install code")
	return v, err
}

func (h *Handshaker) signingSecret(ctx context.Context, ws uuid.UUID, name string) (string, error) {
	if v, ok, err := h.readSecret(ctx, ws, name, "signing secret"); err != nil || ok {
		return v, err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate signing secret: %w", err)
	}
	_, err := h.Secrets.Create(ctx, domain.CreateSecretInput{
		WorkspaceID: ws, Scope: domain.SecretScopeWorkspace, Name: name, Value: hex.EncodeToString(buf),
		CreatedBy: uuid.Nil, CreatedByType: domain.ActorTypeSystem,
	})
	if err != nil {
		var ae *apierror.Error
		if !errors.As(err, &ae) || ae.Code != http.StatusConflict {
			return "", errors.New("store signing secret failed")
		}
	}
	// Read back what is stored: after a lost create race the other writer's value wins.
	v, ok, err := h.readSecret(ctx, ws, name, "signing secret")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("signing secret is not readable after it was stored")
	}
	return v, nil
}

// readSecret finds a current workspace secret by name. Errors name what was
// looked up (what) and never carry the value.
func (h *Handshaker) readSecret(ctx context.Context, ws uuid.UUID, name, what string) (value string, found bool, err error) {
	all, err := h.Reader.ResolveCurrentValues(ctx, ws, nil, nil)
	if err != nil {
		return "", false, errors.New(what + " lookup failed")
	}
	for i := range all {
		if all[i].Name == name {
			if all[i].Expired || all[i].Value == "" {
				return "", false, errors.New(what + " is expired")
			}
			return all[i].Value, true, nil
		}
	}
	return "", false, nil
}

func (h *Handshaker) install(ctx context.Context, p *Provider, base string, req installRequest, secret string) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, base+p.ext.InstallPath, bytes.NewReader(body))
	if err != nil {
		return errors.New("bad install URL")
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("X-Mesh-Timestamp", ts)
	hr.Header.Set("X-Mesh-Signature", Sign(secret, ts, body))
	hr.Header.Set("User-Agent", "evc-mesh-extension/1.0")
	resp, err := h.Client.Do(hr)
	if err != nil {
		return errors.New("service unreachable")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("install endpoint answered %d", resp.StatusCode)
	}
	return nil
}

// alignSubscriptions makes the connection's webhook subscriptions exactly the
// manifest events pointing at base+events_path, signed with secretRef.
func (h *Handshaker) alignSubscriptions(ctx context.Context, connID uuid.UUID, base, eventsPath, secretRef string, events []string) error {
	if eventsPath == "" {
		events = nil
	}
	target := base + eventsPath
	existing, err := h.Subs.ListByConnection(ctx, connID)
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	have := map[string]bool{}
	for i := range existing {
		s := existing[i]
		if s.Delivery != domain.ExtensionDeliveryWebhook || s.SecretRef != secretRef {
			continue
		}
		if s.Target == target && slices.Contains(events, s.Event) {
			have[s.Event] = true
			continue
		}
		// Ours (signed with the extension secret) but stale: other target or an event the manifest dropped.
		if err := h.Subs.Delete(ctx, s.ID); err != nil {
			return fmt.Errorf("remove stale subscription: %w", err)
		}
	}
	for _, ev := range events {
		if have[ev] {
			continue
		}
		if _, err := h.Subs.Create(ctx, &domain.ExtensionEventSubscription{
			ID: uuid.New(), ConnectionID: connID, Event: ev,
			Delivery: domain.ExtensionDeliveryWebhook, Target: target, SecretRef: secretRef,
		}); err != nil {
			return fmt.Errorf("subscribe %s: %w", ev, err)
		}
	}
	return nil
}
