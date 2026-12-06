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

package hub

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func testServerWithClockHook(t *testing.T, clockNow *atomic.Pointer[time.Time]) (*Server, store.Store, *hubstorefakes.HookStore) {
	t.Helper()
	srv, base, hooked, fault := testServerWithStoreFault(t, func(inner store.Store, fault *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: fault,
			OnStoreClock: func(ctx context.Context) (time.Time, error) {
				if p := clockNow.Load(); p != nil {
					return *p, nil
				}
				return inner.StoreClock(ctx)
			},
		}
	})
	fault.Arm()
	srv.quotaService.store = hooked
	return srv, base, hooked
}

func setClock(clockNow *atomic.Pointer[time.Time], ts time.Time) {
	v := ts.UTC()
	clockNow.Store(&v)
}

func seedAgentWithBothReservations(t *testing.T, s store.Store, broker *store.RuntimeBroker, project *store.Project, name string, phase state.Phase, containerStatus string, runIntent store.RunIntent) *store.Agent {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	ag := &store.Agent{
		ID:              id,
		Slug:            name + "-" + id[:8],
		Name:            name,
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(phase),
		ContainerStatus: containerStatus,
		RunIntent:       runIntent,
		CreatedBy:       DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	if runIntent != "" {
		_, err := s.SetRunIntent(ctx, id, runIntent)
		require.NoError(t, err)
	}
	reloaded, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	reserveBrokerSlot(t, s, broker, reloaded.ID)
	seedProjectRow(t, s, reloaded)
	return reloaded
}

// TestStalePreDispatchQuota_AdmissionCountBoundaries verifies deterministic
// StoreClock boundaries (Created+29m59s vs +30m00s vs +35m) for both
// max_agents_per_broker and max_agents_per_project without mutating agent.Phase
// or deleting the stale reservation row (ptone/scion#2028 PR 1).
func TestStalePreDispatchQuota_AdmissionCountBoundaries(t *testing.T) {
	ctx := context.Background()
	var clockNow atomic.Pointer[time.Time]
	srv, s, _ := testServerWithClockHook(t, &clockNow)
	disp := &quotaLifecycleDispatcher{}
	srv.SetDispatcher(disp)

	broker, project := newQuotaTestBrokerAndProject(t, s, "stale-bounds")
	setBrokerAgentCeiling(t, s, 1)
	setProjectAgentCeiling(t, s, 1)

	for _, phase := range []state.Phase{state.PhaseCreated, state.PhaseProvisioning} {
		t.Run(string(phase), func(t *testing.T) {
			b, p := newQuotaTestBrokerAndProject(t, s, "bounds-"+string(phase))
			p.GitRemote = "https://github.com/example/repo.git"
			require.NoError(t, s.UpdateProject(ctx, p))
			stale := seedAgentWithBothReservations(t, s, b, p, "stale-"+string(phase), phase, "", "")

			// At Created+29m59s: still counted -> both broker and project Reserve reject at cap 1.
			setClock(&clockNow, stale.Created.Add(stalePreDispatchGrace-time.Second))
			_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, uuid.NewString())
			assert.ErrorIs(t, err, store.ErrQuotaExceeded, "broker cap must reject at Created+29m59s")
			_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, uuid.NewString())
			assert.ErrorIs(t, err, store.ErrQuotaExceeded, "project cap must reject at Created+29m59s")

			// At Created+30m00s: excluded from count -> new admission succeeds on both limits.
			setClock(&clockNow, stale.Created.Add(stalePreDispatchGrace))
			newBrokerResID := uuid.NewString()
			created, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, newBrokerResID)
			require.NoError(t, err, "broker cap must admit at Created+30m00s")
			assert.True(t, created)
			srv.quotaService.Release(ctx, store.LimitMaxAgentsPerBroker, newBrokerResID)

			newProjResID := uuid.NewString()
			created, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, newProjResID)
			require.NoError(t, err, "project cap must admit at Created+30m00s")
			assert.True(t, created)
			srv.quotaService.Release(ctx, store.LimitMaxAgentsPerProject, newProjResID)

			// At Created+35m: still excluded, phase untouched, and original reservation rows untouched.
			setClock(&clockNow, stale.Created.Add(35*time.Minute))
			newHTTP := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name: "fresh-" + string(phase), ProjectID: p.ID,
			})
			require.Equal(t, http.StatusCreated, newHTTP.Code, newHTTP.Body.String())

			gotStale, err := s.GetAgent(ctx, stale.ID)
			require.NoError(t, err)
			assert.Equal(t, string(phase), gotStale.Phase, "agent.Phase must not be mutated")
			assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, stale.ID), "PR 1 leaves stale broker reservation untouched")
			assert.True(t, hasProjectRow(t, s, stale.ID), "PR 1 leaves stale project reservation untouched")
		})
	}
	_ = broker
	_ = project
}

// TestStalePreDispatchQuota_ClaimLaunchLegacyAndProvisionOnly verifies all
// capacity-predicate branches in QuotaService.Reserve for both broker and
// project limits.
func TestStalePreDispatchQuota_ClaimLaunchLegacyAndProvisionOnly(t *testing.T) {
	ctx := context.Background()
	var clockNow atomic.Pointer[time.Time]
	srv, s, _ := testServerWithClockHook(t, &clockNow)
	setBrokerAgentCeiling(t, s, 1)
	setProjectAgentCeiling(t, s, 1)

	t.Run("persisted start claim at +35m keeps row counted", func(t *testing.T) {
		b, p := newQuotaTestBrokerAndProject(t, s, "claimed")
		ag := seedAgentWithBothReservations(t, s, b, p, "claimed-ag", state.PhaseProvisioning, "", "")
		_, err := s.ClaimAgentStart(ctx, ag.ID, "op-1", store.StartClaimCreate, "hub-1", time.Minute)
		require.NoError(t, err)

		setClock(&clockNow, ag.Created.Add(35*time.Minute))
		_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded, "live StartClaimID must keep broker slot counted past 30m")
		_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded, "live StartClaimID must keep project slot counted past 30m")
	})

	t.Run("active async launch at +35m keeps row counted", func(t *testing.T) {
		b, p := newQuotaTestBrokerAndProject(t, s, "launch")
		ag := seedAgentWithBothReservations(t, s, b, p, "launch-ag", state.PhaseProvisioning, "", "")
		_, err := s.BeginLaunchWithOptions(ctx, ag.ID, store.LaunchKindCreate, time.Hour, store.BeginLaunchOptions{})
		require.NoError(t, err)

		setClock(&clockNow, ag.Created.Add(35*time.Minute))
		_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded, "active LaunchState must keep broker slot counted past 30m")
		_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded, "active LaunchState must keep project slot counted past 30m")
	})

	t.Run("ProvisionOnly row excluded immediately at +0s", func(t *testing.T) {
		b, p := newQuotaTestBrokerAndProject(t, s, "provonly")
		ag := seedAgentWithBothReservations(t, s, b, p, "provonly-ag", state.PhaseCreated, "", store.RunIntentStopped)

		setClock(&clockNow, ag.Created)
		resB := uuid.NewString()
		created, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, resB)
		require.NoError(t, err)
		assert.True(t, created)
		srv.quotaService.Release(ctx, store.LimitMaxAgentsPerBroker, resB)

		resP := uuid.NewString()
		created, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, resP)
		require.NoError(t, err)
		assert.True(t, created)
		srv.quotaService.Release(ctx, store.LimitMaxAgentsPerProject, resP)
	})

	t.Run("legacy running + ContainerStatus=created + zero LastSeen", func(t *testing.T) {
		b, p := newQuotaTestBrokerAndProject(t, s, "legacy")
		ag := seedAgentWithBothReservations(t, s, b, p, "legacy-ag", state.PhaseRunning, "created", "")

		// At +29m59s: still counted.
		setClock(&clockNow, ag.Created.Add(stalePreDispatchGrace-time.Second))
		_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded)

		// At +30m00s: excluded from count.
		setClock(&clockNow, ag.Created.Add(stalePreDispatchGrace))
		resB := uuid.NewString()
		created, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, resB)
		require.NoError(t, err)
		assert.True(t, created)
		srv.quotaService.Release(ctx, store.LimitMaxAgentsPerBroker, resB)

		// Once LastSeen is recorded (e.g. heartbeat observed container), row counts again immediately.
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseRunning),
		}))
		_, err = srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, uuid.NewString())
		assert.ErrorIs(t, err, store.ErrQuotaExceeded, "running row with non-zero LastSeen must count")
	})
}

// TestStalePreDispatchQuota_LateFinalizeNeverLaunchesUncounted proves the PR 1
// safety invariant: because existing reservation rows are left untouched, a
// late submitAgentEnv on a >= 35m stale provisioning row retains both broker
// and project reservations and immediately counts against both caps once
// running.
func TestStalePreDispatchQuota_LateFinalizeNeverLaunchesUncounted(t *testing.T) {
	ctx := context.Background()
	var clockNow atomic.Pointer[time.Time]
	srv, s, _ := testServerWithClockHook(t, &clockNow)
	disp := &quotaLifecycleDispatcher{}
	srv.SetDispatcher(disp)

	b, p := newQuotaTestBrokerAndProject(t, s, "late-fin")
	p.GitRemote = "https://github.com/example/repo.git"
	require.NoError(t, s.UpdateProject(ctx, p))
	setBrokerAgentCeiling(t, s, 1)
	setProjectAgentCeiling(t, s, 1)

	ag := seedAgentWithBothReservations(t, s, b, p, "late-env-ag", state.PhaseProvisioning, "", "")
	setClock(&clockNow, ag.Created.Add(35*time.Minute))

	// Run both reconcilers twice: idempotent, counters never underflow, stale rows untouched.
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	srv.ReconcileStaleBrokerQuotaReservations(ctx)
	srv.ReconcileStaleProjectQuotaReservations(ctx)
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
	assert.True(t, hasProjectRow(t, s, ag.ID))
	assert.GreaterOrEqual(t, brokerReservationCount(t, s, b.ID), int64(1))
	assert.GreaterOrEqual(t, projectRowCount(t, s, p.ID), int64(1))

	// Late submitAgentEnv succeeds and the now-running agent still holds both reservations and blocks cap=1.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+p.ID+"/agents/"+ag.ID+"/env", map[string]any{
		"env": map[string]string{"FOO": "bar"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "late finalize must not leave agent uncounted on broker")
	assert.True(t, hasProjectRow(t, s, ag.ID), "late finalize must not leave agent uncounted on project")

	// A second agent must be rejected with 429 because the launched agent counts again.
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name: "blocked-after-late-fin", ProjectID: p.ID,
	})
	assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
}

// TestStalePreDispatchQuota_ConcurrentReserveClaimAndReconcile exercises real
// concurrency across QuotaService.Reserve, ClaimAgentStart, and both
// reconcilers under -race, verifying counters never underflow and cap=1 holds
// for new admissions.
func TestStalePreDispatchQuota_ConcurrentReserveClaimAndReconcile(t *testing.T) {
	ctx := context.Background()
	var clockNow atomic.Pointer[time.Time]
	srv, s, _ := testServerWithClockHook(t, &clockNow)
	setBrokerAgentCeiling(t, s, 1)
	setProjectAgentCeiling(t, s, 1)

	b, p := newQuotaTestBrokerAndProject(t, s, "conc")
	stale := seedAgentWithBothReservations(t, s, b, p, "stale-conc", state.PhaseProvisioning, "", "")
	setClock(&clockNow, stale.Created.Add(35*time.Minute))

	const contenders = 6
	var brokerWins, projectWins atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent new-admission contenders competing for the single live slot.
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id := uuid.NewString()
			if created, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, b.ID, store.QuotaScopeBroker, b.ID, id); err == nil && created {
				brokerWins.Add(1)
			}
			idP := uuid.NewString()
			if created, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerProject, DevUserID, store.QuotaScopeProject, p.ID, idP); err == nil && created {
				projectWins.Add(1)
			}
		}()
	}

	// Concurrent start claim on the stale row + concurrent reconcilers.
	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		_, _ = s.ClaimAgentStart(ctx, stale.ID, "conc-op", store.StartClaimCreate, "hub-1", time.Minute)
	}()
	go func() {
		defer wg.Done()
		<-start
		srv.ReconcileStaleBrokerQuotaReservations(ctx)
	}()
	go func() {
		defer wg.Done()
		<-start
		srv.ReconcileStaleProjectQuotaReservations(ctx)
	}()

	close(start)
	wg.Wait()

	// At most 1 contender may win each cap=1 slot (0 if ClaimAgentStart landed first).
	assert.LessOrEqual(t, brokerWins.Load(), int32(1), "broker cap=1 must never admit more than 1 contender")
	assert.LessOrEqual(t, projectWins.Load(), int32(1), "project cap=1 must never admit more than 1 contender")
	assert.GreaterOrEqual(t, brokerReservationCount(t, s, b.ID), int64(1), "broker reservation count must never underflow")
	assert.GreaterOrEqual(t, projectRowCount(t, s, p.ID), int64(1), "project reservation count must never underflow")
}
