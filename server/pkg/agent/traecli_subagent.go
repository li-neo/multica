package agent

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/pkg/awakeclock"
)

// traecliSubagentQuietTime is how long the ACP stream must stay silent after
// the last registered background subagent completes before the run treats the
// follow-up turn it wakes as finished. The completion notification wakes the
// main agent, which starts that extra turn after a short lull (~1.8s in the
// traecli 0.221.0 capture this was built from), so this window is deliberately
// longer than acpNotificationQuietTime. Every stream activity resets it. The
// run is still bounded by opts.Timeout and the caller's cancellation.
var traecliSubagentQuietTime = 2 * time.Second

// traecliSubagentMaxWait bounds the wait for background subagents when the
// task itself has no timeout (opts.Timeout <= 0). It is a safety fallback, not
// a second business deadline: a configured task timeout and the caller's
// cancellation remain the primary bounds, and this only covers the timeout=0
// case where nothing else would end the wait. A package var for tests.
var traecliSubagentMaxWait = 30 * time.Minute

const (
	traecliSubagentCallPrefix = "subagent:"
	// traecliSubagentToolName labels the synthetic completion events the
	// parent stream would otherwise not render: the lifecycle frame arrives as
	// an already-completed tool_call with no rawInput, so the shared handler
	// buffers it as a not-yet-started tool and never emits a message.
	traecliSubagentToolName = "subagent"
)

// traecliSubagentObservation is what one ACP frame means for the background
// subagent session.
type traecliSubagentObservation struct {
	// suppressDeliverable marks a frame produced by a background child thread.
	// Its text and tool calls still reach the task message stream, but they
	// must not replace the main turn's answer in Result.Output.
	suppressDeliverable bool
	// completion is set on the lifecycle frame that ends a registered child.
	completion *traecliSubagentCompletion
}

type traecliSubagentCompletion struct {
	callID  string
	childID string
	status  string
	output  string
	// handlerEmittedToolUse records whether the shared ACP handler already
	// emitted a MessageToolUse for this call id, so the synthetic completion
	// only adds the matching result.
	handlerEmittedToolUse bool
}

// traecliSubagentTracker follows the background subagents traecli announces on
// the parent ACP stream. traecli exposes them without a separate transport:
// the spawn is a tool call that either renders `Background: true`, or carries
// `rawInput.runInBackground`, or names the child in `_meta.traex.childThreadId`;
// the child's later work is multiplexed onto the same stream with call ids
// prefixed `subagent:<childThreadId>:exec:` or
// `subagent:<childThreadId>:lifecycle:`.
//
// Only children registered by a background spawn extend the run. Synchronous
// subagents, replayed history and frames for unknown thread ids flow through
// untouched, so they cannot hold a task open (AC-5).
type traecliSubagentTracker struct {
	mu         sync.Mutex
	running    map[string]struct{}
	order      []string
	registered bool
	// promptReturned records that session/prompt has answered, so text that
	// arrives once no child is running belongs to the wake-up turn, not to the
	// main reply.
	promptReturned bool
	// mainTurnSettled latches once the main turn returned and every child it
	// registered had finished. From then on every message is follow-up output.
	mainTurnSettled bool
	// lastActivity is the awakeclock reading of the last background-subagent
	// transition. It is published through Session.ToolActivity so the daemon's
	// idle watchdog budgets a silent child like an in-flight tool.
	lastActivity atomic.Int64
}

func newTraecliSubagentTracker() *traecliSubagentTracker {
	t := &traecliSubagentTracker{}
	// "No activity yet" must sort before every awakeclock reading, because
	// those readings may be negative. Zero is not a safe sentinel.
	t.lastActivity.Store(math.MinInt64)
	return t
}

// observeFrame classifies one raw ACP frame for the given session. It returns
// the zero observation for frames that do not involve a registered background
// child.
func (t *traecliSubagentTracker) observeFrame(sessionID string, frame map[string]json.RawMessage) traecliSubagentObservation {
	var method string
	_ = json.Unmarshal(frame["method"], &method)
	if method != "session/update" && method != "session/notification" {
		return traecliSubagentObservation{}
	}
	var params struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(frame["params"], &params); err != nil || params.SessionID != sessionID || len(params.Update) == 0 {
		return traecliSubagentObservation{}
	}
	kind, data := normalizeACPUpdate(params.Update)

	var update struct {
		ToolCallID string          `json:"toolCallId"`
		Status     string          `json:"status"`
		Content    json.RawMessage `json:"content"`
		RawInput   map[string]any  `json:"rawInput"`
		Input      map[string]any  `json:"input"`
		Parameters map[string]any  `json:"parameters"`
		RawOutput  json.RawMessage `json:"rawOutput"`
		Output     json.RawMessage `json:"output"`
		Meta       struct {
			Traex struct {
				Type          string `json:"type"`
				ChildThreadID string `json:"childThreadId"`
			} `json:"traex"`
			Codex struct {
				Subagent json.RawMessage `json:"subagent"`
			} `json:"codex"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(data, &update); err != nil {
		return traecliSubagentObservation{}
	}

	toolFrame := kind == "tool_call" || kind == "tool_call_update"
	childID, callKind, isChildFrame := parseTraecliSubagentCallID(update.ToolCallID)
	if isChildFrame && !toolFrame {
		isChildFrame = false
	}

	// A background spawn is the only thing that starts tracking, and any of
	// its three signals is enough: rendered `Background: true`, the
	// runInBackground input flag, or the child thread id traecli stamps on the
	// spawn control call. A child-produced frame cannot arrive as a spawn on
	// the meta signal alone, otherwise a synchronous child would register
	// itself; its runInBackground input still marks a nested delegation.
	input := traecliToolCallInput(update.RawInput, update.Input, update.Parameters)
	if toolFrame {
		if childIDs := traecliSpawnChildIDs(
			extractACPToolCallText(traecliContentBlocks(update.Content)),
			input,
			update.Meta.Traex.ChildThreadID,
			isChildFrame,
		); len(childIDs) > 0 {
			t.register(childIDs...)
			t.touch()
		}
	}

	if isChildFrame {
		t.mu.Lock()
		_, tracked := t.running[childID]
		t.mu.Unlock()
		if !tracked {
			// Unknown thread ids (synchronous subagents, replayed or late
			// notifications) must not extend the run or taint the deliverable.
			return traecliSubagentObservation{}
		}
		t.touch()
		if callKind != "lifecycle" {
			return traecliSubagentObservation{suppressDeliverable: true}
		}
		status, output, ok := traecliSubagentCompletionResult(
			update.Status,
			update.RawOutput,
			update.Output,
			extractACPToolCallText(traecliContentBlocks(update.Content)),
		)
		if !ok {
			// A lifecycle frame still in flight: the child is not done yet.
			return traecliSubagentObservation{suppressDeliverable: true}
		}
		if !t.complete(childID) {
			return traecliSubagentObservation{suppressDeliverable: true}
		}
		return traecliSubagentObservation{
			suppressDeliverable: true,
			completion: &traecliSubagentCompletion{
				callID:                update.ToolCallID,
				childID:               childID,
				status:                status,
				output:                output,
				handlerEmittedToolUse: kind == "tool_call" && input != nil,
			},
		}
	}

	// A child thread's own text carries the same child marker; it belongs on
	// the task stream but not in the main turn's reply (FR-4).
	if t.everRegistered() && traecliSubagentMeta(update.Meta.Traex.Type, update.Meta.Codex.Subagent) {
		return traecliSubagentObservation{suppressDeliverable: true}
	}
	return traecliSubagentObservation{}
}

func (t *traecliSubagentTracker) register(childIDs ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running == nil {
		t.running = make(map[string]struct{})
	}
	for _, id := range childIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		t.registered = true
		if _, ok := t.running[id]; ok {
			continue
		}
		t.running[id] = struct{}{}
		t.order = append(t.order, id)
	}
}

// touch records the awakeclock reading of a background-subagent transition.
func (t *traecliSubagentTracker) touch() {
	now := int64(awakeclock.Now())
	for {
		previous := t.lastActivity.Load()
		if now <= previous || t.lastActivity.CompareAndSwap(previous, now) {
			return
		}
	}
}

// Activity reports unfinished background subagents as tools in flight, with
// the awakeclock reading of the last transition. The daemon's idle watchdog
// uses it so a long, silent child gets the in-flight tool budget instead of
// the shorter idle one.
func (t *traecliSubagentTracker) Activity() (int32, time.Duration) {
	t.mu.Lock()
	n := int32(len(t.running))
	t.mu.Unlock()
	return n, time.Duration(t.lastActivity.Load())
}

// complete retires a child and reports whether it was still running.
func (t *traecliSubagentTracker) complete(childID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.running[childID]; !ok {
		return false
	}
	delete(t.running, childID)
	t.updateSettledLocked()
	return true
}

// markPromptReturned records that the main session/prompt answered. The main
// turn's reply is complete at this point unless a registered child is still
// running, in which case its late stream still belongs to the main turn.
func (t *traecliSubagentTracker) markPromptReturned() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.promptReturned = true
	t.updateSettledLocked()
}

// settled reports whether the main turn and every background child it
// registered have finished. It is read on the stdout reader goroutine, so the
// decision cannot be raced by the session goroutine's wait: the frame that
// completes the last child is observed before the frames that follow it.
func (t *traecliSubagentTracker) settled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mainTurnSettled
}

func (t *traecliSubagentTracker) updateSettledLocked() {
	if t.promptReturned && t.registered && len(t.running) == 0 {
		t.mainTurnSettled = true
	}
}

func (t *traecliSubagentTracker) everRegistered() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.registered
}

func (t *traecliSubagentTracker) hasPending() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.running) > 0
}

// pendingIDs returns the still-running child thread ids in registration order.
func (t *traecliSubagentTracker) pendingIDs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.running) == 0 {
		return nil
	}
	ids := make([]string, 0, len(t.running))
	for _, id := range t.order {
		if _, ok := t.running[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// parseTraecliSubagentCallID splits a child call id of the form
// `subagent:<childThreadId>:<kind>:<rest>`.
func parseTraecliSubagentCallID(callID string) (childID, kind string, ok bool) {
	rest, ok := strings.CutPrefix(callID, traecliSubagentCallPrefix)
	if !ok {
		return "", "", false
	}
	childID, rest, ok = strings.Cut(rest, ":")
	if !ok || childID == "" {
		return "", "", false
	}
	kind, _, ok = strings.Cut(rest, ":")
	if !ok || kind == "" {
		return "", "", false
	}
	return childID, kind, true
}

// traecliSpawnChildIDs reports the child thread ids a spawn tool call
// announces. A spawn must be a background one: rendered `Background: true` or
// rawInput.runInBackground. `_meta.traex.childThreadId` only supplements that
// spawn when the input omits the ids; it is never a spawn signal on its own,
// because a synchronous spawn control call can carry the same field and a
// synchronous child does not promise a lifecycle call. A child-produced frame
// never contributes its own meta either, so an unregistered child cannot
// register itself.
func traecliSpawnChildIDs(contentText string, input map[string]any, metaChildThreadID string, childFrame bool) []string {
	background := strings.Contains(contentText, "Background: true")
	if v, ok := input["runInBackground"].(bool); ok && v {
		background = true
	}
	if !background {
		return nil
	}
	metaSupplement := metaChildThreadID != "" && !childFrame
	var ids []string
	switch v := input["receiverThreadIds"].(type) {
	case []any:
		for _, entry := range v {
			if id, ok := entry.(string); ok && strings.TrimSpace(id) != "" {
				ids = append(ids, id)
			}
		}
	case []string:
		ids = append(ids, v...)
	case string:
		ids = append(ids, v)
	}
	if len(ids) == 0 {
		for _, key := range []string{"childThreadId", "agentThreadId"} {
			if id, ok := input[key].(string); ok && strings.TrimSpace(id) != "" {
				ids = append(ids, id)
				break
			}
		}
	}
	if metaSupplement {
		ids = append(ids, metaChildThreadID)
	}
	return ids
}

// traecliSubagentMeta reports whether an update belongs to a background child
// thread. traecli 0.221.0 stamps child updates with
// `_meta.traex.type = "subagent_child"` (and the Codex-compatible vendor block
// with `_meta.codex.subagent`), while the spawn control call itself is
// `subagent_control` and must keep counting as a main-thread tool boundary.
func traecliSubagentMeta(traexType string, codexSubagent json.RawMessage) bool {
	if traexType == "subagent_child" {
		return true
	}
	return len(codexSubagent) > 0 && string(codexSubagent) != "null"
}

// traecliSubagentTerminalStatus is the lifecycle outcome that ends a child.
// traecli reports both a completed and a failed background subagent on the
// same lifecycle call.
func traecliSubagentTerminalStatus(status string) bool {
	return status == "completed" || status == "failed"
}

// traecliSubagentCompletionResult reads the terminal state out of a lifecycle
// frame. The captured shape puts it in rawOutput as
// `{"type":"subagent_completion","status":"completed",...}`; the call's own
// status (completed or failed) and rendered content text are accepted as
// fallbacks for a runtime that reports it there instead.
func traecliSubagentCompletionResult(callStatus string, rawOutput, output json.RawMessage, contentText string) (status, text string, ok bool) {
	rawText := ""
	for _, raw := range []json.RawMessage{rawOutput, output} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		if rawText == "" {
			rawText = strings.TrimSpace(string(raw))
		}
		var obj struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil && obj.Type == "subagent_completion" && traecliSubagentTerminalStatus(obj.Status) {
			return obj.Status, strings.TrimSpace(string(raw)), true
		}
	}
	if traecliSubagentTerminalStatus(callStatus) {
		if rawText == "" {
			rawText = strings.TrimSpace(contentText)
		}
		return callStatus, rawText, true
	}
	if strings.Contains(contentText, "subagent_completion") {
		for _, candidate := range []string{"completed", "failed"} {
			if strings.Contains(contentText, `"status":"`+candidate+`"`) || strings.Contains(contentText, `"status": "`+candidate+`"`) {
				return candidate, strings.TrimSpace(contentText), true
			}
		}
	}
	return "", "", false
}

// traecliContentBlocks decodes a tool call's content array. Non-tool updates
// carry an object here instead, which simply yields no blocks.
func traecliContentBlocks(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	return blocks
}

func traecliToolCallInput(inputs ...map[string]any) map[string]any {
	for _, input := range inputs {
		if input != nil {
			return input
		}
	}
	return nil
}

// emitTraecliSubagentCompletion surfaces a registered child's completion on
// the task message stream. The shared handler emits the tool use itself when
// the lifecycle frame carried rawInput; otherwise both halves are synthesized.
func emitTraecliSubagentCompletion(stream *traecliMessageStream, completion traecliSubagentCompletion) {
	if !completion.handlerEmittedToolUse {
		stream.send(Message{
			Type:   MessageToolUse,
			Tool:   traecliSubagentToolName,
			CallID: completion.callID,
			Input:  map[string]any{"threadId": completion.childID},
		})
	}
	stream.send(Message{
		Type:   MessageToolResult,
		Tool:   traecliSubagentToolName,
		CallID: completion.callID,
		Output: completion.output,
		Status: completion.status,
	})
}

// traecliAppendPendingSubagents names the background children that were still
// running when a run stopped, so a timeout or cancellation says what was left
// behind instead of looking like an ordinary truncated turn.
func traecliAppendPendingSubagents(errText string, pending []string) string {
	if errText == "" || len(pending) == 0 {
		return errText
	}
	return errText + "; background subagents still running: " + strings.Join(pending, ", ")
}

// traecliSubagentDeadlineC returns a channel that fires once the fallback
// deadline passes. A zero deadline means a configured task timeout already
// bounds the run, so the nil channel never fires.
func traecliSubagentDeadlineC(deadline time.Time) (<-chan time.Time, func()) {
	if deadline.IsZero() {
		return nil, func() {}
	}
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	timer := time.NewTimer(remaining)
	return timer.C, func() { timer.Stop() }
}

// waitForTraecliSubagentCompletion blocks until every registered background
// child has reported completion. It is bounded by the run context (the task
// timeout or a cancellation) and, only when the task has no timeout, by the
// fallback deadline. It reports whether the fallback deadline ended the wait.
// Later prompt results are merged as they arrive so a follow-up turn's token
// usage is not lost.
func waitForTraecliSubagentCompletion(
	ctx context.Context,
	activity <-chan struct{},
	readerDone <-chan struct{},
	promptDone <-chan hermesPromptResult,
	tracker *traecliSubagentTracker,
	onLatePrompt func(hermesPromptResult),
	deadline time.Time,
) (hitDeadline bool) {
	limitC, stopLimit := traecliSubagentDeadlineC(deadline)
	defer stopLimit()
	for tracker.hasPending() {
		select {
		case <-activity:
		case pr := <-promptDone:
			if onLatePrompt != nil {
				onLatePrompt(pr)
			}
		case <-readerDone:
			return false
		case <-ctx.Done():
			return false
		case <-limitC:
			return true
		}
	}
	return false
}

// waitForTraecliSubagentSettle follows the extra turn a completion wakes. The
// main agent runs it without a session/prompt of its own, so the only boundary
// is silence: the run ends after the stream has been quiet for
// traecliSubagentQuietTime, resetting on any activity. A follow-up turn that
// delegates again puts a new child in the tracker and the wait extends over it
// too. It reports whether the fallback deadline ended the wait.
func waitForTraecliSubagentSettle(
	ctx context.Context,
	activity <-chan struct{},
	readerDone <-chan struct{},
	promptDone <-chan hermesPromptResult,
	tracker *traecliSubagentTracker,
	onLatePrompt func(hermesPromptResult),
	deadline time.Time,
) (hitDeadline bool) {
	limitC, stopLimit := traecliSubagentDeadlineC(deadline)
	defer stopLimit()
	timer := time.NewTimer(traecliSubagentQuietTime)
	defer timer.Stop()
	reset := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(traecliSubagentQuietTime)
	}

	for {
		if tracker.hasPending() {
			reset()
			select {
			case <-activity:
			case pr := <-promptDone:
				if onLatePrompt != nil {
					onLatePrompt(pr)
				}
			case <-readerDone:
				return false
			case <-ctx.Done():
				return false
			case <-limitC:
				return true
			}
			continue
		}
		select {
		case <-activity:
			reset()
		case pr := <-promptDone:
			if onLatePrompt != nil {
				onLatePrompt(pr)
			}
			reset()
		case <-timer.C:
			return false
		case <-readerDone:
			return false
		case <-ctx.Done():
			return false
		case <-limitC:
			return true
		}
	}
}
