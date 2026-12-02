// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package trigger_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

// alwaysFailReturnWaitingStore simulates a sustained store outage during
// ReturnFiringTriggerFireToWaiting that outlasts the bounded ~350 ms retry loop
// (the D5 outage scenario).
type alwaysFailReturnWaitingStore struct {
	store.TriggerStore
	fail atomic.Bool
}

func (s *alwaysFailReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id, errMsg string) (bool, error) {
	if s.fail.Load() {
		return false, errors.New("simulated sustained store outage")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, errMsg)
}

// ambiguousReturnConcurrentClaimStore reproduces the TLA+ MC_hunt_ambiguous_return
// trace: worker 1's ReturnFiringTriggerFireToWaiting commits on the DB, then
// returns a wire error; before worker 1's retry fires, worker 2 claims the fire
// (attempts=3) and begins delivery. Without an attempts fence on
// ReturnFiringTriggerFireToWaiting, worker 1's retry overwrites worker 2's
// firing row back to waiting, causing double delivery.
type ambiguousReturnConcurrentClaimStore struct {
	store.TriggerStore
	onFirstReturn func(ctx context.Context) error
	triggered     atomic.Bool
}

func (s *ambiguousReturnConcurrentClaimStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id, errMsg string) (bool, error) {
	if s.triggered.CompareAndSwap(false, true) {
		if _, err := s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, errMsg); err != nil {
			return false, err
		}
		if s.onFirstReturn != nil {
			if err := s.onFirstReturn(ctx); err != nil {
				return false, err
			}
		}
		return false, errors.New("simulated post-commit transport error")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, errMsg)
}

func seedWaitingRetryFire(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, t0, waitUntil time.Time) (tr *store.Trigger, ev *store.TriggerEvent, fire *store.TriggerFire, targetID string) {
	t.Helper()
	ctx := context.Background()
	targetID = uuid.NewString()
	tr = &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "d5-retry-trig-" + uuid.NewString()[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev = &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "d5-dedup-" + uuid.NewString()[:8],
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire = &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    tr.ID,
		EventID:      ev.ID,
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   t0.Add(10 * time.Minute),
		StartedAt:    t0,
		CreatedAt:    t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return tr, ev, fire, targetID
}

// TestSpecularRepro_D5_SustainedReturnWaitingFailureReclaimedAndDeliveredOnce
// reproduces the D5 outage: an offline retry attempt hits a sustained store
// outage on ReturnFiringTriggerFireToWaiting, leaving the row firing until its
// lease expires. Because delivery never started, ReapExpiredTriggerFires must
// reclaim it back to waiting (not failed), and the subsequent retry once the
// target comes online must deliver it exactly once.
func TestSpecularRepro_D5_SustainedReturnWaitingFailureReclaimedAndDeliveredOnce(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	faultStore := &alwaysFailReturnWaitingStore{TriggerStore: cs}
	faultStore.fail.Store(true)

	var online atomic.Bool
	var delivered atomic.Int32
	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			if !online.Load() {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			}
			delivered.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-1"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: faultStore,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	// Attempt 1 (target offline): sustained store outage fails ReturnToWaiting.
	res1 := disp.HandleFireRetryItem(ctx, item, nil)
	assert.False(t, res1.Done)
	require.Error(t, res1.Err)

	// Store recovers, lease expires (t0 + 15m < wait_until t0 + 1h), reaper runs.
	faultStore.fail.Store(false)
	now = t0.Add(15 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, now, 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	gotMid, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	require.Equal(t, store.TriggerFireStatusWaiting, gotMid.Status, "D5: undelivered offline retry fire must be reclaimed to waiting, not failed")

	// Target comes online; next retry delivers exactly once.
	online.Store(true)
	item.Attempts = 2
	res2 := disp.HandleFireRetryItem(ctx, item, nil)
	require.True(t, res2.Done)
	assert.NoError(t, res2.Err)
	assert.Equal(t, int32(1), delivered.Load(), "must deliver exactly once")

	gotFinal, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotFinal.Status)
}

// TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery reproduces the
// TLA+ MC_hunt_ambiguous_return shape: worker 1's ReturnFiringTriggerFireToWaiting
// commits on DB then returns a wire error, worker 2 claims attempts=3 and
// delivers, and worker 1's retry must be fenced (0 rows) instead of resetting
// worker 2's row back to waiting and causing a second delivery.
func TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	var delivered atomic.Int32
	faultStore := &ambiguousReturnConcurrentClaimStore{
		TriggerStore: cs,
		onFirstReturn: func(ctx context.Context) error {
			// Worker 2 claims attempts=3 while worker 1 is about to retry ReturnToWaiting.
			claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 3, t0.Add(15*time.Minute))
			if err != nil {
				return err
			}
			if !claimed {
				return errors.New("expected worker 2 to claim waiting fire")
			}
			// Worker 2 delivers message #1 (still in firing before FinishTriggerFire).
			delivered.Add(1)
			return nil
		},
	}

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: faultStore,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	// Worker 1's retry must NOT have reset worker 2's attempts=3 firing row back to waiting!
	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "fenced retry must not overwrite worker 2's firing row back to waiting")
	assert.Equal(t, 3, got.Attempts, "worker 2's attempt number must be preserved")
	// And because the row is still firing (non-terminal), worker 1 must NOT return Done: true (which would drop the queue item).
	assert.False(t, res.Done, "fenced return on a non-terminal row must return retry, not Done")
	assert.Equal(t, int32(1), delivered.Load())
}
