package actorctx

import (
	"context"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

const keyUserPATScopes contextKeyType = "mesh_user_pat_scopes"

// WithUserPATScopes marks the context as authenticated by a scoped personal
// API token (mpat_) carrying scopes. A context without the mark is an
// interactive user session, an agent or a system actor.
func WithUserPATScopes(ctx context.Context, scopes []string) context.Context {
	cp := append([]string{}, scopes...)
	return context.WithValue(ctx, keyUserPATScopes, cp)
}

// UserPATScopes returns the scopes of the personal API token the request
// authenticated with; ok is false when it did not use one.
func UserPATScopes(ctx context.Context) (scopes []string, ok bool) {
	scopes, ok = ctx.Value(keyUserPATScopes).([]string)
	return scopes, ok
}

// IsUserPAT reports whether the actor is a personal API token.
func IsUserPAT(ctx context.Context) bool {
	_, ok := UserPATScopes(ctx)
	return ok
}

// CanAnswerHumanGate reports whether the context's actor may answer (release)
// a human gate or sign off for a person: a user, and — when that user acts
// through a personal API token — only a token holding human_gate:answer.
func CanAnswerHumanGate(ctx context.Context) bool {
	_, actorType := FromContext(ctx)
	if actorType != domain.ActorTypeUser {
		return false
	}
	scopes, isPAT := UserPATScopes(ctx)
	if !isPAT {
		return true
	}
	for _, s := range scopes {
		if s == domain.UserTokenScopeHumanGateAnswer {
			return true
		}
	}
	return false
}
