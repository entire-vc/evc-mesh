package service

import (
	"context"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type PrechangeHandbackStore interface {
	InspectPrechangeHandback(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, *domain.PrechangeHandbackEvidence) (*domain.PrechangeHandbackCandidate, *domain.PrechangeHandbackReceipt, error)
	CommitPrechangeHandback(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, domain.PrechangeHandbackRequest) (*domain.PrechangeHandbackReceipt, bool, error)
}

type PrechangeHandbackService struct {
	store PrechangeHandbackStore
	hooks TurnHooks
}

func NewPrechangeHandbackService(store PrechangeHandbackStore, hooks TurnHooks) *PrechangeHandbackService {
	return &PrechangeHandbackService{store: store, hooks: hooks}
}

func (s *PrechangeHandbackService) Inspect(ctx context.Context, taskID, workspaceID, reviewerID uuid.UUID, key *domain.PrechangeHandbackEvidence) (*domain.PrechangeHandbackCandidate, *domain.PrechangeHandbackReceipt, error) {
	return s.store.InspectPrechangeHandback(ctx, taskID, workspaceID, reviewerID, key)
}

func (s *PrechangeHandbackService) Commit(ctx context.Context, taskID, workspaceID, reviewerID uuid.UUID, req domain.PrechangeHandbackRequest) (*domain.PrechangeHandbackReceipt, error) {
	receipt, applied, err := s.store.CommitPrechangeHandback(ctx, taskID, workspaceID, reviewerID, req)
	if err != nil {
		return nil, err
	}
	if applied {
		s.hooks.AfterTurn(context.WithoutCancel(ctx), taskID, domain.TurnOutcomeHandoff, true)
	}
	return receipt, nil
}
