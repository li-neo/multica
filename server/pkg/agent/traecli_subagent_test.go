package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"log/slog"
)

// fakeTraecliSubagentScript impersonates `traecli acp serve` for the background
// subagent scenarios. Frames mirror the traecli 0.221.0 capture in NEOL-37: a
// spawn tool call whose content says `Background: true` and whose rawInput
// carries receiverThreadIds, the main turn replying end_turn, then the child's
// `subagent:<child>:exec:` and `subagent:<child>:lifecycle:` events on the same
// stream, followed optionally by the main agent's wake-up turn.
func fakeTraecliSubagentScript() string {
	return `#!/bin/sh
emit_subagent_child() {
  printf '%s\n' "$TRAE_SUBAGENT_EXEC_START"
  if [ -n "$TRAE_SUBAGENT_PENDING" ]; then
    sleep 10
    exit 0
  fi
  printf '%s\n' "$TRAE_SUBAGENT_EXEC_DONE"
  [ -z "$TRAE_SUBAGENT_MARKER" ] || : > "$TRAE_SUBAGENT_MARKER"
  printf '%s\n' "$TRAE_SUBAGENT_LIFECYCLE"
  if [ -n "$TRAE_SUBAGENT_WAKEUP" ]; then
    sleep 0.1
    printf '%s\n' "$TRAE_SUBAGENT_WAKEUP_THOUGHT"
    printf '%s\n' "$TRAE_SUBAGENT_WAKEUP_TEXT"
  fi
}
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":true,"sse":true}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses_main","models":{"availableModels":[]}}}\n' "$id"
      ;;
    *'"method":"session/load"'*)
      [ -z "$TRAE_SUBAGENT_HISTORY" ] || printf '%s\n' "$TRAE_SUBAGENT_HISTORY"
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' "$TRAE_SUBAGENT_THOUGHT"
      if [ -n "$TRAE_SUBAGENT_SYNC_SPAWN" ]; then
        printf '%s\n' "$TRAE_SUBAGENT_SYNC_SPAWN"
      elif [ -z "$TRAE_SUBAGENT_UNREGISTERED" ]; then
        printf '%s\n' "$TRAE_SUBAGENT_SPAWN"
      fi
      printf '%s\n' "$TRAE_SUBAGENT_ANSWER"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      # The late-events gate waits for a request this fixture never sends, so
      # the child can only appear if the client asks for it. Waiting on stdin
      # replaces a named pipe: it is portable and the client's close is EOF.
      if [ -n "$TRAE_SUBAGENT_WAIT_FOR_RELEASE" ]; then
        continue
      fi
      sleep "${TRAE_SUBAGENT_DELAY:-0}"
      emit_subagent_child
      exit 0
      ;;
    *'"method":"test/subagent_release"'*)
      emit_subagent_child
      exit 0
      ;;
  esac
done
`
}

// traecliSubagentUpdateFrame wraps one session/update body in the frame shape
// traecli emits for the main session.
func traecliSubagentUpdateFrame(body string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_main","update":` + body + `}}`
}

// traecliSubagentFrames renders the captured frame shapes as single lines.
func traecliSubagentFrames() map[string]string {
	update := traecliSubagentUpdateFrame
	return map[string]string{
		"TRAE_SUBAGENT_THOUGHT":        update(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"let me delegate this"}}`),
		"TRAE_SUBAGENT_SPAWN":          update(`{"sessionUpdate":"tool_call","toolCallId":"call_spawn","title":"Spawn background sleeper","kind":"think","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"Action: spawn_agent\n\nThread: child-1\n\nBackground: true\n\nPrompt:\nsleep 75"}}],"rawInput":{"senderThreadId":"ses_main","receiverThreadIds":["child-1"],"runInBackground":true},"_meta":{"traex":{"type":"subagent_control","action":"spawn_agent","childThreadId":"child-1"}}}`),
		"TRAE_SUBAGENT_ANSWER":         update(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"main answer"}}`),
		"TRAE_SUBAGENT_EXEC_START":     update(`{"sessionUpdate":"tool_call","toolCallId":"subagent:child-1:exec:call_exec","title":"sleep 75","kind":"execute","status":"in_progress","rawInput":{"command":"sleep 75"},"_meta":{"traex":{"type":"subagent_child","childThreadId":"child-1"}}}`),
		"TRAE_SUBAGENT_EXEC_DONE":      update(`{"sessionUpdate":"tool_call_update","toolCallId":"subagent:child-1:exec:call_exec","status":"completed","rawOutput":{"status":"completed","exit_code":0},"_meta":{"traex":{"type":"subagent_child","childThreadId":"child-1"}}}`),
		"TRAE_SUBAGENT_LIFECYCLE":      update(`{"sessionUpdate":"tool_call","toolCallId":"subagent:child-1:lifecycle:turn-1","title":"Background subagent","kind":"think","status":"completed","rawOutput":{"type":"subagent_completion","status":"completed","turnId":"turn-1"},"_meta":{"traex":{"type":"subagent_child","childThreadId":"child-1"}}}`),
		"TRAE_SUBAGENT_WAKEUP_THOUGHT": update(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"the background agent finished"}}`),
		"TRAE_SUBAGENT_WAKEUP_TEXT":    update(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"wakeup tail"}}`),
	}
}

// traecliMetaSpawnFrame is a background spawn whose input carries no
// receiverThreadIds: the child is named only in _meta.traex.childThreadId.
func traecliMetaSpawnFrame() string {
	return traecliSubagentUpdateFrame(`{"sessionUpdate":"tool_call","toolCallId":"call_meta_spawn","title":"Spawn worker","kind":"think","status":"in_progress","rawInput":{"runInBackground":true},"_meta":{"traex":{"type":"subagent_control","childThreadId":"child-1"}}}`)
}

// traecliForegroundMetaSpawnFrame is a synchronous spawn control call: it
// carries _meta.traex.childThreadId but is neither rendered as
// `Background: true` nor flagged runInBackground, so it must not register.
func traecliForegroundMetaSpawnFrame() string {
	return traecliSubagentUpdateFrame(`{"sessionUpdate":"tool_call","toolCallId":"call_fg_spawn","title":"Spawn sync helper","kind":"think","status":"in_progress","rawInput":{"runInBackground":false},"_meta":{"traex":{"type":"subagent_control","childThreadId":"child-1"}}}`)
}

// traecliFailedLifecycleFrame is a background child that finished by failing.
func traecliFailedLifecycleFrame() string {
	return traecliSubagentUpdateFrame(`{"sessionUpdate":"tool_call","toolCallId":"subagent:child-1:lifecycle:turn-1","title":"Background subagent","kind":"think","status":"failed","rawOutput":{"type":"subagent_completion","status":"failed","turnId":"turn-1"},"_meta":{"traex":{"type":"subagent_child","childThreadId":"child-1"}}}`)
}

func traecliSyncSpawnFrame() string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_main","update":{"sessionUpdate":"tool_call","toolCallId":"call_sync","title":"Spawn sync helper","kind":"think","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"Action: spawn_agent\n\nThread: child-1"}}],"rawInput":{"senderThreadId":"ses_main","receiverThreadIds":["child-1"],"runInBackground":false}}}}`
}

func runTraecliSubagentSession(t *testing.T, extraEnv map[string]string, opts ExecOptions, ctx context.Context) (*Session, []Message, Result) {
	t.Helper()
	dir := t.TempDir()
	fakePath := filepath.Join(dir, "traecli")
	writeTestExecutable(t, fakePath, []byte(fakeTraecliSubagentScript()))
	env := traecliSubagentFrames()
	for k, v := range extraEnv {
		env[k] = v
	}
	backend, err := New("traecli", Config{ExecutablePath: fakePath, Logger: slog.Default(), Env: env})
	if err != nil {
		t.Fatalf("new traecli backend: %v", err)
	}
	session, err := backend.Execute(ctx, "task", opts)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var messages []Message
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range session.Messages {
			messages = append(messages, msg)
		}
	}()
	result := <-session.Result
	<-done
	return session, messages, result
}

// TestTraecliFollowsBackgroundSubagentToCompletion replays the captured frame
// order: spawn → main end_turn → child exec → child lifecycle completion. The
// child finishes well after the old 250ms quiet / 2s hard reader-drain window,
// so running to completion is only possible when the turn follows the child.
func TestTraecliFollowsBackgroundSubagentToCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_DELAY":  "1.5",
		"TRAE_SUBAGENT_MARKER": marker,
	}, ExecOptions{Timeout: 12 * time.Second}, ctx)

	if result.Status != "completed" {
		t.Fatalf("status = %q, error = %q", result.Status, result.Error)
	}
	if result.Output != "main answer" {
		t.Fatalf("output = %q, want the main turn's answer", result.Output)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("traecli was closed before the background child completed (marker missing): %v", err)
	}
	var sawExecUse, sawExecResult, sawCompletion, sawCompletionOutput bool
	for _, msg := range messages {
		switch {
		case msg.Type == MessageToolUse && msg.CallID == "subagent:child-1:exec:call_exec":
			sawExecUse = true
		case msg.Type == MessageToolResult && msg.CallID == "subagent:child-1:exec:call_exec":
			sawExecResult = true
		case msg.Type == MessageToolResult && msg.CallID == "subagent:child-1:lifecycle:turn-1":
			sawCompletion = msg.Status == "completed"
			sawCompletionOutput = strings.Contains(msg.Output, "subagent_completion")
		}
	}
	if !sawExecUse || !sawExecResult {
		t.Errorf("child exec events missing from the task stream: use=%t result=%t", sawExecUse, sawExecResult)
	}
	if !sawCompletion || !sawCompletionOutput {
		t.Errorf("child completion missing from the task stream: completion=%t output=%t", sawCompletion, sawCompletionOutput)
	}
}

// TestTraecliBackgroundSubagentOutputStaysMainTurnAnswer pins FR-4/AC-7: the
// completion wakes the main agent for an extra turn. That turn's text must not
// replace the main reply in Result.Output and must not enter the transcript,
// while the child's exec and lifecycle events stay visible.
func TestTraecliBackgroundSubagentOutputStaysMainTurnAnswer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_WAKEUP": "1",
	}, ExecOptions{Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" {
		t.Fatalf("status = %q, error = %q", result.Status, result.Error)
	}
	if result.Output != "main answer" {
		t.Fatalf("output = %q, want only the main turn's answer", result.Output)
	}
	if strings.Contains(result.Output, "wakeup tail") {
		t.Fatalf("wake-up turn text leaked into Result.Output: %q", result.Output)
	}
	var sawWakeupText, sawExec, sawCompletion bool
	for _, msg := range messages {
		if msg.Type == MessageText && strings.Contains(msg.Content, "wakeup tail") {
			sawWakeupText = true
		}
		if msg.Type == MessageToolUse && msg.CallID == "subagent:child-1:exec:call_exec" {
			sawExec = true
		}
		if msg.Type == MessageToolResult && msg.CallID == "subagent:child-1:lifecycle:turn-1" {
			sawCompletion = true
		}
	}
	if sawWakeupText {
		t.Error("wake-up turn text must not enter the task transcript")
	}
	if !sawExec || !sawCompletion {
		t.Errorf("child exec and lifecycle events must stay visible: exec=%t completion=%t", sawExec, sawCompletion)
	}
}

// TestTraecliBackgroundSubagentTimeoutNamesPendingChild pins AC-4: hitting
// opts.Timeout while a child is still running ends the turn as timeout and
// names the unfinished child.
func TestTraecliBackgroundSubagentTimeoutNamesPendingChild(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	_, _, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_PENDING": "1",
	}, ExecOptions{Timeout: 1500 * time.Millisecond}, ctx)

	if result.Status != "timeout" {
		t.Fatalf("status = %q, want timeout (error = %q)", result.Status, result.Error)
	}
	if !strings.Contains(result.Error, "child-1") {
		t.Fatalf("error must name the unfinished child, got %q", result.Error)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("timeout was not bounded by opts.Timeout: %s", elapsed)
	}
}

// TestTraecliBackgroundSubagentCancellation pins AC-4's abort path: a caller
// cancellation while the child runs ends the turn as aborted.
func TestTraecliBackgroundSubagentCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fakePath := filepath.Join(dir, "traecli")
	writeTestExecutable(t, fakePath, []byte(fakeTraecliSubagentScript()))
	env := traecliSubagentFrames()
	env["TRAE_SUBAGENT_PENDING"] = "1"

	backend, err := New("traecli", Config{ExecutablePath: fakePath, Logger: slog.Default(), Env: env})
	if err != nil {
		t.Fatalf("new traecli backend: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, err := backend.Execute(ctx, "task", ExecOptions{Timeout: 15 * time.Second})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	sawExec := make(chan struct{}, 1)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for msg := range session.Messages {
			if msg.Type == MessageToolUse && strings.HasPrefix(msg.CallID, "subagent:child-1:exec:") {
				select {
				case sawExec <- struct{}{}:
				default:
				}
			}
		}
	}()
	select {
	case <-sawExec:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("the child exec event never reached the message stream")
	}
	result := <-session.Result
	<-drained

	if result.Status != "aborted" {
		t.Fatalf("status = %q, want aborted (error = %q)", result.Status, result.Error)
	}
	if !strings.Contains(result.Error, "child-1") {
		t.Fatalf("error must name the unfinished child, got %q", result.Error)
	}
}

// TestTraecliSynchronousSubagentDoesNotExtendTheTurn pins AC-5: only a
// `Background: true` spawn registers a child. A synchronous delegation and its
// `subagent:` events leave the existing drain behavior untouched: the run ends
// on the ordinary post-prompt quiescence path, and the child never surfaces.
func TestTraecliSynchronousSubagentDoesNotExtendTheTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_SYNC_SPAWN":       traecliSyncSpawnFrame(),
		"TRAE_SUBAGENT_WAIT_FOR_RELEASE": "1",
		"TRAE_SUBAGENT_MARKER":           marker,
	}, ExecOptions{Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("an unregistered (synchronous) subagent extended the turn")
	}
	for _, msg := range messages {
		if strings.HasPrefix(msg.CallID, "subagent:child-1:") {
			t.Fatalf("unregistered child events must not be surfaced as tracked work: %+v", msg)
		}
	}
}

// TestTraecliReplayedSubagentHistoryDoesNotExtendTheTurn pins the history-replay
// half of AC-5: background frames flushed during session/load happen before the
// live turn and must not register a child.
func TestTraecliReplayedSubagentHistoryDoesNotExtendTheTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	frames := traecliSubagentFrames()
	// Replay the spawn and the exec start, but not the completion: a tracker
	// that registered during the load would wait for the delayed lifecycle.
	history := frames["TRAE_SUBAGENT_SPAWN"] + "\n" + frames["TRAE_SUBAGENT_EXEC_START"]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, _, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_HISTORY":          history,
		"TRAE_SUBAGENT_UNREGISTERED":     "1",
		"TRAE_SUBAGENT_WAIT_FOR_RELEASE": "1",
		"TRAE_SUBAGENT_MARKER":           marker,
	}, ExecOptions{ResumeSessionID: "ses_main", Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("replayed background history extended the live turn")
	}
}

// TestTraecliSubagentTrackerClassifiesFrames pins the stream classifier on the
// captured frame shapes, independent of process plumbing.
func TestTraecliSubagentTrackerClassifiesFrames(t *testing.T) {
	t.Parallel()
	frames := traecliSubagentFrames()
	decode := func(line string) map[string]json.RawMessage {
		t.Helper()
		var frame map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		return frame
	}
	withUpdate := func(body string) map[string]json.RawMessage {
		return decode(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_main","update":` + body + `}}`)
	}

	t.Run("spawn registers receiver threads", func(t *testing.T) {
		var tracker traecliSubagentTracker
		obs := tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		if obs.suppressDeliverable || obs.completion != nil {
			t.Fatalf("spawn observation = %+v, want no suppression or completion", obs)
		}
		if !tracker.everRegistered() || !tracker.hasPending() {
			t.Fatalf("spawn must register a running child (registered=%t pending=%v)", tracker.everRegistered(), tracker.pendingIDs())
		}
		if got := tracker.pendingIDs(); len(got) != 1 || got[0] != "child-1" {
			t.Fatalf("pending = %v, want [child-1]", got)
		}
	})

	t.Run("synchronous spawn registers nothing", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(traecliSyncSpawnFrame()))
		if tracker.everRegistered() || tracker.hasPending() {
			t.Fatalf("a synchronous delegation must not register a child")
		}
	})

	t.Run("unregistered child events stay inert", func(t *testing.T) {
		var tracker traecliSubagentTracker
		for _, key := range []string{"TRAE_SUBAGENT_EXEC_START", "TRAE_SUBAGENT_EXEC_DONE", "TRAE_SUBAGENT_LIFECYCLE"} {
			obs := tracker.observeFrame("ses_main", decode(frames[key]))
			if obs.suppressDeliverable || obs.completion != nil {
				t.Fatalf("%s for an unregistered child = %+v, want inert", key, obs)
			}
		}
	})

	t.Run("lifecycle completes a registered child", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		if obs := tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_EXEC_START"])); !obs.suppressDeliverable || obs.completion != nil {
			t.Fatalf("exec observation = %+v, want suppression without completion", obs)
		}
		obs := tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_LIFECYCLE"]))
		if obs.completion == nil {
			t.Fatalf("lifecycle must report a completion, got %+v", obs)
		}
		if obs.completion.childID != "child-1" || obs.completion.status != "completed" {
			t.Fatalf("completion = %+v, want child-1/completed", obs.completion)
		}
		if tracker.hasPending() {
			t.Fatalf("child still pending after completion: %v", tracker.pendingIDs())
		}
	})

	t.Run("frames for another session are ignored", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("another", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		if tracker.everRegistered() {
			t.Fatal("a frame for another session must not register a child")
		}
	})

	t.Run("nested spawn registers a second child", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		nested := withUpdate(`{"sessionUpdate":"tool_call","toolCallId":"subagent:child-1:exec:call_nested-spawn","title":"Spawn","kind":"think","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"Background: true\n\nThread: child-2"}}],"rawInput":{"receiverThreadIds":["child-2"],"runInBackground":true}}`)
		tracker.observeFrame("ses_main", nested)
		if got := tracker.pendingIDs(); len(got) != 2 {
			t.Fatalf("pending = %v, want both child-1 and child-2", got)
		}
	})

	t.Run("settles only after the prompt returns", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_LIFECYCLE"]))
		if tracker.settled() {
			t.Fatal("must not settle before session/prompt returns")
		}
		tracker.markPromptReturned()
		if !tracker.settled() {
			t.Fatal("must settle once the prompt returned and every child completed")
		}
	})

	t.Run("child text carries the child marker", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		child := withUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"child says hi"},"_meta":{"traex":{"type":"subagent_child","childThreadId":"child-1"}}}`)
		if obs := tracker.observeFrame("ses_main", child); !obs.suppressDeliverable {
			t.Fatal("a background child's text must not feed the deliverable")
		}
		main := withUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"main says hi"}}`)
		if obs := tracker.observeFrame("ses_main", main); obs.suppressDeliverable {
			t.Fatal("main-thread text must keep feeding the deliverable")
		}
	})

	t.Run("meta supplements a background spawn without receiver ids", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(traecliMetaSpawnFrame()))
		if got := tracker.pendingIDs(); len(got) != 1 || got[0] != "child-1" {
			t.Fatalf("pending = %v, want [child-1] from the background spawn's meta", got)
		}
	})

	t.Run("a foreground spawn's meta does not register", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(traecliForegroundMetaSpawnFrame()))
		if tracker.everRegistered() || tracker.hasPending() {
			t.Fatalf("a foreground spawn registered from meta alone: pending=%v", tracker.pendingIDs())
		}
	})

	t.Run("a child frame's own meta does not register it", func(t *testing.T) {
		var tracker traecliSubagentTracker
		// The captured exec frame names its own thread in _meta; that must not
		// turn an unregistered (synchronous) child into a tracked one.
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_EXEC_START"]))
		if tracker.everRegistered() || tracker.hasPending() {
			t.Fatalf("a child frame registered itself: pending=%v", tracker.pendingIDs())
		}
	})

	t.Run("failed lifecycle completes a registered child", func(t *testing.T) {
		var tracker traecliSubagentTracker
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		obs := tracker.observeFrame("ses_main", decode(traecliFailedLifecycleFrame()))
		if obs.completion == nil || obs.completion.status != "failed" {
			t.Fatalf("failed lifecycle observation = %+v, want a failed completion", obs)
		}
		if tracker.hasPending() {
			t.Fatalf("child still pending after a failed lifecycle: %v", tracker.pendingIDs())
		}
	})

	t.Run("activity reports unfinished children and their last transition", func(t *testing.T) {
		tracker := newTraecliSubagentTracker()
		if count, at := tracker.Activity(); count != 0 || at != time.Duration(-1<<63) {
			t.Fatalf("initial activity = (%d, %v), want (0, no reading)", count, at)
		}
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_SPAWN"]))
		count, at := tracker.Activity()
		if count != 1 || at <= 0 {
			t.Fatalf("activity after spawn = (%d, %v), want (1, an awakeclock reading)", count, at)
		}
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_EXEC_START"]))
		count, next := tracker.Activity()
		if count != 1 || next < at {
			t.Fatalf("activity after exec = (%d, %v), want count 1 and a non-decreasing reading", count, next)
		}
		tracker.observeFrame("ses_main", decode(frames["TRAE_SUBAGENT_LIFECYCLE"]))
		count, after := tracker.Activity()
		if count != 0 || after < next {
			t.Fatalf("activity after lifecycle = (%d, %v), want count 0 and a non-decreasing reading", count, after)
		}
	})
}

// TestTraecliMetaChildThreadIDSpawnRegisters covers the meta supplement: a
// background spawn (runInBackground=true) that names the child only in
// _meta.traex.childThreadId, with no receiverThreadIds, still extends the run
// to the child's lifecycle.
func TestTraecliMetaChildThreadIDSpawnRegisters(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_SPAWN":  traecliMetaSpawnFrame(),
		"TRAE_SUBAGENT_MARKER": marker,
	}, ExecOptions{Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a background spawn with only its meta child id did not keep the run open: %v", err)
	}
	var sawCompletion bool
	for _, msg := range messages {
		if msg.Type == MessageToolResult && msg.CallID == "subagent:child-1:lifecycle:turn-1" {
			sawCompletion = true
		}
	}
	if !sawCompletion {
		t.Fatal("child completion missing from the task stream")
	}
}

// TestTraecliFailedLifecycleCompletes covers a child that finished by failing:
// its lifecycle ends the wait like a completed one and is reported as failed.
func TestTraecliFailedLifecycleCompletes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_LIFECYCLE": traecliFailedLifecycleFrame(),
		"TRAE_SUBAGENT_MARKER":    marker,
	}, ExecOptions{Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a failed lifecycle did not end the wait: %v", err)
	}
	var completionStatus string
	for _, msg := range messages {
		if msg.Type == MessageToolResult && msg.CallID == "subagent:child-1:lifecycle:turn-1" {
			completionStatus = msg.Status
		}
	}
	if completionStatus != "failed" {
		t.Fatalf("completion status = %q, want failed", completionStatus)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("run waited %v for a child that reported failure", elapsed)
	}
}

// TestTraecliSubagentWaitFallbackIsBounded pins the timeout=0 fallback: with no
// task timeout, a child that never completes must not hang the run past
// traecliSubagentMaxWait. Not parallel: the limit is package-wide.
func TestTraecliSubagentWaitFallbackIsBounded(t *testing.T) {
	old := traecliSubagentMaxWait
	traecliSubagentMaxWait = 300 * time.Millisecond
	t.Cleanup(func() { traecliSubagentMaxWait = old })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	_, _, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_PENDING": "1",
	}, ExecOptions{}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("fallback changed the run outcome: status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("run waited %v for a stalled child with no task timeout", elapsed)
	}
}

// TestTraecliSessionReportsSubagentToolActivity pins Session.ToolActivity: an
// unfinished background child is reported as a tool in flight with a real
// awakeclock reading, so the daemon's idle watchdog budgets its silence.
func TestTraecliSessionReportsSubagentToolActivity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fakePath := filepath.Join(dir, "traecli")
	writeTestExecutable(t, fakePath, []byte(fakeTraecliSubagentScript()))
	env := traecliSubagentFrames()
	env["TRAE_SUBAGENT_PENDING"] = "1"

	backend, err := New("traecli", Config{ExecutablePath: fakePath, Logger: slog.Default(), Env: env})
	if err != nil {
		t.Fatalf("new traecli backend: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, err := backend.Execute(ctx, "task", ExecOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if session.ToolActivity == nil {
		t.Fatal("traecli must publish subagent tool activity")
	}
	go func() {
		for range session.Messages {
		}
	}()

	deadline := time.After(5 * time.Second)
	var count int32
	var at time.Duration
	for {
		count, at = session.ToolActivity()
		if count > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("ToolActivity never reported the unfinished child (last count=%d)", count)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if count != 1 {
		t.Fatalf("in-flight tool count = %d, want 1", count)
	}
	if at <= 0 {
		t.Fatalf("last activity = %v, want an awakeclock reading", at)
	}
	cancel()
	result := <-session.Result
	if result.Status != "aborted" {
		t.Fatalf("status = %q, want aborted (error = %q)", result.Status, result.Error)
	}
}

// TestTraecliForegroundSpawnWithMetaDoesNotRegister pins the negative side of
// the meta supplement: a synchronous spawn control call that carries
// _meta.traex.childThreadId but is not a background spawn must not register a
// child, so the run finishes normally instead of waiting for a lifecycle a
// synchronous child never sends.
func TestTraecliForegroundSpawnWithMetaDoesNotRegister(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "lifecycle-emitted")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	_, messages, result := runTraecliSubagentSession(t, map[string]string{
		"TRAE_SUBAGENT_SPAWN":            traecliForegroundMetaSpawnFrame(),
		"TRAE_SUBAGENT_WAIT_FOR_RELEASE": "1",
		"TRAE_SUBAGENT_MARKER":           marker,
	}, ExecOptions{Timeout: 8 * time.Second}, ctx)

	if result.Status != "completed" || result.Output != "main answer" {
		t.Fatalf("status = %q output = %q (error = %q)", result.Status, result.Output, result.Error)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a foreground spawn extended the turn")
	}
	for _, msg := range messages {
		if strings.HasPrefix(msg.CallID, "subagent:child-1:") {
			t.Fatalf("unregistered foreground child events must not surface: %+v", msg)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("turn waited %v for a foreground spawn", elapsed)
	}
}
