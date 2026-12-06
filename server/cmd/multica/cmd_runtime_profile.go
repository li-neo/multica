package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// `multica runtime profile ...` — custom runtime profiles (MUL-3284)
//
// A runtime profile lets a workspace declare a custom agent runtime built on
// top of a supported protocol family (the routing backend) but launched via a
// site-specific command_name (e.g. a wrapper that injects credentials). The
// profile lives server-side and is bound to one machine in the workspace;
// only that machine's daemon resolves command_name at registration time.
//
// `set-path` / `unset-path` are the per-machine escape hatch: they record a
// profile_id -> absolute executable path mapping in this machine's local CLI
// config so the daemon can launch a profile whose command isn't on PATH (or
// pick a specific install among several). That mapping never leaves the
// machine — it is not sent to the server.

var runtimeProfileCmd = &cobra.Command{
	Use:   "profile",
	Short: "Manage custom runtime profiles",
}

var runtimeProfileListCmd = &cobra.Command{
	Use:   "list",
	Short: "List custom runtime profiles in the workspace",
	RunE:  runRuntimeProfileList,
}

var runtimeProfileCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a custom runtime profile",
	RunE:  runRuntimeProfileCreate,
}

var runtimeProfileUpdateCmd = &cobra.Command{
	Use:   "update <profile-id>",
	Short: "Update a custom runtime profile (protocol family is immutable)",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileUpdate,
}

var runtimeProfileDeleteCmd = &cobra.Command{
	Use:   "delete <profile-id>",
	Short: "Delete a custom runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileDelete,
}

var runtimeProfileSetPathCmd = &cobra.Command{
	Use:   "set-path <profile-id>",
	Short: "Pin a per-machine executable path for a runtime profile (local only)",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileSetPath,
}

var runtimeProfileUnsetPathCmd = &cobra.Command{
	Use:   "unset-path <profile-id>",
	Short: "Remove a per-machine executable path override for a runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileUnsetPath,
}

func init() {
	runtimeCmd.AddCommand(runtimeProfileCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileListCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileCreateCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileUpdateCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileDeleteCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileSetPathCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileUnsetPathCmd)

	// list
	runtimeProfileListCmd.Flags().String("output", "table", "Output format: table or json")

	// create
	runtimeProfileCreateCmd.Flags().String("daemon-id", "", "Machine for this profile (defaults to this machine)")
	runtimeProfileCreateCmd.Flags().String("runtime-type", "", "Base runtime compatibility target (e.g. pi or omp)")
	runtimeProfileCreateCmd.Flags().String("protocol-family", "", "Legacy base protocol family (use --runtime-type for Oh-My-Pi)")
	runtimeProfileCreateCmd.Flags().String("command-name", "", "Executable the daemon resolves on PATH (required)")
	runtimeProfileCreateCmd.Flags().String("display-name", "", "Human-readable profile name (required)")
	runtimeProfileCreateCmd.Flags().String("description", "", "Optional description")
	runtimeProfileCreateCmd.Flags().String("output", "json", "Output format: table or json")

	// update
	runtimeProfileUpdateCmd.Flags().String("daemon-id", "", "Bind a legacy profile to this registered local machine")
	runtimeProfileUpdateCmd.Flags().String("display-name", "", "New display name")
	runtimeProfileUpdateCmd.Flags().String("command-name", "", "New command name")
	runtimeProfileUpdateCmd.Flags().String("description", "", "New description")
	// NOTE: --fixed-arg remains out of the CLI create/update surface for now:
	// the product path parses command + args in the UI and stores them as
	// command_name + fixed_args. Keep this CLI shape narrow until we add an
	// argv-aware command-line parser here too.
	runtimeProfileUpdateCmd.Flags().Bool("enabled", true, "Enable or disable the profile")
	runtimeProfileUpdateCmd.Flags().String("output", "json", "Output format: table or json")

	// set-path
	runtimeProfileSetPathCmd.Flags().String("path", "", "Absolute path to the executable on this machine (required)")
}

// runtimeProfilesPath builds the workspace-scoped collection path.
func runtimeProfilesPath(workspaceID string) string {
	return fmt.Sprintf("/api/workspaces/%s/runtime-profiles", workspaceID)
}

// validateProtocolFamily checks a protocol family against the canonical agent
// whitelist client-side so an obvious typo fails fast with a helpful list
// instead of an opaque server 400.
func validateProtocolFamily(family string) error {
	if !agent.IsSupportedType(family) {
		return fmt.Errorf("invalid --protocol-family %q: must be one of %s",
			family, strings.Join(agent.SupportedTypes, ", "))
	}
	return nil
}

// NOTE: a --visibility flag is intentionally NOT exposed in v1. The server
// forces every profile to 'workspace' because the read paths do not yet
// enforce 'private' (exposing it would leak "private" profiles). Re-add once
// creator-visibility filtering exists. Follow-up: MUL-3308.

func runRuntimeProfileList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp struct {
		RuntimeProfiles []map[string]any `json:"runtime_profiles"`
	}
	if err := client.GetJSON(ctx, runtimeProfilesPath(workspaceID), &resp); err != nil {
		return fmt.Errorf("list runtime profiles: %w", err)
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, resp.RuntimeProfiles)
	}
	printRuntimeProfileTable(resp.RuntimeProfiles)
	return nil
}

func runRuntimeProfileCreate(cmd *cobra.Command, _ []string) error {
	family, _ := cmd.Flags().GetString("protocol-family")
	commandName, _ := cmd.Flags().GetString("command-name")
	displayName, _ := cmd.Flags().GetString("display-name")
	description, _ := cmd.Flags().GetString("description")

	runtimeType, _ := cmd.Flags().GetString("runtime-type")
	runtimeType = strings.TrimSpace(runtimeType)
	if runtimeType == "" && strings.TrimSpace(family) == "" {
		return fmt.Errorf("--runtime-type or --protocol-family is required")
	}
	if runtimeType != "" {
		resolved, ok := agent.RuntimeProtocolFamily(runtimeType)
		if !ok {
			return fmt.Errorf("unsupported --runtime-type %q", runtimeType)
		}
		if family != "" && family != resolved {
			return fmt.Errorf("--protocol-family does not match --runtime-type")
		}
		family = resolved
	}
	if strings.TrimSpace(commandName) == "" {
		return fmt.Errorf("--command-name is required")
	}
	if strings.TrimSpace(displayName) == "" {
		return fmt.Errorf("--display-name is required")
	}
	if err := validateProtocolFamily(family); err != nil {
		return err
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	body := map[string]any{
		"display_name":    displayName,
		"protocol_family": family,
		"command_name":    commandName,
	}
	daemonID, _ := cmd.Flags().GetString("daemon-id")
	if daemonID = strings.TrimSpace(daemonID); daemonID == "" {
		daemonID = strings.TrimSpace(os.Getenv("MULTICA_DAEMON_ID"))
	}
	if daemonID == "" {
		daemonID, err = daemon.EnsureDaemonID(resolveProfile(cmd))
		if err != nil {
			return fmt.Errorf("resolve local machine: %w", err)
		}
	}
	body["daemon_id"] = daemonID
	if runtimeType != "" {
		body["runtime_type"] = runtimeType
		delete(body, "protocol_family")
	}
	if description != "" {
		body["description"] = description
	}

	ctx, cancel := context.WithTimeout(context.Background(), cli.AtLeastAPITimeout(60*time.Second))
	defer cancel()

	verifyRuntimeType := runtimeType
	if verifyRuntimeType == "" {
		verifyRuntimeType = family
	}
	verificationID, unsupported, err := verifyRuntimeProfile(ctx, client, workspaceID, runtimeProfileVerificationRequest{
		DaemonID:    daemonID,
		RuntimeType: verifyRuntimeType,
		CommandName: commandName,
	})
	if err != nil {
		return err
	}
	if unsupported {
		fmt.Fprintln(os.Stderr, "Warning: this server or the machine's daemon cannot verify the command before creating the runtime. The runtime will still be registered in the background; a failed registration shows in the runtime list.")
	} else if verificationID != "" {
		body["verification_id"] = verificationID
	}

	var profile map[string]any
	if err := client.PostJSON(ctx, runtimeProfilesPath(workspaceID), body, &profile); err != nil {
		return fmt.Errorf("create runtime profile: %w", err)
	}
	return outputRuntimeProfile(cmd, profile)
}

func runRuntimeProfileUpdate(cmd *cobra.Command, args []string) error {
	profileID := args[0]

	body := map[string]any{}
	if cmd.Flags().Changed("daemon-id") {
		v, _ := cmd.Flags().GetString("daemon-id")
		body["daemon_id"] = v
	}
	if cmd.Flags().Changed("display-name") {
		v, _ := cmd.Flags().GetString("display-name")
		body["display_name"] = v
	}
	if cmd.Flags().Changed("command-name") {
		v, _ := cmd.Flags().GetString("command-name")
		body["command_name"] = v
	}
	if cmd.Flags().Changed("description") {
		v, _ := cmd.Flags().GetString("description")
		body["description"] = v
	}
	if cmd.Flags().Changed("enabled") {
		v, _ := cmd.Flags().GetBool("enabled")
		body["enabled"] = v
	}

	if len(body) == 0 {
		return fmt.Errorf("no fields to update: pass at least one of --display-name, --command-name, --description, --enabled")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	path := runtimeProfilesPath(workspaceID) + "/" + profileID
	ctx, cancel := context.WithTimeout(context.Background(), cli.AtLeastAPITimeout(60*time.Second))
	defer cancel()

	// The verification gate only applies when the command tuple actually
	// changes; a display-name / description / enabled edit saves directly.
	// Read the current row to compare, and to carry its fixed_args into the
	// probe (the server compares them byte for byte).
	var current map[string]any
	if err := client.GetJSON(ctx, path, &current); err != nil {
		return fmt.Errorf("load runtime profile: %w", err)
	}
	oldDaemon := strVal(current, "daemon_id")
	newDaemon := oldDaemon
	if v, ok := body["daemon_id"]; ok {
		newDaemon = fmt.Sprintf("%v", v)
	}
	oldCommand := strVal(current, "command_name")
	newCommand := oldCommand
	if v, ok := body["command_name"]; ok {
		newCommand = fmt.Sprintf("%v", v)
	}
	if newDaemon != oldDaemon || newCommand != oldCommand {
		runtimeType := strVal(current, "runtime_type")
		if runtimeType == "" {
			runtimeType = strVal(current, "protocol_family")
		}
		verificationID, unsupported, err := verifyRuntimeProfile(ctx, client, workspaceID, runtimeProfileVerificationRequest{
			DaemonID:    newDaemon,
			ProfileID:   profileID,
			RuntimeType: runtimeType,
			CommandName: newCommand,
			FixedArgs:   stringSliceVal(current, "fixed_args"),
		})
		if err != nil {
			return err
		}
		if unsupported {
			fmt.Fprintln(os.Stderr, "Warning: this server or the machine's daemon cannot verify the command before saving. The change will still be registered in the background; a failed registration shows in the runtime list.")
		} else if verificationID != "" {
			body["verification_id"] = verificationID
		}
	}

	var profile map[string]any
	if err := client.PatchJSON(ctx, path, body, &profile); err != nil {
		return fmt.Errorf("update runtime profile: %w", err)
	}
	return outputRuntimeProfile(cmd, profile)
}

// runtimeProfileVerificationRequest mirrors the server's pre-create probe
// body. fixed_args matter for the gate: the server compares the recorded
// tuple against the profile row byte for byte.
type runtimeProfileVerificationRequest struct {
	DaemonID    string   `json:"daemon_id,omitempty"`
	ProfileID   string   `json:"profile_id,omitempty"`
	RuntimeType string   `json:"runtime_type"`
	CommandName string   `json:"command_name"`
	FixedArgs   []string `json:"fixed_args,omitempty"`
}

type runtimeProfileVerificationState struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Stage       string `json:"stage"`
	Reason      string `json:"reason"`
	Detail      string `json:"detail"`
	Version     string `json:"version"`
	MachineName string `json:"machine_name"`
	DaemonID    string `json:"daemon_id"`
}

func runtimeProfileVerificationsPath(workspaceID string) string {
	return fmt.Sprintf("/api/workspaces/%s/runtime-profile-verifications", workspaceID)
}

// verifyRuntimeProfile starts a probe and polls until it reaches a terminal
// state. It returns unsupported=true for an old daemon so the caller can
// print the degradation warning and continue without a verification id.
func verifyRuntimeProfile(ctx context.Context, client *cli.APIClient, workspaceID string, req runtimeProfileVerificationRequest) (verificationID string, unsupported bool, err error) {
	var created struct {
		Verification runtimeProfileVerificationState `json:"verification"`
	}
	if err := client.PostJSON(ctx, runtimeProfileVerificationsPath(workspaceID), req, &created); err != nil {
		if runtimeProfileErrorCode(err) == "daemon_verification_unsupported" {
			return "", true, nil
		}
		// A server that predates the endpoint has no gate either. Keep the
		// legacy write path working instead of failing a create/update that
		// would have succeeded before this capability existed.
		var httpErr *cli.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return "", true, nil
		}
		return "", false, fmt.Errorf("verify runtime profile command: %w", err)
	}
	state := created.Verification
	deadline := time.Now().Add(35 * time.Second)
	for {
		switch state.Status {
		case "passed":
			return state.ID, false, nil
		case "failed":
			stage := state.Stage
			if stage == "" {
				stage = "unknown"
			}
			reason := strings.TrimSpace(state.Reason)
			if reason == "" {
				reason = "the command could not be verified"
			}
			where := strings.TrimSpace(state.MachineName)
			if where != "" {
				where = " on " + where
			}
			return "", false, fmt.Errorf("runtime profile command verification failed%s (%s): %s", where, stage, reason)
		}
		if time.Now().After(deadline) {
			return "", false, errors.New("timed out waiting for the runtime profile command verification")
		}
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-time.After(time.Second):
		}
		var polled struct {
			Verification runtimeProfileVerificationState `json:"verification"`
		}
		if err := client.GetJSON(ctx, runtimeProfileVerificationsPath(workspaceID)+"/"+state.ID, &polled); err != nil {
			return "", false, fmt.Errorf("poll runtime profile verification: %w", err)
		}
		state = polled.Verification
	}
}

// runtimeProfileErrorCode extracts the machine-readable `code` from an API
// error body, if the server sent one.
func runtimeProfileErrorCode(err error) string {
	var httpErr *cli.HTTPError
	if !errors.As(err, &httpErr) {
		return ""
	}
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(httpErr.Body), &body) != nil {
		return ""
	}
	return body.Code
}

func stringSliceVal(m map[string]any, key string) []string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func runRuntimeProfileDelete(cmd *cobra.Command, args []string) error {
	profileID := args[0]

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	path := runtimeProfilesPath(workspaceID) + "/" + profileID
	if err := client.DeleteJSON(ctx, path); err != nil {
		// 409 means the server refused — usually because active agents are
		// still bound to this profile, on machines it names. Surface that
		// sentence rather than the raw response body: it already reads as
		// guidance, and it is what tells the user the blockers may be sitting
		// on a machine other than the one they were cleaning up.
		if _, msg, isConflict := serverConflictMessage(err); isConflict {
			return errors.New(msg)
		}
		var httpErr *cli.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict {
			return fmt.Errorf("cannot delete runtime profile %s: profile still has active agents bound to it", profileID)
		}
		return fmt.Errorf("delete runtime profile: %w", err)
	}
	fmt.Printf("Deleted runtime profile %s\n", profileID)
	return nil
}

func runRuntimeProfileSetPath(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile set-path"); err != nil {
		return err
	}
	profileID := args[0]
	path, _ := cmd.Flags().GetString("path")
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("--path is required")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("--path must be an absolute path, got %q", path)
	}

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if cfg.ProfileCommandOverrides == nil {
		cfg.ProfileCommandOverrides = map[string]string{}
	}
	cfg.ProfileCommandOverrides[profileID] = path
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Pinned runtime profile %s to %s on this machine.\n", profileID, path)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}

func runRuntimeProfileUnsetPath(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile unset-path"); err != nil {
		return err
	}
	profileID := args[0]

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if _, ok := cfg.ProfileCommandOverrides[profileID]; !ok {
		fmt.Printf("No per-machine path override set for runtime profile %s.\n", profileID)
		return nil
	}
	delete(cfg.ProfileCommandOverrides, profileID)
	if len(cfg.ProfileCommandOverrides) == 0 {
		// Normalize back to nil so the key drops out of the saved JSON.
		cfg.ProfileCommandOverrides = nil
	}
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Removed per-machine path override for runtime profile %s.\n", profileID)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}

// outputRuntimeProfile renders a single profile honoring --output.
func outputRuntimeProfile(cmd *cobra.Command, profile map[string]any) error {
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, profile)
	}
	printRuntimeProfileTable([]map[string]any{profile})
	return nil
}

// printRuntimeProfileTable renders profiles as a stable, sorted table.
func printRuntimeProfileTable(profiles []map[string]any) {
	headers := []string{"ID", "DISPLAY_NAME", "PROTOCOL_FAMILY", "COMMAND_NAME", "ENABLED"}
	rows := make([][]string, 0, len(profiles))
	for _, p := range profiles {
		rows = append(rows, []string{
			strVal(p, "id"),
			strVal(p, "display_name"),
			strVal(p, "protocol_family"),
			strVal(p, "command_name"),
			strVal(p, "enabled"),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i][1] < rows[j][1] })
	cli.PrintTable(os.Stdout, headers, rows)
}
