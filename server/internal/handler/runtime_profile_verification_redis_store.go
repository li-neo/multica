package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis-backed RuntimeProfileVerificationStore.
//
// Storage layout:
//
//   <prefix>:<verification_id>                    → JSON record, TTL = retention
//   <prefix>:pending:<runtime_id>                 → ZSET { id, created_at }
//   <prefix>:consumed:<verification_id>           → SET NX { profile_id }
//
// PopPending reuses claimPendingScript: removing the id from the pending ZSET
// and writing the running record is one atomic Redis step, so two API nodes
// can never claim the same verification. Consume is a SET NX so exactly one of
// two concurrent profile writes can use a passed result.

const (
	runtimeProfileVerifyKeyPrefix      = "mul:" + runtimePendingRedisHashTag + ":runtime_profile_verify:"
	runtimeProfileVerifyPendingPrefix  = "mul:" + runtimePendingRedisHashTag + ":runtime_profile_verify:pending:"
	runtimeProfileVerifyConsumedPrefix = "mul:" + runtimePendingRedisHashTag + ":runtime_profile_verify:consumed:"
)

func runtimeProfileVerifyKey(id string) string {
	return runtimeProfileVerifyKeyPrefix + id
}
func runtimeProfileVerifyPendingKey(runtimeID string) string {
	return runtimeProfileVerifyPendingPrefix + runtimeID
}
func runtimeProfileVerifyConsumedKey(id string) string {
	return runtimeProfileVerifyConsumedPrefix + id
}

type RedisRuntimeProfileVerificationStore struct {
	rdb redis.UniversalClient
}

func NewRedisRuntimeProfileVerificationStore(rdb redis.UniversalClient) *RedisRuntimeProfileVerificationStore {
	return &RedisRuntimeProfileVerificationStore{rdb: rdb}
}

func (s *RedisRuntimeProfileVerificationStore) Create(ctx context.Context, input RuntimeProfileVerificationInput) (*RuntimeProfileVerification, error) {
	now := time.Now()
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
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("marshal runtime profile verification: %w", err)
	}

	recordKey := runtimeProfileVerifyKey(rec.ID)
	pendingKey := runtimeProfileVerifyPendingKey(input.RuntimeID)
	pipe := s.rdb.Pipeline()
	pipe.Set(ctx, recordKey, data, runtimeProfileVerificationRetention)
	pipe.ZAdd(ctx, pendingKey, redis.Z{Score: float64(now.UnixNano()), Member: rec.ID})
	pipe.Expire(ctx, pendingKey, runtimeProfileVerificationRetention*2)
	if _, err := pipe.Exec(ctx); err != nil {
		_ = s.rdb.Del(ctx, recordKey).Err()
		_ = s.rdb.ZRem(ctx, pendingKey, rec.ID).Err()
		return nil, fmt.Errorf("persist runtime profile verification: %w", err)
	}
	return rec, nil
}

func (s *RedisRuntimeProfileVerificationStore) Get(ctx context.Context, id string) (*RuntimeProfileVerification, error) {
	return s.load(ctx, id)
}

func (s *RedisRuntimeProfileVerificationStore) load(ctx context.Context, id string) (*RuntimeProfileVerification, error) {
	raw, err := s.rdb.Get(ctx, runtimeProfileVerifyKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime profile verification: %w", err)
	}
	var rec RuntimeProfileVerification
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("decode runtime profile verification: %w", err)
	}
	// Timeout is resolved by the polling handler (see the in-memory store).
	return &rec, nil
}

func (s *RedisRuntimeProfileVerificationStore) persist(ctx context.Context, rec *RuntimeProfileVerification) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal runtime profile verification: %w", err)
	}
	if err := s.rdb.Set(ctx, runtimeProfileVerifyKey(rec.ID), data, runtimeProfileVerificationRetention).Err(); err != nil {
		return fmt.Errorf("persist runtime profile verification: %w", err)
	}
	return nil
}

func (s *RedisRuntimeProfileVerificationStore) HasPending(ctx context.Context, runtimeID string) (bool, error) {
	cnt, err := s.rdb.ZCard(ctx, runtimeProfileVerifyPendingKey(runtimeID)).Result()
	if err != nil {
		return false, fmt.Errorf("zcard runtime profile verification: %w", err)
	}
	return cnt > 0, nil
}

func (s *RedisRuntimeProfileVerificationStore) PopPending(ctx context.Context, runtimeID string) (*RuntimeProfileVerification, error) {
	pendingKey := runtimeProfileVerifyPendingKey(runtimeID)
	for attempt := 0; attempt < localSkillRedisPopMaxRetries; attempt++ {
		ids, err := s.rdb.ZRange(ctx, pendingKey, 0, 0).Result()
		if err != nil {
			return nil, fmt.Errorf("zrange runtime profile verification: %w", err)
		}
		if len(ids) == 0 {
			return nil, nil
		}
		id := ids[0]
		rec, err := s.load(ctx, id)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			s.rdb.ZRem(ctx, pendingKey, id)
			continue
		}
		if applyRuntimeProfileVerificationTimeout(rec, time.Now()) {
			// Expired before a daemon claimed it: settle it as terminal so the
			// poller and the pending set agree, then move to the next entry.
			_ = s.persist(ctx, rec)
			s.rdb.ZRem(ctx, pendingKey, id)
			continue
		}
		if rec.Status != RuntimeProfileVerificationPending {
			s.rdb.ZRem(ctx, pendingKey, id)
			continue
		}
		rec.Status = RuntimeProfileVerificationRunning
		data, err := json.Marshal(rec)
		if err != nil {
			return nil, fmt.Errorf("marshal runtime profile verification: %w", err)
		}
		claimed, err := claimPendingScript.Run(
			ctx, s.rdb,
			[]string{pendingKey, runtimeProfileVerifyKey(id)},
			id, data, int(runtimeProfileVerificationRetention.Seconds()),
		).Int64()
		if err != nil {
			return nil, fmt.Errorf("claim runtime profile verification: %w", err)
		}
		if claimed == 0 {
			continue
		}
		return rec, nil
	}
	return nil, nil
}

func (s *RedisRuntimeProfileVerificationStore) Complete(ctx context.Context, id string, status RuntimeProfileVerificationStatus, stage, reason, detail, version string) (bool, error) {
	rec, err := s.load(ctx, id)
	if err != nil {
		return false, err
	}
	if rec == nil || rec.Terminal() {
		return false, nil
	}
	now := time.Now()
	rec.Status = status
	rec.Stage = stage
	rec.Reason = reason
	rec.Detail = detail
	rec.Version = version
	rec.CompletedAt = &now
	if err := s.persist(ctx, rec); err != nil {
		return false, err
	}
	s.rdb.ZRem(ctx, runtimeProfileVerifyPendingKey(rec.RuntimeID), rec.ID)
	return true, nil
}

func (s *RedisRuntimeProfileVerificationStore) Consumed(ctx context.Context, id string) (bool, error) {
	n, err := s.rdb.Exists(ctx, runtimeProfileVerifyConsumedKey(id)).Result()
	if err != nil {
		return false, fmt.Errorf("check runtime profile verification consumption: %w", err)
	}
	return n > 0, nil
}

func (s *RedisRuntimeProfileVerificationStore) Consume(ctx context.Context, id, profileID string) (bool, error) {
	rec, err := s.load(ctx, id)
	if err != nil {
		return false, err
	}
	if rec == nil || rec.Status != RuntimeProfileVerificationPassed {
		return false, nil
	}
	ok, err := s.rdb.SetNX(ctx, runtimeProfileVerifyConsumedKey(id), profileID, runtimeProfileVerificationRetention).Result()
	if err != nil {
		return false, fmt.Errorf("consume runtime profile verification: %w", err)
	}
	return ok, nil
}
