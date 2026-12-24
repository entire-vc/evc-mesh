package service

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	githubapi "github.com/entire-vc/evc-mesh/internal/integration/github"
	gitlabapi "github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// The turn-ending commands wait_for, continue_next, hand_off and add_note
// (docs/api/typed-outcomes.md §Commands 1, 2, 6, 7). This side checks the input
// and the targets that live outside the database (MRs and pipelines on
// GitLab), writes the comment text, and hands the rest to the store, which
// writes everything in one transaction.

// TurnCommandStore is the transactional writer (postgres.TurnCommandRepo).
type TurnCommandStore interface {
	CommitTurn(ctx context.Context, cmd *domain.TurnCommand) (*domain.TurnCommandResult, error)
	AddNote(ctx context.Context, taskID, authorID uuid.UUID, authorType domain.ActorType, body string) (uuid.UUID, error)
	TaskScope(ctx context.Context, taskID uuid.UUID) (projectID, workspaceID uuid.UUID, err error)
	ResolveAgent(ctx context.Context, workspaceID uuid.UUID, to string) (id uuid.UUID, name string, found bool, err error)
	HoldsCheckout(ctx context.Context, taskID, agentID uuid.UUID) (bool, error)
}

// TurnVCSLinks reads the card's own VCS links.
type TurnVCSLinks interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.VCSLink, error)
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error)
}

// TurnHooks are the task-service effects around a command: the same assignee
// checks assign_task runs, and the notifications sent after commit.
type TurnHooks interface {
	CheckHandoffAssignee(ctx context.Context, taskID, projectID, agentID uuid.UUID) error
	AfterTurn(ctx context.Context, taskID uuid.UUID, kind domain.TurnOutcomeKind, activityRecorded bool)
}

// GitLabCheckerSource returns the GitLab client of a workspace. A nil client
// with no error means the workspace has no GitLab API credentials.
type GitLabCheckerSource func(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestChecker, error)

// GitHubCheckerSource returns the GitHub client of a workspace.
type GitHubCheckerSource func(ctx context.Context, workspaceID uuid.UUID) (githubapi.PullRequestChecker, error)

// TurnCommon is carried by every task command.
type TurnCommon struct {
	Fence     *domain.ResultFence
	Receipt   *domain.IdempotencyReceipt
	SessionID *string
	TurnID    *string
}

// WaitForInput is the body of POST /tasks/:task_id/wait.
type WaitForInput struct {
	// Set by the HTTP body guard; cross-workspace membership is checked in the transaction.
	DenySameWorkspaceTarget bool
	TurnCommon
	On                string
	TargetTaskID      *uuid.UUID
	TargetCondition   *string
	ResultName        *string
	ResultHeadSHA     *string
	ResultPreviewRef  *string
	ResultPublisherID *uuid.UUID
	// Criterion names the result an on=card artifact_published wait waits for.
	Criterion    *string
	VCSLinkID    *uuid.UUID
	Provider     *string
	ProjectPath  *string
	MRIID        *int
	PipelineID   *int64
	RequiredJobs []string
	Until        *string
	UntilAt      *time.Time
	// EventRef, Source and Why are a time wait's evidence (see domain.TaskWait).
	EventRef *string
	Source   *string
	Why      *string
	// AfterSHA, AfterPipelineID and AfterStatus are the explicit baseline of an
	// mr or pipeline wait, and the reviewed head of a merge wait.
	AfterSHA        *string
	AfterPipelineID *int64
	AfterStatus     *string
	// Registration and RegistrationRef name a registered wait.
	Registration    *string
	RegistrationRef *string
	Note            string
}

// waitKindsHint is the refusal text for an unknown wait_for kind.
const waitKindsHint = "on must be card, result, mr, pipeline, time, merge, registered or manual; " +
	"a question to an agent is ask_agent, to a person ask_human"

// strayField names a field added with the merge and registered kinds that the
// chosen kind does not read. Such a field is refused, never dropped: an agent
// that sent it meant something the wait would not record.
func (in WaitForInput) strayField() string {
	if in.On != string(domain.TaskWaitResult) {
		switch {
		case in.ResultName != nil:
			return "result_name"
		case in.ResultHeadSHA != nil:
			return "result_head_sha"
		case in.ResultPreviewRef != nil:
			return "result_preview_ref"
		case in.ResultPublisherID != nil:
			return "result_publisher_id"
		}
	}
	baseline := map[string]bool{"mr": true, "pipeline": true, "merge": true}[in.On]
	switch {
	case !baseline && in.AfterSHA != nil:
		return "after_sha"
	case !baseline && in.AfterPipelineID != nil:
		return "after_pipeline_id"
	case !baseline && in.AfterStatus != nil:
		return "after_status"
	case in.On != string(domain.TaskWaitRegistered) && in.Registration != nil:
		return "registration"
	case in.On != string(domain.TaskWaitRegistered) && in.RegistrationRef != nil:
		return "registration_ref"
	case in.On != string(domain.TaskWaitCard) && in.Criterion != nil:
		return "criterion"
	}
	return ""
}

// TurnCommandService runs the commands.
type TurnCommandService struct {
	store  TurnCommandStore
	links  TurnVCSLinks
	hooks  TurnHooks
	gitlab GitLabCheckerSource
	github GitHubCheckerSource
	// humanGate and tasks serve ask_human (WithHumanGate).
	humanGate TurnHumanGate
	tasks     TurnTaskReader
	now       func() time.Time
}

// NewTurnCommandService creates the service. links, hooks and gitlab may be
// nil: without links or gitlab an MR or pipeline target cannot be confirmed
// and is refused; without hooks no assignee policy or notification runs.
func NewTurnCommandService(store TurnCommandStore, links TurnVCSLinks, hooks TurnHooks, gitlab GitLabCheckerSource) *TurnCommandService {
	return &TurnCommandService{store: store, links: links, hooks: hooks, gitlab: gitlab, now: time.Now}
}

// WithGitHub lets a wait on a GitHub PR be confirmed live; without it the
// card's own link is the only evidence.
func (s *TurnCommandService) WithGitHub(src GitHubCheckerSource) *TurnCommandService {
	s.github = src
	return s
}

func trimmed(v *string) *string {
	if v == nil {
		return nil
	}
	t := strings.TrimSpace(*v)
	return &t
}

func refuse(code, msg string) error { return domain.NewOutcomeError(code, msg) }

// invalidField is a 400 validation refusal whose message names the field and
// the reason, so a caller that reads only the message can fix the call.
func invalidField(name, reason string) *apierror.Error {
	e := apierror.ValidationError(map[string]string{name: reason})
	e.Message = "Validation failed: " + name + " " + reason
	return e
}

func checkCommon(c TurnCommon) error {
	for _, f := range []struct {
		name string
		v    *string
	}{{"session_id", c.SessionID}, {"turn_id", c.TurnID}} {
		if f.v != nil && len(*f.v) > domain.MaxSessionIDLen {
			return invalidField(f.name, "must be at most 200 characters")
		}
	}
	return nil
}

// WaitFor declares the caller's wait on the card and releases its checkout.
func (s *TurnCommandService) WaitFor(ctx context.Context, taskID uuid.UUID, in WaitForInput) (*domain.TurnCommandResult, error) {
	agentID, err := callerAgent(ctx)
	if err != nil {
		return nil, err
	}
	err = checkCommon(in.TurnCommon)
	if err != nil {
		return nil, err
	}
	// The whole note goes into the comment; Validate clips the copy the wait
	// row stores to domain.MaxWaitNoteLen characters.
	note := strings.TrimSpace(in.Note)
	w := &domain.TaskWait{TaskID: taskID, AgentID: agentID, Kind: domain.TaskWaitKind(in.On), Note: note}
	if f := in.strayField(); f != "" {
		return nil, refuse(domain.CodeInvalidTarget, f+" is not a field of an on="+in.On+" wait")
	}
	baseline := func() {
		w.AfterSHA, w.AfterPipelineID, w.AfterStatus = trimmed(in.AfterSHA), in.AfterPipelineID, trimmed(in.AfterStatus)
	}
	switch w.Kind {
	case domain.TaskWaitResult:
		w.TargetTaskID = in.TargetTaskID
		// Preserve the exact binding: no trimming or re-resolving its publisher.
		w.ResultName, w.ResultHeadSHA, w.ResultPreviewRef, w.ResultPublisherID = in.ResultName, in.ResultHeadSHA, in.ResultPreviewRef, in.ResultPublisherID
		// Copy foreign fields so validation refuses them instead of discarding them.
		w.TargetCondition, w.VCSLinkID, w.Provider, w.ProjectPath = in.TargetCondition, in.VCSLinkID, in.Provider, in.ProjectPath
		w.MRIID, w.PipelineID, w.RequiredJobs, w.Until, w.UntilAt = in.MRIID, in.PipelineID, in.RequiredJobs, in.Until, in.UntilAt
		w.EventRef, w.Source, w.Why = in.EventRef, in.Source, in.Why
	case domain.TaskWaitCard:
		w.TargetTaskID, w.TargetCondition, w.Criterion = in.TargetTaskID, in.TargetCondition, trimmed(in.Criterion)
	case domain.TaskWaitMR:
		w.VCSLinkID, w.Provider, w.ProjectPath, w.MRIID, w.Until = in.VCSLinkID, in.Provider, in.ProjectPath, in.MRIID, in.Until
		baseline()
		// jobs=[…] narrows a CI wait to those jobs; an mr wait until merged has
		// no CI part and keeps ignoring the field, as it always did.
		if in.Until != nil && *in.Until != domain.WaitUntilMerged {
			w.RequiredJobs = in.RequiredJobs
		}
	case domain.TaskWaitPipeline:
		w.ProjectPath, w.PipelineID, w.RequiredJobs, w.Until = in.ProjectPath, in.PipelineID, in.RequiredJobs, in.Until
		w.Provider = in.Provider
		baseline()
	case domain.TaskWaitMerge:
		// Until and jobs are copied only so that Validate refuses them.
		w.Provider, w.ProjectPath, w.MRIID, w.Until, w.RequiredJobs = in.Provider, in.ProjectPath, in.MRIID, in.Until, in.RequiredJobs
		baseline()
		if w.Provider == nil {
			gitlab := string(domain.VCSProviderGitLab)
			w.Provider = &gitlab
		}
	case domain.TaskWaitRegistered:
		// Until and jobs are copied only so that Validate refuses them.
		w.Registration, w.RegistrationRef = trimmed(in.Registration), trimmed(in.RegistrationRef)
		w.Until, w.RequiredJobs = in.Until, in.RequiredJobs
	case domain.TaskWaitManual:
		// Everything but the card itself is copied only so that Validate refuses it.
		w.TargetTaskID, w.TargetCondition, w.VCSLinkID = in.TargetTaskID, in.TargetCondition, in.VCSLinkID
		w.Provider, w.ProjectPath, w.MRIID, w.PipelineID = in.Provider, in.ProjectPath, in.MRIID, in.PipelineID
		w.RequiredJobs, w.Until, w.UntilAt = in.RequiredJobs, in.Until, in.UntilAt
		w.EventRef, w.Source, w.Why = in.EventRef, in.Source, in.Why
	case domain.TaskWaitTime:
		// Until is copied only so a relative "6h" is refused, not dropped.
		w.UntilAt, w.Until = in.UntilAt, in.Until
		w.EventRef, w.Source, w.Why = trimmed(in.EventRef), trimmed(in.Source), trimmed(in.Why)
		if in.UntilAt != nil {
			off := in.UntilAt.Format("Z07:00")
			w.UntilAtOffset = &off
		}
	default:
		// decision and human waits have their own commands (ask_agent, ask_human).
		return nil, refuse(domain.CodeInvalidTarget, waitKindsHint)
	}
	_, workspaceID, err := s.store.TaskScope(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if w.Kind == domain.TaskWaitMR && w.VCSLinkID != nil {
		err = s.fillFromLink(ctx, w)
		if err != nil {
			return nil, err
		}
	}
	err = w.Validate(s.now())
	if err != nil {
		return nil, err
	}
	if w.Kind == domain.TaskWaitManual {
		// The card itself is the target: it is not stored as a card target.
		w.TargetTaskID = nil
		err = s.checkManual(ctx, taskID)
		if err != nil {
			return nil, err
		}
	}
	unverified := false
	switch w.Kind {
	case domain.TaskWaitMR, domain.TaskWaitMerge:
		unverified, err = s.checkMR(ctx, workspaceID, w)
	case domain.TaskWaitPipeline:
		// A GitHub Actions run is recorded as given: the server has no
		// Actions client to confirm it.
		if w.Provider == nil || *w.Provider != string(domain.VCSProviderGitHub) {
			unverified, err = s.checkPipeline(ctx, workspaceID, w)
		}
	}
	if err != nil {
		return nil, err
	}
	what := describeWait(w)
	body := "Waiting on " + what + "."
	if unverified {
		body += " Not confirmed here: this workspace's GitLab access cannot read the project; the runner watches it with the lane's own access."
	}
	if note != "" {
		body += "\n\n" + note
	}
	res, err := s.store.CommitTurn(ctx, &domain.TurnCommand{TaskID: taskID, AgentID: agentID,
		SessionID: in.SessionID, TurnID: in.TurnID, Kind: domain.TurnOutcomeWait, Wait: w,
		Note: w.Note, CommentBody: body, RuntimeReason: clipRuntimeReason(what),
		DenySameWorkspaceTarget: in.DenySameWorkspaceTarget, Fence: in.Fence, Receipt: in.Receipt})
	if err != nil {
		return nil, err
	}
	s.after(ctx, taskID, domain.TurnOutcomeWait, false)
	return res, nil
}

// ContinueNext records that the caller goes on with the card; the checkout is
// extended, not released.
func (s *TurnCommandService) ContinueNext(ctx context.Context, taskID uuid.UUID, common TurnCommon, note string) (*domain.TurnCommandResult, error) {
	agentID, err := callerAgent(ctx)
	if err != nil {
		return nil, err
	}
	err = checkCommon(common)
	if err != nil {
		return nil, err
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > domain.MaxOutcomeNote {
		return nil, invalidField("note", "must be at most 4096 characters")
	}
	body := "Continuing with the next step."
	if note != "" {
		body = "Continuing: " + note
	}
	res, err := s.store.CommitTurn(ctx, &domain.TurnCommand{TaskID: taskID, AgentID: agentID,
		SessionID: common.SessionID, TurnID: common.TurnID, Kind: domain.TurnOutcomeNext, Note: note, CommentBody: body,
		Fence: common.Fence, Receipt: common.Receipt})
	if err != nil {
		return nil, err
	}
	s.after(ctx, taskID, domain.TurnOutcomeNext, false)
	return res, nil
}

// HandOff assigns the card to another agent, moves it to todo and releases the
// caller's checkout.
func (s *TurnCommandService) HandOff(ctx context.Context, taskID uuid.UUID, common TurnCommon, to, why string) (*domain.TurnCommandResult, error) {
	agentID, err := callerAgent(ctx)
	if err != nil {
		return nil, err
	}
	err = checkCommon(common)
	if err != nil {
		return nil, err
	}
	why = strings.TrimSpace(why)
	if why == "" || len(why) > domain.MaxQuestionLen {
		return nil, invalidField("why", "is required, at most 4000 characters")
	}
	projectID, workspaceID, err := s.store.TaskScope(ctx, taskID)
	if err != nil {
		return nil, err
	}
	toID, toName, found, err := s.store.ResolveAgent(ctx, workspaceID, strings.TrimSpace(to))
	if err != nil {
		return nil, err
	}
	if !found || toID == agentID {
		return nil, refuse(domain.CodeNotAnAgent, fmt.Sprintf("%q is not another agent of the team directory", to))
	}
	if s.hooks != nil {
		err = s.hooks.CheckHandoffAssignee(ctx, taskID, projectID, toID)
		if err != nil {
			return nil, err
		}
	}
	res, err := s.store.CommitTurn(ctx, &domain.TurnCommand{TaskID: taskID, AgentID: agentID,
		SessionID: common.SessionID, TurnID: common.TurnID, Kind: domain.TurnOutcomeHandoff, HandoffTo: &toID,
		Note: truncateNote(why), CommentBody: "Handed over to " + toName + ".\n\n" + why})
	if err != nil {
		return nil, err
	}
	s.after(ctx, taskID, domain.TurnOutcomeHandoff, res.ActivityRecorded)
	return res, nil
}

// AddNote writes a comment that wakes nobody. People may use it too.
func (s *TurnCommandService) AddNote(ctx context.Context, taskID uuid.UUID, text string) (uuid.UUID, error) {
	actorID, actorType := actorctx.FromContext(ctx)
	if actorID == uuid.Nil || (actorType != domain.ActorTypeAgent && actorType != domain.ActorTypeUser) {
		return uuid.Nil, apierror.Forbidden("an agent or a person may add a note")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return uuid.Nil, invalidField("text", "is required")
	}
	return s.store.AddNote(ctx, taskID, actorID, actorType, text)
}

// checkManual allows a manual wait only while a lead's LabelWakeManual is on
// the card: without it the card has an event to wait on, and the agent must name it.
func (s *TurnCommandService) checkManual(ctx context.Context, taskID uuid.UUID) error {
	if s.tasks == nil {
		return refuse(domain.CodeInvalidTarget, "on=manual cannot be confirmed here: the card's labels are unavailable")
	}
	task, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil || !slices.Contains([]string(task.Labels), domain.LabelWakeManual) {
		return refuse(domain.CodeInvalidTarget, "on=manual needs the label "+domain.LabelWakeManual+
			" on this card, which a lead sets when no event can be observed; wait on the card, MR, pipeline or time that will change, "+
			"or ask the lead with ask_agent")
	}
	return nil
}

func (s *TurnCommandService) after(ctx context.Context, taskID uuid.UUID, kind domain.TurnOutcomeKind, activityRecorded bool) {
	if s.hooks != nil {
		s.hooks.AfterTurn(ctx, taskID, kind, activityRecorded)
	}
}

func callerAgent(ctx context.Context) (uuid.UUID, error) {
	id, kind := actorctx.FromContext(ctx)
	if id == uuid.Nil || kind != domain.ActorTypeAgent {
		return uuid.Nil, apierror.Forbidden("only an agent ends a turn with this command")
	}
	return id, nil
}

// fillFromLink copies an MR link's coordinates onto the wait. The link must be
// a pr link of this card.
func (s *TurnCommandService) fillFromLink(ctx context.Context, w *domain.TaskWait) error {
	if s.links == nil {
		return refuse(domain.CodeInvalidTarget, "vcs_link_id cannot be checked: VCS links are unavailable")
	}
	link, err := s.links.GetByID(ctx, *w.VCSLinkID)
	if err != nil {
		return err
	}
	if link == nil || link.TaskID != w.TaskID || link.LinkType != domain.VCSLinkTypePR {
		return refuse(domain.CodeInvalidTarget, "vcs_link_id is not an MR link of this card")
	}
	path, iid, ok := mrCoordinates(link)
	if !ok {
		return refuse(domain.CodeInvalidTarget, "vcs_link_id: the link's URL does not name a merge request")
	}
	provider := string(link.Provider)
	w.Provider, w.ProjectPath, w.MRIID = &provider, &path, &iid
	return nil
}

// mrCoordinates names the project and number a PR/MR link points at, by the
// link's own provider: a GitHub PR is "owner/repo" + number, never looked up
// as a GitLab project.
func mrCoordinates(link *domain.VCSLink) (projectPath string, iid int, ok bool) {
	switch link.Provider {
	case domain.VCSProviderGitLab:
		return gitlabapi.ParseMergeRequestURL(link.URL)
	case domain.VCSProviderGitHub:
		owner, repo, number, ok := githubapi.ParsePullRequestURL(link.URL)
		if !ok {
			return "", 0, false
		}
		return owner + "/" + repo, number, true
	}
	return "", 0, false
}

// projectHidden reports that the checker's GitLab access cannot read the
// project at all, as opposed to the project being readable and the object
// missing. Only a definite "not visible" counts: a checker that cannot say, or
// a GitLab that gave no answer, leaves the refusal in place.
func projectHidden(ctx context.Context, checker any, projectPath string) bool {
	v, ok := checker.(interface {
		ProjectVisible(context.Context, string) (bool, error)
	})
	if !ok {
		return false
	}
	visible, err := v.ProjectVisible(ctx, projectPath)
	return err == nil && !visible
}

// checkMR confirms the MR exists and is still open: live from GitLab when the
// workspace has a client, else from a link of this card. Neither → refused,
// a wait on an MR nobody can see would never end. One case is neither: the
// workspace's GitLab access cannot read the project (another group), while the
// lane that asks can and the runner observes the wait with the lane's access.
// Such a wait is recorded unverified (true) instead of pushing the lane back
// to a marker line.
func (s *TurnCommandService) checkMR(ctx context.Context, workspaceID uuid.UUID, w *domain.TaskWait) (bool, error) {
	var link *domain.VCSLink
	if s.links != nil {
		links, err := s.links.ListByTask(ctx, w.TaskID)
		if err != nil {
			return false, err
		}
		for i := range links {
			l := &links[i]
			if path, iid, ok := mrCoordinates(l); ok && l.LinkType == domain.VCSLinkTypePR &&
				string(l.Provider) == *w.Provider && path == *w.ProjectPath && iid == *w.MRIID {
				link = l
				break
			}
		}
	}
	if link != nil && w.VCSLinkID == nil {
		w.VCSLinkID = &link.ID
	}
	if *w.Provider == string(domain.VCSProviderGitHub) {
		return false, s.checkPullRequest(ctx, workspaceID, w, link)
	}
	target := fmt.Sprintf("MR %s!%d (project_path, mr_iid)", *w.ProjectPath, *w.MRIID)
	hidden := false
	if *w.Provider == string(domain.VCSProviderGitLab) && s.gitlab != nil {
		checker, err := s.gitlab(ctx, workspaceID)
		if err != nil {
			return false, vcsWaitUnavailable("GitLab", workspaceID, err)
		}
		if checker != nil {
			state, err := checker.GetMergeRequestState(ctx, *w.ProjectPath, *w.MRIID)
			switch {
			case err == nil && (state.Merged || state.State == "closed"):
				return false, refuse(domain.CodeAlreadyMet, target+" is already "+state.State)
			case err == nil:
				return false, nil
			case !projectHidden(ctx, checker, *w.ProjectPath):
				return false, refuse(domain.CodeInvalidTarget, target+" was not found on GitLab")
			}
			hidden = true
		}
	}
	if link == nil {
		if hidden {
			return true, nil
		}
		return false, refuse(domain.CodeInvalidTarget, target+" is neither linked to this card nor visible on GitLab")
	}
	if link.Status == domain.VCSLinkStatusMerged || link.Status == domain.VCSLinkStatusClosed {
		return false, refuse(domain.CodeAlreadyMet, target+" is already "+string(link.Status))
	}
	return hidden, nil
}

// checkPullRequest confirms a GitHub PR exists and is still open: live from
// GitHub when the workspace has a client, else from a link of this card. A
// GitHub PR is never asked of GitLab.
func (s *TurnCommandService) checkPullRequest(ctx context.Context, workspaceID uuid.UUID, w *domain.TaskWait, link *domain.VCSLink) error {
	target := fmt.Sprintf("PR %s#%d (project_path, mr_iid)", *w.ProjectPath, *w.MRIID)
	if s.github != nil {
		checker, err := s.github(ctx, workspaceID)
		if err != nil {
			return vcsWaitUnavailable("GitHub", workspaceID, err)
		}
		if checker != nil {
			if owner, repo, found := strings.Cut(*w.ProjectPath, "/"); found {
				state, err := checker.GetPullRequestState(ctx, owner, repo, *w.MRIID)
				if err != nil {
					return refuse(domain.CodeInvalidTarget, target+" was not found on GitHub")
				}
				if state.Merged || state.State == "closed" {
					return refuse(domain.CodeAlreadyMet, target+" is already "+state.State)
				}
				return nil
			}
		}
	}
	if link == nil {
		return refuse(domain.CodeInvalidTarget, target+" is neither linked to this card nor visible on GitHub")
	}
	if link.Status == domain.VCSLinkStatusMerged || link.Status == domain.VCSLinkStatusClosed {
		return refuse(domain.CodeAlreadyMet, target+" is already "+string(link.Status))
	}
	return nil
}

var terminalPipelineStatuses = []string{"success", "failed", "canceled", "skipped"}

func vcsWaitUnavailable(provider string, workspaceID uuid.UUID, err error) error {
	slog.Warn("vcs integration: live check configuration unavailable", "provider", provider, "workspace_id", workspaceID, "error", err)
	return apierror.ServiceUnavailable(provider + " configuration is temporarily unavailable for this workspace; retry the wait")
}

// checkPipeline confirms the pipeline exists and has not finished. A pipeline of
// a project this workspace's GitLab access cannot read is recorded unverified
// (true), as in checkMR.
func (s *TurnCommandService) checkPipeline(ctx context.Context, workspaceID uuid.UUID, w *domain.TaskWait) (bool, error) {
	target := fmt.Sprintf("pipeline %s#%d (project_path, pipeline_id)", *w.ProjectPath, *w.PipelineID)
	var checker gitlabapi.MergeRequestChecker
	if s.gitlab != nil {
		var err error
		checker, err = s.gitlab(ctx, workspaceID)
		if err != nil {
			return false, vcsWaitUnavailable("GitLab", workspaceID, err)
		}
	}
	pipelines, hasPipelines := checker.(interface {
		GetPipelineStatus(context.Context, string, int) (string, error)
	})
	if !hasPipelines {
		return false, refuse(domain.CodeInvalidTarget, "GitLab is not configured for this workspace; "+target+" cannot be confirmed")
	}
	status, err := pipelines.GetPipelineStatus(ctx, *w.ProjectPath, int(*w.PipelineID))
	if err != nil {
		if projectHidden(ctx, checker, *w.ProjectPath) {
			return true, nil
		}
		return false, refuse(domain.CodeInvalidTarget, target+" was not found on GitLab")
	}
	if slices.Contains(terminalPipelineStatuses, status) {
		return false, refuse(domain.CodeAlreadyMet, target+" has already finished: "+status)
	}
	return false, nil
}

// describeWait is the human-readable target, used in the comment and as the
// card's runtime_state reason.
func describeWait(w *domain.TaskWait) string {
	switch w.Kind {
	case domain.TaskWaitResult:
		return fmt.Sprintf("named result %q on #%s at %s", *w.ResultName, w.TargetTaskID.String()[:8], *w.ResultHeadSHA)
	case domain.TaskWaitCard:
		return describeCardWait(w)
	case domain.TaskWaitMR:
		s := fmt.Sprintf("MR %s!%d until %s", *w.ProjectPath, *w.MRIID, *w.Until)
		if len(w.RequiredJobs) > 0 {
			s += " (jobs: " + strings.Join(w.RequiredJobs, ", ") + ")"
		}
		return s + describeBaseline(w)
	case domain.TaskWaitPipeline:
		what := "pipeline"
		if w.Provider != nil && *w.Provider == string(domain.VCSProviderGitHub) {
			what = "GitHub Actions run"
		}
		s := fmt.Sprintf("%s %s#%d until %s", what, *w.ProjectPath, *w.PipelineID, *w.Until)
		if len(w.RequiredJobs) > 0 {
			s += " (jobs: " + strings.Join(w.RequiredJobs, ", ") + ")"
		}
		return s + describeBaseline(w)
	case domain.TaskWaitMerge:
		return fmt.Sprintf("the merge gate of MR %s!%d at %s", *w.ProjectPath, *w.MRIID, (*w.AfterSHA)[:12])
	case domain.TaskWaitRegistered:
		return fmt.Sprintf("registered %s %s", *w.Registration, *w.RegistrationRef)
	case domain.TaskWaitHuman:
		return "@" + *w.Addressee + "'s answer"
	case domain.TaskWaitTime:
		return "time until " + w.UntilAt.UTC().Format(time.RFC3339)
	case domain.TaskWaitManual:
		return "a comment or a lead's action (" + domain.LabelWakeManual + ")"
	}
	return string(w.Kind)
}

// describeCardWait reads a card wait as the rest of the sentence "Waiting on
// …": the card as #<8hex> and its condition in words. TaskWait.Validate still
// refuses a target_condition this server does not know; a condition without
// a phrase here (one added after this text, or a stored wait from a newer
// build) keeps its slug in parentheses instead of breaking the comment.
func describeCardWait(w *domain.TaskWait) string {
	ref := "#" + w.TargetTaskID.String()[:8]
	cond := domain.DependencyConditionTaskDone
	if w.TargetCondition != nil {
		cond = domain.DependencyCondition(*w.TargetCondition)
	}
	switch cond {
	case domain.DependencyConditionTaskDone:
		return ref + " to be done"
	case domain.DependencyConditionShipped:
		return ref + " to ship"
	case domain.DependencyConditionDeployed:
		return ref + " to be deployed"
	case domain.DependencyConditionAccepted:
		return ref + " to be accepted"
	case domain.DependencyConditionArtifactPublished:
		if w.Criterion != nil {
			return ref + " to publish: " + *w.Criterion
		}
		return ref + " to publish its result"
	}
	if w.Criterion != nil {
		return fmt.Sprintf("%s (%s: %s)", ref, cond, *w.Criterion)
	}
	return fmt.Sprintf("%s (%s)", ref, cond)
}

// describeBaseline is the `after` part of an mr or pipeline wait, "" without one.
func describeBaseline(w *domain.TaskWait) string {
	if w.AfterSHA == nil {
		return ""
	}
	s := " after " + (*w.AfterSHA)[:12]
	if w.AfterPipelineID != nil {
		s += fmt.Sprintf(" (pipeline %d %s)", *w.AfterPipelineID, *w.AfterStatus)
	} else if w.AfterStatus != nil {
		s += " (" + *w.AfterStatus + ")"
	}
	return s
}

// maxRuntimeReason is the longest reason RuntimeState.Normalize accepts, in
// bytes. A wait that names many CI jobs describes itself in more than that.
const maxRuntimeReason = 500

// clipRuntimeReason shortens the wait's description for the card's
// runtime_state. The comment keeps the whole text; without the cut a pipeline
// or MR wait with a long jobs list failed in Normalize and the command
// answered 500, which sent the lane back to a marker line.
func clipRuntimeReason(s string) string {
	if len(s) <= maxRuntimeReason {
		return s
	}
	cut := maxRuntimeReason - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// truncateNote keeps the first MaxOutcomeNote characters of an outcome note;
// a byte cut could split a character and the insert would fail on invalid
// UTF-8.
func truncateNote(s string) string {
	return domain.ClipRunes(s, domain.MaxOutcomeNote)
}
