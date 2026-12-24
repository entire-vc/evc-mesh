package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

// (analysis): the gate flickered because fiddler
// comments posted under the author's key counted as a withdrawal, and a marker
// after owner's "ок" re-armed the gate silently.

func TestIsServiceComment(t *testing.T) {
	for _, b := range []string{
		"[fiddler] Восстановление сессии…",
		"  [fiddler] … брошенной",
		"🤖 Auto: задача переведена",
		"**no-stall** проверка",
		"🔀 **fleet-balancer сменил исполнителя**",
		"[intake-sweep] вернул карточку",
		"<!-- alert-member:b2584cbf20b1:resolved -->",
		"<!-- alert-member:b2584cbf20b1:resolved -->\nCorrelated symptom recovered; root remains with its owner.",
		"  \n<!-- ALERT-MEMBER:b2584cbf20b1:firing -->",
	} {
		assert.True(t, isServiceComment(b), b)
	}
	for _, b := range []string{
		"Отзываю запрос: ответ больше не нужен.", "", "fiddler упомянут в тексте",
		"resolved",
		"The symptom resolved; still blocked on the source reference.",
		"Context mentions <!-- alert-member:b2584cbf20b1:resolved -->; this is my own text.",
	} {
		assert.False(t, isServiceComment(b), b)
	}
}

// Path 1: a service comment under the author's key does not release the gate.
func TestReleaseHumanGateOnWithdrawal_ServiceCommentUnderAuthorKey_KeepsGate(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)

	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	for _, body := range []string{
		"[fiddler] Восстановление сессии: карточка не нужна в брошенной очереди, вопрос снят с таймера.",
		"🤖 auto: ответ больше не нужен, блокер самоустранился.",
	} {
		require.NoError(t, env.svc.Create(ctx, &domain.Comment{
			TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent, Body: body,
		}))
	}

	assert.Empty(t, env.taskMover.humanGateCalls(), "service comments must never flip the gate")
	assert.Empty(t, env.releaseComments())
	assert.Empty(t, env.withdrawalMissNotices(), "and must not produce miss notices either")
}

// Positive control: the same words from the author themself do release.
func TestReleaseHumanGateOnWithdrawal_SameWordsFromAuthor_StillReleases(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)

	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "Отзываю свой запрос: ответ больше не нужен, блокер самоустранился.",
	}))
	calls := env.taskMover.humanGateCalls()
	require.Len(t, calls, 1)
	assert.False(t, calls[0].value)
}

func (env triageTestEnv) seedUserReply(taskID uuid.UUID, body string, at time.Time) {
	cid := uuid.New()
	env.commentRepo.items[cid] = &domain.Comment{
		ID: cid, TaskID: taskID, AuthorID: uuid.New(), AuthorType: domain.ActorTypeUser,
		Body: body, CreatedAt: at,
	}
}

func (env triageTestEnv) repeatAskNotices() []domain.Comment {
	var out []domain.Comment
	for _, c := range env.systemComments() {
		if strings.Contains(c.Body, "the previous question already has an answer") {
			out = append(out, c)
		}
	}
	return out
}

// Path 2: a marker after owner's answer is not armed and quotes the answer.
func TestEnforceBlockingTriage_MarkerAfterHumanAnswer_NotArmed(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID) // frozenTime-2h
	env.seedUserReply(taskID, "да - ок", frozenTime.Add(-time.Hour))

	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "Текст абзаца готов.\n\n❓ **Blocking @owner**: утвердить текст?",
	}))

	assert.Empty(t, env.taskMover.humanGateCalls(), "no arm after an answer")
	n := env.repeatAskNotices()
	require.Len(t, n, 1)
	assert.Contains(t, n[0].Body, "да - ок")
	assert.Contains(t, n[0].Body, "supersedes")
}

// Escape hatch and controls: new subject with `supersedes:` arms; no answer arms.
func TestEnforceBlockingTriage_MarkerAfterAnswer_WithSupersedes_Arms(t *testing.T) {
	for name, mk := range map[string]func() *domain.Comment{
		"body line": func() *domain.Comment {
			return &domain.Comment{Body: "❓ **Blocking @owner**: новый предмет — цена.\nsupersedes: ответ «да - ок» не покрывает цену"}
		},
		"metadata": func() *domain.Comment {
			m, _ := json.Marshal(map[string]string{"supersedes": "цена не входила в ответ"})
			return &domain.Comment{Body: "❓ **Blocking @owner**: новый предмет — цена.", Metadata: m}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTriageEnv(t, true)
			taskID := env.seedTask(env.inProgressID)
			askerID := uuid.New()
			env.seedAgentBlockingComment(taskID, askerID)
			env.seedUserReply(taskID, "да - ок", frozenTime.Add(-time.Hour))

			c := mk()
			c.TaskID, c.AuthorID, c.AuthorType = taskID, askerID, domain.ActorTypeAgent
			ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
			require.NoError(t, env.svc.Create(ctx, c))
			assert.Empty(t, env.repeatAskNotices())
			assert.NotEmpty(t, env.taskMover.humanGateArmCalls(), "explicit supersedes must arm")
		})
	}
}

func TestEnforceBlockingTriage_MarkerWithNoAnswerYet_Arms(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)
	// only a fiddler comment after the marker — not an answer
	cid := uuid.New()
	env.commentRepo.items[cid] = &domain.Comment{
		ID: cid, TaskID: taskID, AuthorID: uuid.New(), AuthorType: domain.ActorTypeUser,
		Body: "[fiddler] session restored", CreatedAt: frozenTime.Add(-time.Hour),
	}
	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "❓ **Blocking @owner**: ещё раз, ответа не было",
	}))
	assert.Empty(t, env.repeatAskNotices())
	assert.NotEmpty(t, env.taskMover.humanGateArmCalls())
}

// Path 2b: a recorded decision (human-gate-decisions) counts as an answer too.
func TestEnforceBlockingTriage_MarkerAfterRecordedDecision_NotArmed(t *testing.T) {
	env, hgdRepo := setupHGDTriageEnv(t)
	taskID := env.seedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)
	q := "Владелец в TG: да, ок"
	require.NoError(t, hgdRepo.Create(context.Background(), &domain.HumanGateDecision{
		TaskID: taskID, CanonicalKey: ptr("privacy-policy"), DecidedBy: uuid.New(), Quote: &q,
		Provenance: ptr(domain.HumanGateProvenanceDirect), Channel: ptr(domain.HumanGateChannelMesh),
		CreatedAt: frozenTime.Add(-time.Hour),
	}))
	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "❓ **Blocking @owner**: утвердить текст?",
	}))
	assert.Empty(t, env.taskMover.humanGateArmCalls())
	require.Len(t, env.repeatAskNotices(), 1)
}

// Path 3: hard-class default notice never presents the default as an auto-decision.
func TestPostMarkerDefaultAppliedComment_HardClass_NoAutoDecisionWording(t *testing.T) {
	svc, repo, commentRepo, taskID := newArmingTestServiceWithComments(t)
	repo.items[taskID].HumanGateClass = domain.HumanGateClassHard
	svc.(*taskService).postMarkerDefaultAppliedComment(context.Background(), domain.ArmHumanGateInput{TaskID: taskID})
	c := firstCommentOn(commentRepo, taskID)
	require.NotNil(t, c)
	assert.Contains(t, c.Body, "nothing is applied automatically")
	assert.NotContains(t, c.Body, domain.DefaultMarkerRecommendedDefault)
	assert.NotContains(t, c.Body, "the default is applied automatically")
}

func TestPostMarkerDefaultAppliedComment_SoftClass_KeepsDefault(t *testing.T) {
	svc, repo, commentRepo, taskID := newArmingTestServiceWithComments(t)
	repo.items[taskID].HumanGateClass = domain.HumanGateClassSoft
	svc.(*taskService).postMarkerDefaultAppliedComment(context.Background(), domain.ArmHumanGateInput{TaskID: taskID})
	c := firstCommentOn(commentRepo, taskID)
	require.NotNil(t, c)
	assert.Contains(t, c.Body, domain.DefaultMarkerRecommendedDefault)
}

// Review finding: an unrelated human remark while the ask is still live is not
// an answer — the new marker must still arm (reaffirm).
func TestEnforceBlockingTriage_UnrelatedHumanCommentWhileGateUp_StillArms(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)
	env.seedUserReply(taskID, "кстати, посмотри ещё логи за вчера", frozenTime.Add(-time.Hour))

	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "❓ **Blocking @owner**: всё ещё нужен выбор A/Б",
	}))
	assert.Empty(t, env.repeatAskNotices())
	assert.NotEmpty(t, env.taskMover.humanGateArmCalls())
}

// A direct reply to the marker is an answer even if the gate flag is still up.
func TestEnforceBlockingTriage_DirectReplyWhileGateUp_NotArmed(t *testing.T) {
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	askerID := uuid.New()
	env.seedAgentBlockingComment(taskID, askerID)
	var markerID uuid.UUID
	for id, c := range env.commentRepo.items {
		if hasBlockingMarker(c.Body) {
			markerID = id
		}
	}
	rid := uuid.New()
	env.commentRepo.items[rid] = &domain.Comment{
		ID: rid, TaskID: taskID, AuthorID: uuid.New(), AuthorType: domain.ActorTypeUser,
		Body: "вариант A", ParentCommentID: &markerID, CreatedAt: frozenTime.Add(-time.Hour),
	}
	ctx := actorctx.WithActor(context.Background(), askerID, domain.ActorTypeAgent)
	require.NoError(t, env.svc.Create(ctx, &domain.Comment{
		TaskID: taskID, AuthorID: askerID, AuthorType: domain.ActorTypeAgent,
		Body: "❓ **Blocking @owner**: подтвердить A?",
	}))
	assert.Empty(t, env.taskMover.humanGateArmCalls())
	require.Len(t, env.repeatAskNotices(), 1)
}

type errHGDListRepo struct {
	repository.HumanGateDecisionRepository
	err error
}

func (r *errHGDListRepo) ListByTask(context.Context, uuid.UUID) ([]domain.HumanGateDecision, error) {
	return nil, r.err
}

func TestHumanGateServiceComments_ErrorLoggingPaths(t *testing.T) {
	ctx := context.Background()
	env := setupTriageEnv(t, true)
	taskID := env.seedGatedTask(env.inProgressID)
	task := env.taskRepo.items[taskID]
	markerAt := frozenTime.Add(-2 * time.Hour)
	env.commentRepo.items[uuid.New()] = &domain.Comment{
		ID: uuid.New(), TaskID: taskID, AuthorID: uuid.New(), AuthorType: domain.ActorTypeAgent,
		Body: "Blocking @owner: initial ask", CreatedAt: markerAt,
	}
	cur := &domain.Comment{ID: uuid.New(), TaskID: taskID, AuthorID: uuid.New(), AuthorType: domain.ActorTypeAgent, Body: "Blocking @owner: repeat"}

	// 1. ListByTask fails during repeat-ask check.
	env.commentRepo.listByTaskErr = errors.New("comment list boom")
	assert.Nil(t, env.svc.findAnswerSincePriorMarker(ctx, task, cur))

	// 2. hgdRepo.ListByTask fails during repeat-ask check.
	env.commentRepo.listByTaskErr = nil
	env.svc.hgdRepo = &errHGDListRepo{err: errors.New("hgd list boom")}
	assert.Nil(t, env.svc.findAnswerSincePriorMarker(ctx, task, cur))

	// 3. postRepeatAskNotice fails to create system comment.
	env.commentRepo.errToReturn = errors.New("repeat notice boom")
	env.svc.postRepeatAskNotice(ctx, task, &priorAnswer{at: frozenTime, quote: "approved"})
}

type fakeMarkerReclassifier struct {
	*MockTaskRepository
	ids        []uuid.UUID
	reclassErr error
	deadline   *time.Time
}

func (r *fakeMarkerReclassifier) ListMarkerArmedHardGateIDs(_ context.Context, after uuid.UUID, _ int) ([]uuid.UUID, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	return r.ids, nil
}

func (r *fakeMarkerReclassifier) ReclassifyHumanGateSoft(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) (*time.Time, bool, error) {
	if r.reclassErr != nil {
		return nil, false, r.reclassErr
	}
	return r.deadline, true, nil
}

func TestReclassifyMarkerGate_ErrorAndReplaceLoggingPaths(t *testing.T) {
	ctx := context.Background()
	env := setupTriageEnv(t, true)
	author := uuid.New()
	markerBody := "Blocking @owner: pick a style? (default: compact)"
	reason := gateReasonFromMarker(markerBody, "owner")
	oldDef := "old-default"
	taskID := env.seedTask(env.inProgressID)
	env.taskRepo.items[taskID].HumanGate = true
	env.taskRepo.items[taskID].HumanGateClass = domain.HumanGateClassHard
	env.taskRepo.items[taskID].GateAuthor = &author
	env.taskRepo.items[taskID].GateReason = &reason
	env.taskRepo.items[taskID].RecommendedDefault = &oldDef

	cid := uuid.New()
	env.commentRepo.items[cid] = &domain.Comment{
		ID: cid, TaskID: taskID, AuthorID: author, AuthorType: domain.ActorTypeAgent,
		Body: markerBody, CreatedAt: frozenTime,
	}

	reclassRepo := &fakeMarkerReclassifier{
		MockTaskRepository: env.taskRepo,
		ids:                []uuid.UUID{taskID},
		reclassErr:         errors.New("reclassify boom"),
	}
	env.svc.taskRepo = reclassRepo
	n, err := env.svc.ReconcileMarkerGateClasses(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	// Reclassify succeeds, StoredDefault differs from ask default, and commentRepo.Create fails.
	dl := frozenTime.Add(24 * time.Hour)
	reclassRepo.reclassErr = nil
	reclassRepo.deadline = &dl
	env.commentRepo.createFailFor = func(*domain.Comment) bool { return true }
	n, err = env.svc.ReconcileMarkerGateClasses(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}
