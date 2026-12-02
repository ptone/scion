//go:build !no_sqlite

package entadapter

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func derefClaimProto(p *int16) any {
	if p == nil {
		return nil
	}
	return *p
}

// oldBinaryClaimWaiting executes the exact pre-#10607 ClaimWaitingTriggerFire
// UPDATE (base a3457825): sets status=firing, lease_until, attempts, and clears
// finished_at, without touching claim_protocol, executor_kind, or
// delivery_started_at.
func oldBinaryClaimWaiting(ctx context.Context, cs *CompositeStore, fireID string, attempts int, leaseUntil time.Time) (bool, error) {
	uid := uuid.MustParse(fireID)
	n, err := cs.TriggerStore.client.TriggerFire.Update().
		Where(triggerfire.IDEQ(uid), triggerfire.StatusEQ(store.TriggerFireStatusWaiting)).
		SetStatus(store.TriggerFireStatusFiring).
		SetLeaseUntil(leaseUntil.UTC()).
		ClearFinishedAt().
		SetAttempts(attempts).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// oldBinaryReturnWaiting executes the pre-#10607 ReturnFiringTriggerFireToWaiting
// UPDATE (base a3457825): unfenced by attempts, does not touch claim_protocol,
// executor_kind, or delivery_started_at.
func oldBinaryReturnWaiting(ctx context.Context, cs *CompositeStore, fireID, errMsg string) (bool, error) {
	uid := uuid.MustParse(fireID)
	u := cs.TriggerStore.client.TriggerFire.Update().
		Where(triggerfire.IDEQ(uid), triggerfire.StatusEQ(store.TriggerFireStatusFiring)).
		SetStatus(store.TriggerFireStatusWaiting).
		ClearFinishedAt()
	if errMsg != "" {
		u.SetError(errMsg)
	} else {
		u.ClearError()
	}
	n, err := u.Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// TestReapExpiredTriggerFires_OldBinaryClaimAfterNewReturnNeverReclaimed adopts
// the R1 blind-review probe as a fixed regression test: a row a marker-aware
// binary claimed and returned to waiting must clear claim_protocol (and
// claim-scoped executor_kind) so a subsequent pre-#10607 binary claim (which
// does not touch claim_protocol or executor_kind) is NEVER reclaimed by a new
// reaper after it may have delivered.
func TestReapExpiredTriggerFires_OldBinaryClaimAfterNewReturnNeverReclaimed(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	// New binary retry attempt 2: offline, returned to waiting.
	ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 2, "target not running")
	require.NoError(t, err)
	require.True(t, ok)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	t.Logf("after new-binary return: status=%s claim_protocol=%v executor=%q", got.Status, derefClaimProto(got.ClaimProtocol), got.ExecutorKind)
	assert.Nil(t, got.ClaimProtocol, "ProtocolImpliesHeldByNewClaim: waiting row must clear claim_protocol")
	assert.Empty(t, got.ExecutorKind, "waiting row must clear claim-scoped executor_kind")

	// Old binary retry attempt 3: base ClaimWaitingTriggerFire update shape.
	ok, err = oldBinaryClaimWaiting(ctx, cs, fire.ID, 3, base.Add(20*time.Minute))
	require.NoError(t, err)
	require.True(t, ok)
	// Old binary delivers (no marker write), then stops/crashes before Finish.

	reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(25*time.Minute), 100)
	require.NoError(t, err)
	require.Equal(t, 1, reaped)

	got, err = cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	t.Logf("after reap: status=%s error=%q", got.Status, got.Error)
	require.Equal(t, store.TriggerFireStatusFailed, got.Status,
		"old-binary claim (possibly delivered) must fail on reap, never reclaim to waiting")
}

// TestProtocolImpliesHeldByNewClaim_AllClaimEndingPaths verifies Amendment A2's
// per-claim clearing discipline across every non-terminal claim-ending path:
//  1. ParkTriggerFireWaiting (firing -> waiting)
//  2. ReturnFiringTriggerFireToWaiting (firing -> waiting)
//  3. ReapExpiredTriggerFires reclaim branch (firing -> waiting) + subsequent old-binary claim
//  4. DeferTriggerFire (firing -> deferred)
//  5. ClaimTriggerFireCoalescing create-coalescing (new coalescing row)
func TestProtocolImpliesHeldByNewClaim_AllClaimEndingPaths(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("ParkTriggerFireWaiting clears claim_protocol and executor_kind", func(t *testing.T) {
		_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
		assert.Nil(t, got.ClaimProtocol, "ParkTriggerFireWaiting must clear claim_protocol")
		assert.Empty(t, got.ExecutorKind, "ParkTriggerFireWaiting must clear claim-scoped executor_kind")
	})

	t.Run("ReturnFiringTriggerFireToWaiting clears claim_protocol and executor_kind", func(t *testing.T) {
		_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
		ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
		require.NoError(t, err)
		require.True(t, ok)

		ok, err = cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 2, "target not running")
		require.NoError(t, err)
		require.True(t, ok)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
		assert.Nil(t, got.ClaimProtocol, "ReturnFiringTriggerFireToWaiting must clear claim_protocol")
		assert.Empty(t, got.ExecutorKind, "ReturnFiringTriggerFireToWaiting must clear claim-scoped executor_kind")
	})

	t.Run("ReaperReclaim clears claim_protocol and executor_kind so old binary claim is never reclaimed", func(t *testing.T) {
		_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))
		ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
		require.NoError(t, err)
		require.True(t, ok)

		reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(15*time.Minute), 100)
		require.NoError(t, err)
		require.Equal(t, 1, reaped)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusWaiting, got.Status)
		assert.Nil(t, got.ClaimProtocol, "ReaperReclaim must clear claim_protocol")
		assert.Empty(t, got.ExecutorKind, "ReaperReclaim must clear claim-scoped executor_kind")

		// Subsequent old-binary claim crashes after delivery -> reaper MUST fail, never reclaim.
		ok, err = oldBinaryClaimWaiting(ctx, cs, fire.ID, 3, base.Add(25*time.Minute))
		require.NoError(t, err)
		require.True(t, ok)

		reaped, err = cs.ReapExpiredTriggerFires(ctx, base.Add(30*time.Minute), 100)
		require.NoError(t, err)
		require.Equal(t, 1, reaped)

		got, err = cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusFailed, got.Status,
			"old-binary claim after reaper reclaim must fail on reap, never reclaim to waiting")
	})

	t.Run("DeferTriggerFire clears claim_protocol", func(t *testing.T) {
		projID := uuid.NewString()
		trID := uuid.NewString()
		evID := uuid.NewString()
		proto := store.TriggerFireClaimProtocolMarkerAware
		fire := &store.TriggerFire{
			ID:            uuid.NewString(),
			ProjectID:     projID,
			TriggerID:     trID,
			EventID:       evID,
			Subject:       "s-defer",
			ActionType:    store.TriggerActionDispatchAgent,
			ExecutorKind:  "trigger_drainer",
			ClaimProtocol: &proto,
			LeaseUntil:    base.Add(10 * time.Minute),
			StartedAt:     base,
			CreatedAt:     base,
		}
		claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)

		deferred, err := cs.DeferTriggerFire(ctx, fire.ID, base.Add(time.Second), base.Add(30*time.Second), base.Add(10*time.Minute), "launching")
		require.NoError(t, err)
		require.True(t, deferred)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusDeferred, got.Status)
		assert.Nil(t, got.ClaimProtocol, "DeferTriggerFire must clear claim_protocol")
	})

	t.Run("ClaimTriggerFireCoalescing new coalescing row leaves claim_protocol nil", func(t *testing.T) {
		projID := uuid.NewString()
		trID := uuid.NewString()
		evID := uuid.NewString()
		proto := store.TriggerFireClaimProtocolMarkerAware
		fire := &store.TriggerFire{
			ID:            uuid.NewString(),
			ProjectID:     projID,
			TriggerID:     trID,
			EventID:       evID,
			Subject:       "s-coal",
			ActionType:    store.TriggerActionMessage,
			ExecutorKind:  "trigger_drainer",
			ClaimProtocol: &proto,
			LeaseUntil:    base.Add(10 * time.Minute),
			StartedAt:     base,
			CreatedAt:     base,
		}
		claimed, promoted, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, fire, "coalesced", base, base.Add(time.Minute))
		require.NoError(t, err)
		require.True(t, claimed)
		require.False(t, promoted)

		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerFireStatusCoalescing, got.Status)
		assert.Nil(t, got.ClaimProtocol, "coalescing row must not carry claim_protocol=2 before promotion")
	})
}

type oracleWorkerPhase int

const (
	workerPhaseClaimed oracleWorkerPhase = iota
	workerPhaseMarkerSet
	workerPhaseDelivered
	workerPhasePendingAmbiguousReturn
	workerPhaseDone
)

type oracleWorker struct {
	id      int
	isOld   bool
	attempt int
	phase   oracleWorkerPhase
}

// TestTriggerFireD5Reclaim_InterleavingPropertyOracle implements the base §4
// and Amendment A2 §3 Go property oracle over claim/start/fire/return/crash/reap
// interleavings against the real SQLite store, including an old-binary actor
// (that touches neither claim_protocol, executor_kind, nor delivery_started_at
// and can stop at any point).
//
// Invariants checked after every step:
//  1. AtMostOnceDelivery: deliveredCount <= 1.
//  2. ProtocolImpliesHeldByNewClaim:
//     - status in {waiting, deferred, coalescing} => claim_protocol IS NULL.
//     - status == firing && claim_protocol == 2 => current claim is NOT held by an old binary.
//  3. OldClaimNeverReclaimed: an old-binary claim is never reclaimed to waiting by the reaper.
//
// End-of-trace liveness check:
//  4. NoStrandedRetryDrainerFiring: advancing past lease_until and running the
//     reaper leaves no firing row; an undelivered live-TTL new-binary row is
//     reclaimed to waiting and deliverable.
func TestTriggerFireD5Reclaim_InterleavingPropertyOracle(t *testing.T) {
	ctx := context.Background()

	// Fixed deterministic trace mirroring specular-agent's R1 double-delivery
	// counterexample (MC_regression_r1_sticky_claim_protocol_atmostonce):
	// new claim -> new return -> old claim -> old deliver -> old crash ->
	// lease expire -> reap -> (must NOT reclaim; if reclaimed, next claim delivers #2).
	t.Run("R1_counterexample_shape_no_double_delivery", func(t *testing.T) {
		cs := newTestCompositeStore(t)
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		_, _, _, targetID, fire := seedD5ReclaimFixture(t, cs, base, base.Add(2*time.Hour))
		delivered := 0

		// Step 1: new binary claims attempt 2, observes offline, returns to waiting.
		ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, 2, "target not running")
		require.NoError(t, err)
		require.True(t, ok)

		// Step 2: old binary claims attempt 3 (leaves claim_protocol/executor_kind untouched).
		ok, err = oldBinaryClaimWaiting(ctx, cs, fire.ID, 3, base.Add(20*time.Minute))
		require.NoError(t, err)
		require.True(t, ok)

		// Check ProtocolImpliesHeldByNewClaim while old binary holds firing.
		got, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		if got.ClaimProtocol != nil && *got.ClaimProtocol == store.TriggerFireClaimProtocolMarkerAware {
			t.Fatalf("ProtocolImpliesHeldByNewClaim violated: old-binary claim inherited claim_protocol=2 (executor=%q)", got.ExecutorKind)
		}

		// Step 3: old binary delivers without writing marker, then crashes before Finish.
		delivered++

		// Step 4: lease expires and new reaper runs.
		reaped, err := cs.ReapExpiredTriggerFires(ctx, base.Add(25*time.Minute), 100)
		require.NoError(t, err)
		require.Equal(t, 1, reaped)

		// Step 5: if reaper wrongly reclaimed to waiting, another worker would claim and deliver #2.
		ok, err = cs.ClaimWaitingTriggerFire(ctx, fire.ID, 4, base.Add(35*time.Minute))
		require.NoError(t, err)
		if ok {
			started, sErr := cs.StartTriggerFireDelivery(ctx, fire.ID, 4, base.Add(26*time.Minute))
			require.NoError(t, sErr)
			if started {
				delivered++
				_, _ = cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-2", targetID, "", base.Add(26*time.Minute), 4)
			}
		}
		require.LessOrEqual(t, delivered, 1, "AtMostOnceDelivery violated: delivered=%d", delivered)
	})

	// Seeded randomized interleaving property oracle over 60 seeds.
	const numSeeds = 60
	const stepsPerSeed = 36

	cs := newTestCompositeStore(t)
	for seed := int64(1); seed <= numSeeds; seed++ {
		rng := rand.New(rand.NewSource(seed * 9973))
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		now := base
		waitUntil := base.Add(8 * time.Hour)
		_, _, _, targetID, fire := seedD5ReclaimFixture(t, cs, base, waitUntil)

		var (
			workers                 []*oracleWorker
			nextWorkerID            = 1
			deliveredCount          = 0
			currentClaimByOldBinary = false
			currentClaimAttempt     = 0
			trace                   []string
		)

		assertInvariants := func(stepDesc string) {
			t.Helper()
			trace = append(trace, stepDesc)
			if deliveredCount > 1 {
				t.Fatalf("seed=%d AtMostOnceDelivery violated (delivered=%d)\ntrace:\n%v", seed, deliveredCount, trace)
			}
			row, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			switch row.Status {
			case store.TriggerFireStatusWaiting, store.TriggerFireStatusDeferred, store.TriggerFireStatusCoalescing:
				if row.ClaimProtocol != nil {
					t.Fatalf("seed=%d ProtocolImpliesHeldByNewClaim violated: status=%s has claim_protocol=%d\ntrace:\n%v",
						seed, row.Status, *row.ClaimProtocol, trace)
				}
			case store.TriggerFireStatusFiring:
				if currentClaimByOldBinary && row.ClaimProtocol != nil && *row.ClaimProtocol == store.TriggerFireClaimProtocolMarkerAware {
					t.Fatalf("seed=%d ProtocolImpliesHeldByNewClaim violated: old-binary claim (attempt=%d) carries claim_protocol=2\ntrace:\n%v",
						seed, currentClaimAttempt, trace)
				}
			}
		}

		assertInvariants("init:parked_waiting")

		for step := 0; step < stepsPerSeed; step++ {
			row, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			if row.Status == store.TriggerFireStatusFired ||
				row.Status == store.TriggerFireStatusFailed ||
				row.Status == store.TriggerFireStatusExpired ||
				row.Status == store.TriggerFireStatusSkipped {
				break
			}

			// Pick an action uniformly across available categories.
			action := rng.Intn(8)
			switch action {
			case 0: // New-binary claim waiting
				nextAtt := row.Attempts + 1
				ok, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, nextAtt, now.Add(10*time.Minute))
				require.NoError(t, err)
				if ok {
					w := &oracleWorker{id: nextWorkerID, isOld: false, attempt: nextAtt, phase: workerPhaseClaimed}
					nextWorkerID++
					workers = append(workers, w)
					currentClaimByOldBinary = false
					currentClaimAttempt = nextAtt
					assertInvariants(fmt.Sprintf("step=%d new_claim(w=%d,att=%d)", step, w.id, nextAtt))
				}

			case 1: // Old-binary claim waiting (touches neither claim_protocol, executor_kind, nor marker)
				nextAtt := row.Attempts + 1
				ok, err := oldBinaryClaimWaiting(ctx, cs, fire.ID, nextAtt, now.Add(10*time.Minute))
				require.NoError(t, err)
				if ok {
					w := &oracleWorker{id: nextWorkerID, isOld: true, attempt: nextAtt, phase: workerPhaseClaimed}
					nextWorkerID++
					workers = append(workers, w)
					currentClaimByOldBinary = true
					currentClaimAttempt = nextAtt
					assertInvariants(fmt.Sprintf("step=%d old_claim(w=%d,att=%d)", step, w.id, nextAtt))
				}

			case 2: // Advance an active worker one step (start / deliver / finish)
				var active []*oracleWorker
				for _, w := range workers {
					if w.phase != workerPhaseDone {
						active = append(active, w)
					}
				}
				if len(active) == 0 {
					continue
				}
				w := active[rng.Intn(len(active))]
				switch w.phase {
				case workerPhaseClaimed:
					if w.isOld {
						// Old binary delivers without setting delivery_started_at.
						deliveredCount++
						w.phase = workerPhaseDelivered
						assertInvariants(fmt.Sprintf("step=%d old_deliver(w=%d,att=%d)", step, w.id, w.attempt))
					} else {
						// New binary commits StartTriggerFireDelivery before delivering.
						started, err := cs.StartTriggerFireDelivery(ctx, fire.ID, w.attempt, now)
						require.NoError(t, err)
						if started {
							w.phase = workerPhaseMarkerSet
							assertInvariants(fmt.Sprintf("step=%d new_start_delivery(w=%d,att=%d)", step, w.id, w.attempt))
						} else {
							// FireStatusLeaseLost -> worker aborts with 0 side effects.
							w.phase = workerPhaseDone
							assertInvariants(fmt.Sprintf("step=%d new_start_lease_lost(w=%d,att=%d)", step, w.id, w.attempt))
						}
					}
				case workerPhaseMarkerSet:
					deliveredCount++
					w.phase = workerPhaseDelivered
					assertInvariants(fmt.Sprintf("step=%d new_deliver(w=%d,att=%d)", step, w.id, w.attempt))
				case workerPhaseDelivered:
					if w.isOld {
						ok, err := cs.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-old", targetID, "", now)
						require.NoError(t, err)
						w.phase = workerPhaseDone
						assertInvariants(fmt.Sprintf("step=%d old_finish(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
					} else {
						ok, err := cs.FinishClaimedTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-new", targetID, "", now, w.attempt)
						require.NoError(t, err)
						w.phase = workerPhaseDone
						assertInvariants(fmt.Sprintf("step=%d new_finish(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
					}
				case workerPhasePendingAmbiguousReturn:
					// Retry of an ambiguously-committed ReturnFiringTriggerFireToWaiting.
					ok, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, w.attempt, "target not running")
					require.NoError(t, err)
					w.phase = workerPhaseDone
					if ok {
						currentClaimByOldBinary = false
					}
					assertInvariants(fmt.Sprintf("step=%d new_ambiguous_return_retry(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
				}

			case 3: // Offline return to waiting (including ambiguous-commit retry for new binary)
				var claimed []*oracleWorker
				for _, w := range workers {
					if w.phase == workerPhaseClaimed {
						claimed = append(claimed, w)
					}
				}
				if len(claimed) == 0 {
					continue
				}
				w := claimed[rng.Intn(len(claimed))]
				if w.isOld {
					// Old binary only returns if it is still the active claim (pre-existing #10579
					// two-old-binary ambiguous-return race is out of scope per A2 model note).
					if currentClaimByOldBinary && currentClaimAttempt == w.attempt && row.Status == store.TriggerFireStatusFiring {
						ok, err := oldBinaryReturnWaiting(ctx, cs, fire.ID, "target not running")
						require.NoError(t, err)
						w.phase = workerPhaseDone
						if ok {
							currentClaimByOldBinary = false
						}
						assertInvariants(fmt.Sprintf("step=%d old_return(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
					}
				} else {
					ok, err := cs.ReturnFiringTriggerFireToWaiting(ctx, fire.ID, w.attempt, "target not running")
					require.NoError(t, err)
					if ok {
						currentClaimByOldBinary = false
					}
					// 35% chance of ambiguous commit: DB committed, worker retries later.
					if ok && rng.Intn(100) < 35 {
						w.phase = workerPhasePendingAmbiguousReturn
						assertInvariants(fmt.Sprintf("step=%d new_return_ambiguous(w=%d,att=%d)", step, w.id, w.attempt))
					} else {
						w.phase = workerPhaseDone
						assertInvariants(fmt.Sprintf("step=%d new_return(w=%d,att=%d,ok=%v)", step, w.id, w.attempt, ok))
					}
				}

			case 4: // Worker crash / stop at any point
				var active []*oracleWorker
				for _, w := range workers {
					if w.phase != workerPhaseDone {
						active = append(active, w)
					}
				}
				if len(active) == 0 {
					continue
				}
				w := active[rng.Intn(len(active))]
				prevPhase := w.phase
				w.phase = workerPhaseDone
				assertInvariants(fmt.Sprintf("step=%d crash(w=%d,old=%v,att=%d,phase=%d)", step, w.id, w.isOld, w.attempt, prevPhase))

			case 5, 6: // Advance clock (small or past lease)
				if rng.Intn(2) == 0 {
					now = now.Add(2 * time.Minute)
				} else {
					now = now.Add(11 * time.Minute)
				}

			case 7: // Reaper runs
				wasOldClaim := currentClaimByOldBinary && row.Status == store.TriggerFireStatusFiring
				reaped, err := cs.ReapExpiredTriggerFires(ctx, now, 100)
				require.NoError(t, err)
				if reaped > 0 {
					after, gErr := cs.GetTriggerFire(ctx, fire.ID)
					require.NoError(t, gErr)
					if wasOldClaim && after.Status == store.TriggerFireStatusWaiting {
						t.Fatalf("seed=%d OldClaimNeverReclaimed violated: reaper reclaimed old-binary claim to waiting\ntrace:\n%v", seed, trace)
					}
					if after.Status != store.TriggerFireStatusFiring {
						currentClaimByOldBinary = false
					}
					assertInvariants(fmt.Sprintf("step=%d reap(n=%d,status=%s)", step, reaped, after.Status))
				}
			}
		}

		// End-of-trace liveness check: no retry-drainer firing row may remain
		// stranded beyond lease_until + reaper.
		finalRow, err := cs.GetTriggerFire(ctx, fire.ID)
		require.NoError(t, err)
		if finalRow.Status == store.TriggerFireStatusFiring {
			reapTime := finalRow.LeaseUntil.Add(time.Minute)
			if reapTime.Before(now) {
				reapTime = now.Add(time.Minute)
			}
			wasOld := currentClaimByOldBinary
			wasMarked := finalRow.DeliveryStartedAt != nil
			liveTTL := finalRow.WaitUntil == nil || finalRow.WaitUntil.After(reapTime)

			_, err := cs.ReapExpiredTriggerFires(ctx, reapTime, 100)
			require.NoError(t, err)

			afterReap, err := cs.GetTriggerFire(ctx, fire.ID)
			require.NoError(t, err)
			require.NotEqual(t, store.TriggerFireStatusFiring, afterReap.Status,
				"seed=%d stranded retry-drainer firing row after lease expiry + reap\ntrace:\n%v", seed, trace)
			if !wasOld && !wasMarked && liveTTL {
				require.Equal(t, store.TriggerFireStatusWaiting, afterReap.Status,
					"seed=%d undelivered live-TTL new-binary retry row must be reclaimed to waiting\ntrace:\n%v", seed, trace)
				require.Nil(t, afterReap.ClaimProtocol,
					"seed=%d ProtocolImpliesHeldByNewClaim violated after final reclaim", seed)
			}
			if wasOld {
				require.Equal(t, store.TriggerFireStatusFailed, afterReap.Status,
					"seed=%d OldClaimNeverReclaimed violated on final reap\ntrace:\n%v", seed, trace)
			}
		}
	}
}
