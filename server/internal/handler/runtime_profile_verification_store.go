package handler

import (
	"context"
	"sync"
	"time"
)

// Pre-create runtime-profile verification (NEOL-14).
//
// A verification is a short-lived process record, not durable product data:
// the browser/CLI asks the server to have the target machine resolve and probe
// a profile's command, the server delivers the request on the daemon's next
// heartbeat, and the result lives just long enough to gate the profile write.
// It therefore uses the same in-memory / Redis store pattern as the runtime
// local-skill requests (see runtime_local_skills.go) and needs no migration.

type RuntimeProfileVerificationStatus string

const (
	RuntimeProfileVerificationPending RuntimeProfileVerificationStatus = "pending"
	RuntimeProfileVerificationRunning RuntimeProfileVerificationStatus = "running"
	RuntimeProfileVerificationPassed  RuntimeProfileVerificationStatus = "passed"
	RuntimeProfileVerificationFailed  RuntimeProfileVerificationStatus = "failed"
)

// Failure stages. The set is deliberately a superset of what the v1 probe
// depth (resolve + version + minimum version) produces: auth_failed and
// protocol_handshake_failed are reserved so a deeper probe can report them
// without changing the wire contract.
const (
	RuntimeProfileVerifyStageMachineOffline          = "machine_offline"
	RuntimeProfileVerifyStageCommandNotFound         = "command_not_found"
	RuntimeProfileVerifyStageNotExecutable           = "not_executable"
	RuntimeProfileVerifyStageVersionTooLow           = "version_too_low"
	RuntimeProfileVerifyStageAuthFailed              = "auth_failed"
	RuntimeProfileVerifyStageTimeout                 = "timeout"
	RuntimeProfileVerifyStageProtocolHandshakeFailed = "protocol_handshake_failed"
)

const (
	// runtimeProfileVerificationTimeout is the BR-3 light-probe budget. It is
	// enforced lazily on read (like applyLocalSkillListTimeout): a pending or
	// running record older than this reports a terminal timeout, so an absent
	// or stalled daemon can never leave the caller polling forever.
	runtimeProfileVerificationTimeout = 30 * time.Second
	// runtimeProfileVerificationRetention is how long a record survives in the
	// store. It is longer than the write window below so a late poll still sees
	// the terminal reason.
	runtimeProfileVerificationRetention = 10 * time.Minute
	// runtimeProfileVerificationWriteWindow bounds how long after a passed
	// probe the recorded tuple may be used for a profile write.
	runtimeProfileVerificationWriteWindow = 5 * time.Minute
	// maxRuntimeProfileVerifyDetail bounds the daemon-supplied output kept on
	// the record. The record is admin-only, but an unbounded CLI dump would
	// still bloat the store and the failure panel.
	maxRuntimeProfileVerifyDetail = 500
)

// RuntimeProfileVerification is one probe request and its outcome.
type RuntimeProfileVerification struct {
	ID string `json:"id"`
	// RuntimeID is the agent_runtime row whose heartbeat claims the pending
	// work. It is internal: the caller identifies the verification by ID.
	RuntimeID      string   `json:"runtime_id"`
	WorkspaceID    string   `json:"workspace_id"`
	DaemonID       string   `json:"daemon_id"`
	ProfileID      string   `json:"profile_id,omitempty"`
	CreatedBy      string   `json:"created_by"`
	RuntimeType    string   `json:"runtime_type"`
	ProtocolFamily string   `json:"protocol_family"`
	CommandName    string   `json:"command_name"`
	FixedArgs      []string `json:"fixed_args"`
	// MachineName is the display name of the target machine, resolved at
	// creation so the failure panel can name it without another round trip.
	MachineName string                           `json:"machine_name"`
	Status      RuntimeProfileVerificationStatus `json:"status"`
	Stage       string                           `json:"stage,omitempty"`
	Reason      string                           `json:"reason,omitempty"`
	Detail      string                           `json:"detail,omitempty"`
	Version     string                           `json:"version,omitempty"`
	CreatedAt   time.Time                        `json:"created_at"`
	CompletedAt *time.Time                       `json:"completed_at,omitempty"`
}

func (v *RuntimeProfileVerification) Terminal() bool {
	return v.Status == RuntimeProfileVerificationPassed || v.Status == RuntimeProfileVerificationFailed
}

// applyRuntimeProfileVerificationTimeout marks a pending/running record as a
// terminal timeout once it has outlived the probe budget. Returns true when it
// changed the record.
func applyRuntimeProfileVerificationTimeout(v *RuntimeProfileVerification, now time.Time) bool {
	if v.Terminal() {
		return false
	}
	if now.Sub(v.CreatedAt) <= runtimeProfileVerificationTimeout {
		return false
	}
	completed := now
	v.Status = RuntimeProfileVerificationFailed
	v.Stage = RuntimeProfileVerifyStageTimeout
	v.Reason = "the machine did not respond in time"
	v.CompletedAt = &completed
	return true
}

// RuntimeProfileVerificationInput is the store's creation payload.
type RuntimeProfileVerificationInput struct {
	RuntimeID      string
	WorkspaceID    string
	DaemonID       string
	ProfileID      string
	CreatedBy      string
	RuntimeType    string
	ProtocolFamily string
	CommandName    string
	FixedArgs      []string
	MachineName    string
}

// RuntimeProfileVerificationStore tracks pending / running / terminal
// verifications. Multi-node deployments must use the Redis implementation so
// POST, heartbeat and poll can land on different nodes and agree.
type RuntimeProfileVerificationStore interface {
	Create(ctx context.Context, input RuntimeProfileVerificationInput) (*RuntimeProfileVerification, error)
	Get(ctx context.Context, id string) (*RuntimeProfileVerification, error)
	// HasPending is the cheap read-only probe the heartbeat hot path uses
	// before invoking the side-effecting PopPending.
	HasPending(ctx context.Context, runtimeID string) (bool, error)
	PopPending(ctx context.Context, runtimeID string) (*RuntimeProfileVerification, error)
	// Complete transitions a non-terminal record to its final state. It
	// returns false when the record was already terminal (a daemon retry), so
	// the caller can answer 200 without overwriting the first outcome.
	Complete(ctx context.Context, id string, status RuntimeProfileVerificationStatus, stage, reason, detail, version string) (bool, error)
	// Consume marks a passed record used by one profile write. Exactly one
	// caller can win, including across nodes.
	Consume(ctx context.Context, id, profileID string) (bool, error)
	// Consumed reports whether the record was already used. The write gate
	// checks it before the write so a second profile cannot reuse a result
	// while still leaving a failed write (duplicate name) unconsumed.
	Consumed(ctx context.Context, id string) (bool, error)
}

// InMemoryRuntimeProfileVerificationStore is the single-node implementation
// used by local dev and the in-process test suite.
type InMemoryRuntimeProfileVerificationStore struct {
	mu       sync.Mutex
	records  map[string]*RuntimeProfileVerification
	consumed map[string]string
}

func NewInMemoryRuntimeProfileVerificationStore() *InMemoryRuntimeProfileVerificationStore {
	return &InMemoryRuntimeProfileVerificationStore{
		records:  make(map[string]*RuntimeProfileVerification),
		consumed: make(map[string]string),
	}
}

func (s *InMemoryRuntimeProfileVerificationStore) sweep(now time.Time) {
	for id, rec := range s.records {
		if now.Sub(rec.CreatedAt) > runtimeProfileVerificationRetention {
			delete(s.records, id)
			delete(s.consumed, id)
		}
	}
}

func (s *InMemoryRuntimeProfileVerificationStore) Create(_ context.Context, input RuntimeProfileVerificationInput) (*RuntimeProfileVerification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.sweep(now)
	rec := &RuntimeProfileVerification{
		ID:             randomID(),
		RuntimeID:      input.RuntimeID,
		WorkspaceID:    input.WorkspaceID,
		DaemonID:       input.DaemonID,
		ProfileID:      input.ProfileID,
		CreatedBy:      input.CreatedBy,
		RuntimeType:    input.RuntimeType,
		ProtocolFamily: input.ProtocolFamily,
		CommandName:    input.CommandName,
		FixedArgs:      append([]string{}, input.FixedArgs...),
		MachineName:    input.MachineName,
		Status:         RuntimeProfileVerificationPending,
		CreatedAt:      now,
	}
	s.records[rec.ID] = rec
	copy := *rec
	return &copy, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) Get(_ context.Context, id string) (*RuntimeProfileVerification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return nil, nil
	}
	// Timeout is resolved by the polling handler, which can distinguish
	// machine_offline from a general timeout by re-reading the machine's
	// runtime rows. The store keeps the raw state so that decision has the
	// information it needs.
	copy := *rec
	return &copy, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) HasPending(_ context.Context, runtimeID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, rec := range s.records {
		applyRuntimeProfileVerificationTimeout(rec, now)
		if rec.RuntimeID == runtimeID && rec.Status == RuntimeProfileVerificationPending {
			return true, nil
		}
	}
	return false, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) PopPending(_ context.Context, runtimeID string) (*RuntimeProfileVerification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var oldest *RuntimeProfileVerification
	for _, rec := range s.records {
		applyRuntimeProfileVerificationTimeout(rec, now)
		if rec.RuntimeID != runtimeID || rec.Status != RuntimeProfileVerificationPending {
			continue
		}
		if oldest == nil || rec.CreatedAt.Before(oldest.CreatedAt) {
			oldest = rec
		}
	}
	if oldest == nil {
		return nil, nil
	}
	oldest.Status = RuntimeProfileVerificationRunning
	copy := *oldest
	return &copy, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) Complete(_ context.Context, id string, status RuntimeProfileVerificationStatus, stage, reason, detail, version string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok || rec.Terminal() {
		return false, nil
	}
	now := time.Now()
	rec.Status = status
	rec.Stage = stage
	rec.Reason = reason
	rec.Detail = detail
	rec.Version = version
	rec.CompletedAt = &now
	return true, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) Consume(_ context.Context, id, profileID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok || rec.Status != RuntimeProfileVerificationPassed {
		return false, nil
	}
	if _, used := s.consumed[id]; used {
		return false, nil
	}
	s.consumed[id] = profileID
	return true, nil
}

func (s *InMemoryRuntimeProfileVerificationStore) Consumed(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, used := s.consumed[id]
	return used, nil
}
