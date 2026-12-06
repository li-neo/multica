package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// insertVerificationRuntimeFixture registers one local runtime row for a
// daemon so machine resolution, online detection and the capability gate all
// have something real to read.
func insertVerificationRuntimeFixture(t *testing.T, ctx context.Context, daemonID, status string, capabilities []string) string {
	t.Helper()
	metadata, _ := json.Marshal(map[string]any{"capabilities": capabilities})
	var runtimeID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_runtime (
			workspace_id, daemon_id, name, runtime_mode, provider, status,
			device_info, metadata, owner_id, last_seen_at
		)
		VALUES ($1, $2, $3, 'local', 'codex', $4, $5, $6, $7, now())
		RETURNING id
	`, testWorkspaceID, daemonID, "codex ("+daemonID+")", status, daemonID+" · 1.0", metadata, testUserID).Scan(&runtimeID); err != nil {
		t.Fatalf("insert verification runtime fixture: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
	})
	return runtimeID
}

func insertBoundRuntimeProfileFixture(t *testing.T, ctx context.Context, displayName, daemonID, commandName string) string {
	t.Helper()
	var profileID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO runtime_profile (
			workspace_id, display_name, protocol_family, runtime_type, command_name, daemon_id, created_by
		)
		VALUES ($1, $2, 'codex', 'codex', $3, $4, $5)
		RETURNING id
	`, testWorkspaceID, displayName, commandName, daemonID, testUserID).Scan(&profileID); err != nil {
		t.Fatalf("insert bound runtime profile fixture: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM runtime_profile WHERE id = $1`, profileID)
	})
	return profileID
}

func postVerificationRequest(t *testing.T, daemonID, commandName string) *http.Request {
	t.Helper()
	req := newRequest("POST", "/api/workspaces/"+testWorkspaceID+"/runtime-profile-verifications", map[string]any{
		"daemon_id":    daemonID,
		"runtime_type": "codex",
		"command_name": commandName,
	})
	req = withURLParams(req, "id", testWorkspaceID)
	return req
}

func decodeVerificationBody(t *testing.T, w *httptest.ResponseRecorder) runtimeProfileVerificationResponse {
	t.Helper()
	var body struct {
		Verification runtimeProfileVerificationResponse `json:"verification"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode verification body: %v: %s", err, w.Body.String())
	}
	return body.Verification
}

func TestApplyRuntimeProfileVerificationTimeout(t *testing.T) {
	now := time.Now()
	rec := &RuntimeProfileVerification{Status: RuntimeProfileVerificationPending, CreatedAt: now.Add(-time.Minute)}
	if !applyRuntimeProfileVerificationTimeout(rec, now) {
		t.Fatal("expected a pending record older than the budget to time out")
	}
	if rec.Status != RuntimeProfileVerificationFailed || rec.Stage != RuntimeProfileVerifyStageTimeout {
		t.Fatalf("timeout record = %+v", rec)
	}
	passed := &RuntimeProfileVerification{Status: RuntimeProfileVerificationPassed, CreatedAt: now.Add(-time.Hour)}
	if applyRuntimeProfileVerificationTimeout(passed, now) {
		t.Fatal("terminal records must not be rewritten")
	}
}

func TestInMemoryRuntimeProfileVerificationStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryRuntimeProfileVerificationStore()
	rec, err := store.Create(ctx, RuntimeProfileVerificationInput{
		RuntimeID:      "rt-1",
		WorkspaceID:    "ws-1",
		DaemonID:       "daemon-1",
		CreatedBy:      "user-1",
		RuntimeType:    "codex",
		ProtocolFamily: "codex",
		CommandName:    "codex",
		FixedArgs:      []string{"--profile", "x"},
		MachineName:    "host",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if pending, _ := store.HasPending(ctx, "rt-1"); !pending {
		t.Fatal("expected a pending entry for the runtime")
	}
	claimed, err := store.PopPending(ctx, "rt-1")
	if err != nil || claimed == nil || claimed.Status != RuntimeProfileVerificationRunning {
		t.Fatalf("PopPending = %+v, %v", claimed, err)
	}
	if pending, _ := store.HasPending(ctx, "rt-1"); pending {
		t.Fatal("claiming must remove the pending entry")
	}
	if changed, _ := store.Complete(ctx, rec.ID, RuntimeProfileVerificationPassed, "", "", "", "1.2.3"); !changed {
		t.Fatal("first completion must apply")
	}
	if changed, _ := store.Complete(ctx, rec.ID, RuntimeProfileVerificationFailed, "timeout", "", "", ""); changed {
		t.Fatal("a terminal record must ignore a duplicate report")
	}
	if consumed, _ := store.Consumed(ctx, rec.ID); consumed {
		t.Fatal("record must not be consumed before any write")
	}
	if ok, _ := store.Consume(ctx, rec.ID, "profile-1"); !ok {
		t.Fatal("first consume must win")
	}
	if consumed, _ := store.Consumed(ctx, rec.ID); !consumed {
		t.Fatal("record must report consumed after the first write")
	}
	if ok, _ := store.Consume(ctx, rec.ID, "profile-2"); ok {
		t.Fatal("second consume must be refused")
	}
	got, _ := store.Get(ctx, rec.ID)
	if got == nil || got.Version != "1.2.3" {
		t.Fatalf("stored record = %+v", got)
	}
}

func TestCreateRuntimeProfileVerification_OfflineMachine(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-offline"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "offline", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})

	w := httptest.NewRecorder()
	testHandler.CreateRuntimeProfileVerification(w, postVerificationRequest(t, daemonID, "codex"))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	got := decodeVerificationBody(t, w)
	if got.Status != string(RuntimeProfileVerificationFailed) || got.Stage != RuntimeProfileVerifyStageMachineOffline {
		t.Fatalf("offline verification = %+v", got)
	}
	if got.DaemonID != daemonID || got.MachineName == "" {
		t.Fatalf("machine identity missing: %+v", got)
	}
}

func TestCreateRuntimeProfileVerification_OldDaemonUnsupported(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-legacy"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", nil)

	w := httptest.NewRecorder()
	testHandler.CreateRuntimeProfileVerification(w, postVerificationRequest(t, daemonID, "codex"))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["code"] != "daemon_verification_unsupported" {
		t.Fatalf("code = %v, want daemon_verification_unsupported", body["code"])
	}
	if body["daemon_id"] != daemonID || body["machine_name"] == "" {
		t.Fatalf("unsupported response lacks machine identity: %v", body)
	}
}

func TestCreateRuntimeProfile_RequiresPassedVerification(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-gate"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})

	req := newRequest("POST", "/api/workspaces/"+testWorkspaceID+"/runtime-profiles", map[string]any{
		"daemon_id":    daemonID,
		"display_name": "NEOL-14 Gate Required",
		"runtime_type": "codex",
		"command_name": "codex",
	})
	req.Header.Set("X-Client-Capabilities", protocol.AppCapabilityRuntimeProfileVerifyV1)
	req = withURLParams(req, "id", testWorkspaceID)

	w := httptest.NewRecorder()
	testHandler.CreateRuntimeProfile(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["code"] != "runtime_profile_verification_required" {
		t.Fatalf("code = %v", body["code"])
	}
}

func TestCreateRuntimeProfile_ConsumesPassedVerification(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-pass"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})

	rec, err := testHandler.RuntimeProfileVerificationStore.Create(ctx, RuntimeProfileVerificationInput{
		RuntimeID:      "neol14-verify-runtime",
		WorkspaceID:    testWorkspaceID,
		DaemonID:       daemonID,
		CreatedBy:      testUserID,
		RuntimeType:    "codex",
		ProtocolFamily: "codex",
		CommandName:    "codex",
		FixedArgs:      []string{},
		MachineName:    "host",
	})
	if err != nil {
		t.Fatalf("create verification record: %v", err)
	}
	if _, err := testHandler.RuntimeProfileVerificationStore.Complete(ctx, rec.ID, RuntimeProfileVerificationPassed, "", "", "", "1.0.0"); err != nil {
		t.Fatalf("complete verification: %v", err)
	}

	create := func(name string) *httptest.ResponseRecorder {
		req := newRequest("POST", "/api/workspaces/"+testWorkspaceID+"/runtime-profiles", map[string]any{
			"daemon_id":       daemonID,
			"display_name":    name,
			"runtime_type":    "codex",
			"command_name":    "codex",
			"verification_id": rec.ID,
		})
		req.Header.Set("X-Client-Capabilities", protocol.AppCapabilityRuntimeProfileVerifyV1)
		req = withURLParams(req, "id", testWorkspaceID)
		w := httptest.NewRecorder()
		testHandler.CreateRuntimeProfile(w, req)
		return w
	}

	first := create("NEOL-14 Passed Verification")
	if first.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", first.Code, first.Body.String())
	}
	var created RuntimeProfileResponse
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created profile: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM runtime_profile WHERE id = $1`, created.ID)
	})

	second := create("NEOL-14 Reused Verification")
	if second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), "runtime_profile_verification_required") {
		t.Fatalf("reusing a consumed verification must 409, got %d: %s", second.Code, second.Body.String())
	}
}

func TestUpdateRuntimeProfile_NameOnlySkipsVerification(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-name-only"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})
	profileID := insertBoundRuntimeProfileFixture(t, ctx, "NEOL-14 Name Only", daemonID, "codex")

	req := newRequest("PATCH", "/api/workspaces/"+testWorkspaceID+"/runtime-profiles/"+profileID, map[string]any{
		"display_name": "NEOL-14 Name Only Renamed",
	})
	req.Header.Set("X-Client-Capabilities", protocol.AppCapabilityRuntimeProfileVerifyV1)
	req = withURLParams(req, "id", testWorkspaceID, "profileId", profileID)

	w := httptest.NewRecorder()
	testHandler.UpdateRuntimeProfile(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for a display-name-only edit, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUpdateRuntimeProfile_CommandChangeRequiresVerification(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-update"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})
	profileID := insertBoundRuntimeProfileFixture(t, ctx, "NEOL-14 Command Change", daemonID, "codex")

	patch := func(command string, verificationID string) *httptest.ResponseRecorder {
		body := map[string]any{"command_name": command}
		if verificationID != "" {
			body["verification_id"] = verificationID
		}
		req := newRequest("PATCH", "/api/workspaces/"+testWorkspaceID+"/runtime-profiles/"+profileID, body)
		req.Header.Set("X-Client-Capabilities", protocol.AppCapabilityRuntimeProfileVerifyV1)
		req = withURLParams(req, "id", testWorkspaceID, "profileId", profileID)
		w := httptest.NewRecorder()
		testHandler.UpdateRuntimeProfile(w, req)
		return w
	}

	w := patch("codex-next", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "runtime_profile_verification_required") {
		t.Fatalf("expected 409 without verification, got %d: %s", w.Code, w.Body.String())
	}

	rec, err := testHandler.RuntimeProfileVerificationStore.Create(ctx, RuntimeProfileVerificationInput{
		RuntimeID:      "neol14-verify-runtime-update",
		WorkspaceID:    testWorkspaceID,
		DaemonID:       daemonID,
		ProfileID:      profileID,
		CreatedBy:      testUserID,
		RuntimeType:    "codex",
		ProtocolFamily: "codex",
		CommandName:    "codex-next",
		FixedArgs:      []string{},
		MachineName:    "host",
	})
	if err != nil {
		t.Fatalf("create verification record: %v", err)
	}
	if _, err := testHandler.RuntimeProfileVerificationStore.Complete(ctx, rec.ID, RuntimeProfileVerificationPassed, "", "", "", "1.0.0"); err != nil {
		t.Fatalf("complete verification: %v", err)
	}
	if got := patch("codex-next", rec.ID); got.Code != http.StatusOK {
		t.Fatalf("expected 200 with a passed verification, got %d: %s", got.Code, got.Body.String())
	}
}

func TestDaemonReportRuntimeProfileVerification_IdentityAndIdempotency(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	const daemonID = "neol14-daemon-report"
	insertVerificationRuntimeFixture(t, ctx, daemonID, "online", []string{protocol.DaemonCapabilityRuntimeProfileVerifyV1})

	rec, err := testHandler.RuntimeProfileVerificationStore.Create(ctx, RuntimeProfileVerificationInput{
		RuntimeID:      "neol14-verify-report-runtime",
		WorkspaceID:    testWorkspaceID,
		DaemonID:       daemonID,
		CreatedBy:      testUserID,
		RuntimeType:    "codex",
		ProtocolFamily: "codex",
		CommandName:    "codex",
		MachineName:    "host",
	})
	if err != nil {
		t.Fatalf("create verification record: %v", err)
	}

	report := func(actingDaemonID string) *httptest.ResponseRecorder {
		req := newRequest("POST", "/api/daemon/workspaces/"+testWorkspaceID+"/runtime-profile-verifications/"+rec.ID+"/result", map[string]any{
			"status": "passed",
		})
		req = req.WithContext(middleware.WithDaemonContext(req.Context(), testWorkspaceID, actingDaemonID))
		req = withURLParams(req, "workspaceId", testWorkspaceID, "verificationId", rec.ID)
		w := httptest.NewRecorder()
		testHandler.DaemonReportRuntimeProfileVerification(w, req)
		return w
	}

	if got := report("some-other-daemon"); got.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a different daemon, got %d: %s", got.Code, got.Body.String())
	}
	if got := report(daemonID); got.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", got.Code, got.Body.String())
	}
	if got := report(daemonID); got.Code != http.StatusOK {
		t.Fatalf("a duplicate report must stay 200, got %d: %s", got.Code, got.Body.String())
	}
	stored, _ := testHandler.RuntimeProfileVerificationStore.Get(ctx, rec.ID)
	if stored == nil || stored.Status != RuntimeProfileVerificationPassed {
		t.Fatalf("stored record = %+v", stored)
	}
}
