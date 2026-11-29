package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shota-urano/evaloom/backend/internal/adapter"
	"github.com/shota-urano/evaloom/backend/internal/adapter/codex"
	"github.com/shota-urano/evaloom/backend/internal/model"
)

// A program task (spec 20) reaches every stage with its client ID as the
// source identifier and a null url (task-005, 2026-11-29).
func TestExecuteStagesProgramSource(t *testing.T) {
	r, claim, reporter, services := stageFixture(t, true)
	claim.Task.Source = json.RawMessage(`{"kind":"program","identifier":"brain-research","url":null}`)
	claim.Route = json.RawMessage(`{"kind":"harness","projectId":null,"projectName":null}`)
	claim.Params = json.RawMessage(`{}`)
	if err := r.ExecuteStages(context.Background(), claim, services); err != nil {
		t.Fatal(err)
	}
	want := []model.Stage{model.StagePrepare, model.StageWork, model.StageCheck, model.StagePublish}
	if !slices.Equal(reporter.started, want) || !slices.Equal(reporter.finished, want) {
		t.Fatalf("start=%v finish=%v", reporter.started, reporter.finished)
	}
	for _, stage := range want {
		req := readStageRequest(t, reporter.requests[stage])
		if req.Task.Source.Kind != model.SourceProgram || req.Task.Source.Identifier == nil ||
			*req.Task.Source.Identifier != "brain-research" || req.Task.Source.URL != nil {
			t.Fatalf("%s request source: %s", stage, reporter.requests[stage])
		}
	}
}

// A claim whose request cannot be built ends the first stage with
// config_error before anything runs, instead of returning with the
// Execution still claimed.
func TestExecuteStagesUnbuildableRequestFailsStage(t *testing.T) {
	for _, tc := range []struct{ name, source, route string }{
		{"unknown source", `{"kind":"other","identifier":null,"url":null}`, ""},
		{"invalid route", "", `{"kind":"other"}`},
		{"contract violation", `{"kind":"manual","identifier":"x","url":null}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, claim, reporter, services := stageFixture(t, true)
			if tc.source != "" {
				claim.Task.Source = json.RawMessage(tc.source)
			}
			if tc.route != "" {
				claim.Route = json.RawMessage(tc.route)
			}
			ran := false
			services.Executor = stageExecutorFunc(func(context.Context, StageInvocation) StageOutcome {
				ran = true
				return StageOutcome{}
			})
			err := r.ExecuteStages(context.Background(), claim, services)
			if err == nil || !strings.Contains(err.Error(), "invalid stage request") {
				t.Fatalf("err=%v", err)
			}
			if ran || !slices.Equal(reporter.started, []model.Stage{model.StagePrepare}) ||
				!slices.Equal(reporter.finished, []model.Stage{model.StagePrepare}) {
				t.Fatalf("ran=%v start=%v finish=%v", ran, reporter.started, reporter.finished)
			}
			if got := reporter.outcomes[0].RunnerError; got == nil || *got != "config_error" {
				t.Fatalf("outcome=%+v", reporter.outcomes[0])
			}
			var placeholder map[string]any
			if err := json.Unmarshal(reporter.requests[model.StagePrepare], &placeholder); err != nil ||
				placeholder["runnerError"] != "config_error" || placeholder["stage"] != "prepare" {
				t.Fatalf("placeholder=%s err=%v", reporter.requests[model.StagePrepare], err)
			}
			if _, err := os.Stat(filepath.Join(claim.Workspace.Path, "keep")); err != nil {
				t.Fatalf("workspace must be kept: %v", err)
			}
		})
	}
}

// Through the real Control Plane: the Execution fails with config_error and
// the reason, so it no longer holds the queue (task-005 stayed claimed).
func TestUnbuildableRequestFailsExecutionThroughControlPlane(t *testing.T) {
	f := newLogControlPlane(t)
	r, err := New(f.config)
	if err != nil {
		t.Fatal(err)
	}
	_, claim, _, _ := taskLinksFixture(t, nil, "title", "body", "")
	claim.Execution.ID, claim.Execution.TaskID, claim.Task.ID = logExecution, "task-001", "task-001"
	claim.Task.Source = json.RawMessage(`{"kind":"other","identifier":null,"url":null}`)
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
	config.Container.RuntimeEnv = map[string]string{"REQ_STATE": state}
	if err := os.WriteFile(config.Container.RuntimePath, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$REQ_STATE/calls\"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	err = r.ExecuteClaim(t.Context(), config, claim, func(c WorkAdapterConfig) *adapter.Registry {
		adapters := &adapter.Registry{}
		if err := adapters.Register("codex", codex.New(codex.Config{Launch: c.Launch, ResolveConfig: c.ResolveConfig,
			ResolveAuthentication: c.ResolveAuthentication, ResolveToolPermissions: c.ResolveToolPermissions, CancelGrace: c.CancelGrace})); err != nil {
			t.Fatal(err)
		}
		return adapters
	})
	if err == nil || !strings.Contains(err.Error(), "invalid stage request source") {
		t.Fatalf("err=%v", err)
	}
	if calls, err := os.ReadFile(filepath.Join(state, "calls")); err == nil {
		t.Fatalf("container runtime was called: %s", calls)
	}
	var status, taskStatus, errorClass, message string
	if err := f.db.QueryRow(`SELECT e.status,t.status,e.error_class,coalesce(e.error_message,'') FROM executions e
		JOIN tasks t ON t.id=e.task_id WHERE e.id=?`, logExecution).Scan(&status, &taskStatus, &errorClass, &message); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || taskStatus != "failed" || errorClass != "config_error" ||
		!strings.HasPrefix(message, "runner could not build the stage request: runner: invalid stage request source:") ||
		!strings.Contains(message, `invalid TaskSource "other"`) {
		t.Fatalf("execution=%s task=%s class=%s message=%q", status, taskStatus, errorClass, message)
	}
	var runs int
	if err := f.db.QueryRow(`SELECT count(*) FROM stage_runs WHERE execution_id=? AND stage='prepare' AND status='failed'`, logExecution).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("failed prepare runs=%d err=%v", runs, err)
	}
}

// A continue claim whose inherited workspace is not on the Runner fails with
// config_error and the reason in executions.error_message (task-005 retries,
// 2026-11-29, failed with an empty message).
func TestMissingInheritedWorkspaceReasonReachesExecution(t *testing.T) {
	f := newLogControlPlane(t)
	r, err := New(f.config)
	if err != nil {
		t.Fatal(err)
	}
	_, claim, _, _ := taskLinksFixture(t, nil, "title", "body", "")
	claim.Execution.ID, claim.Execution.TaskID, claim.Task.ID = logExecution, "task-001", "task-001"
	r.dataDir = channelDirectory(t)
	claim.Workspace.Path = filepath.Join(r.workspaceRoot, claim.Workspace.ID) // never created
	claim.Workspace.Created = false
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
	err = r.ExecuteClaim(t.Context(), config, claim, func(c WorkAdapterConfig) *adapter.Registry {
		adapters := &adapter.Registry{}
		if err := adapters.Register("codex", codex.New(codex.Config{Launch: c.Launch, ResolveConfig: c.ResolveConfig,
			ResolveAuthentication: c.ResolveAuthentication, ResolveToolPermissions: c.ResolveToolPermissions, CancelGrace: c.CancelGrace})); err != nil {
			t.Fatal(err)
		}
		return adapters
	})
	if err != nil {
		t.Fatal(err)
	}
	var status, errorClass, message string
	if err := f.db.QueryRow(`SELECT status,error_class,coalesce(error_message,'') FROM executions WHERE id=?`, logExecution).
		Scan(&status, &errorClass, &message); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || errorClass != "config_error" || message != "runner: inherited workspace is missing: "+claim.Workspace.Path {
		t.Fatalf("execution=%s/%s message=%q", status, errorClass, message)
	}
}
