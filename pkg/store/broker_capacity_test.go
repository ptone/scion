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

package store

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentHoldsBrokerCapacity_HeldAgentsDoNotCount(t *testing.T) {
	// A held agent is logically being deleted and must not count toward active
	// capacity even when ContainerStopFailed left Phase="running" or a queued
	// stop was present (ptone/scion#10610).
	for _, tc := range []struct {
		name  string
		agent *Agent
		want  bool
	}{
		{
			name:  "nil agent",
			agent: nil,
			want:  false,
		},
		{
			name:  "running non-held agent counts",
			agent: &Agent{Phase: string(state.PhaseRunning)},
			want:  true,
		},
		{
			name:  "running agent with failed delete still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), DeletionState: DeletionStateFailed},
			want:  true,
		},
		{
			name: "held agent with phase running (ContainerStopFailed) does not count",
			agent: &Agent{
				Phase:         string(state.PhaseRunning),
				DeletionState: DeletionStateHeld,
				DeletionCode:  DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "held agent with stop_queued does not count",
			agent: &Agent{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: ContainerStatusStopQueued,
				DeletionState:   DeletionStateHeld,
				DeletionCode:    DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "held retry in flight (deleting + capture_pending) does not count",
			agent: &Agent{
				Phase:         string(state.PhaseRunning),
				DeletionState: DeletionStateDeleting,
				DeletionCode:  DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "stopped non-held agent does not count",
			agent: &Agent{
				Phase: string(state.PhaseStopped),
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AgentHoldsBrokerCapacity(tc.agent))
		})
	}

	// AgentReleaseCond.NotCounted must allow releasing a held agent's
	// reservation even while Phase is still "running".
	heldRunning := &Agent{
		RunID:         "run-1",
		Phase:         string(state.PhaseRunning),
		DeletionState: DeletionStateHeld,
		DeletionCode:  DeletionCodeCapturePending,
	}
	cond := AgentReleaseCond{
		ExpectedRunID:    "run-1",
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	assert.True(t, cond.Holds(heldRunning), "NotCounted must hold for a held agent even when Phase=running")
}

func TestAgentHoldsBrokerCapacityAt_PreDispatchAndStaleRows(t *testing.T) {
	const grace = 30 * time.Minute
	created := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		agent *Agent
		now   time.Time
		grace time.Duration
		want  bool
	}{
		{
			name:  "nil agent",
			agent: nil,
			now:   created.Add(time.Hour),
			grace: grace,
			want:  false,
		},
		{
			name:  "capture hold overrides everything",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created, StartClaimID: "claim-1", LaunchState: LaunchStateActive, DeletionState: DeletionStateHeld, DeletionCode: DeletionCodeCapturePending},
			now:   created,
			grace: grace,
			want:  false,
		},
		{
			name:  "stop_queued always counts",
			agent: &Agent{Phase: string(state.PhaseStopped), ContainerStatus: ContainerStatusStopQueued, Created: created},
			now:   created.Add(time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "stopped phase never counts",
			agent: &Agent{Phase: string(state.PhaseStopped), Created: created, StartClaimID: "claim-1"},
			now:   created,
			grace: grace,
			want:  false,
		},
		{
			name:  "provisioning at Created+29m59s counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created},
			now:   created.Add(grace - time.Second),
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning at Created+30m00s does not count",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created},
			now:   created.Add(grace),
			grace: grace,
			want:  false,
		},
		{
			name:  "provisioning at Created+35m does not count",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created},
			now:   created.Add(35 * time.Minute),
			grace: grace,
			want:  false,
		},
		{
			name:  "created at Created+29m59s counts",
			agent: &Agent{Phase: string(state.PhaseCreated), Created: created},
			now:   created.Add(grace - time.Second),
			grace: grace,
			want:  true,
		},
		{
			name:  "created at Created+30m00s does not count",
			agent: &Agent{Phase: string(state.PhaseCreated), Created: created},
			now:   created.Add(grace),
			grace: grace,
			want:  false,
		},
		{
			name:  "ProvisionOnly (created + RunIntentStopped) does not count even at +0s",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, Created: created},
			now:   created,
			grace: grace,
			want:  false,
		},
		{
			name:  "ProvisionOnly with active start claim counts",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "stale provisioning with live start claim counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), StartClaimID: "claim-1", StartClaimKind: StartClaimCreate, Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "stale provisioning with stop-kind claim does not count",
			agent: &Agent{Phase: string(state.PhaseProvisioning), StartClaimID: "claim-stop", StartClaimKind: StartClaimStop, Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  false,
		},
		{
			name:  "stale provisioning with active launch counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), LaunchState: LaunchStateActive, Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "stale provisioning fails closed when grace <= 0",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created},
			now:   created.Add(2 * time.Hour),
			grace: 0,
			want:  true,
		},
		{
			name:  "stale provisioning fails closed when now is zero",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created},
			now:   time.Time{},
			grace: grace,
			want:  true,
		},
		{
			name:  "stale provisioning fails closed when Created is zero",
			agent: &Agent{Phase: string(state.PhaseProvisioning)},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "future Created clock skew fails closed (counts)",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: created.Add(5 * time.Minute)},
			now:   created,
			grace: grace,
			want:  true,
		},
		{
			name:  "legacy running + ContainerStatus=created + zero LastSeen at +29m59s counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: created},
			now:   created.Add(grace - time.Second),
			grace: grace,
			want:  true,
		},
		{
			name:  "legacy running + ContainerStatus=created + zero LastSeen at +30m00s does not count",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: created},
			now:   created.Add(grace),
			grace: grace,
			want:  false,
		},
		{
			name:  "legacy running + ContainerStatus=created + zero LastSeen with active claim counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "legacy running + ContainerStatus=created + non-zero LastSeen counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", LastSeen: created.Add(time.Minute), Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "normal running with empty ContainerStatus and zero LastSeen counts",
			agent: &Agent{Phase: string(state.PhaseRunning), Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
		{
			name:  "starting phase always counts regardless of age",
			agent: &Agent{Phase: string(state.PhaseStarting), Created: created},
			now:   created.Add(2 * time.Hour),
			grace: grace,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AgentHoldsBrokerCapacityAt(tc.agent, tc.now, tc.grace))
		})
	}
}

func TestAgentHoldsBrokerCapacityAt_AllHoursAndTimezones(t *testing.T) {
	const grace = 30 * time.Minute
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)

	zones := []*time.Location{time.UTC, la, tokyo}
	for hour := 0; hour < 24; hour++ {
		for _, minute := range []int{0, 30, 45, 59} {
			baseUTC := time.Date(2026, 12, 31, hour, minute, 0, 0, time.UTC)
			for _, loc := range zones {
				created := baseUTC.In(loc)
				ag := &Agent{Phase: string(state.PhaseProvisioning), Created: created}
				assert.True(t, AgentHoldsBrokerCapacityAt(ag, created.Add(grace-time.Second).UTC(), grace),
					"hour=%d min=%d loc=%s +29m59s", hour, minute, loc)
				assert.False(t, AgentHoldsBrokerCapacityAt(ag, created.Add(grace).UTC(), grace),
					"hour=%d min=%d loc=%s +30m00s", hour, minute, loc)
			}
		}
	}
}

func TestAgentReleaseCond_HoldsAt(t *testing.T) {
	const grace = 30 * time.Minute
	created := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	stale := &Agent{RunID: "r1", Phase: string(state.PhaseProvisioning), Created: created}

	// Without PreDispatchGrace, NotCounted uses pure-phase AgentHoldsBrokerCapacity (provisioning is counted).
	condNoGrace := AgentReleaseCond{ExpectedRunID: "r1", NotCounted: true}
	assert.False(t, condNoGrace.Holds(stale))

	// With PreDispatchGrace, stale row passes NotCounted at +30m but not at +29m59s.
	condGrace := AgentReleaseCond{ExpectedRunID: "r1", NotCounted: true, PreDispatchGrace: grace}
	assert.False(t, condGrace.HoldsAt(stale, created.Add(grace-time.Second)))
	assert.True(t, condGrace.HoldsAt(stale, created.Add(grace)))

	// Explicit cond.Now overrides the fallback now passed to HoldsAt.
	condExplicitNow := AgentReleaseCond{ExpectedRunID: "r1", NotCounted: true, PreDispatchGrace: grace, Now: created.Add(grace)}
	assert.True(t, condExplicitNow.HoldsAt(stale, created))
	assert.True(t, condExplicitNow.Holds(stale))
}
