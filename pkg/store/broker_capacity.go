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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

// ContainerStatusStopQueued is the container status of an agent whose stop
// was queued for an offline Runtime Broker. Its container may still be
// running until the stop is applied or the container is confirmed gone.
const ContainerStatusStopQueued = "stop_queued"

// BrokerQuotaCountedPhase reports whether phase counts toward the agent's
// Runtime Broker's max_agents_per_broker cap. Only stopped, suspended, error
// and halted (a run the platform ended) are excluded: a container in any
// other phase occupies, or is moving toward occupying, broker capacity.
func BrokerQuotaCountedPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseStopped, state.PhaseSuspended, state.PhaseError, state.PhaseHalted:
		return false
	default:
		return true
	}
}

// AgentHoldsBrokerCapacity reports whether a's broker reservation must be
// kept: it is in a counted phase, or its stop is queued for an offline
// Runtime Broker. Agents under a trajectory capture custody hold
// (IsUnderCaptureHold) are logically being deleted and do not hold capacity,
// even if ContainerStopFailed left Phase="stopping"/"running"
// (ptone/scion#10610).
func AgentHoldsBrokerCapacity(a *Agent) bool {
	if a == nil || a.IsUnderCaptureHold() {
		return false
	}
	return BrokerQuotaCountedPhase(a.Phase) || a.ContainerStatus == ContainerStatusStopQueued
}

// AgentHoldsBrokerCapacityAt is the time-aware broker/project capacity
// predicate evaluated at now with preDispatchGrace (ptone/scion#2028):
//
//   - Nil agents and agents under a capture custody hold hold no capacity.
//   - A queued stop (ContainerStatusStopQueued) always holds capacity.
//   - Non-counted resting phases (stopped, suspended, error, halted) hold no
//     capacity.
//   - Pre-dispatch rows (created, provisioning) hold capacity while they have
//     a persisted non-stop start claim (StartClaimID != "" && StartClaimKind !=
//     StartClaimStop) or an active async launch (LaunchState == LaunchStateActive).
//     Otherwise:
//   - ProvisionOnly rows (PhaseCreated with RunIntentStopped) hold no
//     capacity (no grace needed).
//   - Other created/provisioning rows hold capacity while
//     now.UTC().Sub(a.Created.UTC()) < preDispatchGrace; if preDispatchGrace <= 0,
//     now is zero, or a.Created is zero (or in the future), this fails closed
//     (returns true).
//   - Legacy never-started running rows (PhaseRunning, ContainerStatus ==
//     "created", LastSeen.IsZero()) with no live dispatch hold no capacity once
//     now.UTC().Sub(a.Created.UTC()) >= preDispatchGrace.
//   - All other counted phases (starting, cloning, running, stopping, etc.)
//     hold capacity.
func AgentHoldsBrokerCapacityAt(a *Agent, now time.Time, preDispatchGrace time.Duration) bool {
	if a == nil || a.IsUnderCaptureHold() {
		return false
	}
	if a.ContainerStatus == ContainerStatusStopQueued {
		return true
	}
	if !BrokerQuotaCountedPhase(a.Phase) {
		return false
	}
	hasLiveDispatch := (a.StartClaimID != "" && a.StartClaimKind != StartClaimStop) || a.LaunchState == LaunchStateActive
	switch state.Phase(a.Phase) {
	case state.PhaseCreated, state.PhaseProvisioning:
		if hasLiveDispatch {
			return true
		}
		if state.Phase(a.Phase) == state.PhaseCreated && a.RunIntent == RunIntentStopped {
			return false
		}
		if preDispatchGrace <= 0 || now.IsZero() || a.Created.IsZero() {
			return true
		}
		return now.UTC().Sub(a.Created.UTC()) < preDispatchGrace
	case state.PhaseRunning:
		if !hasLiveDispatch && a.ContainerStatus == "created" && a.LastSeen.IsZero() &&
			preDispatchGrace > 0 && !now.IsZero() && !a.Created.IsZero() &&
			now.UTC().Sub(a.Created.UTC()) >= preDispatchGrace {
			return false
		}
		return true
	default:
		return true
	}
}

// QueuedStopStillIntended reports whether a's queued stop is still what the
// agent should do: container status stop_queued, run intent stopped, no
// claim of any kind, not deleted.
func QueuedStopStillIntended(a *Agent) bool {
	return a.ContainerStatus == ContainerStatusStopQueued && a.RunIntent == RunIntentStopped &&
		a.StartClaimID == "" && a.DeletedAt.IsZero()
}

// AgentReleaseCond is the condition ReleaseReservationIfAgent evaluates on
// the agent row it has locked. Every set field must hold for the release to
// happen.
type AgentReleaseCond struct {
	// ExpectedRunID is the agent's run ID when the caller read the row. It
	// is always checked, an empty value included: the release happens only
	// if the run is unchanged, so a start that minted a run in between keeps
	// the slot.
	ExpectedRunID string
	// NoStartKindClaim requires that the agent holds no claim, or only a
	// stop-kind claim. A stop-kind claim blocks every start, so no start can
	// own the slot while one is held.
	NoStartKindClaim bool
	// QueuedStopIntent requires QueuedStopStillIntended with run intent
	// written at exactly QueuedStopRunIntentAt (nil matches only an unset
	// time).
	QueuedStopIntent      bool
	QueuedStopRunIntentAt *time.Time
	// NotCounted requires !AgentHoldsBrokerCapacity on the stored row (or
	// !AgentHoldsBrokerCapacityAt when PreDispatchGrace > 0). Only for callers
	// whose read of the row is current; a caller that acts on a phase observed
	// before it is written must not set it.
	NotCounted bool
	// PreDispatchGrace, when positive alongside NotCounted, evaluates capacity
	// using AgentHoldsBrokerCapacityAt at Now (or the store's clock when Now
	// is zero) so stale never-dispatched created/provisioning rows are treated
	// as not holding capacity. Zero preserves pure-phase AgentHoldsBrokerCapacity.
	PreDispatchGrace time.Duration
	// Now is the reference timestamp for PreDispatchGrace evaluation. When
	// zero, ReleaseReservationIfAgent reads the store clock inside the
	// row-locked transaction.
	Now time.Time
	// ReservationID, when set, limits the release to that active row: a
	// caller acting on a reservation it read never releases a newer one.
	ReservationID string
}

// Holds reports whether c holds for the agent row a, using c.Now when
// PreDispatchGrace is set.
func (c AgentReleaseCond) Holds(a *Agent) bool {
	return c.HoldsAt(a, c.Now)
}

// HoldsAt reports whether c holds for the agent row a at fallbackNow (used
// when c.Now is zero).
func (c AgentReleaseCond) HoldsAt(a *Agent, fallbackNow time.Time) bool {
	if a.RunID != c.ExpectedRunID {
		return false
	}
	if c.NoStartKindClaim && a.StartClaimID != "" && a.StartClaimKind != StartClaimStop {
		return false
	}
	if c.QueuedStopIntent && (!QueuedStopStillIntended(a) || !sameOptionalTime(a.RunIntentAt, c.QueuedStopRunIntentAt)) {
		return false
	}
	if c.NotCounted {
		if c.PreDispatchGrace > 0 {
			evalNow := c.Now
			if evalNow.IsZero() {
				evalNow = fallbackNow
			}
			if AgentHoldsBrokerCapacityAt(a, evalNow, c.PreDispatchGrace) {
				return false
			}
		} else if AgentHoldsBrokerCapacity(a) {
			return false
		}
	}
	return true
}

// sameOptionalTime reports whether two optional times are both unset or
// equal.
func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
