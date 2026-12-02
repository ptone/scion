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

package entadapter

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func seedD5ReclaimFixture(t *testing.T, cs *CompositeStore, base time.Time, waitUntil time.Time) (projID, trID, evID, targetID string, fire *store.TriggerFire) {
	t.Helper()
	ctx := context.Background()
	projID = uuid.NewString()
	trID = uuid.NewString()
	evID = uuid.NewString()
	targetID = uuid.NewString()

	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "d5-reclaim-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"queue","queueTtlSeconds":3600}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	proto := store.TriggerFireClaimProtocolMarkerAware
	fire = &store.TriggerFire{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		TriggerID:     trID,
		EventID:       evID,
		Subject:       "s1",
		ActionType:    store.TriggerActionMessage,
		ExecutorKind:  "trigger_drainer",
		ClaimProtocol: &proto,
		LeaseUntil:    base.Add(10 * time.Minute),
		StartedAt:     base,
		CreatedAt:     base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return projID, trID, evID, targetID, fire
}

type d5ReapLogEntry struct {
	firesReaped int64
	reconciled  int64
	reclaimed   int64
	expired     int64
	failed      int64
}

type d5ReapLogCapture struct {
	mu      sync.Mutex
	entries []d5ReapLogEntry
}

func (h *d5ReapLogCapture) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *d5ReapLogCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "trigger: reaped expired trigger fires" {
		return nil
	}
	var e d5ReapLogEntry
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "fires_reaped":
			e.firesReaped = a.Value.Int64()
		case "reconciled":
			e.reconciled = a.Value.Int64()
		case "reclaimed":
			e.reclaimed = a.Value.Int64()
		case "expired":
			e.expired = a.Value.Int64()
		case "failed":
			e.failed = a.Value.Int64()
		}
		return true
	})
	h.mu.Lock()
	h.entries = append(h.entries, e)
	h.mu.Unlock()
	return nil
}
func (h *d5ReapLogCapture) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *d5ReapLogCapture) WithGroup(_ string) slog.Handler      { return h }

func captureD5ReapLogs(t *testing.T) *d5ReapLogCapture {
	t.Helper()
	h := &d5ReapLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// TestClaimWaitingTriggerFire_SetsExecutorKind verifies that
// ClaimWaitingTriggerFire writes executor_kind='trigger_retry_drainer' and
// claim_protocol=2 so ReapExpiredTriggerFires can distinguish retry-drainer
// marker-aware claims from first-pass and pre-marker claims.
func TestClaimWaitingTriggerFire_SetsExecutorKind(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Equal(t, store.TriggerFireExecutorKindTriggerRetryDrainer, got.ExecutorKind)
	assert.Equal(t, 2, got.Attempts)
	require.NotNil(t, got.ClaimProtocol)
	assert.Equal(t, store.TriggerFireClaimProtocolMarkerAware, *got.ClaimProtocol)
	assert.Nil(t, got.DeliveryStartedAt)
}

// TestStartTriggerFireDelivery_CASPredicates verifies every CAS guard on
// StartTriggerFireDelivery: live lease, status=firing, matching attempts,
// delivery_started_at IS NULL, and claim_protocol=2.
func TestStartTriggerFireDelivery_CASPredicates(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	// Waiting row (not firing) -> 0 rows.
	ok, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 1, base.Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "waiting fire must fail StartTriggerFireDelivery")

	// Claim attempt 2 with lease until base+10m.
	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	// Stale attempts (attempts=1 != 2) -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 1, base.Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "stale attempts must fail StartTriggerFireDelivery")

	// Expired lease (now == lease_until) -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "expired lease must fail StartTriggerFireDelivery")

	// Valid live lease + matching attempts + marker nil + claim_protocol=2 -> 1 row.
	startAt := base.Add(2 * time.Minute)
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, startAt)
	require.NoError(t, err)
	assert.True(t, ok)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	require.NotNil(t, got.DeliveryStartedAt)
	assert.Equal(t, startAt, got.DeliveryStartedAt.UTC())

	// Second call when marker is already set -> 0 rows.
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(3*time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "already-marked fire must fail StartTriggerFireDelivery")

	// Old-protocol claim (claim_protocol IS NULL) -> 0 rows.
	uid, err := uuid.Parse(fire.ID)
	require.NoError(t, err)
	_, err = cs.TriggerStore.client.TriggerFire.UpdateOneID(uid).
		ClearDeliveryStartedAt().
		ClearClaimProtocol().
		Save(ctx)
	require.NoError(t, err)
	ok, err = cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(3*time.Minute))
	require.NoError(t, err)
	assert.False(t, ok, "claim_protocol NULL must fail StartTriggerFireDelivery")
}

// TestReturnFiringTriggerFireToWaiting_AttemptsFenceAndClearsMarker verifies
// that ReturnFiringTriggerFireToWaiting enforces attempts=expectedAttempts,
// clears delivery_started_at atomically, and keeps lease_until non-null.
func TestReturnFiringTriggerFireToWaiting_AttemptsFenceAndClearsMarker(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, 2, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// Stale attempt 1 -> 0 rows, row stays firing with marker intact.
	returned, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 1, "stale return")
	require.NoError(t, err)
	assert.False(t, returned, "stale attempts must fail ReturnFiringTriggerFireToWaiting")

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.NotNil(t, got.DeliveryStartedAt)

	// Matching attempt 2 -> 1 row, clears delivery_started_at atomically, keeps lease_until non-null.
	returned, err = cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 2, "target not running")
	require.NoError(t, err)
	assert.True(t, returned)

	got, err = cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
	assert.Nil(t, got.DeliveryStartedAt, "ReturnToWaiting must clear delivery_started_at atomically")
	assert.False(t, got.LeaseUntil.IsZero(), "lease_until must remain non-null")
}

// TestFinishTriggerFire_AttemptsFence verifies that FinishTriggerFire enforces
// attempts=expectedAttempts when supplied so a stale worker cannot finish a
// newer attempt's row.
func TestFinishTriggerFire_AttemptsFence(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, targetID, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	// Stale attempt 1 -> 0 rows.
	finished, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-stale", targetID, "", base.Add(time.Minute), 1)
	require.NoError(t, err)
	assert.False(t, finished, "stale attempts must fail FinishClaimedTriggerFire")

	// Matching attempt 2 -> 1 row.
	finished, err = cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-ok", targetID, "", base.Add(2*time.Minute), 2)
	require.NoError(t, err)
	assert.True(t, finished)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got.Status)
	assert.Equal(t, "msg-ok", got.ResultRef)
}

// TestReapExpiredTriggerFires_ReclaimsUndeliveredRetryFire verifies that an
// expired-lease retry-drainer firing row whose delivery marker was never set
// and whose TTL is still live is reclaimed back to waiting without flushing
// terminal trigger counters, and logs reclaimed=1.
func TestReapExpiredTriggerFires_ReclaimsUndeliveredRetryFire(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	logs := captureD5ReapLogs(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, trID, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, got.Status, "undelivered retry fire with live TTL must be reclaimed to waiting")
	assert.Equal(t, "reclaimed: delivery never started", got.Error)
	assert.False(t, got.LeaseUntil.IsZero(), "lease_until must remain non-null")
	assert.Nil(t, got.FinishedAt)

	tr, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 0, tr.FireCount, "reclaim is not a terminal outcome and must not flush fire_count")
	assert.Equal(t, 0, tr.ErrorCount, "reclaim is not a terminal outcome and must not flush error_count")

	logs.mu.Lock()
	entries := append([]d5ReapLogEntry(nil), logs.entries...)
	logs.mu.Unlock()
	require.Len(t, entries, 1)
	assert.Equal(t, int64(1), entries[0].firesReaped)
	assert.Equal(t, int64(1), entries[0].reclaimed)
	assert.Equal(t, int64(0), entries[0].failed)
}

// TestReapExpiredTriggerFires_TTLElapsedRetryFireGoesExpired verifies that an
// expired-lease retry-drainer firing row whose delivery marker was never set
// and whose offline-queue wait_until TTL has elapsed transitions to expired
// rather than being reclaimed to waiting or marked failed.
func TestReapExpiredTriggerFires_TTLElapsedRetryFireGoesExpired(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, trID, evID, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(12*time.Minute))

	// Attach an active unbound subject claim to verify the expired reap branch releases it (O9).
	sc, existing, err := cs.ClaimTriggerSubject(ctx, trID, 0, "s1", evID, fire.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	require.NotNil(t, sc)

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusExpired, got.Status, "TTL-elapsed undelivered retry fire must transition to expired")
	assert.NotNil(t, got.FinishedAt)

	gotClaim, err := cs.TriggerStore.client.TriggerSubjectClaim.Get(ctx, uuid.MustParse(sc.ID))
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectClaimStateReleased, gotClaim.State, "expired reap branch must release active unbound subject claim")
	assert.NotNil(t, gotClaim.ReleasedAt)

	tr, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, tr.FireCount, "expired reap must flush trigger fire_count once")
	assert.Equal(t, store.TriggerFireStatusExpired, tr.LastFireStatus)
	assert.Equal(t, "offline queue expired", tr.LastFireError)

	// Second reap must not double-flush counters.
	reaped2, err := cs.ReapExpiredTriggerFires(ctx, base.Add(20*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 0, reaped2)
	tr2, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 1, tr2.FireCount, "second reap must not flush fire_count again")
	assert.Equal(t, tr.ErrorCount, tr2.ErrorCount, "second reap must not flush error_count again")
}

// TestReapExpiredTriggerFires_ReclaimGuardrails verifies that
// ReapExpiredTriggerFires NEVER reclaims:
//  1. old-protocol claims (claim_protocol IS NULL),
//  2. retry-drainer claims with delivery_started_at set,
//  3. first-pass executor_kind claims (trigger_drainer),
//  4. claims with a bound subject claim (reconciled to fired instead).
func TestReapExpiredTriggerFires_ReclaimGuardrails(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	// 1. Old-protocol retry-drainer claim (claim_protocol IS NULL) -> failed, never reclaimed.
	_, _, _, _, oldProtoFire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
	claimed, err := cs.ClaimWaitingTriggerFire(ctx, oldProtoFire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	uidOld, err := uuid.Parse(oldProtoFire.ID)
	require.NoError(t, err)
	_, err = cs.TriggerStore.client.TriggerFire.UpdateOneID(uidOld).ClearClaimProtocol().Save(ctx)
	require.NoError(t, err)

	// 2. Marker-set retry-drainer claim (delivery_started_at != NULL) -> failed, never reclaimed.
	_, _, _, _, markedFire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
	claimed, err = cs.ClaimWaitingTriggerFire(ctx, markedFire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	started, err := cs.StartTriggerFireDelivery(ctx, markedFire.ID, 2, base.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, started)

	// 3. First-pass claim (executor_kind = trigger_drainer, claim_protocol = 2, marker NULL) -> failed, never reclaimed.
	projID := uuid.NewString()
	trID := uuid.NewString()
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "first-pass-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + uuid.NewString() + `","message":"hi"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))
	proto := store.TriggerFireClaimProtocolMarkerAware
	firstPassFire := &store.TriggerFire{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		TriggerID:     trID,
		EventID:       uuid.NewString(),
		Subject:       "s1",
		ActionType:    store.TriggerActionMessage,
		ExecutorKind:  "trigger_drainer",
		ClaimProtocol: &proto,
		LeaseUntil:    base.Add(10 * time.Minute),
		StartedAt:     base,
		CreatedAt:     base,
	}
	ok, _, err := cs.ClaimTriggerFire(ctx, firstPassFire)
	require.NoError(t, err)
	require.True(t, ok)

	// 4. Retry-drainer claim with a bound subject claim -> reconciled to fired, never reclaimed.
	projID2, trID2, evID2, _, boundFire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
	claimed, err = cs.ClaimWaitingTriggerFire(ctx, boundFire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)
	agentID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projID2, Name: "p2-" + projID2[:8], Slug: "p2-" + projID2[:8]}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		ProjectID: projID2,
		Name:      "bound-agent-" + agentID[:8],
		Slug:      "bound-agent-" + agentID[:8],
		Phase:     string(state.PhaseRunning),
	}))
	sc, existing, err := cs.ClaimTriggerSubject(ctx, trID2, 0, "s1", evID2, boundFire.ID, base, base.Add(-5*time.Minute))
	require.NoError(t, err)
	require.Nil(t, existing)
	bound, err := cs.BindTriggerSubjectClaim(ctx, sc.ID, boundFire.ID, agentID, base.Add(time.Second))
	require.NoError(t, err)
	require.True(t, bound)

	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
	require.NoError(t, err)
	assert.Equal(t, 4, reaped)

	gotOld, err := cs.GetTriggerFire(ctx, oldProtoFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotOld.Status, "old-protocol claim must never be reclaimed")

	gotMarked, err := cs.GetTriggerFire(ctx, markedFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotMarked.Status, "marker-set retry claim must never be reclaimed")

	gotFirstPass, err := cs.GetTriggerFire(ctx, firstPassFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotFirstPass.Status, "first-pass claim must never be reclaimed")

	gotBound, err := cs.GetTriggerFire(ctx, boundFire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, gotBound.Status, "bound-claim fire must reconcile to fired, not reclaim")
	assert.Equal(t, agentID, gotBound.TargetAgentID)
}
