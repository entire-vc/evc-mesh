package extensions

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ErrConnectionLookup distinguishes a workspace read failure from a failure
// reading the instance level.
var ErrConnectionLookup = errors.New("workspace connection lookup failed")

// Connection is a workspace-level connection row for one extension.
type Connection struct {
	Settings map[string]any
	IsActive bool
}

// InstanceSetting is the instance-level setting for one extension.
type InstanceSetting struct {
	Settings map[string]any
	Enabled  bool
}

// ConnectionStore reads workspace connections. A missing row is (nil, nil).
type ConnectionStore interface {
	Connection(ctx context.Context, workspaceID uuid.UUID, extensionID string) (*Connection, error)
}

// InstanceStore reads instance-level settings. A missing entry is (nil, nil).
type InstanceStore interface {
	InstanceSetting(ctx context.Context, extensionID string) (*InstanceSetting, error)
}

// ResolveSettings is the single implementation of the resolution order
// (spec 03 §1): workspace connection -> instance setting -> off.
//
// Levels never mix. A workspace row governs whenever it exists: is_active=false
// means "off in this workspace" and does not fall through to the instance
// setting (and does not touch it). Only the absence of a row lets the
// instance level decide. inst may be nil (no instance level yet).
//
// The allow-list governs over both levels: a refused extension resolves as
// off with NotAllowed set. allow may be nil (everything allowed).
func ResolveSettings(ctx context.Context, conns ConnectionStore, inst InstanceStore, allow AllowList, workspaceID uuid.UUID, extensionID string) (Resolved, error) {
	res, err := resolveLevels(ctx, conns, inst, workspaceID, extensionID)
	if err != nil {
		return Resolved{}, err
	}
	return ApplyAllowList(ctx, allow, extensionID, res)
}

func resolveLevels(ctx context.Context, conns ConnectionStore, inst InstanceStore, workspaceID uuid.UUID, extensionID string) (Resolved, error) {
	res := Resolved{ExtensionID: extensionID, Source: SourceNone}

	if conns != nil {
		c, err := conns.Connection(ctx, workspaceID, extensionID)
		if err != nil {
			return Resolved{}, fmt.Errorf("%w: %w", ErrConnectionLookup, err)
		}
		if c != nil {
			res.Source = SourceWorkspace
			res.Enabled = c.IsActive
			if c.IsActive {
				res.Settings = c.Settings
			}
			// The instance row does not govern here. It is read only to tell the
			// UI the instance level is off, so a failing lookup must not break
			// resolution: the flag is simply left unset.
			if inst != nil {
				if s, err := inst.InstanceSetting(ctx, extensionID); err == nil {
					res.InstanceDisabled = s != nil && !s.Enabled
				}
			}
			return res, nil
		}
	}

	if inst != nil {
		s, err := inst.InstanceSetting(ctx, extensionID)
		if err != nil {
			return Resolved{}, err
		}
		if s != nil && s.Enabled {
			res.Source = SourceInstance
			res.Enabled = true
			res.Settings = s.Settings
		}
		res.InstanceDisabled = s != nil && !s.Enabled
	}
	return res, nil
}

// BaseProvider gives an extension the shared Resolve plus neutral defaults for
// Health, Hooks and UI. Embed it and override what differs; Validate stays
// with the extension.
type BaseProvider struct {
	Man   Manifest
	Conns ConnectionStore
	Inst  InstanceStore
	Allow AllowList
}

func (b BaseProvider) Manifest() Manifest { return b.Man }

func (b BaseProvider) Resolve(ctx context.Context, workspaceID uuid.UUID) (Resolved, error) {
	return ResolveSettings(ctx, b.Conns, b.Inst, b.Allow, workspaceID, b.Man.ID)
}

type instanceLookup func(context.Context, string) (*InstanceSetting, error)

func (f instanceLookup) InstanceSetting(ctx context.Context, extensionID string) (*InstanceSetting, error) {
	return f(ctx, extensionID)
}

// ResolveLiveConnection reads the governing settings without opening instance
// secrets. A live API check fails closed if it cannot read the workspace's
// override. An empty workspace placeholder still inherits the instance.
func (b BaseProvider) ResolveLiveConnection(ctx context.Context, workspaceID uuid.UUID, hasConnection func(Resolved) bool) (Resolved, error) {
	res, err := resolveLevels(ctx, b.Conns, nil, workspaceID, b.Man.ID)
	if err != nil {
		return Resolved{}, err
	}
	if res.Source == SourceWorkspace && (!res.Enabled || hasConnection(res)) {
		return ApplyAllowList(ctx, b.Allow, b.Man.ID, res)
	}
	inst := b.Inst
	if store, ok := inst.(*DBInstanceStore); ok {
		inst = instanceLookup(store.storedInstanceSetting)
	}
	return ResolveSettings(ctx, nil, inst, b.Allow, workspaceID, b.Man.ID)
}

func (b BaseProvider) Health(_ context.Context, r Resolved) HealthReport {
	return HealthReport{OK: r.Enabled}
}

func (b BaseProvider) Hooks() Hooks { return Hooks{} }
