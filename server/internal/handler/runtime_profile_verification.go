package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Pre-create runtime-profile verification endpoints (NEOL-14).
//
// Why this lives on the heartbeat path instead of the create request: the
// server has no server→daemon request/response channel, and the existing
// affordable pattern is heartbeat-carried pending work. The caller gets a
// verification id back immediately and polls it; the daemon claims the work
// on its next heartbeat and reports the outcome. The profile write is then
// gated on a passed record for the same tuple.

type runtimeProfileVerificationResponse struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Stage       string `json:"stage,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Version     string `json:"version,omitempty"`
	MachineName string `json:"machine_name"`
	DaemonID    string `json:"daemon_id"`
	CreatedAt   string `json:"created_at"`
	CompletedAt string `json:"completed_at,omitempty"`
}

func runtimeProfileVerificationToResponse(v *RuntimeProfileVerification) runtimeProfileVerificationResponse {
	resp := runtimeProfileVerificationResponse{
		ID:          v.ID,
		Status:      string(v.Status),
		Stage:       v.Stage,
		Reason:      v.Reason,
		Detail:      v.Detail,
		Version:     v.Version,
		MachineName: v.MachineName,
		DaemonID:    v.DaemonID,
		CreatedAt:   v.CreatedAt.UTC().Format(time.RFC3339),
	}
	if v.CompletedAt != nil {
		resp.CompletedAt = v.CompletedAt.UTC().Format(time.RFC3339)
	}
	return resp
}

type createRuntimeProfileVerificationRequest struct {
	DaemonID       string   `json:"daemon_id"`
	ProfileID      string   `json:"profile_id"`
	ProtocolFamily string   `json:"protocol_family"`
	RuntimeType    string   `json:"runtime_type"`
	CommandName    string   `json:"command_name"`
	FixedArgs      []string `json:"fixed_args"`
}

// CreateRuntimeProfileVerification queues a resolve+probe of a prospective
// profile command on its target machine. Admin-gated by the router.
//
// It answers immediately:
//   - 202 with a pending record when the machine can verify;
//   - 409 daemon_verification_unsupported when the daemon is too old;
//   - 202 with a terminal failed/machine_offline record when no runtime on
//     the machine is online (an offline machine can never pass, so there is
//     no reason to make the caller wait out the 30s budget);
//   - 400 runtime_profile_machine_unresolved when no single machine can be
//     inferred.
func (h *Handler) CreateRuntimeProfileVerification(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(chi.URLParam(r, "id"))
	member, ok := h.requireWorkspaceMember(w, r, wsID, "workspace not found")
	if !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, wsID, "workspace id")
	if !ok {
		return
	}

	var req createRuntimeProfileVerificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.DaemonID = strings.TrimSpace(req.DaemonID)
	req.ProfileID = strings.TrimSpace(req.ProfileID)
	req.ProtocolFamily = strings.TrimSpace(req.ProtocolFamily)
	req.CommandName = strings.TrimSpace(req.CommandName)
	req.RuntimeType = agent.ProfileRuntimeType(strings.TrimSpace(req.RuntimeType), req.ProtocolFamily)
	if req.RuntimeType == "museapp" {
		writeError(w, http.StatusBadRequest, "runtime_type 'museapp' is a builtin backend and cannot be used for custom profiles")
		return
	}
	family, supported := agent.RuntimeProtocolFamily(req.RuntimeType)
	if !supported {
		writeError(w, http.StatusBadRequest, "unsupported runtime_type: "+req.RuntimeType)
		return
	}
	if req.ProtocolFamily != "" && req.ProtocolFamily != family {
		writeError(w, http.StatusBadRequest, "protocol_family does not match runtime_type")
		return
	}
	if err := validateRuntimeProfileCommandName(req.CommandName); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	fixedArgsJSON, err := marshalFixedArgs(req.FixedArgs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var fixedArgs []string
	if err := json.Unmarshal(fixedArgsJSON, &fixedArgs); err != nil {
		writeError(w, http.StatusBadRequest, "invalid fixed_args")
		return
	}

	var profileID string
	if req.ProfileID != "" {
		profileUUID, ok := parseUUIDOrBadRequest(w, req.ProfileID, "profile_id")
		if !ok {
			return
		}
		// Editing uses the per-machine command path override keyed by profile
		// id, so the id must be a real profile in this workspace. Verifying a
		// foreign id would only let the daemon look up someone else's override.
		if _, err := h.Queries.GetRuntimeProfileForWorkspace(r.Context(), db.GetRuntimeProfileForWorkspaceParams{
			ID:          profileUUID,
			WorkspaceID: wsUUID,
		}); err != nil {
			writeError(w, http.StatusBadRequest, "runtime profile not found")
			return
		}
		profileID = uuidToString(profileUUID)
	}

	machine, err := h.resolveRuntimeProfileMachine(r.Context(), wsUUID, member.UserID, req.DaemonID)
	if err != nil {
		if errors.Is(err, errProfileMachineUnavailable) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "daemon_id must select a registered local machine; upgrade your client or pass daemon_id explicitly",
				"code":  "runtime_profile_machine_unresolved",
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve runtime profile machine")
		return
	}
	daemonID := machine.String

	rows, err := h.Queries.ListRuntimeProfileMachineRuntimes(r.Context(), db.ListRuntimeProfileMachineRuntimesParams{
		WorkspaceID: wsUUID,
		DaemonID:    machine,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the machine's runtimes")
		return
	}
	machineName := runtimeProfileMachineDisplayName(rows, daemonID)

	if !runtimeProfileMachineCanVerify(rows) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":        "this machine's daemon is too old to verify commands before creating a runtime",
			"code":         "daemon_verification_unsupported",
			"machine_name": machineName,
			"daemon_id":    daemonID,
		})
		return
	}

	rec, err := h.RuntimeProfileVerificationStore.Create(r.Context(), RuntimeProfileVerificationInput{
		RuntimeID:      runtimeProfileMachineVerifyRuntimeID(rows),
		WorkspaceID:    uuidToString(wsUUID),
		DaemonID:       daemonID,
		ProfileID:      profileID,
		CreatedBy:      uuidToString(member.UserID),
		RuntimeType:    req.RuntimeType,
		ProtocolFamily: family,
		CommandName:    req.CommandName,
		FixedArgs:      fixedArgs,
		MachineName:    machineName,
	})
	if err != nil {
		slog.Error("create runtime profile verification failed", "error", err, "workspace_id", wsID)
		writeError(w, http.StatusInternalServerError, "failed to start verification")
		return
	}

	if !runtimeProfileMachineHasOnlineRuntime(rows) {
		// OP-1=A / AC-4: an offline machine can never pass. Settle the record
		// as machine_offline now instead of making the UI wait 30 seconds.
		if _, err := h.RuntimeProfileVerificationStore.Complete(r.Context(), rec.ID,
			RuntimeProfileVerificationFailed, RuntimeProfileVerifyStageMachineOffline,
			"the machine is offline", "", ""); err != nil {
			slog.Error("settle runtime profile verification failed", "error", err, "verification_id", rec.ID)
		}
		if settled, err := h.RuntimeProfileVerificationStore.Get(r.Context(), rec.ID); err == nil && settled != nil {
			rec = settled
		} else {
			rec.Status = RuntimeProfileVerificationFailed
			rec.Stage = RuntimeProfileVerifyStageMachineOffline
			rec.Reason = "the machine is offline"
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"verification": runtimeProfileVerificationToResponse(rec)})
		return
	}

	h.requestDaemonPendingWork(rec.RuntimeID, protocol.PendingWorkKindRuntimeProfileVerify)
	writeJSON(w, http.StatusAccepted, map[string]any{"verification": runtimeProfileVerificationToResponse(rec)})
}

// GetRuntimeProfileVerification polls one verification. Admin-gated by the
// router; scoped to the creating user and workspace. Lazy timeout handling
// lives here, not in the store, so it can tell an offline machine apart from a
// daemon that accepted the work and then stalled.
func (h *Handler) GetRuntimeProfileVerification(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(chi.URLParam(r, "id"))
	member, ok := h.requireWorkspaceMember(w, r, wsID, "workspace not found")
	if !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, wsID, "workspace id")
	if !ok {
		return
	}
	verificationID := strings.TrimSpace(chi.URLParam(r, "verificationId"))

	rec, err := h.RuntimeProfileVerificationStore.Get(r.Context(), verificationID)
	if err != nil {
		slog.Warn("load runtime profile verification failed", "error", err, "verification_id", verificationID)
		writeError(w, http.StatusInternalServerError, "failed to load verification")
		return
	}
	if rec == nil || rec.WorkspaceID != uuidToString(wsUUID) || rec.CreatedBy != uuidToString(member.UserID) {
		writeError(w, http.StatusNotFound, "verification not found")
		return
	}

	if !rec.Terminal() && time.Since(rec.CreatedAt) > runtimeProfileVerificationTimeout {
		stage := RuntimeProfileVerifyStageTimeout
		reason := "the machine did not respond in time"
		if rows, err := h.Queries.ListRuntimeProfileMachineRuntimes(r.Context(), db.ListRuntimeProfileMachineRuntimesParams{
			WorkspaceID: wsUUID,
			DaemonID:    strToText(rec.DaemonID),
		}); err == nil && !runtimeProfileMachineHasOnlineRuntime(rows) {
			stage = RuntimeProfileVerifyStageMachineOffline
			reason = "the machine is offline"
		}
		if _, err := h.RuntimeProfileVerificationStore.Complete(r.Context(), rec.ID,
			RuntimeProfileVerificationFailed, stage, reason, "", ""); err != nil {
			slog.Error("time out runtime profile verification failed", "error", err, "verification_id", rec.ID)
		}
		if updated, err := h.RuntimeProfileVerificationStore.Get(r.Context(), rec.ID); err == nil && updated != nil {
			rec = updated
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"verification": runtimeProfileVerificationToResponse(rec)})
}

type daemonRuntimeProfileVerificationResult struct {
	Status  string `json:"status"`
	Stage   string `json:"stage"`
	Reason  string `json:"reason"`
	Detail  string `json:"detail"`
	Version string `json:"version"`
}

// DaemonReportRuntimeProfileVerification records the daemon's probe outcome.
// Daemon-gated by the router; the token's daemon id must match the record so
// two machines cannot settle each other's requests.
func (h *Handler) DaemonReportRuntimeProfileVerification(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	if !h.requireDaemonWorkspaceAccess(w, r, workspaceID) {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	verificationID := strings.TrimSpace(chi.URLParam(r, "verificationId"))

	rec, err := h.RuntimeProfileVerificationStore.Get(r.Context(), verificationID)
	if err != nil {
		slog.Warn("load runtime profile verification failed", "error", err, "verification_id", verificationID)
		writeError(w, http.StatusInternalServerError, "failed to load verification")
		return
	}
	if rec == nil || rec.WorkspaceID != uuidToString(wsUUID) {
		writeError(w, http.StatusNotFound, "verification not found")
		return
	}
	if daemonID := middleware.DaemonIDFromContext(r.Context()); daemonID == "" || daemonID != rec.DaemonID {
		writeError(w, http.StatusForbidden, "daemon identity mismatch")
		return
	}

	var body daemonRuntimeProfileVerificationResult
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Status != string(RuntimeProfileVerificationPassed) && body.Status != string(RuntimeProfileVerificationFailed) {
		writeError(w, http.StatusBadRequest, "status must be passed or failed")
		return
	}
	detail := truncateRuntimeProfileVerifyDetail(body.Detail)

	changed, err := h.RuntimeProfileVerificationStore.Complete(r.Context(), verificationID,
		RuntimeProfileVerificationStatus(body.Status), body.Stage, body.Reason, detail, body.Version)
	if err != nil {
		slog.Error("persist runtime profile verification failed", "error", err, "verification_id", verificationID)
		writeError(w, http.StatusInternalServerError, "failed to persist verification result")
		return
	}
	if !changed {
		slog.Debug("ignoring stale runtime profile verification report", "verification_id", verificationID, "status", body.Status)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func truncateRuntimeProfileVerifyDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	if len(detail) <= maxRuntimeProfileVerifyDetail {
		return detail
	}
	return detail[:maxRuntimeProfileVerifyDetail]
}

// runtimeProfileMachineCanVerify reports whether any runtime row on the
// machine advertised the verification capability. A daemon refreshes the
// metadata on every (re-)registration, so a failed profile's row counts too.
func runtimeProfileMachineCanVerify(rows []db.ListRuntimeProfileMachineRuntimesRow) bool {
	for _, row := range rows {
		if runtimeHasCapability(row.Metadata, protocol.DaemonCapabilityRuntimeProfileVerifyV1) {
			return true
		}
	}
	return false
}

func runtimeProfileMachineHasOnlineRuntime(rows []db.ListRuntimeProfileMachineRuntimesRow) bool {
	for _, row := range rows {
		if row.Status == "online" {
			return true
		}
	}
	return false
}

// runtimeProfileMachineVerifyRuntimeID picks the runtime whose heartbeat
// claims the pending work. Any online row can carry it: the daemon dispatches
// the action against the machine, and the verification itself is driven by the
// profile tuple rather than the runtime's provider.
func runtimeProfileMachineVerifyRuntimeID(rows []db.ListRuntimeProfileMachineRuntimesRow) string {
	for _, row := range rows {
		if row.Status == "online" {
			return uuidToString(row.ID)
		}
	}
	if len(rows) > 0 {
		return uuidToString(rows[0].ID)
	}
	return ""
}

// runtimeProfileMachineDisplayName mirrors the frontend's machine label enough
// to identify the target in the failure panel: a custom name shared by every
// runtime on the machine, else the device/host name, else the daemon id.
func runtimeProfileMachineDisplayName(rows []db.ListRuntimeProfileMachineRuntimesRow, daemonID string) string {
	shared := ""
	for i, row := range rows {
		name := ""
		if row.CustomName.Valid {
			name = strings.TrimSpace(row.CustomName.String)
		}
		if name == "" {
			shared = ""
			break
		}
		if i == 0 {
			shared = name
		} else if name != shared {
			shared = ""
			break
		}
	}
	if shared != "" {
		return shared
	}
	if len(rows) > 0 {
		if host := runtimeNameHostname(rows[0].Name); host != "" {
			return host
		}
		info := strings.TrimSpace(rows[0].DeviceInfo)
		if info != "" {
			if i := strings.Index(info, " · "); i >= 0 {
				info = strings.TrimSpace(info[:i])
			}
			if info != "" {
				return info
			}
		}
	}
	return daemonID
}

func runtimeNameHostname(name string) string {
	name = strings.TrimSpace(name)
	if !strings.HasSuffix(name, ")") {
		return ""
	}
	if i := strings.LastIndex(name, " ("); i > 0 {
		return strings.TrimSpace(name[i+2 : len(name)-1])
	}
	return ""
}

// enforceRuntimeProfileVerificationGate refuses a profile create/update that
// does not carry a passed, unconsumed verification for the same tuple.
//
// The gate is conditional on both sides advertising the capability
// (DECISION-3): a client that never sends runtime-profile-verify-v1 keeps
// today's behavior, and a machine whose daemon cannot verify falls back to the
// legacy asynchronous registration path (BR-5 / AC-8).
//
// It returns the verification id to consume after the write commits, or "" when
// no verification is involved. Consuming after the write is deliberate: a
// create refused for a duplicate display name must not burn the result, because
// the UI reuses it and retries without re-probing.
func (h *Handler) enforceRuntimeProfileVerificationGate(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	wsUUID pgtype.UUID,
	userID pgtype.UUID,
	daemonID, runtimeType, protocolFamily, commandName string,
	fixedArgs []byte,
	verificationID string,
) (allowed bool, consumeID string) {
	if !requestHasClientCapability(r, protocol.AppCapabilityRuntimeProfileVerifyV1) {
		return true, ""
	}
	if daemonID == "" {
		// No single machine to verify against (legacy unbound profile). There
		// is nothing deterministic to check, so keep the legacy path.
		return true, ""
	}
	rows, err := h.Queries.ListRuntimeProfileMachineRuntimes(ctx, db.ListRuntimeProfileMachineRuntimesParams{
		WorkspaceID: wsUUID,
		DaemonID:    strToText(daemonID),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the machine's runtimes")
		return false, ""
	}
	if !runtimeProfileMachineCanVerify(rows) {
		return true, ""
	}

	refuse := func() (bool, string) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "a passed command verification is required before saving this runtime profile",
			"code":  "runtime_profile_verification_required",
		})
		return false, ""
	}

	verificationID = strings.TrimSpace(verificationID)
	if verificationID == "" {
		return refuse()
	}
	rec, err := h.RuntimeProfileVerificationStore.Get(ctx, verificationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load verification")
		return false, ""
	}
	if rec == nil ||
		rec.WorkspaceID != uuidToString(wsUUID) ||
		rec.DaemonID != daemonID ||
		rec.CreatedBy != uuidToString(userID) ||
		rec.RuntimeType != runtimeType ||
		rec.ProtocolFamily != protocolFamily ||
		rec.CommandName != commandName ||
		rec.Status != RuntimeProfileVerificationPassed ||
		rec.CompletedAt == nil ||
		time.Since(*rec.CompletedAt) > runtimeProfileVerificationWriteWindow {
		return refuse()
	}
	recordFixedArgs, err := json.Marshal(rec.FixedArgs)
	if err != nil || !bytes.Equal(recordFixedArgs, fixedArgs) {
		return refuse()
	}
	// The record is consumed after a successful write, so a failed write
	// (duplicate display name) leaves it reusable. A record already used by a
	// previous profile must not pass this gate again.
	consumed, err := h.RuntimeProfileVerificationStore.Consumed(ctx, verificationID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to check verification")
		return false, ""
	}
	if consumed {
		return refuse()
	}
	return true, verificationID
}

// consumeRuntimeProfileVerification marks a passed record used by one profile
// write. The write has already committed, so a lost race here is logged rather
// than turned into a user-visible failure; sequential retries are still
// stopped by the consumed marker.
func (h *Handler) consumeRuntimeProfileVerification(ctx context.Context, verificationID, profileID string) {
	if verificationID == "" {
		return
	}
	if _, err := h.RuntimeProfileVerificationStore.Consume(ctx, verificationID, profileID); err != nil {
		slog.Warn("consume runtime profile verification failed", "error", err, "verification_id", verificationID)
	}
}
