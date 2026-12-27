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

package desktops

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// fenceFixture is one opted-in project with a capturing broker, one desktop
// owned by human "owner-1" and an enrolled agent Operator "agent-1" whose
// run is "run-1". The agent row lives in the component env's principal store
// so a test can move it through lifecycle phases and runs directly.
type fenceFixture struct {
	env     *testEnv
	proj    *store.Project
	broker  *store.RuntimeBroker
	src     *desktop.SyntheticCaptureSource
	mgr     *desktop.BrokerDesktopManager
	desk    DesktopResponse
	agentID string
}

const (
	fenceOwner   = "owner-1"
	fenceAgent   = "agent-1"
	fenceWatcher = "watcher-1"
	fenceRun1    = "run-1"
	fenceRun2    = "run-2"
)

func newFenceFixture(t *testing.T, slug string) *fenceFixture {
	t.Helper()
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, slug, map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, src, mgr := env.seedCapturingBroker(t, proj.ID)
	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", fenceOwner, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Fence " + slug})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	env.seedAgent(t, proj.ID, fenceAgent)
	f := &fenceFixture{env: env, proj: proj, broker: broker, src: src, mgr: mgr, desk: d, agentID: fenceAgent}
	f.setAgent(func(a *store.Agent) { a.Phase = string(state.PhaseRunning); a.RunID = fenceRun1 })
	resp = env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", fenceOwner, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: fenceAgent, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	return f
}

func (f *fenceFixture) setAgent(fn func(a *store.Agent)) {
	f.env.pstore.mu.Lock()
	defer f.env.pstore.mu.Unlock()
	fn(f.env.pstore.agents[f.agentID])
}

func (f *fenceFixture) suspendAgentRow() {
	f.setAgent(func(a *store.Agent) { a.Phase = string(state.PhaseSuspended) })
}

func (f *fenceFixture) resumeAgentRow(runID string) {
	f.setAgent(func(a *store.Agent) { a.Phase = string(state.PhaseRunning); a.RunID = runID })
}

func (f *fenceFixture) gate() *desktop.InputGate {
	alloc, ok := f.mgr.GetByDesktopID(f.desk.ID)
	if !ok || alloc.Mux == nil {
		panic("desktop allocation missing")
	}
	return alloc.Mux.Gate()
}

func (f *fenceFixture) mux() *desktop.SessionMultiplexer {
	alloc, _ := f.mgr.GetByDesktopID(f.desk.ID)
	return alloc.Mux
}

func (f *fenceFixture) stored(t *testing.T) *store.Desktop {
	t.Helper()
	d, err := f.env.st.GetDesktop(context.Background(), f.desk.ID)
	require.NoError(t, err)
	return d
}

func (f *fenceFixture) control(t *testing.T, action, principal, kind string, req ControlRequest) *http.Response {
	t.Helper()
	return f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/"+action, principal, kind, req)
}

func (f *fenceFixture) errCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	if code, ok := body["code"].(string); ok {
		return code
	}
	if inner, ok := body["error"].(map[string]any); ok {
		if code, ok := inner["code"].(string); ok {
			return code
		}
	}
	return ""
}

// ownerTakes connects owner-1 and takes control; the owner's stream and the
// control generation are returned.
func (f *fenceFixture) ownerTakes(t *testing.T) (*websocket.Conn, int64) {
	t.Helper()
	ws, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)
	resp := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	return ws, f.stored(t).ControlGeneration
}

// passToAgent passes control from owner-1 to the agent connection agentConn.
func (f *fenceFixture) passToAgent(t *testing.T, agentConn string) *http.Response {
	t.Helper()
	return f.control(t, "pass", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{TargetPrincipalID: fenceAgent, ConnectionID: agentConn})
}

// agentReady acknowledges the agent's current observation on ws and confirms
// its target so its input is admitted.
func (f *fenceFixture) agentReady(t *testing.T, ws *websocket.Conn, connID string) {
	t.Helper()
	m := fenceReadCurrentMarker(t, f.gate(), ws, connID)
	ack := ackStreamMarker(t, f.env, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent, m)
	require.Equal(t, http.StatusOK, ack.StatusCode)
	_ = ack.Body.Close()
	confirm := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/confirm-target", fenceAgent, store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-main"})
	require.Equal(t, http.StatusOK, confirm.StatusCode)
	_ = confirm.Body.Close()
}

// handoffToAgent makes owner-1 take control and pass it to a fresh agent
// connection, which acknowledges and confirms; the agent types one accepted
// edit. It returns the owner and agent streams, the agent connection ID and
// the active control generation.
func (f *fenceFixture) handoffToAgent(t *testing.T) (ownerWS, agentWS *websocket.Conn, agentConn string, gen int64) {
	t.Helper()
	ownerWS, _ = f.ownerTakes(t)
	agentWS, _, agentInit := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)
	resp := f.passToAgent(t, agentInit.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	f.agentReady(t, agentWS, agentInit.ConnectionID)
	gen = f.stored(t).ControlGeneration
	assertAcceptedEdit(t, f.gate(), agentWS, gen, 'a')
	return ownerWS, agentWS, agentInit.ConnectionID, gen
}

// fenceReadCurrentMarker drains ws until the observation marker the gate
// currently requires for connID arrives.
func fenceReadCurrentMarker(t *testing.T, gate *desktop.InputGate, ws *websocket.Conn, connID string) desktop.ObservationMarker {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m))
		_, required, _, ctrlGen := gate.ViewerNeedsRenewal(connID)
		if m.ObservationSeq == required && m.ControlGeneration == ctrlGen {
			return m
		}
	}
}

// expectStreamClosed asserts the server closed ws promptly (not a timeout).
func expectStreamClosed(t *testing.T, ws *websocket.Conn, what string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		_, _, err := ws.ReadMessage()
		if err == nil {
			continue
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("%s: expected the server to close the stream, got read timeout", what)
		}
		return
	}
}

// expectStreamOpen asserts ws is still served: a pushed frame reaches it.
func expectStreamOpen(t *testing.T, src *desktop.SyntheticCaptureSource, ws *websocket.Conn, marker byte, what string) {
	t.Helper()
	src.PushFrame(desktop.MakeLiveTestFrame(32, 24, 1, marker))
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err, "%s: stream must remain open", what)
		if mt == websocket.BinaryMessage && len(data) > 16 && data[16] == marker {
			return
		}
	}
}

// keyDowns counts accepted key-down events the editor recorded.
func keyDowns(events []desktop.InputEvent) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == desktop.InputKindKey && ev.KeyDown {
			n++
		}
	}
	return n
}

// assertFenced checks the shared post-fence state: host and Hub paused with
// no operator, the agent's participant grant and the desktop allocation
// preserved.
func (f *fenceFixture) assertFenced(t *testing.T, allocationID string) {
	t.Helper()
	st := f.gate().Status()
	assert.True(t, st.ControlPaused, "host gate must be paused")
	assert.Empty(t, st.ActiveOperatorID)
	assert.Empty(t, st.DrivingConnID)
	cur := f.stored(t)
	assert.True(t, cur.ControlPaused, "Hub row must be paused")
	assert.Empty(t, cur.ActiveOperatorID)
	assert.Empty(t, cur.PendingOperatorID)
	assert.Equal(t, st.ControlGeneration, cur.ControlGeneration, "Hub and host generations must agree")
	assert.Nil(t, cur.DeletedAt)
	assert.Equal(t, allocationID, cur.AllocationID, "the allocation (drafts) must be retained")
	part, err := f.env.st.GetDesktopParticipant(context.Background(), f.desk.ID, fenceAgent)
	require.NoError(t, err, "the agent's participant grant must be preserved")
	assert.Equal(t, store.DesktopRoleOperator, part.Role)
}

// TestComponent_AgentFence_SuspendWithRetainedSocket: the agent drives with a
// confirmed target and Shift held while its socket stays open. Fencing its
// run after suspension closes exactly its stream, pauses control on host and
// Hub, releases the held key at the editor, keeps the observer, the grant and
// the allocation, and admits no further input from the retained client.
// After resume under a new run the agent reconnects but control stays paused
// until a fresh explicit transfer, after which it types exactly one edit.
func TestComponent_AgentFence_SuspendWithRetainedSocket(t *testing.T) {
	f := newFenceFixture(t, "fence-suspend")
	alloc := f.stored(t).AllocationID
	ownerWS, agentWS, _, gen := f.handoffToAgent(t)
	defer func() { _ = ownerWS.Close() }()
	watcherWS, _, _ := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)

	// The agent holds Shift when the suspension lands.
	assertAcceptedEdit(t, f.gate(), agentWS, gen, desktop.KeysymShiftL)
	before := f.src.InjectedEvents()
	require.Equal(t, 2, keyDowns(before))

	f.suspendAgentRow()
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))

	expectStreamClosed(t, agentWS, "suspended agent stream")
	f.assertFenced(t, alloc)
	assert.Greater(t, f.stored(t).ControlGeneration, gen)
	after := f.src.InjectedEvents()
	require.Len(t, after, len(before)+2, "both held keys must be released at the editor")
	releasedShift := false
	for _, ev := range after[len(before):] {
		assert.False(t, ev.KeyDown, "only releases follow the fence")
		releasedShift = releasedShift || ev.Keysym == desktop.KeysymShiftL
	}
	assert.True(t, releasedShift, "the held Shift must be released at the editor")
	expectStreamOpen(t, f.src, watcherWS, 0x61, "unrelated observer")

	// The retained client keeps writing: nothing reaches the editor.
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(false, 'z'))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, keyDowns(before), keyDowns(f.src.InjectedEvents()), "no input after the fence")

	// Fencing again (duplicate lifecycle event) is idempotent.
	genAfter := f.stored(t).ControlGeneration
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	assert.Equal(t, genAfter, f.stored(t).ControlGeneration)

	// Resume under run-2: the preserved grant admits the stream, but control
	// is not restored and input is refused until a fresh explicit transfer.
	f.resumeAgentRow(fenceRun2)
	agentWS2, _, init2 := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)
	assert.True(t, f.stored(t).ControlPaused, "resume must not restore control")
	curGen := f.stored(t).ControlGeneration
	require.NoError(t, agentWS2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'q')))
	require.Eventually(t, func() bool {
		return f.gate().MetricsSnapshot()[curGen].RejectedByReason[desktop.RejectControlPaused] >= 1
	}, 2*time.Second, 10*time.Millisecond)
	confirm := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/confirm-target", fenceAgent, store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusForbidden, confirm.StatusCode, "no target confirmation without an active transfer")
	_ = confirm.Body.Close()

	// Fresh explicit transfer: owner takes, passes to the new run, which
	// observes, confirms and types exactly one edit.
	ownerWS2, _ := f.ownerTakes(t)
	defer func() { _ = ownerWS2.Close() }()
	resp := f.passToAgent(t, init2.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	f.agentReady(t, agentWS2, init2.ConnectionID)
	gen2 := f.stored(t).ControlGeneration
	n := keyDowns(f.src.InjectedEvents())
	assertAcceptedEdit(t, f.gate(), agentWS2, gen2, 'b')
	assert.Equal(t, n+1, keyDowns(f.src.InjectedEvents()))
}

// TestComponent_AgentFence_SuspendRacesPendingPass holds a Pass to the agent
// between host pause-ack and the conditional commit, and suspends the agent
// there. Whether the suspension is recorded before the fence (lifecycle
// order) or only the fence has run (a broker report ahead of the row), the
// pending grant is cancelled, nothing activates, control stays paused with
// no pending operator, confirm-target is refused and the owner can take
// again.
func TestComponent_AgentFence_SuspendRacesPendingPass(t *testing.T) {
	cases := []struct {
		name      string
		writeRow  bool
		wantCode  int
		wantError string
	}{
		{"row_suspended_then_fenced", true, http.StatusForbidden, "target_ineligible"},
		{"fenced_before_row_write", false, http.StatusConflict, "target_connection_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFenceFixture(t, "fence-race-"+tc.name)
			alloc := f.stored(t).AllocationID
			ownerWS, _ := f.ownerTakes(t)
			defer func() { _ = ownerWS.Close() }()
			agentWS, _, agentInit := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)

			var once sync.Once
			var fenceErr error
			f.env.handler.SetBeforeControlCommitHook(func() {
				once.Do(func() {
					if tc.writeRow {
						f.suspendAgentRow()
					}
					fenceErr = f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1)
				})
			})
			resp := f.passToAgent(t, agentInit.ConnectionID)
			f.env.handler.SetBeforeControlCommitHook(nil)
			require.NoError(t, fenceErr)
			require.Equal(t, tc.wantCode, resp.StatusCode)
			assert.Equal(t, tc.wantError, f.errCode(t, resp))

			expectStreamClosed(t, agentWS, "agent stream during pending transfer")
			f.assertFenced(t, alloc)
			if !tc.writeRow {
				f.suspendAgentRow()
			}
			confirm := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/confirm-target", fenceAgent, store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-main"})
			assert.Equal(t, http.StatusConflict, confirm.StatusCode)
			assert.Equal(t, "agent_not_live", f.errCode(t, confirm))
			assert.Empty(t, f.src.InjectedEvents(), "no input was admitted during or after the pending transfer")

			// The desktop is free again for the owner.
			ownerWS2, _ := f.ownerTakes(t)
			_ = ownerWS2.Close()
		})
	}
}

// TestComponent_AgentFence_SuspendedAgentRefusedFailClosed: with the agent
// row suspended but no fence delivered (a missed signal), the Hub still
// refuses to pass control to the agent, refuses its Take and target
// confirmation, closes its retained stream on the periodic recheck and
// refuses a reconnect.
func TestComponent_AgentFence_SuspendedAgentRefusedFailClosed(t *testing.T) {
	prev := streamRevalidateInterval
	streamRevalidateInterval = 100 * time.Millisecond
	t.Cleanup(func() { streamRevalidateInterval = prev })

	f := newFenceFixture(t, "fence-failclosed")
	ownerWS, _ := f.ownerTakes(t)
	defer func() { _ = ownerWS.Close() }()
	agentWS, _, agentInit := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)

	f.suspendAgentRow()

	resp := f.passToAgent(t, agentInit.ConnectionID)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, resp))
	cur := f.stored(t)
	assert.Equal(t, fenceOwner, cur.ActiveOperatorID, "the owner keeps control")
	assert.Empty(t, cur.PendingOperatorID)

	confirm := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/confirm-target", fenceAgent, store.DesktopPrincipalAgent, ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusConflict, confirm.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, confirm))

	// The periodic recheck closes the retained stream.
	expectStreamClosed(t, agentWS, "suspended agent stream on recheck")
	assert.Equal(t, fenceOwner, f.stored(t).ActiveOperatorID, "closing the agent's stream leaves the owner driving")

	// A reconnect by the suspended agent is refused at registration.
	wsURL := "ws" + strings.TrimPrefix(f.env.srv.URL, "http") + "/api/v1/desktops/" + f.desk.ID + "/stream"
	hdr := http.Header{}
	hdr.Set("X-Test-Principal-ID", fenceAgent)
	hdr.Set("X-Test-Principal-Kind", store.DesktopPrincipalAgent)
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	closed := false
	for i := 0; i < 8 && !closed; i++ {
		mt, data, rerr := ws.ReadMessage()
		if rerr != nil {
			closed = true
			break
		}
		// Answer the RFB handshake so the server reaches its registration recheck.
		switch {
		case mt == websocket.BinaryMessage && string(data) == desktop.RFBProtocolVersion38:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38))
		case mt == websocket.BinaryMessage && len(data) >= 2 && data[1] == desktop.RFBSecurityNone:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone})
		case mt == websocket.BinaryMessage && len(data) == 4:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte{1})
		}
	}
	assert.True(t, closed, "a suspended agent must not get a served stream")

	// Once paused, the suspended agent cannot Take either.
	pause := f.control(t, "pause", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{})
	require.Equal(t, http.StatusOK, pause.StatusCode)
	_ = pause.Body.Close()
	take := f.control(t, "take", fenceAgent, store.DesktopPrincipalAgent, ControlRequest{ConnectionID: agentInit.ConnectionID})
	assert.Equal(t, http.StatusConflict, take.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, take))
}

// TestComponent_AgentFence_LateOldRunCleanupKeepsReplacement: after the
// suspended run was fenced, the agent resumes under run-2, reconnects and
// receives a fresh explicit transfer. A delayed fence for run-1, whether it
// reads the row after the replacement is live or was already in flight when
// the replacement took over, leaves the replacement driving.
func TestComponent_AgentFence_LateOldRunCleanupKeepsReplacement(t *testing.T) {
	f := newFenceFixture(t, "fence-late")
	alloc := f.stored(t).AllocationID
	ownerWS, agentWS, _, _ := f.handoffToAgent(t)
	defer func() { _ = ownerWS.Close() }()
	f.suspendAgentRow()
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	expectStreamClosed(t, agentWS, "run-1 stream")
	f.assertFenced(t, alloc)

	// replace resumes the agent under run-2 and hands it fresh control.
	var agentWS2 *websocket.Conn
	var gen2 int64
	replace := func() {
		f.resumeAgentRow(fenceRun2)
		var init2 desktop.ObservationMarker
		agentWS2, _, init2 = dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)
		o, _ := f.ownerTakes(t)
		t.Cleanup(func() { _ = o.Close() })
		resp := f.passToAgent(t, init2.ConnectionID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
		f.agentReady(t, agentWS2, init2.ConnectionID)
		gen2 = f.stored(t).ControlGeneration
		assertAcceptedEdit(t, f.gate(), agentWS2, gen2, 'r')
	}
	assertReplacementDriving := func(what string) {
		t.Helper()
		cur := f.stored(t)
		assert.False(t, cur.ControlPaused, "%s: replacement must keep control", what)
		assert.Equal(t, fenceAgent, cur.ActiveOperatorID, what)
		assert.Equal(t, gen2, cur.ControlGeneration, what)
		st := f.gate().Status()
		assert.False(t, st.ControlPaused, what)
		assert.Equal(t, fenceAgent, st.ActiveOperatorID, what)
		assertAcceptedEdit(t, f.gate(), agentWS2, gen2, 's')
	}

	// (1) The delayed fence reads the row after the replacement is live.
	replace()
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	assertReplacementDriving("fence after replacement")
	_ = agentWS2.Close()
	expectStreamClosed(t, agentWS2, "closed by test")

	// Put the agent back at rest under run-1 as the fence will have read it.
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, ""))
	f.setAgent(func(a *store.Agent) { a.Phase = string(state.PhaseSuspended); a.RunID = fenceRun1 })
	f.assertFenced(t, alloc)

	// (2) The delayed fence is in flight (row read: run-1 at rest) when the
	// replacement takes over: the run-bound disconnect spares run-2's
	// connection and the host shows it driving, so nothing is paused.
	var once sync.Once
	f.env.handler.SetBeforeAgentFenceHook(func() { once.Do(replace) })
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	f.env.handler.SetBeforeAgentFenceHook(nil)
	assertReplacementDriving("fence in flight across replacement")
	expectStreamOpen(t, f.src, agentWS2, 0x7a, "run-2 connection after the delayed run-1 fence")
}

// TestComponent_AgentFence_UnrelatedHumanDriverPreserved: the owner drives
// while the agent only observes. Fencing the agent's run closes the agent's
// stream and nothing else: the owner keeps the same generation and keeps
// typing, and the agent's grant stays.
func TestComponent_AgentFence_UnrelatedHumanDriverPreserved(t *testing.T) {
	f := newFenceFixture(t, "fence-human")
	ownerWS, gen := f.ownerTakes(t)
	defer func() { _ = ownerWS.Close() }()
	_, m := readStreamFrameAndMarker(t, ownerWS)
	ack := ackStreamMarker(t, f.env, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman, m)
	require.Equal(t, http.StatusOK, ack.StatusCode)
	_ = ack.Body.Close()
	assertAcceptedEdit(t, f.gate(), ownerWS, gen, 'h')
	agentWS, _, _ := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent)

	f.suspendAgentRow()
	require.NoError(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))

	expectStreamClosed(t, agentWS, "observing agent stream")
	cur := f.stored(t)
	assert.False(t, cur.ControlPaused, "the human driver must not be paused")
	assert.Equal(t, fenceOwner, cur.ActiveOperatorID)
	assert.Equal(t, gen, cur.ControlGeneration, "no generation change for an unrelated driver")
	st := f.gate().Status()
	assert.False(t, st.ControlPaused)
	assert.Equal(t, fenceOwner, st.ActiveOperatorID)
	assertAcceptedEdit(t, f.gate(), ownerWS, gen, 'i')
	_, err := f.env.st.GetDesktopParticipant(context.Background(), f.desk.ID, fenceAgent)
	require.NoError(t, err, "the agent's grant is preserved")
}

// TestComponent_AgentFence_BrokerUnreachableIsUnconfirmed: when the host
// cannot be reached the fence reports an error (enforcement unconfirmed)
// while the Hub row is paused so no new authority is granted until the host
// is reconciled.
func TestComponent_AgentFence_BrokerUnreachableIsUnconfirmed(t *testing.T) {
	f := newFenceFixture(t, "fence-unreachable")
	ownerWS, _, _, gen := f.handoffToAgent(t)
	defer func() { _ = ownerWS.Close() }()

	o, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)
	defer func() { _ = o.Close() }()
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, true)
	f.suspendAgentRow()
	err := f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1)
	require.Error(t, err, "an unreachable host cannot confirm the fence")

	cur := f.stored(t)
	assert.True(t, cur.ControlPaused, "the Hub row is paused regardless")
	assert.Empty(t, cur.ActiveOperatorID)
	assert.Greater(t, cur.ControlGeneration, gen)
	_, pErr := f.env.st.GetDesktopParticipant(context.Background(), f.desk.ID, fenceAgent)
	require.NoError(t, pErr)

	// No new authority while the host is unreachable; once reachable the
	// owner's fresh Take advances the host past the fenced generation.
	take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	assert.Equal(t, http.StatusServiceUnavailable, take.StatusCode)
	_ = take.Body.Close()
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, false)
	take = f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	assert.Equal(t, fenceOwner, f.gate().Status().ActiveOperatorID)
}
