package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/shota-urano/evaloom/backend/internal/adapter"
	"github.com/shota-urano/evaloom/backend/internal/adapter/codex"
	"github.com/shota-urano/evaloom/backend/internal/model"
)

// A claim the Runner cannot resume ends the stage the Control Plane expects
// with config_error instead of returning with the Execution still claimed
// (USL-333). Nothing runs and the workspace is kept.
func TestExecuteStagesBadResumeFailsStage(t *testing.T) {
	work, publish := "work", "publish"
	for _, tc := range []struct {
		name, resume string
		resumeStage  *string
		want         model.Stage
		message      string
	}{
		{"invalid stage resume", `{"stage":"check"}`, &work, model.StageWork, "runner: invalid stage resume"},
		{"undecodable resume", `{"stage":`, &work, model.StageWork, "runner: invalid stage resume"},
		{"inconsistent stage resume", `{"stage":"work"}`, &publish, model.StagePublish, "runner: inconsistent stage resume"},
		{"resume without resume stage", `{"stage":"work"}`, nil, model.StagePrepare, "runner: inconsistent stage resume"},
		{"invalid completed stages", `{"stage":"work","completedStages":["check"]}`, &work, model.StageWork, "runner: invalid completed stages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, claim, reporter, services := stageFixture(t, true)
			claim.Resume = json.RawMessage(tc.resume)
			claim.Execution.ResumeStage = tc.resumeStage
			ran := false
			services.Executor = stageExecutorFunc(func(context.Context, StageInvocation) StageOutcome {
				ran = true
				return StageOutcome{}
			})
			err := r.ExecuteStages(context.Background(), claim, services)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("err=%v", err)
			}
			if ran || !slices.Equal(reporter.started, []model.Stage{tc.want}) || !slices.Equal(reporter.finished, []model.Stage{tc.want}) {
				t.Fatalf("ran=%v start=%v finish=%v", ran, reporter.started, reporter.finished)
			}
			if got := reporter.outcomes[0].RunnerError; got == nil || *got != "config_error" {
				t.Fatalf("outcome=%+v", reporter.outcomes[0])
			}
			var placeholder map[string]any
			if err := json.Unmarshal(reporter.requests[tc.want], &placeholder); err != nil ||
				placeholder["runnerError"] != "config_error" ||
				placeholder["message"] != "runner could not resume the stage: "+tc.message {
				t.Fatalf("placeholder=%s err=%v", reporter.requests[tc.want], err)
			}
			if _, err := os.Stat(filepath.Join(claim.Workspace.Path, "keep")); err != nil {
				t.Fatalf("workspace must be kept: %v", err)
			}
		})
	}
}

// An owner's cancellation that arrives before the first stage (while the
// Profile is read, or at the loop's first check) ends that stage as cancelled.
// A Runner that is itself stopping reports nothing: its next boot interrupts
// the Execution (spec 04 3.9).
func TestExecuteStagesCancelledBeforeFirstStage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner bool
	}{{"owner cancellation", true}, {"runner stopping", false}} {
		t.Run(tc.name, func(t *testing.T) {
			r, claim, reporter, services := stageFixture(t, true)
			if tc.owner {
				markCancelRequested(r, claim.Execution.ID)
			}
			ran := false
			services.Executor = stageExecutorFunc(func(context.Context, StageInvocation) StageOutcome {
				ran = true
				return StageOutcome{}
			})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := r.ExecuteStages(ctx, claim, services)
			if !errors.Is(err, context.Canceled) || ran {
				t.Fatalf("err=%v ran=%v", err, ran)
			}
			if !tc.owner {
				if len(reporter.started) != 0 || len(reporter.finished) != 0 {
					t.Fatalf("stopping Runner reported: start=%v finish=%v", reporter.started, reporter.finished)
				}
				return
			}
			if !slices.Equal(reporter.started, []model.Stage{model.StagePrepare}) ||
				!slices.Equal(reporter.finished, []model.Stage{model.StagePrepare}) {
				t.Fatalf("start=%v finish=%v", reporter.started, reporter.finished)
			}
			if got := reporter.outcomes[0].RunnerError; got == nil || *got != "cancelled" {
				t.Fatalf("outcome=%+v", reporter.outcomes[0])
			}
		})
	}
}

// Cancellation between stages ends the next stage as cancelled before it runs.
func TestExecuteStagesCancelledBetweenStages(t *testing.T) {
	r, claim, reporter, services := stageFixture(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stages []model.Stage
	services.Executor = stageExecutorFunc(func(_ context.Context, in StageInvocation) StageOutcome {
		stages = append(stages, in.Stage)
		return StageOutcome{ExitCode: stagePtr(0), Result: json.RawMessage(`{"stage":"prepare","status":"succeeded"}`)}
	})
	reporter.next = func(stage model.Stage, outcome StageOutcome) StageNext {
		if stage == model.StagePrepare && outcome.RunnerError == nil {
			// The owner cancels while prepare's report is answered.
			markCancelRequested(r, claim.Execution.ID)
			cancel()
			return StageNext{Next: "work"}
		}
		return StageNext{Next: "stop"}
	}
	err := r.ExecuteStages(ctx, claim, services)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	want := []model.Stage{model.StagePrepare, model.StageWork}
	if !slices.Equal(stages, []model.Stage{model.StagePrepare}) || !slices.Equal(reporter.started, want) || !slices.Equal(reporter.finished, want) {
		t.Fatalf("ran=%v start=%v finish=%v", stages, reporter.started, reporter.finished)
	}
	if got := reporter.outcomes[1].RunnerError; got == nil || *got != "cancelled" {
		t.Fatalf("work outcome=%+v", reporter.outcomes[1])
	}
}

// A Runner that cannot save the request under its data directory ends the
// stage with config_error through a placeholder sent from memory; the reason
// reaches executions.error_message (USL-333).
func TestUnsavedStageRequestFailsExecutionThroughControlPlane(t *testing.T) {
	f, r, claim := controlPlaneClaim(t)
	// The request artifact directory cannot be created.
	if err := os.WriteFile(filepath.Join(r.dataDir, "artifacts"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	err := r.ExecuteClaim(t.Context(), f.config, claim, codexAdapters(t))
	if !errors.Is(err, errStageRequestNotSaved) {
		t.Fatalf("err=%v", err)
	}
	var status, taskStatus, errorClass, message string
	if err := f.db.QueryRow(`SELECT e.status,t.status,e.error_class,coalesce(e.error_message,'') FROM executions e
		JOIN tasks t ON t.id=e.task_id WHERE e.id=?`, logExecution).Scan(&status, &taskStatus, &errorClass, &message); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || taskStatus != "failed" || errorClass != "config_error" ||
		message != "runner could not save the stage request: runner: could not save the stage request: create request artifact directory failed" {
		t.Fatalf("execution=%s task=%s class=%s message=%q", status, taskStatus, errorClass, message)
	}
}

// An owner's cancellation before the first stage ends the Execution and the
// task as cancelled through the real Control Plane (USL-333).
func TestCancelBeforeFirstStageThroughControlPlane(t *testing.T) {
	f, r, claim := controlPlaneClaim(t)
	if _, err := f.db.Exec(`UPDATE executions SET cancel_requested_at='2026-11-30T00:00:00Z' WHERE id=?`, logExecution); err != nil {
		t.Fatal(err)
	}
	markCancelRequested(r, logExecution)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := r.ExecuteClaim(ctx, f.config, claim, codexAdapters(t))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	var status, taskStatus, errorClass, message string
	if err := f.db.QueryRow(`SELECT e.status,t.status,e.error_class,coalesce(e.error_message,'') FROM executions e
		JOIN tasks t ON t.id=e.task_id WHERE e.id=?`, logExecution).Scan(&status, &taskStatus, &errorClass, &message); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" || taskStatus != "cancelled" || errorClass != "cancelled" ||
		!strings.HasPrefix(message, "runner stopped before the stage started: ") {
		t.Fatalf("execution=%s task=%s class=%s message=%q", status, taskStatus, errorClass, message)
	}
}

// A 4xx answer to the request artifact ends StartStage instead of retrying
// forever while the Runner keeps the Execution in its heartbeat. The Control
// Plane then interrupts the claim (spec 04 3.9.1).
func TestStartStageStopsOnRejectedRequestArtifact(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
	}))
	defer server.Close()
	r := newProfileRunner(t)
	r.dataDir = channelDirectory(t)
	r.controlPlaneURL = server.URL
	r.client = server.Client()
	_, err := r.StartStage(t.Context(), ulid.Make().String(), model.StagePrepare, []byte(`{}`))
	var rejected *artifactRejectedError
	if !errors.As(err, &rejected) || rejected.status != http.StatusConflict || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

func controlPlaneClaim(t *testing.T) (*logControlPlane, *Runner, Claim) {
	t.Helper()
	f := newLogControlPlane(t)
	r, err := New(f.config)
	if err != nil {
		t.Fatal(err)
	}
	_, claim, _, _ := taskLinksFixture(t, nil, "title", "body", "")
	claim.Execution.ID, claim.Execution.TaskID, claim.Task.ID = logExecution, "task-001", "task-001"
	r.dataDir = channelDirectory(t)
	claim.Workspace.Path = filepath.Join(r.workspaceRoot, claim.Workspace.ID)
	if err := os.MkdirAll(claim.Workspace.Path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE harness_profiles SET definition=? WHERE id='fixture-profile'`, string(claim.Profile.Definition)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE executions SET status='claimed',profile_id='fixture-profile',profile_commit_sha=? WHERE id=?`, claim.Profile.CommitSHA, logExecution); err != nil {
		t.Fatal(err)
	}
	config := f.config
	state := t.TempDir()
	config.Container.RuntimePath = filepath.Join(state, "runtime")
	if err := os.WriteFile(config.Container.RuntimePath, []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f.config = config
	return f, r, claim
}

func codexAdapters(t *testing.T) func(WorkAdapterConfig) *adapter.Registry {
	return func(c WorkAdapterConfig) *adapter.Registry {
		adapters := &adapter.Registry{}
		if err := adapters.Register("codex", codex.New(codex.Config{Launch: c.Launch, ResolveConfig: c.ResolveConfig,
			ResolveAuthentication: c.ResolveAuthentication, ResolveToolPermissions: c.ResolveToolPermissions, CancelGrace: c.CancelGrace})); err != nil {
			t.Fatal(err)
		}
		return adapters
	}
}

// markCancelRequested records a heartbeat's cancelExecutionIds entry.
func markCancelRequested(r *Runner, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancelledExecutions == nil {
		r.cancelledExecutions = map[string]bool{}
	}
	r.cancelledExecutions[id] = true
}
