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
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/assert"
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
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		agent *Agent
		now   time.Time
		grace time.Duration
		want  bool
	}{
		{
			name:  "ProvisionOnly created with RunIntentStopped does not count even at 0s age",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, Created: now},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "ProvisionOnly created with active start claim counts",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, Created: now.Add(-2 * time.Hour), StartClaimID: "claim-1", StartClaimKind: StartClaimUser, StartClaimState: StartClaimLive},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "ProvisionOnly created with unconfirmed start claim counts",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, Created: now.Add(-2 * time.Hour), StartClaimID: "claim-1", StartClaimKind: StartClaimCreate, StartClaimState: StartClaimUnconfirmed},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "ProvisionOnly created with active async launch counts",
			agent: &Agent{Phase: string(state.PhaseCreated), RunIntent: RunIntentStopped, Created: now.Add(-2 * time.Hour), LaunchState: LaunchStateActive},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "created younger than grace (29m59s) counts",
			agent: &Agent{Phase: string(state.PhaseCreated), Created: now.Add(-grace + time.Second)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "created exactly at grace (30m) does not count",
			agent: &Agent{Phase: string(state.PhaseCreated), Created: now.Add(-grace)},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "created older than grace (30m01s) does not count",
			agent: &Agent{Phase: string(state.PhaseCreated), Created: now.Add(-grace - time.Second)},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "provisioning younger than grace (29m59s) counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-grace + time.Second)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning exactly at grace (30m) does not count",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-grace)},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "provisioning older than grace with active start claim counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour), StartClaimID: "claim-2", StartClaimKind: StartClaimCreate},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning older than grace with stop-kind claim does not count",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour), StartClaimID: "claim-stop", StartClaimKind: StartClaimStop},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "provisioning older than grace with active launch counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour), LaunchState: LaunchStateActive},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning with future Created (clock skew) conservatively counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(2 * time.Minute)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning with zero now conservatively counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour)},
			now:   time.Time{},
			grace: grace,
			want:  true,
		},
		{
			name:  "provisioning with zero grace conservatively counts",
			agent: &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour)},
			now:   now,
			grace: 0,
			want:  true,
		},
		{
			name:  "legacy running + ContainerStatus=created + zero LastSeen younger than grace counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: now.Add(-grace + time.Second)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "legacy running + ContainerStatus=created + zero LastSeen at grace does not count",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: now.Add(-grace)},
			now:   now,
			grace: grace,
			want:  false,
		},
		{
			name:  "running + ContainerStatus=created with non-zero LastSeen still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: now.Add(-2 * time.Hour), LastSeen: now.Add(-time.Hour)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "running + ContainerStatus=created with active start claim still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: now.Add(-2 * time.Hour), StartClaimID: "claim-3", StartClaimKind: StartClaimUser},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "running + ContainerStatus=created with active launch still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: now.Add(-2 * time.Hour), LaunchState: LaunchStateActive},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "running + ContainerStatus=running with zero LastSeen older than grace still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "running", Created: now.Add(-2 * time.Hour)},
			now:   now,
			grace: grace,
			want:  true,
		},
		{
			name:  "starting older than grace still counts",
			agent: &Agent{Phase: string(state.PhaseStarting), Created: now.Add(-2 * time.Hour)},
			now:   now,
			grace: grace,
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AgentHoldsBrokerCapacityAt(tc.agent, tc.now, tc.grace))
		})
	}
}

func TestAgentHoldsBrokerCapacityAt_AllHoursAndTimezones(t *testing.T) {
	const grace = 30 * time.Minute
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		la = time.FixedZone("PST", -8*3600)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		tokyo = time.FixedZone("JST", 9*3600)
	}
	zones := []*time.Location{time.UTC, la, tokyo}

	// Check every hour of the day including UTC midnight rollover (23:45 -> 00:15).
	for hour := 0; hour < 24; hour++ {
		for _, minute := range []int{0, 15, 45} {
			baseNow := time.Date(2026, 12, 5, hour, minute, 0, 0, time.UTC)
			for _, zNow := range zones {
				for _, zCreated := range zones {
					now := baseNow.In(zNow)
					justInside := &Agent{
						Phase:   string(state.PhaseProvisioning),
						Created: baseNow.Add(-grace + time.Second).In(zCreated),
					}
					atBoundary := &Agent{
						Phase:   string(state.PhaseProvisioning),
						Created: baseNow.Add(-grace).In(zCreated),
					}
					assert.True(t, AgentHoldsBrokerCapacityAt(justInside, now, grace),
						fmt.Sprintf("hour=%02d:%02d nowTZ=%s createdTZ=%s justInside", hour, minute, zNow, zCreated))
					assert.False(t, AgentHoldsBrokerCapacityAt(atBoundary, now, grace),
						fmt.Sprintf("hour=%02d:%02d nowTZ=%s createdTZ=%s atBoundary", hour, minute, zNow, zCreated))
				}
			}
		}
	}
}

func TestAgentReleaseCond_HoldsAt_PreDispatchGrace(t *testing.T) {
	const grace = 30 * time.Minute
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cond := AgentReleaseCond{
		ExpectedRunID:    "",
		NoStartKindClaim: true,
		NotCounted:       true,
		PreDispatchGrace: grace,
	}

	staleProv := &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-grace)}
	assert.True(t, cond.HoldsAt(staleProv, now), "stale provisioning without claim/launch should be releasable")

	freshProv := &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-grace + time.Second)}
	assert.False(t, cond.HoldsAt(freshProv, now), "fresh provisioning within grace must not be releasable")

	claimedProv := &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour), StartClaimID: "c1", StartClaimKind: StartClaimCreate}
	assert.False(t, cond.HoldsAt(claimedProv, now), "claimed provisioning must not be releasable")

	launchingProv := &Agent{Phase: string(state.PhaseProvisioning), Created: now.Add(-2 * time.Hour), LaunchState: LaunchStateActive}
	assert.False(t, cond.HoldsAt(launchingProv, now), "launching provisioning must not be releasable")
}
