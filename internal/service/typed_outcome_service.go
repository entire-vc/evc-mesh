package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Page bounds of the turn-outcome read.
const (
	DefaultTurnOutcomeLimit = 20
	MaxTurnOutcomeLimit     = 100
)

// TypedOutcomeService is the runner's side of typed turn outcomes
// (docs/api/typed-outcomes.md): the reads it uses in place of parsing the last
// comment, and the resolve it calls when it observed a wait's event.
type TypedOutcomeService interface {
	ListTurnOutcomes(ctx context.Context, taskID uuid.UUID, sessionID *string, limit int) ([]domain.TurnOutcome, error)
	ActiveWait(ctx context.Context, taskID uuid.UUID, agentID *uuid.UUID) (*domain.TaskWait, error)
	// WaitReceipt reads an active or resolved wait on its source card. Access
	// is checked on that card by the route, never on the wait's target.
	WaitReceipt(ctx context.Context, taskID, waitID uuid.UUID) (*domain.TaskWait, error)
	// ResolveWait ends a wait whose event was observed. resolved is false when
	// the wait had already ended with the same resolution (an idempotent repeat).
	ResolveWait(ctx context.Context, taskID, waitID uuid.UUID, by WaitResolver, in ResolveWaitInput) (w *domain.TaskWait, resolved bool, err error)
}

// WaitResolver is the authenticated caller of the resolve route.
type WaitResolver struct {
	AgentID         uuid.UUID
	AuthWorkspaceID uuid.UUID
	Connector       bool
	Native          bool // Presented native agent key, never actor-shaped delegation.
}

// ResolveWaitInput is the body of POST /tasks/:task_id/waits/:wait_id/resolve.
type ResolveWaitInput struct {
	Resolution  string                   `json:"resolution"`
	Cause       string                   `json:"cause"`
	ResultClaim *domain.NamedResultClaim `json:"result_claim,omitempty"`
}

func (in *ResolveWaitInput) UnmarshalJSON(raw []byte) error {
	type plain ResolveWaitInput
	var value plain
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if claim, ok := fields["result_claim"]; ok && bytes.Equal(bytes.TrimSpace(claim), []byte("null")) {
		return fmt.Errorf("result_claim must be an object")
	}
	*in = ResolveWaitInput(value)
	return nil
}

// ControllerCheck reports whether the caller is a controller of workspace ws
// (postgres.RuntimeRepo.IsController).
type ControllerCheck func(ctx context.Context, ws uuid.UUID, by WaitResolver) (bool, error)

type typedOutcomeService struct {
	waits       repository.TaskWaitRepository
	outcomes    repository.TurnOutcomeRepository
	controllers ControllerCheck
}

// TypedOutcomeOption configures the service.
type TypedOutcomeOption func(*typedOutcomeService)

// WithControllerCheck lets a workspace's controller resolve any wait in it;
// without it only the wait's own agent may.
func WithControllerCheck(c ControllerCheck) TypedOutcomeOption {
	return func(s *typedOutcomeService) { s.controllers = c }
}

// NewTypedOutcomeService creates the service.
func NewTypedOutcomeService(waits repository.TaskWaitRepository, outcomes repository.TurnOutcomeRepository, opts ...TypedOutcomeOption) TypedOutcomeService {
	s := &typedOutcomeService{waits: waits, outcomes: outcomes}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *typedOutcomeService) ListTurnOutcomes(ctx context.Context, taskID uuid.UUID, sessionID *string, limit int) ([]domain.TurnOutcome, error) {
	if limit <= 0 {
		limit = DefaultTurnOutcomeLimit
	}
	if limit > MaxTurnOutcomeLimit {
		limit = MaxTurnOutcomeLimit
	}
	return s.outcomes.ListByTask(ctx, taskID, sessionID, limit)
}

func (s *typedOutcomeService) ActiveWait(ctx context.Context, taskID uuid.UUID, agentID *uuid.UUID) (*domain.TaskWait, error) {
	w, err := s.waits.GetActive(ctx, taskID, agentID)
	if err != nil {
		return nil, err
	}
	return s.withResultSnapshot(ctx, w)
}

func (s *typedOutcomeService) WaitReceipt(ctx context.Context, taskID, waitID uuid.UUID) (*domain.TaskWait, error) {
	w, _, err := s.waits.GetForTask(ctx, taskID, waitID)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, apierror.NotFound("Wait")
	}
	return s.withResultSnapshot(ctx, w)
}

func (s *typedOutcomeService) withResultSnapshot(ctx context.Context, w *domain.TaskWait) (*domain.TaskWait, error) {
	if w == nil || w.Kind != domain.TaskWaitResult || w.ResolvedAt != nil {
		return w, nil
	}
	r, ok := s.waits.(repository.NamedResultWaitRepository)
	if !ok {
		return nil, apierror.Conflict("named result snapshots are unavailable")
	}
	snapshot, err := r.ResultSnapshot(ctx, w)
	if err != nil {
		return nil, err
	}
	w.ResultSnapshot = snapshot
	return w, nil
}

// ResolveWait marks a wait ended by the event the runner observed. Only the
// wait's own agent (the lane key the runner turns with) or a controller of
// the card's workspace (its reporter key) may; a person may not. Idempotent:
// a repeat with the same resolution returns the stored row, another
// resolution of an ended wait is a conflict.
func (s *typedOutcomeService) ResolveWait(ctx context.Context, taskID, waitID uuid.UUID, by WaitResolver, in ResolveWaitInput) (*domain.TaskWait, bool, error) {
	if by.AgentID == uuid.Nil {
		return nil, false, apierror.Forbidden("only the wait's own agent or the workspace's controller resolves a wait")
	}
	res := domain.WaitResolution(strings.TrimSpace(in.Resolution))
	if res == "" {
		res = domain.WaitResolutionMet
	}
	fields := map[string]string{}
	if !res.ResolvableByRoute() {
		fields["resolution"] = "must be met, cancelled, expired or invalid"
	}
	cause := strings.TrimSpace(in.Cause)
	if cause == "" || utf8.RuneCountInString(cause) > domain.MaxResolveCauseLen {
		fields["cause"] = "is required, at most 200 characters: what ended the wait"
	}
	if len(fields) > 0 {
		return nil, false, apierror.ValidationError(fields)
	}
	w, ws, err := s.waits.GetForTask(ctx, taskID, waitID)
	if err != nil {
		return nil, false, err
	}
	if w == nil {
		return nil, false, apierror.NotFound("Wait")
	}
	if w.Kind == domain.TaskWaitSharedResult {
		return nil, false, apierror.NotFound("Wait")
	}
	if w.ResultObserverGrantID != nil && (!by.Native || by.Connector || by.AgentID != w.AgentID || by.AuthWorkspaceID != ws) {
		return nil, false, apierror.NotFound("Wait")
	}
	if by.AgentID != w.AgentID {
		allowed := false
		if s.controllers != nil {
			if allowed, err = s.controllers(ctx, ws, by); err != nil {
				return nil, false, err
			}
		}
		if !allowed {
			return nil, false, apierror.Forbidden("only the wait's own agent or the workspace's controller resolves a wait")
		}
	}
	if in.ResultClaim != nil {
		if w.Kind != domain.TaskWaitResult {
			return nil, false, apierror.BadRequest("result_claim is only valid for a named result wait")
		}
		if res != domain.WaitResolutionMet && res != domain.WaitResolutionInvalid {
			return nil, false, apierror.BadRequest("result_claim requires met or invalid resolution")
		}
		r, ok := s.waits.(repository.NamedResultWaitRepository)
		if !ok {
			return nil, false, apierror.Conflict("named result claims are unavailable")
		}
		return r.ClaimResult(ctx, taskID, waitID, by.AgentID, by.AuthWorkspaceID, by.Connector, *in.ResultClaim, res, cause)
	}
	// A cause alone is not delivery proof. Cancellation remains available.
	if w.Kind == domain.TaskWaitResult && res == domain.WaitResolutionMet {
		return nil, false, apierror.BadRequest("a named result requires a durable server seal; met/cause alone is not delivery proof")
	}
	if w.ResolvedAt == nil {
		var resolved bool
		w, resolved, err = s.waits.ResolveWithCause(ctx, taskID, waitID, res, cause, by.AgentID)
		if err != nil || resolved {
			return w, resolved, err
		}
	}
	if w.Resolution != nil && *w.Resolution == res {
		return w, false, nil
	}
	got := ""
	if w.Resolution != nil {
		got = string(*w.Resolution)
	}
	return nil, false, apierror.Conflict("the wait already ended as " + got)
}
