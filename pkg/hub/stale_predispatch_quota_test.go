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
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalePreDispatchDispatcher records dispatch calls and can return custom
// container status or errors for finalize-env, workspace finalize, and start.
type stalePreDispatchDispatcher struct {
	createAgentDispatcher
	startCalls       atomic.Int32
	finalizeEnvCalls atomic.Int32
	createCalls      atomic.Int32
	provisionCalls   atomic.Int32
	startErr         error
	finalizeEnvErr   error
	createErr        error
	returnStatus     string
	returnPhase      string
	onStart          func(ctx context.Context, agent *store.Agent)
}

func (d *stalePreDispatchDispatcher) DispatchAgentProvision(_ context.Context, _ *store.Agent) error {
	d.provisionCalls.Add(1)
	return nil
}

func (d *stalePreDispatchDispatcher) DispatchAgentCreate(_ context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	d.createCalls.Add(1)
	if d.createErr != nil {
		return nil, d.createErr
	}
	if d.returnStatus != "" {
		agent.ContainerStatus = d.returnStatus
	}
	if d.returnPhase != "" {
		agent.Phase = d.returnPhase
	} else {
		agent.Phase = string(state.PhaseRunning)
	}
	return nil, nil
}

func (d *stalePreDispatchDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, _ string, _ bool) error {
	d.startCalls.Add(1)
	if d.onStart != nil {
		d.onStart(ctx, agent)
	}
	if d.startErr != nil {
		return d.startErr
	}
	if d.returnStatus != "" {
		agent.ContainerStatus = d.returnStatus
	}
	if d.returnPhase != "" {
		agent.Phase = d.returnPhase
	}
	return nil
}

func (d *stalePreDispatchDispatcher) DispatchFinalizeEnv(_ context.Context, agent *store.Agent, _ map[string]string) (*CreateDispatchResult, error) {
	d.finalizeEnvCalls.Add(1)
	if d.finalizeEnvErr != nil {
		return nil, d.finalizeEnvErr
	}
	if d.returnStatus != "" {
		agent.ContainerStatus = d.returnStatus
	}
	if d.returnPhase != "" {
		agent.Phase = d.returnPhase
	}
	return nil, nil
}

func reserveStaleProjectSlot(t *testing.T, s store.Store, project *store.Project, agentID string, createdAt time.Time) {
	t.Helper()
	def, err := s.GetLimitDefinitionByName(context.Background(), store.LimitMaxAgentsPerProject)
	require.NoError(t, err)
	_, err = s.CreateUsageReservation(context.Background(), &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         project.ID,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           project.ID,
		ResourceID:        agentID,
		Reserved:          1,
		CreatedAt:         createdAt,
	})
	require.NoError(t, err)
}

func reserveBrokerSlotAt(t *testing.T, s store.Store, broker *store.RuntimeBroker, agentID string, createdAt time.Time) {
	t.Helper()
	def, err := s.GetLimitDefinitionByName(context.Background(), store.LimitMaxAgentsPerBroker)
	require.NoError(t, err)
	_, err = s.CreateUsageReservation(context.Background(), &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         broker.ID,
		ScopeType:         store.QuotaScopeBroker,
		ScopeID:           broker.ID,
		ResourceID:        agentID,
		Reserved:          1,
		CreatedAt:         createdAt,
	})
	require.NoError(t, err)
}

// TestStalePreDispatchQuota_ReconcileReleasesAndDoesNotBackfill verifies
// ptone/scion#2028 Option A across both max_agents_per_broker and
// max_agents_per_project:
//   - stale created/provisioning rows (>= 30m, no claim, no launch) and
//     ProvisionOnly rows release their reservations WITHOUT mutating agent.Phase
//     and are NOT re-backfilled;
//   - fresh provisioning rows (< 30m) keep their reservations;
//   - legacy running + ContainerStatus="created" + zero LastSeen rows past 30m
//     release their reservations without mutating Phase, while one with a
//     non-zero LastSeen keeps its slot.
func TestStalePreDispatchQuota_ReconcileReleasesAndDoesNotBackfill(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	var clockNow atomic.Int64
	hook, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				return time.Unix(0, clockNow.Load()).UTC(), nil
			},
		}
	})
	_ = hook

	broker, project := newQuotaTestBrokerAndProject(t, s, "stale-pre")

	staleProv := newQuotaTestAgent(t, s, broker, project, "stale-prov", state.PhaseProvisioning)
	staleCreated := newQuotaTestAgent(t, s, broker, project, "stale-created", state.PhaseCreated)
	provOnly := newQuotaTestAgent(t, s, broker, project, "prov-only", state.PhaseCreated)
	_, err := s.SetRunIntent(ctx, provOnly.ID, store.RunIntentStopped)
	require.NoError(t, err)

	// Create legacyNeverStarted directly with ContainerStatus="created" and
	// zero LastSeen (UpdateAgentStatus would populate LastSeen).
	legacyNeverStarted := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "legacy-running-created",
		Name:            "legacy-running-created",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "created",
	}
	require.NoError(t, s.CreateAgent(ctx, legacyNeverStarted))

	liveRunningCreated := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "live-running-created",
		Name:            "live-running-created",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		ContainerStatus: "created",
		LastSeen:        time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, liveRunningCreated))

	// Read persisted Created timestamp so our simulated store clock is exact.
	storedProv, err := s.GetAgent(ctx, staleProv.ID)
	require.NoError(t, err)
	baseCreated := storedProv.Created.UTC()
	resAt := baseCreated

	for _, a := range []*store.Agent{staleProv, staleCreated, provOnly, legacyNeverStarted, liveRunningCreated} {
		reserveBrokerSlotAt(t, s, broker, a.ID, resAt)
		reserveStaleProjectSlot(t, s, project, a.ID, resAt)
	}

	// 1. Just before the 30m boundary (29m59s): staleProv, staleCreated,
	// legacyNeverStarted, and liveRunningCreated all KEEP their slots; only
	// provOnly (RunIntent=stopped, reservation >= 15m) is released.
	clockNow.Store(baseCreated.Add(stalePreDispatchGrace - time.Second).UnixNano())
	fault.Arm()
	srv.reconcileQuotaReservations(ctx)

	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, staleProv.ID), "provisioning at 29m59s must keep broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, staleProv.ID), "provisioning at 29m59s must keep project slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, staleCreated.ID), "created at 29m59s must keep broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, legacyNeverStarted.ID), "running+created at 29m59s must keep broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, liveRunningCreated.ID), "running+created with LastSeen must keep broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, provOnly.ID), "ProvisionOnly must release broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, provOnly.ID), "ProvisionOnly must release project slot")

	// 2. Exactly at the 30m boundary (plus 2s margin for per-row Created offsets):
	// staleProv, staleCreated, and legacyNeverStarted are all released and NOT
	// re-backfilled; their Phase is unchanged (Option A).
	clockNow.Store(baseCreated.Add(stalePreDispatchGrace + 2*time.Second).UnixNano())
	srv.reconcileQuotaReservations(ctx)
	// Second pass verifies idempotency (no re-backfill, no underflow).
	srv.reconcileQuotaReservations(ctx)

	for _, id := range []string{staleProv.ID, staleCreated.ID, provOnly.ID, legacyNeverStarted.ID} {
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id), "stale agent %s must not hold broker slot", id)
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "stale agent %s must not hold project slot", id)
	}
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, liveRunningCreated.ID), "running+created with LastSeen must keep broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, liveRunningCreated.ID), "running+created with LastSeen must keep project slot")
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID), "double reconcile must not underflow or backfill stale rows")

	// Option A invariant: agent.Phase is NOT mutated by reconcile.
	gotProv, err := s.GetAgent(ctx, staleProv.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseProvisioning), gotProv.Phase)
	gotCreated, err := s.GetAgent(ctx, staleCreated.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseCreated), gotCreated.Phase)
	gotLegacy, err := s.GetAgent(ctx, legacyNeverStarted.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotLegacy.Phase)
}

// TestStalePreDispatchQuota_ReconcileKeepsLiveDispatch_ClaimAndLaunch verifies
// that slow-but-live dispatches (StartClaimLive, StartClaimUnconfirmed after
// restart, or LaunchStateActive) are NEVER released by reconcile even when
// older than stalePreDispatchGrace (preserving #2011/#2014 safety).
func TestStalePreDispatchQuota_ReconcileKeepsLiveDispatch_ClaimAndLaunch(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	var clockNow atomic.Int64
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				return time.Unix(0, clockNow.Load()).UTC(), nil
			},
		}
	})

	broker, project := newQuotaTestBrokerAndProject(t, s, "live-disp")
	liveClaimed := newQuotaTestAgent(t, s, broker, project, "live-claimed", state.PhaseProvisioning)
	unconfirmedClaimed := newQuotaTestAgent(t, s, broker, project, "unconfirmed-claimed", state.PhaseCreated)
	asyncLaunching := newQuotaTestAgent(t, s, broker, project, "async-launching", state.PhaseProvisioning)

	_, err := s.ClaimAgentStart(ctx, liveClaimed.ID, "op-live", store.StartClaimCreate, "hub-a", 10*time.Minute)
	require.NoError(t, err)
	unconfClaim, err := s.ClaimAgentStart(ctx, unconfirmedClaimed.ID, "op-unconf", store.StartClaimCreate, "hub-a", 10*time.Minute)
	require.NoError(t, err)
	_, err = s.MarkStartUnconfirmed(ctx, unconfirmedClaimed.ID, unconfClaim.ID, "hub-a", 16*time.Minute)
	require.NoError(t, err)
	_, err = s.BeginLaunch(ctx, asyncLaunching.ID, store.LaunchKindCreate, 10*time.Minute)
	require.NoError(t, err)

	stored, err := s.GetAgent(ctx, liveClaimed.ID)
	require.NoError(t, err)
	for _, a := range []*store.Agent{liveClaimed, unconfirmedClaimed, asyncLaunching} {
		reserveBrokerSlotAt(t, s, broker, a.ID, stored.Created)
		reserveStaleProjectSlot(t, s, project, a.ID, stored.Created)
	}

	clockNow.Store(stored.Created.Add(2 * time.Hour).UnixNano())
	fault.Arm()
	srv.reconcileQuotaReservations(ctx)

	for _, id := range []string{liveClaimed.ID, unconfirmedClaimed.ID, asyncLaunching.ID} {
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id), "live dispatch %s must keep broker slot", id)
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "live dispatch %s must keep project slot", id)
	}
}

// TestStalePreDispatchQuota_ReconcileRaceWithConcurrentStartClaim verifies the
// atomic lock-and-check race: reconcile reads a stale created row, a concurrent
// start claims the row right before ReleaseReservationIfAgent runs, and the
// conditional store write refuses the release so the live start keeps its slot.
func TestStalePreDispatchQuota_ReconcileRaceWithConcurrentStartClaim(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	var clockNow atomic.Int64
	var targetID string
	var raced atomic.Bool

	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnStoreClock: func(context.Context) (time.Time, error) {
				return time.Unix(0, clockNow.Load()).UTC(), nil
			},
			OnReleaseReservationIfAgent: func(c context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
				if agentID == targetID && raced.CompareAndSwap(false, true) {
					// Simulate a concurrent start claiming the agent between
					// reconcile's read and its conditional release.
					_, claimErr := inner.ClaimAgentStart(c, agentID, "op-race", store.StartClaimUser, "hub-b", 10*time.Minute)
					require.NoError(t, claimErr)
				}
				return inner.ReleaseReservationIfAgent(c, limitDefID, agentID, cond)
			},
		}
	})

	broker, project := newQuotaTestBrokerAndProject(t, s, "race-claim")
	ag := newQuotaTestAgent(t, s, broker, project, "race-agent", state.PhaseCreated)
	targetID = ag.ID
	stored, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	reserveBrokerSlotAt(t, s, broker, ag.ID, stored.Created)
	reserveStaleProjectSlot(t, s, project, ag.ID, stored.Created)

	clockNow.Store(stored.Created.Add(2 * time.Hour).UnixNano())
	fault.Arm()
	srv.reconcileQuotaReservations(ctx)

	require.True(t, raced.Load(), "race hook must have fired")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "concurrent start claim must prevent broker slot release")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID), "concurrent start claim must prevent project slot release")
}

// TestStalePreDispatchQuota_ProvisionOnlySkipsCreateReservationAndReservesOnStart
// verifies that ProvisionOnly creates do not reserve broker/project quota,
// succeed even at cap, are not backfilled by reconcile, reserve on start (and
// enforce the cap with 429), and roll back Phase + reservations on start failure.
func TestStalePreDispatchQuota_ProvisionOnlySkipsCreateReservationAndReservesOnStart(t *testing.T) {
	ctx := context.Background()
	disp := &stalePreDispatchDispatcher{}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)
	setProjectAgentCeiling(t, s, 1)
	brokerID := project.DefaultRuntimeBrokerID
	broker, err := s.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)

	// Fill the single slot with an active running agent.
	occupant := newQuotaTestAgent(t, s, broker, project, "occupant", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, occupant.ID)
	reserveStaleProjectSlot(t, s, project, occupant.ID, time.Now().UTC())

	// ProvisionOnly create must succeed even when broker + project are at cap.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:          "prov-only-agent",
		ProjectID:     project.ID,
		ProvisionOnly: true,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var createResp CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
	provID := createResp.Agent.ID

	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, provID), "ProvisionOnly must not reserve broker quota")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, provID), "ProvisionOnly must not reserve project quota")

	// Reconcile must NOT backfill the ProvisionOnly agent.
	srv.reconcileQuotaReservations(ctx)
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, provID), "reconcile must not backfill ProvisionOnly broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, provID), "reconcile must not backfill ProvisionOnly project slot")

	// Starting the ProvisionOnly agent while at cap must fail with 429.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+provID+"/start", nil)
	assertBrokerQuotaExceeded(t, rec)

	// Free the occupant slot; now start with a failing broker dispatch must
	// write PhaseStarting during dispatch and roll back to created + release
	// both reservations on failure.
	srv.releaseBrokerQuota(ctx, occupant)
	srv.releaseProjectQuota(ctx, occupant)

	var phaseDuringDispatch string
	disp.onStart = func(c context.Context, a *store.Agent) {
		cur, gerr := s.GetAgent(c, a.ID)
		if gerr == nil {
			phaseDuringDispatch = cur.Phase
		}
	}
	disp.startErr = errors.New("broker start boom")
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+provID+"/start", nil)
	require.GreaterOrEqual(t, rec.Code, http.StatusBadGateway, rec.Body.String())
	assert.Equal(t, string(state.PhaseStarting), phaseDuringDispatch, "beginStartDispatch must mark created agent starting during dispatch")

	afterFail, err := s.GetAgent(ctx, provID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseCreated), afterFail.Phase, "failed start must roll back to created")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, provID), "failed start must release newly reserved broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, provID), "failed start must release newly reserved project slot")
}

// TestStalePreDispatchQuota_LateFinalizeEnvReReservesAndEnforcesCap verifies
// that a late POST .../env after the create-time reservation was released:
//   - returns 429 when the broker is at cap (without dispatching);
//   - re-reserves and rolls back on dispatch failure when capacity is free;
//   - does not coerce Phase to running when the broker reports ContainerStatus="created".
func TestStalePreDispatchQuota_LateFinalizeEnvReReservesAndEnforcesCap(t *testing.T) {
	ctx := context.Background()
	disp := &stalePreDispatchDispatcher{}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)
	broker, err := s.GetRuntimeBroker(ctx, project.DefaultRuntimeBrokerID)
	require.NoError(t, err)

	// Stale provisioning agent whose reservation has already been released.
	ag := newQuotaTestAgent(t, s, broker, project, "late-env", state.PhaseProvisioning)
	occupant := newQuotaTestAgent(t, s, broker, project, "late-env-occ", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, occupant.ID)

	envPath := "/api/v1/projects/" + project.ID + "/agents/" + ag.ID + "/env"
	rec := doRequest(t, srv, http.MethodPost, envPath, map[string]any{"env": map[string]string{"FOO": "bar"}})
	assertBrokerQuotaExceeded(t, rec)
	assert.Zero(t, disp.finalizeEnvCalls.Load(), "must not dispatch finalize-env when broker is at cap")

	// Free occupant; a definite finalize-env failure must roll back the re-reserved slots.
	srv.releaseBrokerQuota(ctx, occupant)
	disp.finalizeEnvErr = &ErrEnvStillMissing{Requirements: &RemoteEnvRequirementsResponse{Needs: []string{"EXTRA_KEY"}}}
	rec = doRequest(t, srv, http.MethodPost, envPath, map[string]any{"env": map[string]string{"FOO": "bar"}})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "failed finalize-env must roll back broker reservation")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID), "failed finalize-env must roll back project reservation")

	// Succeeding finalize-env with ContainerStatus="created" must keep the
	// reservation and must NOT coerce Phase to running.
	disp.finalizeEnvErr = nil
	disp.returnStatus = "created"
	disp.returnPhase = string(state.PhaseProvisioning)
	rec = doRequest(t, srv, http.MethodPost, envPath, map[string]any{"env": map[string]string{"FOO": "bar"}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "succeeded finalize-env must hold broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID), "succeeded finalize-env must hold project slot")
	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseProvisioning), got.Phase, "ContainerStatus=created must not be coerced to running")
}

// TestStalePreDispatchQuota_LateWorkspaceFinalizeReReservesAndEnforcesCap
// verifies that a late POST .../workspace/finalize after the create-time
// reservation was released re-reserves capacity, enforces the cap with 429,
// and rolls back newly reserved slots on dispatch failure.
func TestStalePreDispatchQuota_LateWorkspaceFinalizeReReservesAndEnforcesCap(t *testing.T) {
	ctx := context.Background()
	disp := &stalePreDispatchDispatcher{}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetDispatcher(disp)
	srv.SetStorage(newMockStorage("local"))
	setBrokerAgentCeiling(t, s, 1)
	broker, err := s.GetRuntimeBroker(ctx, project.DefaultRuntimeBrokerID)
	require.NoError(t, err)

	ag := newQuotaTestAgent(t, s, broker, project, "late-ws", state.PhaseProvisioning)
	occupant := newQuotaTestAgent(t, s, broker, project, "late-ws-occ", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, occupant.ID)

	wsPath := "/api/v1/agents/" + ag.ID + "/workspace/sync-to/finalize"
	body := map[string]any{"manifest": map[string]any{"files": []any{}}}

	rec := doRequest(t, srv, http.MethodPost, wsPath, body)
	assertBrokerQuotaExceeded(t, rec)
	assert.Zero(t, disp.createCalls.Load(), "must not dispatch workspace finalize when broker is at cap")

	// Free occupant; a definite dispatch refusal must roll back newly reserved slots.
	srv.releaseBrokerQuota(ctx, occupant)
	disp.createErr = &brokerStatusError{
		StatusCode: http.StatusServiceUnavailable,
		Body:       `{"error":{"code":"runtime_unavailable","message":"runtime unavailable"}}`,
	}
	rec = doRequest(t, srv, http.MethodPost, wsPath, body)
	require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "failed workspace finalize must roll back broker reservation")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID), "failed workspace finalize must roll back project reservation")

	// Succeeding dispatch re-reserves and keeps both slots.
	disp.createErr = nil
	rec = doRequest(t, srv, http.MethodPost, wsPath, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID), "succeeded workspace finalize must hold broker slot")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID), "succeeded workspace finalize must hold project slot")
}

// TestStalePreDispatchQuota_LifecycleNoBrokerRefusesStartAndRestart verifies
// that handleAgentLifecycle refuses start and restart for non-managed agents
// when no dispatcher or RuntimeBrokerID is available, instead of writing
// Phase=running without a confirmed container launch.
func TestStalePreDispatchQuota_LifecycleNoBrokerRefusesStartAndRestart(t *testing.T) {
	ctx := context.Background()
	for _, action := range []string{api.AgentActionStart, api.AgentActionRestart} {
		t.Run("no_broker/"+action, func(t *testing.T) {
			srv, s := testServer(t)
			srv.SetDispatcher(&stalePreDispatchDispatcher{})
			_, project := newQuotaTestBrokerAndProject(t, s, "nobrk-"+action)
			ag := &store.Agent{
				ID:        api.NewUUID(),
				Slug:      "nobrk-" + action,
				Name:      "nobrk-" + action,
				ProjectID: project.ID,
				Phase:     string(state.PhaseCreated),
			}
			require.NoError(t, s.CreateAgent(ctx, ag))

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/"+action, nil)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			got, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseCreated), got.Phase, "must not transition to running without a runtime broker")
		})
		t.Run("no_dispatcher/"+action, func(t *testing.T) {
			srv, s := testServer(t)
			broker, project := newQuotaTestBrokerAndProject(t, s, "nodisp-"+action)
			ag := newQuotaTestAgent(t, s, broker, project, "nodisp-"+action, state.PhaseCreated)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/"+action, nil)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			got, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseCreated), got.Phase, "must not transition to running without a dispatcher")
		})
	}
}

// TestStalePreDispatchQuota_WriteStartedStatusGuardsCreatedContainer verifies
// that writeStartedStatus does not coerce an unstarted ContainerStatus="created"
// broker response to PhaseRunning.
func TestStalePreDispatchQuota_WriteStartedStatusGuardsCreatedContainer(t *testing.T) {
	ctx := context.Background()
	disp := &stalePreDispatchDispatcher{
		returnStatus: "created",
		returnPhase:  string(state.PhaseCreated),
	}
	srv, s := testServer(t)
	srv.SetDispatcher(disp)
	broker, project := newQuotaTestBrokerAndProject(t, s, "guard-created")
	ag := newQuotaTestAgent(t, s, broker, project, "guard-created", state.PhaseStopped)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/start", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseCreated), got.Phase, "ContainerStatus=created must not be coerced to running by writeStartedStatus")
}
