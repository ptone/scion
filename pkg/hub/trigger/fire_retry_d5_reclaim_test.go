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
	"sync"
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

func (s *alwaysFailReturnWaitingStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.fail.Load() {
		return false, errors.New("simulated sustained store outage")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
}

// ambiguousReturnConcurrentClaimStore reproduces the TLA+ MC_hunt_ambiguous_return
// trace: worker 1's ReturnFiringTriggerFireToWaiting commits on the DB, then
// returns a wire error; before worker 1's retry fires, worker 2 claims the fire
// (attempts=3) and begins delivery. With the attempts fence on
// ReturnFiringTriggerFireToWaiting, worker 1's retry affects 0 rows and leaves
// worker 2's firing row untouched.
type ambiguousReturnConcurrentClaimStore struct {
	store.TriggerStore
	onFirstReturn func(ctx context.Context) error
	triggered     atomic.Bool
}

func (s *ambiguousReturnConcurrentClaimStore) ReturnFiringTriggerFireToWaiting(ctx context.Context, id string, expectedAttempts int, errMsg string) (bool, error) {
	if s.triggered.CompareAndSwap(false, true) {
		if _, err := s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg); err != nil {
			return false, err
		}
		if s.onFirstReturn != nil {
			if err := s.onFirstReturn(ctx); err != nil {
				return false, err
			}
		}
		return false, errors.New("simulated post-commit transport error")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, expectedAttempts, errMsg)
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

	proto := store.TriggerFireClaimProtocolMarkerAware
	fire = &store.TriggerFire{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		TriggerID:     tr.ID,
		EventID:       ev.ID,
		Subject:       "s1",
		ActionType:    store.TriggerActionMessage,
		ExecutorKind:  "trigger_drainer",
		ClaimProtocol: &proto,
		LeaseUntil:    t0.Add(10 * time.Minute),
		StartedAt:     t0,
		CreatedAt:     t0,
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
// lease expires. Because delivery never started (BeforeDelivery runs strictly
// after the offline check), ReapExpiredTriggerFires reclaims it back to waiting
// (not failed), and the subsequent retry once the target comes online delivers
// it exactly once.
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
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			// Mirror deliverMessageAction: offline check runs BEFORE BeforeDelivery.
			if !online.Load() {
				return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
			}
			if req.BeforeDelivery != nil {
				if err := req.BeforeDelivery(fctx); err != nil {
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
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

	// Verify offline attempt left delivery_started_at unset.
	gotOutage, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotOutage.Status)
	assert.Nil(t, gotOutage.DeliveryStartedAt, "offline attempt must leave delivery_started_at unset")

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
	assert.NotNil(t, gotFinal.DeliveryStartedAt, "delivered fire must have delivery_started_at recorded")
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
			claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 3, t0.Add(15*time.Minute))
			if err != nil {
				return err
			}
			if !claimed {
				return errors.New("expected worker 2 to claim waiting fire")
			}
			started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 3, t0.Add(time.Second))
			if err != nil {
				return err
			}
			if !started {
				return errors.New("expected worker 2 to commit delivery marker")
			}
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
	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "fenced retry must not overwrite worker 2's firing row back to waiting")
	assert.Equal(t, 3, got.Attempts, "worker 2's attempt number must be preserved")
	assert.NotNil(t, got.DeliveryStartedAt, "worker 2's delivery marker must remain set")
	assert.False(t, res.Done, "fenced return on a non-terminal row must return retry, not Done")
	assert.Equal(t, int32(1), delivered.Load())
}

// TestHandleFireRetryItem_StaleStartDeliveryHijackNoDoubleDelivery reproduces
// the TLA+ MC_hunt_stale_start_hijack / MC_diag_placement_only_atmostonce
// trace: worker 1 claims attempt 2 and pauses before BeforeDelivery; its lease
// expires, the reaper reclaims to waiting, and worker 2 claims attempt 3 with a
// fresh lease. When stale worker 1 resumes and invokes BeforeDelivery, the
// attempts fence must reject it with FireStatusLeaseLost (0 deliveries from
// worker 1, worker 2's row untouched), and worker 2 delivers exactly once.
func TestHandleFireRetryItem_StaleStartDeliveryHijackNoDoubleDelivery(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	var clockMu sync.Mutex
	curNow := t0
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	w1EnteredFire := make(chan struct{})
	w1Resume := make(chan struct{})
	var delivered atomic.Int32
	var w1LeaseLost atomic.Bool

	core := &fakeRetryCore{
		fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
			if req.Attempts == 2 {
				close(w1EnteredFire)
				<-w1Resume
			}
			if req.BeforeDelivery != nil {
				if err := req.BeforeDelivery(fctx); err != nil {
					if req.Attempts == 2 {
						w1LeaseLost.Store(true)
					}
					return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
				}
			}
			delivered.Add(1)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-once"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item1 := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	w1ResCh := make(chan durablequeue.Result, 1)
	go func() {
		w1ResCh <- disp.HandleFireRetryItem(ctx, item1, nil)
	}()

	<-w1EnteredFire

	// Lease expires -> reaper reclaims to waiting.
	setNow(t0.Add(15 * time.Minute))
	reaped, err := cs.ReapExpiredTriggerFires(ctx, clock(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, reaped)

	// Worker 2 claims attempt 3 with a fresh lease (still in firing before delivery).
	claimed2, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 3, clock().Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed2)

	// Resume stale worker 1 while worker 2 holds a live lease on attempt 3.
	close(w1Resume)
	w1Res := <-w1ResCh
	assert.True(t, w1LeaseLost.Load(), "stale worker 1 must hit FireStatusLeaseLost on BeforeDelivery")
	assert.False(t, w1Res.Done, "worker 1 must not drop the queue item while attempt 3 is firing")
	assert.Equal(t, int32(0), delivered.Load(), "stale worker 1 must not deliver")

	// Verify worker 2's row is still firing with marker unset, then worker 2 delivers once.
	gotMid, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotMid.Status)
	assert.Equal(t, 3, gotMid.Attempts)
	assert.Nil(t, gotMid.DeliveryStartedAt, "stale worker 1 must not have hijacked worker 2's delivery marker")

	started2, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 3, clock().Add(time.Second))
	require.NoError(t, err)
	require.True(t, started2)
	delivered.Add(1)
	fin2, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-once", targetID, "", clock().Add(2*time.Second), 3)
	require.NoError(t, err)
	require.True(t, fin2)

	assert.Equal(t, int32(1), delivered.Load(), "at-most-once delivery must hold across hijack race")
}

// TestHandleFireRetryItem_CrashAfterMarkerBeforeDeliveryFailsNeverDoubleDelivers
// verifies that if a worker commits StartTriggerFireDelivery and crashes before
// FinishTriggerFire, the reaper marks the row failed (never reclaimed to
// waiting), preventing duplicate delivery.
func TestHandleFireRetryItem_CrashAfterMarkerBeforeDeliveryFailsNeverDoubleDelivers(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	// Worker commits pre-delivery marker then crashes before FinishTriggerFire.
	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, t0.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, t0.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, got.Status, "marker-set fire must fail on reap, never reclaim")
	assert.Equal(t, "hub restarted during fire", got.Error)
}

// TestHandleFireRetryItem_LeaseLostHasNoSideEffect verifies that when Core.Fire
// returns FireStatusLeaseLost, HandleFireRetryItem writes nothing to the row,
// flushes 0 trigger counters, and emits 0 fire-audit records.
func TestHandleFireRetryItem_LeaseLostHasNoSideEffect(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }

	tr, _, fire, _ := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: cs,
		Now:   clock,
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	assert.False(t, res.Done, "non-terminal row on LeaseLost must return retry, not Done")
	assert.False(t, res.RetryAt.IsZero())

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "LeaseLost must not mutate row status")
	assert.Nil(t, got.FinishedAt)
	assert.Equal(t, got.LeaseUntil, res.RetryAt, "fenced firing retry must wait until lease_until rather than hot-spinning at now")

	gotTr, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, gotTr.FireCount, "LeaseLost must not flush fire_count")
	assert.Equal(t, 0, gotTr.ErrorCount, "LeaseLost must not flush error_count")
}

// TestDispatcher_FirstPassBeforeDeliverySetsMarkerAndLeaseLostLeavesRowUntouched
// pins first-pass BeforeDelivery gate wiring (O4):
//  1. When Core.Fire invokes req.BeforeDelivery and delivers, delivery_started_at
//     is persisted on the finished trigger_fires row.
//  2. When Core.Fire returns FireStatusLeaseLost, the first-pass dispatcher does
//     not call FinishClaimedTriggerFire and leaves the row firing with 0 counters.
func TestDispatcher_FirstPassBeforeDeliverySetsMarkerAndLeaseLostLeavesRowUntouched(t *testing.T) {
	ctx := context.Background()

	seedFirstPassEvent := func(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, now time.Time) (*store.Trigger, *store.TriggerEvent, string) {
		t.Helper()
		targetID := uuid.NewString()
		trID := uuid.NewString()
		tr := &store.Trigger{
			ID:             trID,
			ProjectID:      projID,
			Name:           "first-pass-gate-" + trID[:8],
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hello","offline":"wait"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "s-first-pass",
			DedupKey:   "fp-dedup-" + uuid.NewString()[:8],
			Status:     store.TriggerEventStatusPending,
			OccurredAt: now,
			ReceivedAt: now,
			CreatedAt:  now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return tr, ev, targetID
	}

	t.Run("delivered first-pass fire sets delivery_started_at", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, ev, targetID := seedFirstPassEvent(t, cs, projID, epID, t0)

		var sawBeforeDelivery atomic.Bool
		core := &fakeRetryCore{
			fireFn: func(fctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				if req.BeforeDelivery != nil {
					sawBeforeDelivery.Store(true)
					if err := req.BeforeDelivery(fctx); err != nil {
						return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
					}
				}
				return hubfire.FireOutcome{Status: hubfire.FireStatusFired, TargetAgentID: targetID, ResultRef: "msg-fp-1"}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		raw, err := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		require.NoError(t, err)
		res := disp.HandleItem(ctx, durablequeue.Item{
			Seq:       1,
			Kind:      trigger.EventQueueKind,
			DedupKey:  ev.ID,
			ProjectID: projID,
			Payload:   raw,
		}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)
		assert.True(t, sawBeforeDelivery.Load(), "first-pass FireRequest must wire BeforeDelivery")

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{EventID: ev.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)
		assert.NotNil(t, fires.Items[0].DeliveryStartedAt, "first-pass delivered row must persist delivery_started_at")
	})

	t.Run("first-pass FireStatusLeaseLost leaves row firing and untouched", func(t *testing.T) {
		cs, projID, epID := setupRealFireRetryStore(t)
		t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		tr, ev, _ := seedFirstPassEvent(t, cs, projID, epID, t0)

		core := &fakeRetryCore{
			fireFn: func(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
				require.NotNil(t, req.BeforeDelivery, "first-pass FireRequest must wire BeforeDelivery")
				return hubfire.FireOutcome{Status: hubfire.FireStatusLeaseLost}
			},
		}

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Core:  core,
			Store: cs,
			Now:   func() time.Time { return t0 },
		})
		require.NoError(t, err)

		raw, err := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: ev.ID})
		require.NoError(t, err)
		res := disp.HandleItem(ctx, durablequeue.Item{
			Seq:       2,
			Kind:      trigger.EventQueueKind,
			DedupKey:  ev.ID,
			ProjectID: projID,
			Payload:   raw,
		}, nil)
		assert.True(t, res.Done)
		assert.NoError(t, res.Err)

		fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{EventID: ev.ID}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusFiring, fires.Items[0].Status, "first-pass LeaseLost must not finish the firing row")
		assert.Nil(t, fires.Items[0].FinishedAt)

		gotTr, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, gotTr.FireCount, "first-pass LeaseLost must not flush fire_count")
		assert.Equal(t, 0, gotTr.ErrorCount, "first-pass LeaseLost must not flush error_count")
	})
}
