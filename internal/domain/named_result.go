package domain

import (
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

func validateResultWait(w *TaskWait) error {
	if w.TargetTaskID == nil || *w.TargetTaskID == uuid.Nil {
		return outcomeErr(CodeInvalidTarget, "a result wait needs target_task_id")
	}
	if *w.TargetTaskID == w.TaskID {
		return outcomeErr(CodeSelfWait, "target_task_id is this card: a card cannot observe itself")
	}
	if emptyStr(w.ResultName) || utf8.RuneCountInString(*w.ResultName) > 500 {
		return outcomeErr(CodeInvalidTarget, "result_name must be 1 to 500 characters")
	}
	if w.ResultHeadSHA == nil || !headSHA.MatchString(*w.ResultHeadSHA) {
		return outcomeErr(CodeInvalidTarget, "result_head_sha must be a full lowercase 40 or 64 hex-digit SHA")
	}
	if w.ResultPreviewRef == nil || utf8.RuneCountInString(*w.ResultPreviewRef) > 2048 || !validResultPreview(*w.ResultPreviewRef) {
		return outcomeErr(CodeInvalidTarget, "result_preview_ref must be an https URL with hostname or artifact:UUID, at most 2048 characters")
	}
	if w.ResultPublisherID == nil || *w.ResultPublisherID == uuid.Nil {
		return outcomeErr(CodeInvalidTarget, "a result wait needs result_publisher_id")
	}
	if w.TargetCondition != nil || w.Criterion != nil || w.VCSLinkID != nil || w.Provider != nil || w.ProjectPath != nil ||
		w.MRIID != nil || w.PipelineID != nil || len(w.RequiredJobs) > 0 || w.Until != nil || w.UntilAt != nil ||
		w.EventRef != nil || w.Source != nil || w.Why != nil || w.UntilAtOffset != nil || w.EvidenceStatus != nil ||
		w.AfterSHA != nil || w.AfterPipelineID != nil || w.AfterStatus != nil || w.Registration != nil || w.RegistrationRef != nil ||
		w.DecisionRequestID != nil || w.HumanGateRef != nil || w.Addressee != nil || w.Question != nil || w.ServerObserved ||
		w.DependencyID != nil || w.DependencyGeneration != nil || w.DependencyOwned != nil {
		return outcomeErr(CodeInvalidTarget, "a result wait accepts only target_task_id and result binding fields")
	}
	return nil
}

func validResultPreview(ref string) bool {
	if id, ok := strings.CutPrefix(ref, "artifact:"); ok {
		parsed, err := uuid.Parse(id)
		return err == nil && parsed != uuid.Nil
	}
	u, err := url.Parse(ref)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}
