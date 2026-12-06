package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// Pre-create runtime-profile verification (NEOL-14).
//
// The server queues one probe per profile the user is about to create or
// change, then gates the write on a passed result. The probe runs the same
// resolution chain registration uses and adds the minimum-version check the
// built-in runtimes apply. It never performs a real agent call: the deepest
// action is the CLI's own version probe (and, for dsh, its protocol probe).

const (
	runtimeProfileVerifyStageMachineOffline          = "machine_offline"
	runtimeProfileVerifyStageCommandNotFound         = "command_not_found"
	runtimeProfileVerifyStageNotExecutable           = "not_executable"
	runtimeProfileVerifyStageVersionTooLow           = "version_too_low"
	runtimeProfileVerifyStageTimeout                 = "timeout"
	runtimeProfileVerifyStageProtocolHandshakeFailed = "protocol_handshake_failed"

	// runtimeProfileVerifyBudget bounds daemon-side work for one verification.
	// The server's BR-3 budget is 30s; leaving headroom keeps a slow probe from
	// reporting after the caller has already seen a timeout.
	runtimeProfileVerifyBudget = 10 * time.Second
)

// profileCommandResolution is the shared resolution result. Path is empty only
// when no executable could be found; VersionErr is reported separately so
// registration can tolerate it while verification refuses the command.
type profileCommandResolution struct {
	Path         string
	Version      string
	VersionErr   error
	FailureStage string
	Reason       string
}

// resolveProfileCommand resolves the executable for a profile. A per-machine
// path override (MUL-3284, `multica runtime profile set-path`) wins over PATH
// when it points at a real executable; a configured-but-unusable override logs
// and falls back to PATH and then to the matching provider command already
// discovered at daemon startup. The latter matters for GUI-launched daemons
// whose environment cannot resolve a CLI directly even though built-in
// discovery found it through a login shell or provider install path.
func (d *Daemon) resolveProfileCommand(ctx context.Context, profileID, commandName, runtimeType string, fixedArgs []string) profileCommandResolution {
	var res profileCommandResolution
	var failureReason string
	if profileID != "" {
		if override := strings.TrimSpace(d.cfg.ProfileCommandOverrides[profileID]); override != "" {
			if path, err := resolveProfileOverridePath(override); err == nil {
				res.Path = path
				d.logger.Info("custom runtime profile: using per-machine command path override",
					"profile_id", profileID, "command_path", res.Path)
			} else {
				failureReason = "Configured path override is not executable: " + override
				d.logger.Warn("custom runtime profile: command path override not executable; falling back to PATH",
					"profile_id", profileID, "override_path", override, "command_name", commandName)
			}
		}
	}
	if res.Path == "" {
		resolved, err := lookPath(commandName)
		if err != nil {
			if discovered, ok := d.agents()[runtimeType]; ok && discovered.Command == commandName && discovered.Path != "" {
				res.Path = discovered.Path
				d.logger.Info("custom runtime profile: using discovered provider command path",
					"profile_id", profileID, "runtime_type", runtimeType, "command_path", res.Path)
			} else {
				if failureReason != "" {
					failureReason += "; "
				}
				failureReason += "command not found on PATH or provider discovery: " + commandName
				res.FailureStage = runtimeProfileVerifyStageCommandNotFound
				res.Reason = failureReason
				return res
			}
		} else {
			res.Path = resolved
		}
	}
	// The probe carries the profile's fixed_args so a wrapper reports the
	// version of the CLI it execs rather than its own: `ccms start q36
	// --version` is Claude Code's version, `ccms --version` is the wrapper's,
	// and only the former means anything to the min-version gate (GH #7046).
	res.Version, res.VersionErr = detectAgentVersion(ctx, agent.NewCommand(res.Path,
		agent.FilterLaunchPrefix(runtimeType, fixedArgs, d.logger)).ForVersionProbe(runtimeType))
	if res.VersionErr != nil {
		d.logger.Debug("custom runtime profile: version probe failed",
			"profile_id", profileID, "path", res.Path, "error", res.VersionErr)
		res.Version = ""
	}
	return res
}

// verifyRuntimeProfileCommand maps a resolution attempt onto a terminal verdict.
// stage is empty when the command passed.
func (d *Daemon) verifyRuntimeProfileCommand(ctx context.Context, pending PendingRuntimeProfileVerification) (stage, reason, detail, version string) {
	res := d.resolveProfileCommand(ctx, pending.ProfileID, pending.CommandName, pending.RuntimeType, pending.FixedArgs)
	if res.FailureStage != "" {
		return res.FailureStage, res.Reason, "", ""
	}
	version = res.Version
	if res.VersionErr != nil {
		detail = res.VersionErr.Error()
		if ctx.Err() != nil {
			return runtimeProfileVerifyStageTimeout, "the command did not respond in time", detail, version
		}
		return runtimeProfileVerifyStageNotExecutable, "the command could not be started", detail, version
	}
	if version != "" {
		if err := checkAgentMinVersion(pending.RuntimeType, version); err != nil {
			return runtimeProfileVerifyStageVersionTooLow, "the detected version is below the minimum Multica requires", err.Error(), version
		}
	}
	// DSH profiles need their own protocol probe: resolving the binary and
	// reading a version does not prove the Multica profile it launches works.
	if pending.RuntimeType == "dsh" {
		result := probeDshMulticaProfile(ctx, res.Path)
		switch result.verdict {
		case dshProbeOK:
			// Passed.
		case dshProbeIncompatible:
			return runtimeProfileVerifyStageProtocolHandshakeFailed, "the DSH profile answered with an incompatible protocol", result.detail, version
		case dshProbeUnavailable:
			if ctx.Err() != nil {
				return runtimeProfileVerifyStageTimeout, "the profile probe did not respond in time", result.detail, version
			}
			return runtimeProfileVerifyStageNotExecutable, "the DSH profile could not be probed", result.detail, version
		default:
			return runtimeProfileVerifyStageNotExecutable, "the DSH profile is not ready", result.detail, version
		}
	}
	return "", "", "", version
}

// handleRuntimeProfileVerification runs one queued probe and reports the
// outcome. It is dispatched from handleHeartbeatActions in its own goroutine.
func (d *Daemon) handleRuntimeProfileVerification(ctx context.Context, rt Runtime, pending PendingRuntimeProfileVerification) {
	probeCtx, cancel := context.WithTimeout(ctx, runtimeProfileVerifyBudget)
	defer cancel()

	stage, reason, detail, version := d.verifyRuntimeProfileCommand(probeCtx, pending)
	status := "passed"
	if stage != "" {
		status = "failed"
	}
	payload := map[string]any{
		"status":  status,
		"stage":   stage,
		"reason":  reason,
		"detail":  detail,
		"version": version,
	}
	d.reportRuntimeResultWithRetry(ctx, "runtime_profile_verify", rt.ID, pending.ID, func(ctx context.Context) error {
		return d.client.ReportRuntimeProfileVerification(ctx, pending.WorkspaceID, pending.ID, payload)
	})
}
