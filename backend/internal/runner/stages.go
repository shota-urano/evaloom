package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shota-urano/evaloom/backend/internal/adapter"
	"github.com/shota-urano/evaloom/backend/internal/contract"
	"github.com/shota-urano/evaloom/backend/internal/model"
	"github.com/shota-urano/evaloom/backend/internal/registry"
	"github.com/shota-urano/evaloom/backend/internal/sandbox"
	stageplan "github.com/shota-urano/evaloom/backend/internal/stage"
)

// StageReporter is the spec 04 3.4.1 reporting boundary. StartStage must
// register request as a request_json artifact before sending stage_started,
// and return the Control Plane's attempt. FinishStage returns its next reply.
// Delivery retries belong here and must never rerun the producing stage.
type StageReporter interface {
	StartStage(context.Context, string, model.Stage, []byte) (int, error)
	FinishStage(context.Context, string, model.Stage, int, StageOutcome) (StageNext, error)
}

type StageNext struct {
	Next             string                     `json:"next"`
	CheckedContentID *string                    `json:"checkedContentId"`
	Approvals        []contract.RequestApproval `json:"approvals"`
}

// StageOutcome contains the collected, redacted stage data. The executor owns
// result-file collection, work result assembly, artifacts and supervision.
// The framework does not validate program results or decide their status.
type StageOutcome struct {
	ExitCode         *int            `json:"exitCode"`
	RunnerError      *string         `json:"runnerError"`
	Result           json.RawMessage `json:"result"`
	ResultArtifactID *string         `json:"resultArtifactId"`
	Work             *StageWork      `json:"work"`
	Usage            StageUsage      `json:"usage"`
	// Err is the cause behind a Runner-decided sandbox_error. It is not part
	// of the stage_finished report; the executor records its redacted reason
	// in the stage log (stream=runner) instead (spec 05 3.8, 3.9).
	Err error `json:"-"`
}

type StageWork struct {
	SessionID         *string         `json:"sessionId"`
	SummaryArtifactID *string         `json:"summaryArtifactId"`
	Question          json.RawMessage `json:"question"`
}

type StageUsage struct {
	WallTimeMS   int64    `json:"wallTimeMs"`
	InputTokens  *int64   `json:"inputTokens"`
	OutputTokens *int64   `json:"outputTokens"`
	CostAmount   *float64 `json:"costAmount"`
}

// StageInvocation separates host files from sandbox-visible request paths.
// Implementations must mount request and inputs read-only, apply contract 6.2
// visibility, and return only after the whole stage has stopped. WorkSessionID
// is Adapter metadata, never an extra field in the harness request JSON.
// Executors use SandboxSpec, NewLog and CollectArtifact to connect stage keys
// to transport and exclusion. All processes and readers must stop before return.
type StageInvocation struct {
	Stage         model.Stage
	Attempt       int
	Profile       LoadedProfile
	Workspace     string
	Directory     string
	WorkSessionID *string
	// Adapter is selected solely by stages.work.microHarness. Program stages
	// receive nil; CLI details remain in the registered implementation.
	Adapter adapter.Adapter
	// Stage channel handler (nil for work). The executor supplies its own
	// sandbox-visible EVALOOM_CHANNEL path and copies this into
	// SandboxSpec.Channel, which places it behind a relay sidecar.
	Channel sandbox.ChannelHandler
	// taskLinks are the links granted to prepare (spec 09 3.3, Q233); their
	// hosts' port 443 is added to the stage's network.allow. taskLinksErr is
	// set when the links exceed the limit: the stage fails before a container
	// is created.
	taskLinks    []string
	taskLinksErr error
	security     *stageSecurity
	timeout      time.Duration
	measurement  *stageMeasurement
}

type StageExecutor interface {
	// RunStage owns interruption reporting at the execution boundary. Cleanup
	// and credential recovery may outlast ctx without changing that result.
	RunStage(context.Context, StageInvocation) StageOutcome
}

type StageServices struct {
	Reporter StageReporter
	Executor StageExecutor
	Adapters *adapter.Registry
	// Paths are supplied by Sandbox wiring. The contract gives examples,
	// not fixed mount paths; the framework must not choose its own defaults.
	Paths contract.RequestPaths
}

type stageResume struct {
	Stage            model.Stage                `json:"stage"`
	CheckedContentID *string                    `json:"checkedContentId"`
	Approvals        []contract.RequestApproval `json:"approvals"`
	Answer           *contract.Answer           `json:"answer"`
	WorkSessionID    *string                    `json:"workSessionId"`
	CompletedStages  []model.Stage              `json:"completedStages"`
}

var executionStageOrder = []model.Stage{model.StagePrepare, model.StageWork, model.StageCheck, model.StagePublish}

func stageIndex(stage model.Stage) int {
	for i, s := range executionStageOrder {
		if stage == s {
			return i
		}
	}
	return -1
}

// ExecuteStages runs the frame of spec 05 3.3 and prepares and checks the
// workspace (3.5) and stage keys (3.6). Sandbox/Adapter implementation remains
// a caller boundary. Workspace contents are retained on failure or stop.
// Profile preflight errors are returned before any stage starts, as WithProfile
// requires. Job wiring owns reporting those preflight failures.
func (runner *Runner) ExecuteStages(ctx context.Context, claim Claim, services StageServices) error {
	if services.Reporter == nil || services.Executor == nil {
		return fmt.Errorf("runner: stage reporter and executor are required")
	}
	for _, path := range []string{services.Paths.Profile, services.Paths.Workspace, services.Paths.Out,
		services.Paths.Inputs, services.Paths.Records, services.Paths.Scratch} {
		if path == "" {
			return fmt.Errorf("runner: sandbox request paths are required")
		}
	}
	started := false
	err := runner.WithProfile(ctx, claim, func(ctx context.Context, profile LoadedProfile) error {
		started = true
		return runner.executeStages(ctx, claim, profile, services)
	})
	if !started && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		// Stopped while the Profile was being read: no stage has started, so
		// end the one the claim starts with (spec 05 6) instead of leaving the
		// Execution claimed.
		def, _ := contract.DecodeProfile(claim.Profile.Definition)
		return runner.stopBeforeStage(context.WithoutCancel(ctx), services.Reporter, claim.Execution.ID, claimFirstStage(claim, def), err)
	}
	return err
}

// claimFirstStage is the stage the Control Plane expects a claim to start
// with: its resume stage, or the Profile's first stage.
func claimFirstStage(claim Claim, def contract.ProfileDefinition) model.Stage {
	if claim.Execution.ResumeStage != nil {
		if s := model.Stage(*claim.Execution.ResumeStage); s.Validate() == nil {
			return s
		}
	}
	return stageplan.First(def)
}

func (runner *Runner) executeStages(ctx context.Context, claim Claim, profile LoadedProfile, services StageServices) error {
	// Heartbeat cancellation stops the job, not delivery of its final report.
	reportCtx := context.WithoutCancel(ctx)
	stage := stageplan.First(profile.Definition)
	// A claim the Runner cannot resume ends the stage the Control Plane
	// expects with config_error, as an unbuildable request does (spec 05 6).
	badResume := func(cause error) error {
		return runner.failStageBeforeStart(reportCtx, services.Reporter, claim.Execution.ID,
			claimFirstStage(claim, profile.Definition), "config_error", "runner could not resume the stage", cause)
	}
	var resume stageResume
	if raw := bytes.TrimSpace(claim.Resume); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &resume); err != nil ||
			(resume.Stage != model.StageWork && resume.Stage != model.StagePublish) {
			return badResume(fmt.Errorf("runner: invalid stage resume"))
		}
		stage = resume.Stage
	}
	if (claim.Execution.ResumeStage == nil) != (resume.Stage == "") ||
		(claim.Execution.ResumeStage != nil && *claim.Execution.ResumeStage != string(resume.Stage)) {
		return badResume(fmt.Errorf("runner: inconsistent stage resume"))
	}
	completed := append([]model.Stage(nil), resume.CompletedStages...)
	seen := map[model.Stage]bool{}
	for _, done := range completed {
		if stageIndex(done) < 0 || stageIndex(done) >= stageIndex(stage) || seen[done] ||
			(done == model.StagePrepare && profile.Definition.Stages.Prepare == nil) {
			return badResume(fmt.Errorf("runner: invalid completed stages"))
		}
		seen[done] = true
	}
	workspacePrepared := false
	for {
		if err := ctx.Err(); err != nil {
			return runner.stopBeforeStage(reportCtx, services.Reporter, claim.Execution.ID, stage, err)
		}
		requestLinks, links, linksErr := stageTaskLinks(claim, profile.Definition, stage, services.Adapters)
		request, err := stageRequestWithLinks(claim, stage, services.Paths, resume, requestLinks)
		if err != nil {
			return runner.failUnbuildableStage(reportCtx, services.Reporter, claim.Execution.ID, stage, err)
		}
		attempt, err := services.Reporter.StartStage(reportCtx, claim.Execution.ID, stage, request)
		if errors.Is(err, errStageRequestNotSaved) {
			// Nothing reached the Control Plane; end the stage with a
			// placeholder held in memory (spec 05 6).
			return runner.failStageBeforeStart(reportCtx, services.Reporter, claim.Execution.ID, stage,
				"config_error", "runner could not save the stage request", err)
		}
		if err != nil {
			// A rejected stage_started (4xx) cannot be reported by the Runner.
			// Once this job ends the Execution leaves the heartbeat and the
			// Control Plane interrupts it (spec 04 3.9.1).
			return err
		}
		if attempt < 1 {
			return fmt.Errorf("runner: invalid stage attempt")
		}
		directory, err := runner.prepareStageFiles(claim.Execution.ID, stage, attempt, request, completed)
		if err == nil {
			if !workspacePrepared {
				err = runner.prepareWorkspace(claim)
				workspacePrepared = err == nil
			} else {
				err = runner.checkWorkspace(claim)
			}
		}
		var outcome StageOutcome
		var noteErr error
		if err != nil {
			code := "config_error"
			if errors.Is(err, errStageOutMissing) || errors.Is(err, errWorkspaceMissing) {
				code = "workspace_missing"
			}
			outcome.RunnerError = &code
			// The reason reaches executions.error_message through the stage log
			// (stream=runner, "<code>: "), as for every Runner-decided failure.
			reason := stageFailureReason(err)
			if errors.Is(err, errWorkspaceMissing) {
				reason += ": " + claim.Workspace.Path
			}
			// A failed note loses only the reason; the stage is still finished
			// so the Execution does not stay active.
			if services.Reporter == StageReporter(runner) {
				if noteErr = runner.noteRunnerFailure(reportCtx, claim.Execution.ID, stage, code+": "+reason); noteErr != nil {
					noteErr = errors.Join(err, noteErr)
				}
			}
		} else if err := ctx.Err(); err != nil {
			code := stageInterruption(err)
			outcome.RunnerError = &code
		} else {
			invocation := StageInvocation{Stage: stage, Attempt: attempt, Profile: profile,
				Workspace: claim.Workspace.Path, Directory: directory, taskLinks: links, taskLinksErr: linksErr,
				timeout: time.Duration(claim.Limits.TimeoutSec[string(stage)]) * time.Second}
			if stage == model.StageWork {
				invocation.WorkSessionID = resume.WorkSessionID
				if services.Adapters == nil {
					err = adapter.ErrNotRegistered
				} else {
					invocation.Adapter, err = services.Adapters.Lookup(profile.Definition.Stages.Work.MicroHarness)
				}
			}
			if err != nil {
				code := "config_error"
				outcome.RunnerError = &code
			} else {
				stageCtx, cancel := context.WithTimeout(ctx, invocation.timeout)
				outcome = runner.runStageWithSecrets(stageCtx, claim.Execution.ID, claim.Profile.HarnessID, invocation, services.Executor)
				// The executor has already observed execution termination. A deadline
				// reached during credential recovery/collection cannot replace it.
				if cooperativeCancellation(stageCtx, stage, outcome) {
					outcome.RunnerError = nil
				}
				cancel()
			}
		}
		next, err := services.Reporter.FinishStage(reportCtx, claim.Execution.ID, stage, attempt, outcome)
		if err != nil {
			return errors.Join(noteErr, err)
		}
		if next.Next == "stop" {
			return noteErr
		}
		// A malformed response must not skip stages, restart a failed stage,
		// or create an automatic retry. Only the immediate successor is legal.
		i := stageIndex(stage)
		if outcome.RunnerError != nil || i+1 >= len(executionStageOrder) || next.Next != string(executionStageOrder[i+1]) {
			return fmt.Errorf("runner: invalid next stage")
		}
		completed = append(completed, stage)
		stage = model.Stage(next.Next)
		if stage == model.StagePublish {
			resume.CheckedContentID, resume.Approvals = next.CheckedContentID, next.Approvals
		}
	}
}

// failUnbuildableStage ends a stage whose request cannot be assembled from the
// claim (spec 05 6: config_error without starting the stage), so the Control
// Plane fails the Execution with that reason instead of leaving it active and
// holding later tasks (task-005, 2026-11-29). The cause is returned for the
// Runner's own log.
func (runner *Runner) failUnbuildableStage(ctx context.Context, reporter StageReporter, executionID string, stage model.Stage, cause error) error {
	return runner.failStageBeforeStart(ctx, reporter, executionID, stage, "config_error", "runner could not build the stage request", cause)
}

// stopBeforeStage handles a job context that ended before stage started
// (spec 05 6). An owner's cancellation (heartbeat cancelExecutionIds) is
// reported as cancelled and a deadline as timeout, as stageInterruption does
// for a running stage. When the Runner itself is stopping, nothing is
// reported: the next boot's first heartbeat interrupts the Execution (spec 04
// 3.9). The cause is always returned.
func (runner *Runner) stopBeforeStage(ctx context.Context, reporter StageReporter, executionID string, stage model.Stage, cause error) error {
	if !errors.Is(cause, context.DeadlineExceeded) && !runner.cancelRequested(executionID) {
		return cause
	}
	return runner.failStageBeforeStart(ctx, reporter, executionID, stage, stageInterruption(cause),
		"runner stopped before the stage started", cause)
}

// cancelRequested reports whether a heartbeat asked to cancel the Execution.
func (runner *Runner) cancelRequested(executionID string) bool {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.cancelledExecutions[executionID]
}

// failStageBeforeStart ends stage with runnerError code without running
// anything. stage_started registers a placeholder request that records the
// failure, the reason goes to the stage log as one stream=runner "<code>: "
// line, and stage_finished reports code, so the Control Plane ends the
// Execution with that reason instead of leaving it claimed. The Runner's own
// reporter sends the placeholder from memory, so a Runner that cannot write
// its data directory still reports. The cause is returned with any report
// failure.
func (runner *Runner) failStageBeforeStart(ctx context.Context, reporter StageReporter, executionID string, stage model.Stage, code, summary string, cause error) error {
	reason := summary + ": " + stageFailureReason(cause)
	placeholder, err := json.Marshal(map[string]any{"stage": stage, "runnerError": code, "message": reason})
	if err != nil {
		return errors.Join(cause, err)
	}
	own := reporter == StageReporter(runner)
	var attempt int
	if own {
		attempt, err = runner.startStage(ctx, executionID, stage, placeholder, true)
	} else {
		attempt, err = reporter.StartStage(ctx, executionID, stage, placeholder)
	}
	if err != nil {
		return errors.Join(cause, err)
	}
	if attempt < 1 {
		return errors.Join(cause, fmt.Errorf("runner: invalid stage attempt"))
	}
	// Only the Runner's own reporter delivers logs to the Control Plane; a
	// substituted reporter (tests) receives the outcome alone.
	// A failed note loses only the reason; stage_finished is still sent so the
	// Execution does not stay active.
	var noteErr error
	if own {
		noteErr = runner.noteRunnerFailure(ctx, executionID, stage, code+": "+reason)
	}
	_, err = reporter.FinishStage(ctx, executionID, stage, attempt, StageOutcome{RunnerError: strPtr(code)})
	return errors.Join(cause, noteErr, err)
}

// noteRunnerFailure delivers one stream=runner line in the stage's log before
// stage_finished, as RunStage does for its own Runner-decided failures.
func (runner *Runner) noteRunnerFailure(ctx context.Context, executionID string, stage model.Stage, text string) error {
	log, err := runner.NewLog(executionID, string(stage), nil)
	if err != nil {
		return err
	}
	delivered := make(chan error, 1)
	go func() { delivered <- log.Deliver(ctx) }()
	noteErr := log.Note(text, MaxStageFailureReason)
	finishErr := log.Finish(false)
	return errors.Join(noteErr, finishErr, <-delivered)
}

// modelAPIDestinations is the union of the registered Adapters' model API
// destinations (the Q146 list).
func modelAPIDestinations(adapters *adapter.Registry) []string {
	var out []string
	if adapters == nil {
		return out
	}
	for _, name := range adapters.Names() {
		a, _ := adapters.Lookup(name)
		if d, ok := a.(registry.ModelAPIDeclarer); ok {
			out = append(out, d.ModelAPIDestinations()...)
		}
	}
	return out
}

// stageTaskLinks applies spec 09 3.3 "タスクのリンク". Only prepare of a Profile
// declaring taskLinks: true gets a request value (an empty array when there
// are no links). Over the limit, the request carries no link, nothing is
// granted, and the returned error fails the stage before its container.
func stageTaskLinks(claim Claim, profile contract.ProfileDefinition, s model.Stage, adapters *adapter.Registry) (*[]string, []string, error) {
	if s != model.StagePrepare || !stageplan.DeclaresTaskLinks(profile) {
		return nil, nil, nil
	}
	links := stageplan.TaskLinks(modelAPIDestinations(adapters), claim.Task.Title, claim.Task.Body, claim.Task.AcceptanceCriteria)
	if len(links) > contract.MaxTaskLinks {
		return &[]string{}, nil, stageplan.ErrTooManyTaskLinks
	}
	return &links, links, nil
}

func stageRequest(claim Claim, stage model.Stage, paths contract.RequestPaths, resume stageResume) ([]byte, error) {
	return stageRequestWithLinks(claim, stage, paths, resume, nil)
}

func stageRequestWithLinks(claim Claim, stage model.Stage, paths contract.RequestPaths, resume stageResume, taskLinks *[]string) ([]byte, error) {
	if claim.Limits.TimeoutSec[string(stage)] > int(time.Duration(1<<63-1)/time.Second) {
		return nil, fmt.Errorf("runner: stage timeout exceeds duration range")
	}
	r := contract.Request{
		ContractVersion: contract.Version, Stage: stage,
		Execution: contract.RequestExecution{ID: claim.Execution.ID, Seq: claim.Execution.Seq, Mode: model.ExecutionMode(claim.Execution.Mode)},
		Task:      contract.RequestTask{ID: claim.Task.ID, Title: claim.Task.Title, Body: claim.Task.Body, AcceptanceCriteria: claim.Task.AcceptanceCriteria},
		Params:    claim.Params, Profile: contract.RequestProfile{HarnessID: claim.Profile.HarnessID, Version: claim.Profile.Version, CommitSHA: claim.Profile.CommitSHA},
		Paths: paths, Limits: contract.RequestLimits{TimeoutSec: claim.Limits.TimeoutSec[string(stage)]},
	}
	if claim.Execution.ResumeStage != nil {
		s := model.Stage(*claim.Execution.ResumeStage)
		r.Execution.ResumeStage = &s
	}
	// The decode error names the rejected value (e.g. an unknown source kind);
	// claim data carries no secrets.
	if err := json.Unmarshal(claim.Task.Source, &r.Task.Source); err != nil {
		return nil, fmt.Errorf("runner: invalid stage request source: %w", err)
	}
	if err := json.Unmarshal(claim.Route, &r.Route); err != nil {
		return nil, fmt.Errorf("runner: invalid stage request route: %w", err)
	}
	if len(claim.Previous) > 0 && json.Unmarshal(claim.Previous, &r.Previous) != nil {
		return nil, fmt.Errorf("runner: invalid previous execution")
	}
	if stage == model.StageWork {
		r.Answer = resume.Answer
	}
	if stage == model.StagePublish {
		r.CheckedContentID, r.Approvals = resume.CheckedContentID, resume.Approvals
	}
	r.TaskLinks = taskLinks
	data, err := json.Marshal(r)
	// Re-decode through the existing strict contract, including required and
	// stage-specific fields. No Profile definition, secret values or host-only
	// metadata are copied into the request.
	var validated contract.Request
	if err == nil {
		err = json.Unmarshal(data, &validated)
	}
	if err != nil {
		return nil, fmt.Errorf("runner: invalid stage request: %w", err)
	}
	return data, nil
}
