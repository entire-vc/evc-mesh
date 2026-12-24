package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

func assertNoHardcodedOwnerNames(t *testing.T, body string) {
	t.Helper()
	assert.NotContains(t, body, "Alex")
	assert.NotContains(t, body, "workspace owner")
}

func TestReleaseHumanGate_ActorLabel_CommentAuthorName(t *testing.T) {
	t.Run("not moved from triage", func(t *testing.T) {
		env := setupTriageEnv(t, true)
		taskID := env.seedGatedTask(env.inProgressID)
		env.seedBlockingComment(taskID)

		userID := uuid.New()
		ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			AuthorName: strPtr("Dmitry"),
			Body:       "Looks good, proceed.",
		}))

		sys := env.releaseComments()
		require.Len(t, sys, 1)
		assert.Equal(t,
			"🔓 Auto: human_gate cleared — Dmitry commented after the blocking request.",
			sys[0].Body,
		)
		assertNoHardcodedOwnerNames(t, sys[0].Body)
		require.NotNil(t, sys[0].SystemCode)
		assert.Equal(t, SysCodeGateReleasedHumanReply, *sys[0].SystemCode)
		assert.JSONEq(t, `{"from_triage":false}`, string(sys[0].SystemParams))
	})

	t.Run("moved from triage", func(t *testing.T) {
		ts, _, _ := setupTaskService()
		env := setupTriageEnvWithOptions(t, true, WithCommentTaskService(ts))
		ts.taskRepo, ts.statusRepo = env.taskRepo, env.statusRepo

		todoID := uuid.New()
		env.statusRepo.items[todoID] = &domain.TaskStatus{
			ID: todoID, ProjectID: env.projID, Category: domain.StatusCategoryTodo, Name: "Todo",
		}

		taskID := env.seedGatedTask(env.triageID)
		env.seedBlockingComment(taskID)

		userID := uuid.New()
		ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			AuthorName: strPtr("  Dmitry  "),
			Body:       "Approved, ship it.",
		}))

		assert.Equal(t, todoID, env.taskRepo.items[taskID].StatusID)
		sys := env.releaseComments()
		require.Len(t, sys, 1)
		assert.Equal(t,
			"🔓 Auto: human_gate cleared, task moved from triage → todo — Dmitry commented after the blocking request.",
			sys[0].Body,
		)
		assertNoHardcodedOwnerNames(t, sys[0].Body)
		require.NotNil(t, sys[0].SystemCode)
		assert.Equal(t, SysCodeGateReleasedHumanReply, *sys[0].SystemCode)
		assert.JSONEq(t, `{"from_triage":true}`, string(sys[0].SystemParams))
	})
}

func TestReleaseHumanGate_ActorLabel_UserRepoDisplayName(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorName *string
	}{
		{name: "nil AuthorName", authorName: nil},
		{name: "blank AuthorName", authorName: strPtr("   ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTriageEnv(t, true)
			taskID := env.seedGatedTask(env.inProgressID)
			env.seedBlockingComment(taskID)

			userID := uuid.New()
			env.userRepo.AddUser(env.wsID, &domain.User{
				ID:       userID,
				Email:    "maria@example.com",
				Name:     "Maria Ivanova",
				Username: "maria",
			})

			ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
			require.NoError(t, env.svc.Create(ctx, &domain.Comment{
				TaskID:     taskID,
				AuthorID:   userID,
				AuthorType: domain.ActorTypeUser,
				AuthorName: tc.authorName,
				Body:       "Approved.",
			}))

			sys := env.releaseComments()
			require.Len(t, sys, 1)
			assert.Equal(t,
				"🔓 Auto: human_gate cleared — Maria Ivanova commented after the blocking request.",
				sys[0].Body,
			)
			assertNoHardcodedOwnerNames(t, sys[0].Body)
		})
	}
}

func TestReleaseHumanGate_ActorLabel_UserRepoPlaceholderFallsBackToUsername(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	env.seedBlockingComment(taskID)

	userID := uuid.New()
	env.userRepo.AddUser(env.wsID, &domain.User{
		ID:       userID,
		Email:    "reviewer@example.com",
		Name:     "reviewer@example.com",
		Username: "reviewer_handle",
	})

	ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID:     taskID,
		AuthorID:   userID,
		AuthorType: domain.ActorTypeUser,
		Body:       "Go ahead.",
	}))

	sys := env.releaseComments()
	require.Len(t, sys, 1)
	assert.Equal(t,
		"🔓 Auto: human_gate cleared — @reviewer_handle commented after the blocking request.",
		sys[0].Body,
	)
	assertNoHardcodedOwnerNames(t, sys[0].Body)
}

func TestReleaseHumanGate_ActorLabel_ContextNameFallback(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	env.seedBlockingComment(taskID)

	userID := uuid.New() // intentionally not in userRepo
	ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
	ctx = actorctx.WithActorName(ctx, "Elena")

	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID:     taskID,
		AuthorID:   userID,
		AuthorType: domain.ActorTypeUser,
		Body:       "Confirmed.",
	}))

	sys := env.releaseComments()
	require.Len(t, sys, 1)
	assert.Equal(t,
		"🔓 Auto: human_gate cleared — Elena commented after the blocking request.",
		sys[0].Body,
	)
	assertNoHardcodedOwnerNames(t, sys[0].Body)
}

func TestReleaseHumanGate_ActorLabel_DefaultHumanFallback(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	env.seedBlockingComment(taskID)

	userID := uuid.New() // not in userRepo, no actor name in ctx, nil AuthorName
	ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)

	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID:     taskID,
		AuthorID:   userID,
		AuthorType: domain.ActorTypeUser,
		Body:       "Proceed.",
	}))

	sys := env.releaseComments()
	require.Len(t, sys, 1)
	assert.Equal(t,
		"🔓 Auto: human_gate cleared — a human commented after the blocking request.",
		sys[0].Body,
	)
	assertNoHardcodedOwnerNames(t, sys[0].Body)
}

func TestReleaseHumanGate_ActorLabel_UserRepoAuthoritativeOverEmailAndLocalPart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorName string
		ctxName    string
		username   string
		wantLabel  string
	}{
		{
			name:       "full email in AuthorName and actorctx yields @username",
			authorName: "reviewer@example.com",
			ctxName:    "reviewer@example.com",
			username:   "reviewer_handle",
			wantLabel:  "@reviewer_handle",
		},
		{
			name:       "email local-part in AuthorName and email in actorctx yields @username",
			authorName: "reviewer",
			ctxName:    "reviewer@example.com",
			username:   "reviewer_handle",
			wantLabel:  "@reviewer_handle",
		},
		{
			name:       "placeholder user with empty username returns a human without falling through",
			authorName: "reviewer",
			ctxName:    "reviewer@example.com",
			username:   "",
			wantLabel:  "a human",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTriageEnv(t, true)
			taskID := env.seedGatedTask(env.inProgressID)
			env.seedBlockingComment(taskID)

			userID := uuid.New()
			env.userRepo.AddUser(env.wsID, &domain.User{
				ID:       userID,
				Email:    "reviewer@example.com",
				Name:     "reviewer@example.com",
				Username: tc.username,
			})

			ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
			ctx = actorctx.WithActorName(ctx, tc.ctxName)
			require.NoError(t, env.svc.Create(ctx, &domain.Comment{
				TaskID:     taskID,
				AuthorID:   userID,
				AuthorType: domain.ActorTypeUser,
				AuthorName: strPtr(tc.authorName),
				Body:       "Approved.",
			}))

			sys := env.releaseComments()
			require.Len(t, sys, 1)
			assert.Equal(t,
				"🔓 Auto: human_gate cleared — "+tc.wantLabel+" commented after the blocking request.",
				sys[0].Body,
			)
			assert.NotContains(t, sys[0].Body, "reviewer@example.com")
			if tc.username != "" {
				assert.NotContains(t, sys[0].Body, "— reviewer commented")
			}
			assertNoHardcodedOwnerNames(t, sys[0].Body)
		})
	}
}

func TestReleaseHumanGate_ActorLabel_SkipsEmailWhenUserRepoNilOrFails(t *testing.T) {
	t.Run("userRepo nil skips email in AuthorName and actorctx", func(t *testing.T) {
		env := setupTriageEnvWithOptions(t, true, WithCommentUserRepo(nil))
		taskID := env.seedGatedTask(env.inProgressID)
		env.seedBlockingComment(taskID)

		userID := uuid.New()
		ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
		ctx = actorctx.WithActorName(ctx, "ctx-user@example.com")
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			AuthorName: strPtr("author@example.com"),
			Body:       "Proceed.",
		}))

		sys := env.releaseComments()
		require.Len(t, sys, 1)
		assert.Equal(t,
			"🔓 Auto: human_gate cleared — a human commented after the blocking request.",
			sys[0].Body,
		)
		assertNoHardcodedOwnerNames(t, sys[0].Body)
	})

	t.Run("userRepo GetByID error skips email in AuthorName and actorctx", func(t *testing.T) {
		env := setupTriageEnv(t, true)
		env.userRepo.errToReturn = errors.New("db unavailable")
		taskID := env.seedGatedTask(env.inProgressID)
		env.seedBlockingComment(taskID)

		userID := uuid.New()
		ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
		ctx = actorctx.WithActorName(ctx, "ctx-user@example.com")
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			AuthorName: strPtr("author@example.com"),
			Body:       "Proceed.",
		}))

		sys := env.releaseComments()
		require.Len(t, sys, 1)
		assert.Equal(t,
			"🔓 Auto: human_gate cleared — a human commented after the blocking request.",
			sys[0].Body,
		)
		assertNoHardcodedOwnerNames(t, sys[0].Body)
	})

	t.Run("userRepo nil skips email AuthorName and uses non-email actorctx", func(t *testing.T) {
		env := setupTriageEnvWithOptions(t, true, WithCommentUserRepo(nil))
		taskID := env.seedGatedTask(env.inProgressID)
		env.seedBlockingComment(taskID)

		userID := uuid.New()
		ctx := actorctx.WithActor(context.Background(), userID, domain.ActorTypeUser)
		ctx = actorctx.WithActorName(ctx, "Elena")
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			AuthorName: strPtr("elena@example.com"),
			Body:       "Proceed.",
		}))

		sys := env.releaseComments()
		require.Len(t, sys, 1)
		assert.Equal(t,
			"🔓 Auto: human_gate cleared — Elena commented after the blocking request.",
			sys[0].Body,
		)
		assertNoHardcodedOwnerNames(t, sys[0].Body)
	})
}

func TestSoftGateParked_UsesNeutralHumanWording(t *testing.T) {
	env := setupTriageEnv(t, true)
	env.taskMover.triageStrict = true
	backlogID := uuid.New()
	env.statusRepo.items[backlogID] = &domain.TaskStatus{
		ID: backlogID, ProjectID: env.projID, Category: domain.StatusCategoryBacklog, Name: "Backlog",
	}
	taskID := env.seedTask(env.inProgressID)

	require.NoError(t, env.svc.Create(context.Background(), &domain.Comment{
		TaskID:     taskID,
		AuthorID:   uuid.New(),
		AuthorType: domain.ActorTypeAgent,
		Body:       "❓ **Blocking @owner** [soft]: can this wait a day?",
	}))

	sys := env.systemComments()
	require.Len(t, sys, 1)
	require.NotNil(t, sys[0].SystemCode)
	assert.Equal(t, SysCodeSoftGateParked, *sys[0].SystemCode)
	assert.Contains(t, sys[0].Body, "A human's answer lifts the gate as usual")
	assertNoHardcodedOwnerNames(t, sys[0].Body)
}
