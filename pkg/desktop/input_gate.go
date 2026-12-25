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

package desktop

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// RejectionReason classifies why the Host Input Gate dropped an input event.
type RejectionReason string

const (
	RejectStaleGeneration   RejectionReason = "stale_generation"
	RejectControlPaused     RejectionReason = "control_paused"
	RejectNotActiveOperator RejectionReason = "not_active_operator"
	RejectViewerRole        RejectionReason = "viewer_role"
	RejectBlindInput        RejectionReason = "blind_input_not_ready"
	RejectTargetUnconfirmed RejectionReason = "target_not_confirmed"
	RejectCaptureUnhealthy  RejectionReason = "capture_unhealthy"
	RejectCaptureStalled    RejectionReason = "capture_stalled"
	RejectGrayScreen        RejectionReason = "gray_screen_detected"
	RejectUnknownViewer     RejectionReason = "unknown_viewer"
)

// InputEventRecord is a structured event-level audit entry keyed by
// control_generation for correlation evidence around handoff cutoffs.
type InputEventRecord struct {
	Timestamp         time.Time       `json:"timestamp"`
	ViewerID          string          `json:"viewer_id"`
	PrincipalID       string          `json:"principal_id"`
	ControlGeneration int64           `json:"control_generation"`
	EventGeneration   int64           `json:"event_generation"`
	Kind              InputEventKind  `json:"kind"`
	Keysym            uint32          `json:"keysym,omitempty"`
	KeyDown           bool            `json:"key_down,omitempty"`
	Accepted          bool            `json:"accepted"`
	RejectionReason   RejectionReason `json:"rejection_reason,omitempty"`
}

// GenerationMetrics summarizes accepted/rejected input counts for one
// control_generation.
type GenerationMetrics struct {
	ControlGeneration int64                     `json:"control_generation"`
	Accepted          int64                     `json:"accepted"`
	Rejected          int64                     `json:"rejected"`
	RejectedByReason  map[RejectionReason]int64 `json:"rejected_by_reason"`
	PauseAckedAt      *time.Time                `json:"pause_acked_at,omitempty"`
	ActivatedAt       *time.Time                `json:"activated_at,omitempty"`
}

// ControlAck is returned by the Host Input Gate when pausing/advancing
// control_generation so the Hub can verify old input is fenced and modifiers
// released before enabling the next active operator.
type ControlAck struct {
	ControlGeneration int64     `json:"control_generation"`
	Paused            bool      `json:"paused"`
	ReleasedModifiers []string  `json:"released_modifiers,omitempty"`
	ReleasedKeysyms   []uint32  `json:"released_keysyms,omitempty"`
	DiscardedQueued   int       `json:"discarded_queued"`
	AckedAt           time.Time `json:"acked_at"`
}

// InputSink receives accepted input events and synthesized modifier key-up
// releases to inject into the upstream Linux desktop session.
type InputSink interface {
	InjectInput(ev InputEvent) error
}

// ViewerSession tracks one authenticated viewer connection's authorization and
// frame-observation readiness.
type ViewerSession struct {
	ViewerID      string
	PrincipalID   string
	PrincipalKind string
	Role          string // "owner", "operator", "viewer"

	// Observation readiness state: updated only when this specific connection
	// has received a valid live framebuffer for the current session
	// generation and geometry AND acknowledged observation readiness.
	LastDeliveredSessionGen int64
	LastDeliveredControlGen int64
	LastDeliveredWidth      uint16
	LastDeliveredHeight     uint16
	LastDeliveredFrameSeq   uint64
	ObservationAcked        bool

	// TargetConfirmed requires explicit target confirmation after handback
	// (design ruling D2 gate #4). Reset on every pause/handoff or focus change.
	TargetConfirmed   bool
	ConfirmedTargetID string
}

// InputGate enforces server-side exclusive control, generation fencing,
// blind-input blocking, observer exclusion, and modifier key-up release.
type InputGate struct {
	mu sync.Mutex

	sessionGen int64
	controlGen int64

	activeOperatorID   string
	activeOperatorKind string
	controlPaused      bool

	// Current upstream frame & capture health state.
	frameReady          bool
	captureHealthy      bool
	captureStalled      bool
	grayScreenDetected  bool
	lastFrameCapturedAt time.Time
	lastLivenessAt      time.Time
	captureStaleTimeout time.Duration
	frameWidth          uint16
	frameHeight         uint16
	frameSeq            uint64

	// Currently held keysyms (modifiers and ordinary keys) on the upstream
	// desktop, synthesized as key-up on pause/handoff.
	heldKeysyms map[uint32]bool

	// Pending queued events (for testing/broker-side buffering) discarded on
	// generation advance.
	queued []queuedInput

	viewers     map[string]*ViewerSession
	sink        InputSink
	onHostPause func(ControlAck)

	// Structured per-generation metrics and bounded event trace.
	metrics map[int64]*GenerationMetrics
	trace   []InputEventRecord
	now     func() time.Time
}

type queuedInput struct {
	viewerID string
	ev       InputEvent
}

// NewInputGate constructs an InputGate starting in control_paused=true with
// zero active operator and frame_ready=false (fail-closed until a live non-gray
// frame arrives).
func NewInputGate(sessionGen, controlGen int64, sink InputSink) *InputGate {
	if sessionGen <= 0 {
		sessionGen = 1
	}
	if controlGen <= 0 {
		controlGen = 1
	}
	return &InputGate{
		sessionGen:          sessionGen,
		controlGen:          controlGen,
		controlPaused:       true,
		frameReady:          false,
		captureHealthy:      false,
		captureStalled:      false,
		grayScreenDetected:  true,
		captureStaleTimeout: 10 * time.Second,
		heldKeysyms:         make(map[uint32]bool),
		viewers:             make(map[string]*ViewerSession),
		sink:                sink,
		metrics:             make(map[int64]*GenerationMetrics),
		now:                 time.Now,
	}
}

// SetCaptureStaleTimeout configures the maximum age of a captured frame before
// the gate treats capture as stalled (even if cached pixels are non-gray).
func (g *InputGate) SetCaptureStaleTimeout(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.captureStaleTimeout = d
}

// SetClock overrides the gate's clock (used in deterministic staleness tests).
func (g *InputGate) SetClock(fn func() time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if fn != nil {
		g.now = fn
	}
}

// MarkCaptureStalled explicitly marks the upstream capture as stalled (holding
// an old image with no live updates) and invalidates viewer readiness.
func (g *InputGate) MarkCaptureStalled() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.captureStalled = true
	g.frameReady = false
	for _, v := range g.viewers {
		v.ObservationAcked = false
		v.TargetConfirmed = false
	}
}

// RegisterViewer registers a viewer connection with its authenticated
// principal and role. It starts with ObservationAcked=false (blind input
// blocked until a valid non-gray frame is delivered and acknowledged).
func (g *InputGate) RegisterViewer(viewerID, principalID, principalKind, role string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.viewers[viewerID] = &ViewerSession{
		ViewerID:      viewerID,
		PrincipalID:   principalID,
		PrincipalKind: principalKind,
		Role:          role,
	}
}

// SetOnHostPause registers a callback invoked (outside the gate mutex)
// whenever a host-initiated pause occurs (such as the active operator's last
// viewer disconnecting), allowing the Hub to synchronize DB state.
func (g *InputGate) SetOnHostPause(fn func(ControlAck)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onHostPause = fn
}

// RecordCaptureLiveness updates the upstream capture liveness timestamp
// without requiring a full pixel change, preventing false stalls on idle
// static desktops.
func (g *InputGate) RecordCaptureLiveness() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.captureHealthy {
		return
	}
	g.lastLivenessAt = g.now().UTC()
	g.captureStalled = false
	if g.frameWidth > 0 && g.frameHeight > 0 {
		g.frameReady = true
	}
}

// UpdateViewerRoles updates the cached role for all live viewer sessions
// belonging to principalID (used on role change/downgrade).
func (g *InputGate) UpdateViewerRoles(principalID, newRole string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, v := range g.viewers {
		if v.PrincipalID == principalID {
			v.Role = newRole
		}
	}
}

// ConfirmViewerTargetByPrincipal confirms the active target for all observed
// viewer connections belonging to principalID.
func (g *InputGate) ConfirmViewerTargetByPrincipal(principalID, targetID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if targetID == "" {
		return fmt.Errorf("target_id is required")
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot confirm target while capture is unhealthy or stalled")
	}
	confirmed := 0
	for _, v := range g.viewers {
		if v.PrincipalID != principalID {
			continue
		}
		if !v.ObservationAcked ||
			v.LastDeliveredSessionGen != g.sessionGen ||
			v.LastDeliveredControlGen != g.controlGen ||
			v.LastDeliveredWidth != g.frameWidth ||
			v.LastDeliveredHeight != g.frameHeight {
			continue
		}
		v.TargetConfirmed = true
		v.ConfirmedTargetID = targetID
		confirmed++
	}
	if confirmed == 0 {
		return fmt.Errorf("no observed viewer connection for principal %q on current generation (%d/%d)", principalID, g.sessionGen, g.controlGen)
	}
	return nil
}

// UnregisterViewer removes a disconnected viewer. If it belonged to the active
// operator and no other connection of that operator remains active, control
// transitions to paused (never auto-resuming on reconnect), held modifiers
// are released, and the host-pause callback is notified.
func (g *InputGate) UnregisterViewer(viewerID string) *ControlAck {
	g.mu.Lock()
	v, ok := g.viewers[viewerID]
	if !ok {
		g.mu.Unlock()
		return nil
	}
	delete(g.viewers, viewerID)
	if !g.controlPaused && v.PrincipalID == g.activeOperatorID {
		otherActive := false
		for _, rem := range g.viewers {
			if rem.PrincipalID == g.activeOperatorID {
				otherActive = true
				break
			}
		}
		if !otherActive {
			ack := g.pauseLocked(g.controlGen + 1)
			cb := g.onHostPause
			g.mu.Unlock()
			if cb != nil {
				cb(ack)
			}
			return &ack
		}
	}
	g.mu.Unlock()
	return nil
}

// UpdateFrame updates the gate's view of upstream capture health and geometry.
// Per design ruling D2, pixel color alone cannot establish failure or
// readiness:
//   - Healthy uniform-gray content (CaptureHealthy=true, !OutputPowerOff,
//     !CaptureStalled, non-empty dimensions) is READY and does NOT false-fail.
//   - Disconnected / OutputPowerOff / !CaptureHealthy fails readiness.
//   - Stalled capture (CaptureStalled=true or stale CapturedAt) fails
//     readiness even when holding an old non-gray image.
func (g *InputGate) UpdateFrame(fb *Framebuffer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now().UTC()
	if fb == nil || fb.OutputPowerOff || fb.Width == 0 || fb.Height == 0 || len(fb.Pixels) < int(fb.Width)*int(fb.Height)*4 {
		g.frameReady = false
		g.captureHealthy = false
		g.captureStalled = false
		g.grayScreenDetected = true
		for _, v := range g.viewers {
			v.ObservationAcked = false
			v.TargetConfirmed = false
		}
		return
	}
	capturedAt := fb.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = now
	}
	isStale := fb.CaptureStalled || (g.captureStaleTimeout > 0 && now.Sub(capturedAt) > g.captureStaleTimeout)
	if !fb.CaptureHealthy || isStale {
		g.frameReady = false
		g.captureHealthy = fb.CaptureHealthy
		g.captureStalled = isStale
		g.grayScreenDetected = IsGrayOrBlankFrame(fb)
		g.lastFrameCapturedAt = capturedAt
		for _, v := range g.viewers {
			v.ObservationAcked = false
			v.TargetConfirmed = false
		}
		return
	}

	geomChanged := fb.Width != g.frameWidth || fb.Height != g.frameHeight
	if fb.SessionGeneration > 0 && fb.SessionGeneration != g.sessionGen {
		g.sessionGen = fb.SessionGeneration
		geomChanged = true
	}
	g.frameReady = true
	g.captureHealthy = true
	g.captureStalled = false
	// GrayScreenDetected is only true for unhealthy/unready gray screens, never
	// for healthy live uniform-gray content.
	g.grayScreenDetected = false
	g.lastFrameCapturedAt = capturedAt
	g.lastLivenessAt = capturedAt
	g.frameWidth = fb.Width
	g.frameHeight = fb.Height
	g.frameSeq = fb.Sequence
	if geomChanged {
		for _, v := range g.viewers {
			v.ObservationAcked = false
			v.TargetConfirmed = false
		}
	}
}

// isCaptureCurrentlyStalledLocked checks both explicit stall state and
// upstream liveness timeout (separate from pixel-change time so static idle
// desktops with live capture stay ready).
func (g *InputGate) isCaptureCurrentlyStalledLocked(now time.Time) bool {
	if g.captureStalled {
		return true
	}
	liveness := g.lastLivenessAt
	if liveness.IsZero() {
		liveness = g.lastFrameCapturedAt
	}
	if g.captureStaleTimeout > 0 && !liveness.IsZero() && now.Sub(liveness) > g.captureStaleTimeout {
		return true
	}
	return false
}

// RecordFrameDeliveredToViewer records that a healthy live frame of the
// current generation and geometry was sent to viewerID.
func (g *InputGate) RecordFrameDeliveredToViewer(viewerID string, fb *Framebuffer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.viewers[viewerID]
	if !ok || fb == nil || fb.OutputPowerOff || !fb.CaptureHealthy || fb.CaptureStalled || fb.Width == 0 || fb.Height == 0 {
		return
	}
	v.LastDeliveredSessionGen = g.sessionGen
	v.LastDeliveredControlGen = g.controlGen
	v.LastDeliveredWidth = fb.Width
	v.LastDeliveredHeight = fb.Height
	seq := fb.Sequence
	if seq == 0 {
		seq = 1
	}
	v.LastDeliveredFrameSeq = seq
}

// AckViewerObservation marks viewerID as having observed and acknowledged a
// live healthy frame for the current session generation, control generation,
// and geometry. Returns an error if capture is unhealthy/stalled or the viewer
// has not yet received a frame matching the current state.
func (g *InputGate) AckViewerObservation(viewerID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.viewers[viewerID]
	if !ok {
		return fmt.Errorf("unknown viewer %q", viewerID)
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot acknowledge observation while capture is unhealthy or stalled")
	}
	if v.LastDeliveredFrameSeq == 0 ||
		v.LastDeliveredSessionGen != g.sessionGen ||
		v.LastDeliveredControlGen != g.controlGen ||
		v.LastDeliveredWidth != g.frameWidth ||
		v.LastDeliveredHeight != g.frameHeight {
		return fmt.Errorf("viewer %q has not received a valid frame for current generation (%d/%d) and geometry (%dx%d)",
			viewerID, g.sessionGen, g.controlGen, g.frameWidth, g.frameHeight)
	}
	v.ObservationAcked = true
	return nil
}

// ConfirmViewerTarget records explicit operator/agent target confirmation for
// viewerID after observing a fresh frame (design ruling D2 gate #4). Requires
// ObservationAcked to already hold for the current generation and geometry.
func (g *InputGate) ConfirmViewerTarget(viewerID, targetID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.viewers[viewerID]
	if !ok {
		return fmt.Errorf("unknown viewer %q", viewerID)
	}
	if targetID == "" {
		return fmt.Errorf("target_id is required")
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot confirm target while capture is unhealthy or stalled")
	}
	if !v.ObservationAcked ||
		v.LastDeliveredSessionGen != g.sessionGen ||
		v.LastDeliveredControlGen != g.controlGen ||
		v.LastDeliveredWidth != g.frameWidth ||
		v.LastDeliveredHeight != g.frameHeight {
		return fmt.Errorf("viewer %q must acknowledge a fresh frame before confirming target", viewerID)
	}
	v.TargetConfirmed = true
	v.ConfirmedTargetID = targetID
	return nil
}

// RequireFreshObservation resets observation readiness and target confirmation
// for all viewers (e.g., after focus/target change on handback).
func (g *InputGate) RequireFreshObservation() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, v := range g.viewers {
		v.ObservationAcked = false
		v.TargetConfirmed = false
		v.ConfirmedTargetID = ""
	}
}

// PauseAndAcknowledge advances the gate to newControlGen (must be >= current),
// immediately fences the previous operator, discards queued stale events,
// synthesizes key-up releases for all held keys (including modifiers), resets
// viewer observation readiness so the next operator must observe a fresh frame,
// and returns a ControlAck.
func (g *InputGate) PauseAndAcknowledge(newControlGen int64) ControlAck {
	g.mu.Lock()
	defer g.mu.Unlock()
	if newControlGen < g.controlGen {
		newControlGen = g.controlGen
	}
	return g.pauseLocked(newControlGen)
}

func (g *InputGate) pauseLocked(newControlGen int64) ControlAck {
	g.controlGen = newControlGen
	g.controlPaused = true
	g.activeOperatorID = ""
	g.activeOperatorKind = ""

	// Discard any queued events from older generations.
	discarded := len(g.queued)
	g.queued = nil

	// Synthesize key-up releases for all held keysyms (modifiers first in
	// deterministic order).
	var releasedKeysyms []uint32
	for ks := range g.heldKeysyms {
		releasedKeysyms = append(releasedKeysyms, ks)
	}
	sort.Slice(releasedKeysyms, func(i, j int) bool { return releasedKeysyms[i] < releasedKeysyms[j] })
	var releasedMods []string
	for _, ks := range releasedKeysyms {
		if IsModifierKeysym(ks) {
			releasedMods = append(releasedMods, ModifierName(ks))
		}
		if g.sink != nil {
			_ = g.sink.InjectInput(InputEvent{
				Kind:              InputKindKey,
				Keysym:            ks,
				KeyDown:           false,
				ControlGeneration: g.controlGen,
			})
		}
		delete(g.heldKeysyms, ks)
	}

	// Reset observation readiness and target confirmation so any incoming
	// operator must observe a fresh frame and reconfirm target on the new
	// generation before typing.
	for _, v := range g.viewers {
		v.ObservationAcked = false
		v.TargetConfirmed = false
		v.ConfirmedTargetID = ""
	}

	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)
	m.PauseAckedAt = &now

	return ControlAck{
		ControlGeneration: g.controlGen,
		Paused:            true,
		ReleasedModifiers: releasedMods,
		ReleasedKeysyms:   releasedKeysyms,
		DiscardedQueued:   discarded,
		AckedAt:           now,
	}
}

// ActivateOperator enables principalID as the sole active operator for
// expectedControlGen (which must match the gate's acknowledged generation).
// Note: even after activation, the operator's viewer connection MUST still
// receive and acknowledge a fresh non-gray frame for this generation before
// any input event is accepted (blind-input blocking).
func (g *InputGate) ActivateOperator(expectedControlGen int64, principalID, principalKind string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if expectedControlGen != g.controlGen {
		return fmt.Errorf("control generation mismatch: gate at %d, activate requested %d", g.controlGen, expectedControlGen)
	}
	if principalID == "" {
		return fmt.Errorf("principal_id is required to activate operator")
	}
	g.activeOperatorID = principalID
	g.activeOperatorKind = principalKind
	g.controlPaused = false
	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)
	m.ActivatedAt = &now
	return nil
}

// EnqueueInput buffers an input event for later flush (used to exercise
// queued-event discard on generation handoff).
func (g *InputGate) EnqueueInput(viewerID string, ev InputEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queued = append(g.queued, queuedInput{viewerID: viewerID, ev: ev})
}

// FlushQueued processes any queued events through SubmitInput and clears the
// queue.
func (g *InputGate) FlushQueued() (accepted, rejected int) {
	g.mu.Lock()
	items := g.queued
	g.queued = nil
	g.mu.Unlock()
	for _, it := range items {
		if ok, _ := g.SubmitInput(it.viewerID, it.ev); ok {
			accepted++
		} else {
			rejected++
		}
	}
	return accepted, rejected
}

// SubmitInput evaluates an input event against every server-side safety gate:
//  1. Known authenticated viewer.
//  2. Non-viewer role (Owner or Operator only).
//  3. Control not paused.
//  4. Event generation matches current control_generation (no stale input).
//  5. Viewer principal is the current active_operator.
//  6. Upstream capture is healthy and non-gray.
//  7. Viewer has received and acknowledged a valid frame for the current
//     session_generation, control_generation, and geometry (blind-input block).
//
// Accepted events are injected into the InputSink and tracked for modifier
// release. Every decision is recorded in per-generation metrics and trace.
func (g *InputGate) SubmitInput(viewerID string, ev InputEvent) (bool, RejectionReason) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)

	record := func(principalID string, accepted bool, reason RejectionReason) (bool, RejectionReason) {
		if accepted {
			m.Accepted++
		} else {
			m.Rejected++
			m.RejectedByReason[reason]++
		}
		g.trace = append(g.trace, InputEventRecord{
			Timestamp:         now,
			ViewerID:          viewerID,
			PrincipalID:       principalID,
			ControlGeneration: g.controlGen,
			EventGeneration:   ev.ControlGeneration,
			Kind:              ev.Kind,
			Keysym:            ev.Keysym,
			KeyDown:           ev.KeyDown,
			Accepted:          accepted,
			RejectionReason:   reason,
		})
		if len(g.trace) > 2000 {
			g.trace = g.trace[len(g.trace)-2000:]
		}
		return accepted, reason
	}

	v, ok := g.viewers[viewerID]
	if !ok {
		return record("", false, RejectUnknownViewer)
	}
	if v.Role != "owner" && v.Role != "operator" {
		return record(v.PrincipalID, false, RejectViewerRole)
	}
	if ev.ControlGeneration != 0 && ev.ControlGeneration < g.controlGen {
		return record(v.PrincipalID, false, RejectStaleGeneration)
	}
	if g.controlPaused {
		return record(v.PrincipalID, false, RejectControlPaused)
	}
	if ev.ControlGeneration != 0 && ev.ControlGeneration != g.controlGen {
		return record(v.PrincipalID, false, RejectStaleGeneration)
	}
	if v.PrincipalID != g.activeOperatorID {
		return record(v.PrincipalID, false, RejectNotActiveOperator)
	}
	if g.isCaptureCurrentlyStalledLocked(now) {
		return record(v.PrincipalID, false, RejectCaptureStalled)
	}
	if !g.frameReady || !g.captureHealthy {
		if g.grayScreenDetected {
			return record(v.PrincipalID, false, RejectGrayScreen)
		}
		return record(v.PrincipalID, false, RejectCaptureUnhealthy)
	}
	if !v.ObservationAcked ||
		v.LastDeliveredSessionGen != g.sessionGen ||
		v.LastDeliveredControlGen != g.controlGen ||
		v.LastDeliveredWidth != g.frameWidth ||
		v.LastDeliveredHeight != g.frameHeight {
		return record(v.PrincipalID, false, RejectBlindInput)
	}
	if v.PrincipalKind == "agent" && !v.TargetConfirmed {
		return record(v.PrincipalID, false, RejectTargetUnconfirmed)
	}

	// Track held keysyms for deterministic key-up release on handoff/pause.
	if ev.Kind == InputKindKey {
		if ev.KeyDown {
			g.heldKeysyms[ev.Keysym] = true
		} else {
			delete(g.heldKeysyms, ev.Keysym)
		}
	}

	ev.ControlGeneration = g.controlGen
	if g.sink != nil {
		_ = g.sink.InjectInput(ev)
	}
	return record(v.PrincipalID, true, "")
}

// GateStatus is a snapshot of the Host Input Gate's live state.
type GateStatus struct {
	SessionGeneration  int64  `json:"session_generation"`
	ControlGeneration  int64  `json:"control_generation"`
	ActiveOperatorID   string `json:"active_operator_id,omitempty"`
	ActiveOperatorKind string `json:"active_operator_kind,omitempty"`
	ControlPaused      bool   `json:"control_paused"`
	FrameReady         bool   `json:"frame_ready"`
	CaptureHealthy     bool   `json:"capture_healthy"`
	CaptureStalled     bool   `json:"capture_stalled"`
	GrayScreenDetected bool   `json:"gray_screen_detected"`
	Width              uint16 `json:"width"`
	Height             uint16 `json:"height"`
	FrameSequence      uint64 `json:"frame_sequence"`
	ViewerCount        int    `json:"viewer_count"`
}

// Status returns a consistent snapshot of the gate state.
func (g *InputGate) Status() GateStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now().UTC()
	stalled := g.isCaptureCurrentlyStalledLocked(now)
	ready := g.frameReady && g.captureHealthy && !stalled
	return GateStatus{
		SessionGeneration:  g.sessionGen,
		ControlGeneration:  g.controlGen,
		ActiveOperatorID:   g.activeOperatorID,
		ActiveOperatorKind: g.activeOperatorKind,
		ControlPaused:      g.controlPaused,
		FrameReady:         ready,
		CaptureHealthy:     g.captureHealthy,
		CaptureStalled:     stalled,
		GrayScreenDetected: g.grayScreenDetected,
		Width:              g.frameWidth,
		Height:             g.frameHeight,
		FrameSequence:      g.frameSeq,
		ViewerCount:        len(g.viewers),
	}
}

// MetricsSnapshot returns a copy of per-generation input acceptance/rejection
// metrics.
func (g *InputGate) MetricsSnapshot() map[int64]GenerationMetrics {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[int64]GenerationMetrics, len(g.metrics))
	for gen, m := range g.metrics {
		reasons := make(map[RejectionReason]int64, len(m.RejectedByReason))
		for k, v := range m.RejectedByReason {
			reasons[k] = v
		}
		cp := *m
		cp.RejectedByReason = reasons
		out[gen] = cp
	}
	return out
}

// TraceSnapshot returns a copy of the recorded event-level input trace.
func (g *InputGate) TraceSnapshot() []InputEventRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]InputEventRecord, len(g.trace))
	copy(out, g.trace)
	return out
}

func (g *InputGate) metricsLocked(gen int64) *GenerationMetrics {
	m, ok := g.metrics[gen]
	if !ok {
		m = &GenerationMetrics{
			ControlGeneration: gen,
			RejectedByReason:  make(map[RejectionReason]int64),
		}
		g.metrics[gen] = m
	}
	return m
}
