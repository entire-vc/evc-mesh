package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// TurnCommandHandler serves the turn-ending commands wait_for, continue_next,
// hand_off, add_note and ask_human (docs/api/typed-outcomes.md §Commands 1, 2, 6, 7, 8).
type TurnCommandHandler struct {
	svc    *service.TurnCommandService
	tasks  taskIDResolver
	shared *SharedResultHandler
}

func (h *TurnCommandHandler) WithSharedResults(shared *SharedResultHandler) *TurnCommandHandler {
	h.shared = shared
	return h
}

// NewTurnCommandHandler creates the handler.
func NewTurnCommandHandler(svc *service.TurnCommandService, tasks taskIDResolver) *TurnCommandHandler {
	return &TurnCommandHandler{svc: svc, tasks: tasks}
}

type turnCommonBody struct {
	SessionID *string `json:"session_id"`
	TurnID    *string `json:"turn_id"`
}

func (b turnCommonBody) common() service.TurnCommon {
	return service.TurnCommon{SessionID: b.SessionID, TurnID: b.TurnID}
}

type waitForBody struct {
	turnCommonBody
	shared            *domain.SharedResultWaitRequest
	On                string      `json:"on"`
	TargetTaskID      *uuid.UUID  `json:"target_task_id"`
	TargetCondition   *string     `json:"target_condition"`
	Criterion         *string     `json:"criterion"`
	ResultName        *string     `json:"result_name"`
	ResultHeadSHA     *string     `json:"result_head_sha"`
	ResultPreviewRef  *string     `json:"result_preview_ref"`
	ResultPublisherID *uuid.UUID  `json:"result_publisher_id"`
	VCSLinkID         *uuid.UUID  `json:"vcs_link_id"`
	Provider          *string     `json:"provider"`
	ProjectPath       *string     `json:"project_path"`
	MRIID             *int        `json:"mr_iid"`
	PipelineID        *int64      `json:"pipeline_id"`
	RequiredJobs      []string    `json:"required_jobs"`
	Until             *string     `json:"until"`
	UntilAt           untilAtJSON `json:"until_at"`
	EventRef          *string     `json:"event_ref"`
	Source            *string     `json:"source"`
	Why               *string     `json:"why"`
	AfterSHA          *string     `json:"after_sha"`
	AfterPipelineID   *int64      `json:"after_pipeline_id"`
	AfterStatus       *string     `json:"after_status"`
	Registration      *string     `json:"registration"`
	RegistrationRef   *string     `json:"registration_ref"`
	Note              string      `json:"note"`
}

type waitFieldError struct{ field, kind string }

func (e *waitFieldError) Error() string {
	return e.field + " is not a field of an on=" + e.kind + " wait"
}

// Inspect key presence as well as values: a foreign null or empty list is
// still a declaration of a field this kind cannot interpret.
func (b *waitForBody) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	var kind string
	if rawKind, ok := fields["on"]; ok {
		if err := json.Unmarshal(rawKind, &kind); err != nil {
			return err
		}
	}
	if kind == "shared_result" {
		var shared domain.SharedResultWaitRequest
		if err := domain.DecodeSharedResultJSON(raw, &shared); err != nil {
			return err
		}
		if err := shared.Validate(); err != nil {
			return err
		}
		b.shared = &shared
		return nil
	}
	allowed := map[string]bool{"on": true, "target_task_id": true, "result_name": true,
		"result_head_sha": true, "result_preview_ref": true, "result_publisher_id": true,
		"session_id": true, "turn_id": true, "note": true}
	for key := range fields {
		if key == "disclosure_id" || key == "shared_result_binding" {
			return &waitFieldError{field: key, kind: kind}
		}
		if (kind == "result" && !allowed[key]) || (kind != "result" && strings.HasPrefix(key, "result_")) {
			return &waitFieldError{field: key, kind: kind}
		}
	}
	type plain waitForBody
	return json.Unmarshal(raw, (*plain)(b))
}

// untilAtJSON is until_at in a wait_for body. Anything but an RFC 3339 time
// with Z or an offset ("6h", "2026-10-30T03:00:00") is a refused time wait,
// 422 naive_time, not a malformed body.
type untilAtJSON struct{ Time *time.Time }

type untilAtTimeError struct{ value string }

func (e *untilAtTimeError) Error() string {
	return "until_at must be an absolute RFC 3339 time with Z or an offset, not " + e.value
}

func (u *untilAtJSON) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		u.Time = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return &untilAtTimeError{value: string(b)}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return &untilAtTimeError{value: string(b)}
	}
	u.Time = &t
	return nil
}

// bindWaitFor binds a wait_for body; a naive or relative until_at is 422.
func bindWaitFor(c echo.Context, b *waitForBody) *apierror.Error {
	err := c.Bind(b)
	if err == nil {
		return nil
	}
	var fieldErr *waitFieldError
	if errors.As(err, &fieldErr) {
		return &apierror.Error{Code: http.StatusUnprocessableEntity, ErrorCode: domain.CodeInvalidTarget, Message: fieldErr.Error()}
	}
	var uaErr *untilAtTimeError
	if errors.As(err, &uaErr) {
		return &apierror.Error{Code: http.StatusUnprocessableEntity, ErrorCode: domain.CodeNaiveTime, Message: uaErr.Error()}
	}
	return bodyError(err)
}

// bodyError renders a body that does not bind, naming what is wrong: the field
// and the type it expected, or the body itself when it is not a JSON object,
// so the caller can fix the call instead of guessing from a bare "invalid
// request body".
func bodyError(err error) *apierror.Error {
	const msg = "invalid request body: "
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		return apierror.BadRequest(fmt.Sprintf("%sbody is not valid JSON at byte %d: %s", msg, syn.Offset, syn.Error()))
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return apierror.BadRequest(msg + "body is not valid JSON: it ends before the JSON value is complete")
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		if te.Field == "" {
			return apierror.BadRequest(msg + "body must be a JSON object, got " + te.Value)
		}
		return apierror.BadRequest(fmt.Sprintf("%s%s must be %s, got %s", msg, te.Field, te.Type, te.Value))
	}
	var he *echo.HTTPError
	if errors.As(err, &he) {
		if m, ok := he.Message.(string); ok && m != "" {
			return apierror.BadRequest(msg + "body: " + m)
		}
	}
	return apierror.BadRequest(msg + "body: " + err.Error())
}

// turnError renders a command refusal: an OutcomeError is 422 with its code,
// everything else keeps the usual mapping.
func turnError(c echo.Context, err error) error {
	var oe *domain.OutcomeError
	if errors.As(err, &oe) {
		return c.JSON(http.StatusUnprocessableEntity, &apierror.Error{
			Code: http.StatusUnprocessableEntity, ErrorCode: oe.Code, Message: oe.Message,
		})
	}
	return handleError(c, err)
}

func (h *TurnCommandHandler) taskID(c echo.Context) (uuid.UUID, error) {
	return resolveTaskID(c.Request().Context(), c.Param("task_id"), h.tasks)
}

// WaitFor handles POST /tasks/:task_id/wait.
func (h *TurnCommandHandler) WaitFor(c echo.Context) error {
	id, err := h.taskID(c)
	if err != nil {
		return handleError(c, err)
	}
	replay := renderWritten[domain.TurnCommandResult](c, http.StatusCreated, nil)
	if done, answer := replayWritten(c, domain.IdemRouteTaskWait, id, replay); done {
		return answer
	}
	fence, err := checkoutBoundFenceFromRequest(c, id)
	if err != nil {
		return handleError(c, err)
	}
	var b waitForBody
	if apiErr := bindWaitFor(c, &b); apiErr != nil {
		return c.JSON(apiErr.Code, apiErr)
	}
	if b.shared != nil {
		if h.shared == nil {
			return handleError(c, apierror.NotFound("Shared result"))
		}
		return h.shared.arm(c, id, *b.shared, fence)
	}
	// The body guard is scoped to the source workspace. Card waits may cross
	// it only through the transactional membership check; retain the existing
	// project restriction for targets in the source workspace.
	targetDenied := b.TargetTaskID != nil && !mw.MayAccessTask(c, *b.TargetTaskID)
	actorID, actorType := actorctx.FromContext(c.Request().Context())
	if targetDenied && b.On == string(domain.TaskWaitResult) {
		if _, _, nativeErr := observerNativeActor(c); nativeErr != nil {
			return handleError(c, nativeErr)
		}
	}
	if targetDenied && ((b.On != string(domain.TaskWaitCard) && b.On != string(domain.TaskWaitResult)) || actorID == uuid.Nil || actorType != domain.ActorTypeAgent) {
		return c.JSON(http.StatusNotFound, apierror.NotFoundWithDetails("Task", "target_task_id names no card you can read"))
	}
	common := b.common()
	common.Fence = fence
	common.Receipt = idemReceipt(c, domain.IdemRouteTaskWait, id)
	res, err := h.svc.WaitFor(c.Request().Context(), id, service.WaitForInput{
		DenySameWorkspaceTarget: targetDenied,
		TurnCommon:              common, On: b.On, TargetTaskID: b.TargetTaskID, TargetCondition: b.TargetCondition,
		Criterion: b.Criterion, VCSLinkID: b.VCSLinkID, Provider: b.Provider, ProjectPath: b.ProjectPath, MRIID: b.MRIID,
		ResultName: b.ResultName, ResultHeadSHA: b.ResultHeadSHA, ResultPreviewRef: b.ResultPreviewRef, ResultPublisherID: b.ResultPublisherID,
		PipelineID: b.PipelineID, RequiredJobs: b.RequiredJobs, Until: b.Until, UntilAt: b.UntilAt.Time,
		EventRef: b.EventRef, Source: b.Source, Why: b.Why, Note: b.Note,
		AfterSHA: b.AfterSHA, AfterPipelineID: b.AfterPipelineID, AfterStatus: b.AfterStatus,
		Registration: b.Registration, RegistrationRef: b.RegistrationRef,
	})
	if err != nil {
		if done, answer := replayAfterRefusal(c, err, domain.IdemRouteTaskWait, id, replay); done {
			return answer
		}
		return turnError(c, err)
	}
	return c.JSON(http.StatusCreated, res)
}

// AskHuman handles POST /tasks/:task_id/ask-human.
func (h *TurnCommandHandler) AskHuman(c echo.Context) error {
	id, err := h.taskID(c)
	if err != nil {
		return handleError(c, err)
	}
	var b struct {
		turnCommonBody
		To                 string     `json:"to"`
		Question           string     `json:"question"`
		RecommendedDefault string     `json:"recommended_default"`
		Deadline           *time.Time `json:"deadline"`
		Soft               bool       `json:"soft"`
		CanonicalKey       string     `json:"canonical_key"`
		Supersedes         string     `json:"supersedes"`
	}
	if err = c.Bind(&b); err != nil {
		return c.JSON(http.StatusBadRequest, bodyError(err))
	}
	res, err := h.svc.AskHuman(c.Request().Context(), id, service.AskHumanInput{
		TurnCommon: b.common(), To: b.To, Question: b.Question, RecommendedDefault: b.RecommendedDefault,
		Deadline: b.Deadline, Soft: b.Soft, CanonicalKey: b.CanonicalKey, Supersedes: b.Supersedes,
	})
	if err != nil {
		return turnError(c, err)
	}
	return c.JSON(http.StatusCreated, res)
}

// ContinueNext handles POST /tasks/:task_id/next.
func (h *TurnCommandHandler) ContinueNext(c echo.Context) error {
	id, err := h.taskID(c)
	if err != nil {
		return handleError(c, err)
	}
	var b struct {
		turnCommonBody
		Note string `json:"note"`
	}
	err = c.Bind(&b)
	if err != nil {
		return c.JSON(http.StatusBadRequest, bodyError(err))
	}
	replay := renderWritten[domain.TurnCommandResult](c, http.StatusOK, nil)
	if done, answer := replayWritten(c, domain.IdemRouteTaskNext, id, replay); done {
		return answer
	}
	common := b.common()
	common.Fence, err = checkoutBoundFenceFromRequest(c, id)
	if err != nil {
		return handleError(c, err)
	}
	common.Receipt = idemReceipt(c, domain.IdemRouteTaskNext, id)
	res, err := h.svc.ContinueNext(c.Request().Context(), id, common, b.Note)
	if err != nil {
		if done, answer := replayAfterRefusal(c, err, domain.IdemRouteTaskNext, id, replay); done {
			return answer
		}
		return turnError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// HandOff handles POST /tasks/:task_id/handoff.
func (h *TurnCommandHandler) HandOff(c echo.Context) error {
	id, err := h.taskID(c)
	if err != nil {
		return handleError(c, err)
	}
	var b struct {
		turnCommonBody
		To  string `json:"to"`
		Why string `json:"why"`
	}
	err = c.Bind(&b)
	if err != nil {
		return c.JSON(http.StatusBadRequest, bodyError(err))
	}
	res, err := h.svc.HandOff(c.Request().Context(), id, b.common(), b.To, b.Why)
	if err != nil {
		return turnError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// AddNote handles POST /tasks/:task_id/notes.
func (h *TurnCommandHandler) AddNote(c echo.Context) error {
	id, err := h.taskID(c)
	if err != nil {
		return handleError(c, err)
	}
	var b struct {
		Text string `json:"text"`
	}
	err = c.Bind(&b)
	if err != nil {
		return c.JSON(http.StatusBadRequest, bodyError(err))
	}
	commentID, err := h.svc.AddNote(c.Request().Context(), id, b.Text)
	if err != nil {
		return turnError(c, err)
	}
	return c.JSON(http.StatusCreated, map[string]uuid.UUID{"comment_id": commentID})
}
