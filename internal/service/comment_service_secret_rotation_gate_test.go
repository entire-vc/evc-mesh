package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// End-to-end tests that a "❓ Blocking @user" marker posted on a
// secret-leak/rotation card behaves according to MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE.

func setupSecretRotationTriageEnv(t *testing.T) triageTestEnv {
	t.Helper()
	env := setupTriageEnv(t, true)
	env.userRepo.AddUser(env.wsID, &domain.User{ID: uuid.New(), Username: "reviewer", Name: "Reviewer"})
	return env
}

// TestEnforceBlockingTriage_SecretLeakCard_ArmsByDefault verifies that with
// MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE unset (default false), secret-leak
// cards still arm human_gate normally.
func TestEnforceBlockingTriage_SecretLeakCard_ArmsByDefault(t *testing.T) {
	t.Setenv("MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE", "")
	env := setupSecretRotationTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	env.taskRepo.items[taskID].Labels = []string{"secret-leak"}
	author := uuid.New()

	comment := &domain.Comment{
		TaskID:     taskID,
		AuthorID:   author,
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @reviewer**: rotate credential now?",
	}
	require.NoError(t, env.svc.Create(context.Background(), comment))

	arms := env.taskMover.humanGateArmCalls()
	require.Len(t, arms, 1, "default unset policy must not suppress human_gate")
	assert.Equal(t, taskID, arms[0].TaskID)
	assert.Equal(t, author, arms[0].Author)
}

// TestEnforceBlockingTriage_SecretLeakCard_DoesNotArm checks that when
// MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE=true, a marker on a `secret-leak`-labelled
// card is still CREATED, does not arm human_gate, and emits a neutral notice.
func TestEnforceBlockingTriage_SecretLeakCard_DoesNotArm(t *testing.T) {
	t.Setenv("MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE", "true")
	env := setupSecretRotationTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	env.taskRepo.items[taskID].Labels = []string{"secret-leak"}
	author := uuid.New()

	comment := &domain.Comment{
		TaskID:     taskID,
		AuthorID:   author,
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @reviewer**: ротировать сейчас?",
	}
	require.NoError(t, env.svc.Create(context.Background(), comment))

	// The original comment was persisted — the ask is not lost, only unarmed.
	persisted, ok := env.commentRepo.items[comment.ID]
	require.True(t, ok, "the marker comment itself must still be created")
	assert.Contains(t, persisted.Body, "ротировать сейчас")

	assert.Empty(t, env.taskMover.humanGateArmCalls(),
		"a secret-leak/rotation card must not arm human_gate when policy suppression is enabled")
	assert.Empty(t, env.taskMover.calls(),
		"must not occupy the triage column either when policy suppresses the class")

	sys := env.systemComments()
	require.Len(t, sys, 1, "an explanation must replace the arm, not vanish silently")
	assert.Contains(t, sys[0].Body, "NOT armed")
	assert.Contains(t, sys[0].Body, "Instance policy suppresses automatic human_gate arming")
	assert.Contains(t, sys[0].Body, "label(s) secret-leak")
	assert.NotContains(t, sys[0].Body, "Pav"+"el")
	assert.NotContains(t, sys[0].Body, "\u041f\u0430\u0432\u0435\u043b")
	assert.NotContains(t, sys[0].Body, "e8388213")
	assert.Contains(t, sys[0].Body, secretRotationNotSecretRotationLabel,
		"the one-label undo must be discoverable in the refusal itself")
}

// TestEnforceBlockingTriage_OrdinaryCard_StillArms is the positive control:
// without it, a version of enforceBlockingTriage that suppressed EVERY marker would
// pass the suppression test for the wrong reason.
func TestEnforceBlockingTriage_OrdinaryCard_StillArms(t *testing.T) {
	t.Setenv("MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE", "true")
	env := setupSecretRotationTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	author := uuid.New()

	comment := &domain.Comment{
		TaskID:     taskID,
		AuthorID:   author,
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @reviewer**: какой хост для деплоя?",
	}
	require.NoError(t, env.svc.Create(context.Background(), comment))

	arms := env.taskMover.humanGateArmCalls()
	require.Len(t, arms, 1, "an ordinary card's marker must arm exactly once")
	assert.Equal(t, taskID, arms[0].TaskID)
	assert.Equal(t, author, arms[0].Author)
}

// TestEnforceBlockingTriage_SeverityCriticalException_StillArms checks that
// confirmed ACTIVE exploitation is an incident, not a deferred rotation ask:
// `severity:critical` is the machine-readable escape hatch in secretRotationExcludeLabels.
func TestEnforceBlockingTriage_SeverityCriticalException_StillArms(t *testing.T) {
	t.Setenv("MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE", "true")
	env := setupSecretRotationTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	env.taskRepo.items[taskID].Labels = []string{"secret-leak", "severity:critical"}
	author := uuid.New()

	comment := &domain.Comment{
		TaskID:     taskID,
		AuthorID:   author,
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @reviewer**: подтверждённая эксплуатация, ротировать немедленно?",
	}
	require.NoError(t, env.svc.Create(context.Background(), comment))

	arms := env.taskMover.humanGateArmCalls()
	require.Len(t, arms, 1, "severity:critical is the active-exploitation escape hatch — it must still arm")
	assert.Equal(t, taskID, arms[0].TaskID)
}

// TestEnforceBlockingTriage_SecretLeakCard_OptOutLabelStillArms proves the one-label
// undo actually works end to end, not just inside the predicate unit tests: a false
// positive must be reversible without touching code.
func TestEnforceBlockingTriage_SecretLeakCard_OptOutLabelStillArms(t *testing.T) {
	t.Setenv("MESH_SUPPRESS_SECRET_ROTATION_HUMAN_GATE", "true")
	env := setupSecretRotationTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	env.taskRepo.items[taskID].Labels = []string{"secret-leak", secretRotationNotSecretRotationLabel}
	author := uuid.New()

	comment := &domain.Comment{
		TaskID:     taskID,
		AuthorID:   author,
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @reviewer**: это не ротация, реальный вопрос",
	}
	require.NoError(t, env.svc.Create(context.Background(), comment))

	arms := env.taskMover.humanGateArmCalls()
	require.Len(t, arms, 1, "the not-secret-rotation label must undo the suppression")
	assert.Equal(t, taskID, arms[0].TaskID)
}
