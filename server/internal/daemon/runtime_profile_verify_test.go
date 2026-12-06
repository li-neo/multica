package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// withVersionProbe stubs the daemon's version and min-version indirections for
// the duration of one test.
func withVersionProbe(t *testing.T, version string, probeErr error, minErr error) {
	t.Helper()
	origDetect := detectAgentVersion
	origCheck := checkAgentMinVersion
	detectAgentVersion = func(_ context.Context, _ agent.Command) (string, error) {
		return version, probeErr
	}
	checkAgentMinVersion = func(_, _ string) error { return minErr }
	t.Cleanup(func() {
		detectAgentVersion = origDetect
		checkAgentMinVersion = origCheck
	})
}

func TestVerifyRuntimeProfileCommand_FailureStages(t *testing.T) {
	base := PendingRuntimeProfileVerification{
		ID:             "v1",
		WorkspaceID:    "ws-1",
		RuntimeType:    "codex",
		ProtocolFamily: "codex",
		CommandName:    "company-codex",
	}

	t.Run("command not found", func(t *testing.T) {
		stubLookPath(t, map[string]string{})
		withVersionProbe(t, "9.9.9", nil, nil)
		d := freshDaemon("")
		stage, reason, _, _ := d.verifyRuntimeProfileCommand(context.Background(), base)
		if stage != runtimeProfileVerifyStageCommandNotFound {
			t.Fatalf("stage = %q, want command_not_found", stage)
		}
		if reason == "" {
			t.Fatal("expected a reason naming the missing command")
		}
	})

	t.Run("version probe fails", func(t *testing.T) {
		stubLookPath(t, map[string]string{"company-codex": "/opt/bin/company-codex"})
		withVersionProbe(t, "", errors.New("exit status 1"), nil)
		d := freshDaemon("")
		stage, _, detail, _ := d.verifyRuntimeProfileCommand(context.Background(), base)
		if stage != runtimeProfileVerifyStageNotExecutable {
			t.Fatalf("stage = %q, want not_executable", stage)
		}
		if detail == "" {
			t.Fatal("expected the probe error in the detail")
		}
	})

	t.Run("version below minimum", func(t *testing.T) {
		stubLookPath(t, map[string]string{"company-codex": "/opt/bin/company-codex"})
		withVersionProbe(t, "0.0.1", nil, errors.New("requires 1.0.0"))
		d := freshDaemon("")
		stage, _, detail, version := d.verifyRuntimeProfileCommand(context.Background(), base)
		if stage != runtimeProfileVerifyStageVersionTooLow {
			t.Fatalf("stage = %q, want version_too_low", stage)
		}
		if version != "0.0.1" || detail == "" {
			t.Fatalf("version/detail = %q/%q", version, detail)
		}
	})

	t.Run("passes", func(t *testing.T) {
		stubLookPath(t, map[string]string{"company-codex": "/opt/bin/company-codex"})
		withVersionProbe(t, "1.2.3", nil, nil)
		d := freshDaemon("")
		stage, reason, detail, version := d.verifyRuntimeProfileCommand(context.Background(), base)
		if stage != "" || reason != "" || detail != "" {
			t.Fatalf("unexpected failure: stage=%q reason=%q detail=%q", stage, reason, detail)
		}
		if version != "1.2.3" {
			t.Fatalf("version = %q, want 1.2.3", version)
		}
	})
}

func TestVerifyRuntimeProfileCommand_UsesPerMachineOverride(t *testing.T) {
	stubLookPath(t, map[string]string{}) // not on PATH
	withVersionProbe(t, "1.0.0", nil, nil)
	origResolve := resolveProfileOverridePath
	resolveProfileOverridePath = func(path string) (string, error) { return path, nil }
	t.Cleanup(func() { resolveProfileOverridePath = origResolve })

	d := freshDaemon("")
	d.cfg.ProfileCommandOverrides = map[string]string{"prof-1": "/opt/pinned/company-codex"}
	stage, _, _, _ := d.verifyRuntimeProfileCommand(context.Background(), PendingRuntimeProfileVerification{
		ID:          "v1",
		WorkspaceID: "ws-1",
		ProfileID:   "prof-1",
		RuntimeType: "codex",
		CommandName: "company-codex",
	})
	if stage != "" {
		t.Fatalf("override should resolve the command, stage = %q", stage)
	}
}

func TestHandleRuntimeProfileVerification_ReportsOutcome(t *testing.T) {
	stubLookPath(t, map[string]string{"company-codex": "/opt/bin/company-codex"})
	withVersionProbe(t, "1.2.3", nil, nil)

	var gotMethod, gotPath string
	var gotStatus string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		var body struct {
			Status string `json:"status"`
			Stage  string `json:"stage"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotStatus = body.Status
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := freshDaemon(srv.URL)
	d.handleRuntimeProfileVerification(context.Background(), Runtime{ID: "rt-1"}, PendingRuntimeProfileVerification{
		ID:          "verification-1",
		WorkspaceID: "ws-1",
		RuntimeType: "codex",
		CommandName: "company-codex",
	})

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	wantPath := "/api/daemon/workspaces/ws-1/runtime-profile-verifications/verification-1/result"
	if gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
	if gotStatus != "passed" {
		t.Errorf("reported status = %q, want passed", gotStatus)
	}
}

func TestHandleRuntimeProfileVerification_ReportsFailure(t *testing.T) {
	stubLookPath(t, map[string]string{})
	withVersionProbe(t, "", nil, nil)

	var gotStatus, gotStage string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status string `json:"status"`
			Stage  string `json:"stage"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotStatus, gotStage = body.Status, body.Stage
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := freshDaemon(srv.URL)
	d.handleRuntimeProfileVerification(context.Background(), Runtime{ID: "rt-1"}, PendingRuntimeProfileVerification{
		ID:          "verification-2",
		WorkspaceID: "ws-1",
		RuntimeType: "codex",
		CommandName: "missing-command",
	})
	if gotStatus != "failed" || gotStage != runtimeProfileVerifyStageCommandNotFound {
		t.Fatalf("reported status/stage = %q/%q", gotStatus, gotStage)
	}
}
