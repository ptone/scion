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

package desktops

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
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
	// run is the run the agent client's credential is bound to; agent
	// requests and streams authenticate with it.
	run string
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
	f := &fenceFixture{env: env, proj: proj, broker: broker, src: src, mgr: mgr, desk: d, agentID: fenceAgent, run: fenceRun1}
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

// resumeAgentRow records a new live run on the row and hands the agent
// client a credential for it.
func (f *fenceFixture) resumeAgentRow(runID string) {
	f.setAgent(func(a *store.Agent) { a.Phase = string(state.PhaseRunning); a.RunID = runID })
	f.run = runID
}

// runFor is the authenticated run a caller sends: the agent client's run,
// nothing for a human.
func (f *fenceFixture) runFor(principal, kind string) string {
	if kind == store.DesktopPrincipalAgent && principal == f.agentID {
		return f.run
	}
	return ""
}

// agentDo sends a desktop request as the agent client with its run.
func (f *fenceFixture) agentDo(t *testing.T, action string, body any) *http.Response {
	t.Helper()
	return f.env.doJSONRun(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/"+action, f.agentID, store.DesktopPrincipalAgent, f.run, body)
}

// dialAgent opens the agent client's stream with its run.
func (f *fenceFixture) dialAgent(t *testing.T) (*websocket.Conn, desktop.ObservationMarker) {
	t.Helper()
	ws, _, init := dialCorrelatedStreamRun(t, f.env.srv.URL, f.desk.ID, f.agentID, store.DesktopPrincipalAgent, f.run)
	return ws, init
}

func (f *fenceFixture) gate() *desktop.InputGate {
	alloc, ok := f.mgr.GetByDesktopID(f.desk.ID)
	if !ok || alloc.Mux == nil {
		panic("desktop allocation missing")
	}
	return alloc.Mux.Gate()
}

func (f *fenceFixture) stored(t *testing.T) *store.Desktop {
	t.Helper()
	d, err := f.env.st.GetDesktop(context.Background(), f.desk.ID)
	require.NoError(t, err)
	return d
}

func (f *fenceFixture) control(t *testing.T, action, principal, kind string, req ControlRequest) *http.Response {
	t.Helper()
	return f.env.doJSONRun(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/"+action, principal, kind, f.runFor(principal, kind), req)
}

func (f *fenceFixture) errCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	return decodeErrCode(t, resp)
}

// decodeErrCode reads the error code of an error response body and closes it.
func decodeErrCode(t *testing.T, resp *http.Response) string {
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

// expectStreamRefused asserts a stream dial by the caller is refused before
// the upgrade and returns the refusal's status and error code.
func expectStreamRefused(t *testing.T, srvURL, desktopID, principal, kind, runID string) (int, string) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, streamHeaders(principal, kind, runID))
	if err == nil {
		_ = ws.Close()
		t.Fatal("stream must be refused before the upgrade")
	}
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, resp)
	return resp.StatusCode, decodeErrCode(t, resp)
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
	ack := f.agentDo(t, "control/ack-observation", AckObservationRequest{
		ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
		SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
	})
	require.Equal(t, http.StatusOK, ack.StatusCode)
	_ = ack.Body.Close()
	confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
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
	agentWS, agentInit := f.dialAgent(t)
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
	agentWS2, init2 := f.dialAgent(t)
	assert.True(t, f.stored(t).ControlPaused, "resume must not restore control")
	curGen := f.stored(t).ControlGeneration
	require.NoError(t, agentWS2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'q')))
	require.Eventually(t, func() bool {
		return f.gate().MetricsSnapshot()[curGen].RejectedByReason[desktop.RejectControlPaused] >= 1
	}, 2*time.Second, 10*time.Millisecond)
	confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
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
			agentWS, agentInit := f.dialAgent(t)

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
			confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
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
	prev := setStreamRevalidateInterval(100 * time.Millisecond)
	t.Cleanup(func() { setStreamRevalidateInterval(prev) })

	f := newFenceFixture(t, "fence-failclosed")
	ownerWS, _ := f.ownerTakes(t)
	defer func() { _ = ownerWS.Close() }()
	agentWS, agentInit := f.dialAgent(t)

	f.suspendAgentRow()

	resp := f.passToAgent(t, agentInit.ConnectionID)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, resp))
	cur := f.stored(t)
	assert.Equal(t, fenceOwner, cur.ActiveOperatorID, "the owner keeps control")
	assert.Empty(t, cur.PendingOperatorID)

	confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusConflict, confirm.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, confirm))

	// The periodic recheck closes the retained stream.
	expectStreamClosed(t, agentWS, "suspended agent stream on recheck")
	assert.Equal(t, fenceOwner, f.stored(t).ActiveOperatorID, "closing the agent's stream leaves the owner driving")

	// A reconnect by the suspended agent is refused before the upgrade.
	status, code := expectStreamRefused(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent, f.run)
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "agent_not_live", code)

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
		agentWS2, init2 = f.dialAgent(t)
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
	agentWS, _ := f.dialAgent(t)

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
	assert.Equal(t, store.DesktopStatusFenceUnconfirmed, cur.Status, "the unconfirmed fence is recorded durably")
	_, pErr := f.env.st.GetDesktopParticipant(context.Background(), f.desk.ID, fenceAgent)
	require.NoError(t, pErr)

	// No new authority while the host is unreachable; once reachable the
	// owner's fresh Take first reconciles the host (the agent's retained
	// connection is closed) and then succeeds.
	take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	assert.Equal(t, http.StatusConflict, take.StatusCode)
	assert.Equal(t, "fence_unconfirmed", f.errCode(t, take))
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, false)
	take = f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	assert.Equal(t, fenceOwner, f.gate().Status().ActiveOperatorID)
	assert.Equal(t, store.DesktopStatusRunning, f.stored(t).Status)
}

// TestComponent_AgentFence_MissingRunIdentityRefused: an agent caller whose
// credential carries no run identity is refused fail-closed on the stream
// and on every control endpoint, even though the agent row is live and
// current; the same caller with its run is served. Human callers are
// unaffected.
func TestComponent_AgentFence_MissingRunIdentityRefused(t *testing.T) {
	f := newFenceFixture(t, "fence-norun")
	ownerWS, _ := f.ownerTakes(t)
	defer func() { _ = ownerWS.Close() }()

	status, code := expectStreamRefused(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent, "")
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "agent_run_required", code)

	noRun := func(action string, body any) *http.Response {
		return f.env.doJSONRun(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/"+action, fenceAgent, store.DesktopPrincipalAgent, "", body)
	}
	for _, tc := range []struct {
		action string
		body   any
	}{
		{"take", ControlRequest{ConnectionID: "any"}},
		{"pass", ControlRequest{TargetPrincipalID: fenceOwner, ConnectionID: "any"}},
		{"confirm-target", ConfirmTargetRequest{TargetID: "editor-main"}},
	} {
		resp := noRun(tc.action, tc.body)
		assert.Equal(t, http.StatusConflict, resp.StatusCode, tc.action)
		assert.Equal(t, "agent_run_required", f.errCode(t, resp), tc.action)
	}
	assert.Equal(t, fenceOwner, f.stored(t).ActiveOperatorID, "the owner keeps control")

	// With its run the same agent is served and receives a fresh transfer.
	agentWS, init := f.dialAgent(t)
	resp := f.passToAgent(t, init.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	f.agentReady(t, agentWS, init.ConnectionID)
	assertAcceptedEdit(t, f.gate(), agentWS, f.stored(t).ControlGeneration, 'k')
}

// TestComponent_AgentFence_SupersededRunRefused: once run-2 is the agent's
// current run, a run-1 credential is refused on reconnect, Take and
// confirm-target; a run-1 connection that is still open is never a transfer
// target; the periodic recheck closes it; and a run-2 credential streams and
// receives a fresh explicit transfer.
func TestComponent_AgentFence_SupersededRunRefused(t *testing.T) {
	t.Run("stale_credential_and_connection_refused", func(t *testing.T) {
		f := newFenceFixture(t, "fence-stale")
		ownerWS, agentWS, agentConn, _ := f.handoffToAgent(t)
		defer func() { _ = ownerWS.Close() }()

		// Run-2 becomes current (a missed fence left run-1's socket open);
		// the test client still holds the run-1 credential.
		f.setAgent(func(a *store.Agent) { a.RunID = fenceRun2 })

		status, code := expectStreamRefused(t, f.env.srv.URL, f.desk.ID, fenceAgent, store.DesktopPrincipalAgent, fenceRun1)
		assert.Equal(t, http.StatusConflict, status)
		assert.Equal(t, "stale_run", code)
		confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
		assert.Equal(t, http.StatusConflict, confirm.StatusCode)
		assert.Equal(t, "stale_run", f.errCode(t, confirm))

		// The owner pauses and takes; run-1's open connection is not a valid
		// target for run-2, and run-1's Take is refused.
		pause := f.control(t, "pause", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{})
		require.Equal(t, http.StatusOK, pause.StatusCode)
		_ = pause.Body.Close()
		take := f.control(t, "take", fenceAgent, store.DesktopPrincipalAgent, ControlRequest{ConnectionID: agentConn})
		assert.Equal(t, http.StatusConflict, take.StatusCode)
		assert.Equal(t, "stale_run", f.errCode(t, take))
		o2, _ := f.ownerTakes(t)
		defer func() { _ = o2.Close() }()
		pass := f.passToAgent(t, agentConn)
		assert.Equal(t, http.StatusConflict, pass.StatusCode)
		assert.Equal(t, "target_connection_unavailable", f.errCode(t, pass))
		cur := f.stored(t)
		assert.Equal(t, fenceOwner, cur.ActiveOperatorID, "the owner keeps control")
		assert.Empty(t, cur.PendingOperatorID)
		expectStreamOpen(t, f.src, agentWS, 0x41, "run-1 socket (not yet rechecked) is merely a viewer")
		assert.Equal(t, fenceOwner, f.gate().Status().ActiveOperatorID)

		// A run-2 credential is served and receives the fresh transfer.
		f.run = fenceRun2
		agentWS2, init2 := f.dialAgent(t)
		pass = f.passToAgent(t, init2.ConnectionID)
		require.Equal(t, http.StatusOK, pass.StatusCode)
		_ = pass.Body.Close()
		f.agentReady(t, agentWS2, init2.ConnectionID)
		gen2 := f.stored(t).ControlGeneration
		assertAcceptedEdit(t, f.gate(), agentWS2, gen2, 'n')
		assert.Equal(t, init2.ConnectionID, f.gate().Status().DrivingConnID, "run-2's own connection drives")
	})

	t.Run("stale_stream_closed_on_recheck", func(t *testing.T) {
		prev := setStreamRevalidateInterval(100 * time.Millisecond)
		t.Cleanup(func() { setStreamRevalidateInterval(prev) })

		f := newFenceFixture(t, "fence-stale-recheck")
		ownerWS, agentWS, _, gen := f.handoffToAgent(t)
		defer func() { _ = ownerWS.Close() }()
		f.setAgent(func(a *store.Agent) { a.RunID = fenceRun2 })

		expectStreamClosed(t, agentWS, "run-1 stream once run-2 is current")
		cur := f.stored(t)
		assert.True(t, cur.ControlPaused, "closing the driving stale connection pauses control")
		assert.Empty(t, cur.ActiveOperatorID)
		assert.Greater(t, cur.ControlGeneration, gen)
		assert.True(t, f.gate().Status().ControlPaused)
		_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, 1, keyDowns(f.src.InjectedEvents()), "nothing from the stale run after the recheck")

		// Fresh positive control under run-2.
		f.run = fenceRun2
		agentWS2, init2 := f.dialAgent(t)
		o2, _ := f.ownerTakes(t)
		defer func() { _ = o2.Close() }()
		pass := f.passToAgent(t, init2.ConnectionID)
		require.Equal(t, http.StatusOK, pass.StatusCode)
		_ = pass.Body.Close()
		f.agentReady(t, agentWS2, init2.ConnectionID)
		assertAcceptedEdit(t, f.gate(), agentWS2, f.stored(t).ControlGeneration, 'p')
	})
}

// TestComponent_AgentFence_UnconfirmedFenceSurvivesRestart: a fence the host
// could not confirm is recorded durably on the desktop. After a simulated Hub
// restart (fresh Handlers over the same store and hosts) Take, Pass and
// confirm-target stay refused while the host still cannot confirm, an
// owner pause keeps the record, and once the host is reachable the next
// authority request reconciles it (the agent's retained connection is
// closed, the host acknowledges a paused generation) and then succeeds; a
// fresh explicit transfer to the resumed agent works.
func TestComponent_AgentFence_UnconfirmedFenceSurvivesRestart(t *testing.T) {
	f := newFenceFixture(t, "fence-restart")
	alloc := f.stored(t).AllocationID
	ownerWS, agentWS, agentConn, _ := f.handoffToAgent(t)
	defer func() { _ = ownerWS.Close() }()
	ownerInit := func() desktop.ObservationMarker {
		_, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)
		return init
	}
	oi := ownerInit()

	f.env.adapter.SetBrokerUnreachable(f.broker.ID, true)
	f.suspendAgentRow()
	require.Error(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	require.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status)

	// Hub restart: nothing in memory survives; the row does.
	f.env.restart(t)
	require.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status)

	refused := func(what string, resp *http.Response) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, resp.StatusCode, what)
		assert.Equal(t, "fence_unconfirmed", f.errCode(t, resp), what)
	}
	refused("take", f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: oi.ConnectionID}))
	// The record keeps control paused, so a Pass is refused by the
	// active-driver rule and a suspended agent by its liveness, both before
	// any host work; a live run-2 agent reaches the gate and is refused by it.
	pass := f.passToAgent(t, agentConn)
	assert.Equal(t, http.StatusForbidden, pass.StatusCode)
	assert.Equal(t, "not_authorized_to_pass", f.errCode(t, pass))
	confirm := f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusConflict, confirm.StatusCode)
	assert.Equal(t, "agent_not_live", f.errCode(t, confirm))
	f.resumeAgentRow(fenceRun2)
	refused("confirm-target after resume", f.agentDo(t, "control/confirm-target", ConfirmTargetRequest{TargetID: "editor-main"}))
	f.suspendAgentRow()

	// An owner pause while the host is unreachable keeps the record.
	pause := f.control(t, "pause", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{})
	assert.Equal(t, http.StatusServiceUnavailable, pause.StatusCode)
	_ = pause.Body.Close()
	assert.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status)
	assert.True(t, f.stored(t).ControlPaused)

	// The host is reachable again: the owner's Take reconciles, then succeeds.
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, false)
	oi = ownerInit()
	take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: oi.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	expectStreamClosed(t, agentWS, "retained run-1 stream on reconciliation")
	cur := f.stored(t)
	assert.Equal(t, store.DesktopStatusRunning, cur.Status)
	assert.Equal(t, fenceOwner, cur.ActiveOperatorID)
	assert.Equal(t, alloc, cur.AllocationID)
	st := f.gate().Status()
	assert.Equal(t, fenceOwner, st.ActiveOperatorID)
	assert.Equal(t, cur.ControlGeneration, st.ControlGeneration, "host and Hub agree after reconciliation")
	_, pErr := f.env.st.GetDesktopParticipant(context.Background(), f.desk.ID, fenceAgent)
	require.NoError(t, pErr, "the grant survives")

	// Fresh explicit transfer to the resumed agent under run-2.
	f.resumeAgentRow(fenceRun2)
	agentWS2, init2 := f.dialAgent(t)
	pass = f.passToAgent(t, init2.ConnectionID)
	require.Equal(t, http.StatusOK, pass.StatusCode)
	_ = pass.Body.Close()
	f.agentReady(t, agentWS2, init2.ConnectionID)
	assertAcceptedEdit(t, f.gate(), agentWS2, f.stored(t).ControlGeneration, 'w')
}

// TestComponent_AgentFence_PendingPassFencedAfterEligibilityRecheck: the
// window after the pending transfer's last eligibility recheck and before
// the conditional commit. In "fence_in_window" the suspension and the full
// fence land there. In "pending_pause_in_window" only the pause path runs
// there, with the target's connection left intact: the row pauses solely
// because the agent is its pending operator, so the commit fails and the
// agent never drives (the pending-operator clause of
// pauseControlIfPrincipalActive is exercised on its own).
func TestComponent_AgentFence_PendingPassFencedAfterEligibilityRecheck(t *testing.T) {
	t.Run("fence_in_window", func(t *testing.T) {
		f := newFenceFixture(t, "fence-after-recheck")
		alloc := f.stored(t).AllocationID
		ownerWS, _ := f.ownerTakes(t)
		defer func() { _ = ownerWS.Close() }()
		agentWS, init := f.dialAgent(t)

		var once sync.Once
		var fenceErr error
		var pendingSeen string
		f.env.handler.SetAfterEligibilityRecheckHook(func() {
			once.Do(func() {
				pendingSeen = f.stored(t).PendingOperatorID
				f.suspendAgentRow()
				fenceErr = f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1)
			})
		})
		resp := f.passToAgent(t, init.ConnectionID)
		f.env.handler.SetAfterEligibilityRecheckHook(nil)
		require.NoError(t, fenceErr)
		assert.Equal(t, fenceAgent, pendingSeen, "the fence ran while the agent was the pending operator")
		assert.NotEqual(t, http.StatusOK, resp.StatusCode, "the transfer must not complete")
		_ = resp.Body.Close()

		expectStreamClosed(t, agentWS, "agent stream fenced before commit")
		f.assertFenced(t, alloc)
		assert.Empty(t, f.src.InjectedEvents(), "no input was admitted")
		assert.Empty(t, f.gate().Status().DrivingConnID)
	})

	t.Run("pending_pause_in_window", func(t *testing.T) {
		f := newFenceFixture(t, "fence-pause-after-recheck")
		ownerWS, _ := f.ownerTakes(t)
		defer func() { _ = ownerWS.Close() }()
		agentWS, init := f.dialAgent(t)

		var once sync.Once
		var pauseErr error
		var genBefore, genAfter int64
		f.env.handler.SetAfterEligibilityRecheckHook(func() {
			once.Do(func() {
				cur := f.stored(t)
				genBefore = cur.ControlGeneration
				require.Equal(t, fenceAgent, cur.PendingOperatorID)
				require.Empty(t, cur.ActiveOperatorID)
				pauseErr = f.env.handler.pauseControlIfPrincipalActive(context.Background(), f.desk.ID, f.broker.ID, fenceAgent)
				genAfter = f.stored(t).ControlGeneration
			})
		})
		resp := f.passToAgent(t, init.ConnectionID)
		f.env.handler.SetAfterEligibilityRecheckHook(nil)
		require.NoError(t, pauseErr)
		assert.Greater(t, genAfter, genBefore, "a pending operator is paused")
		assert.NotEqual(t, http.StatusOK, resp.StatusCode, "the transfer must not complete")
		_ = resp.Body.Close()

		cur := f.stored(t)
		assert.True(t, cur.ControlPaused)
		assert.Empty(t, cur.ActiveOperatorID)
		assert.Empty(t, cur.PendingOperatorID)
		st := f.gate().Status()
		assert.True(t, st.ControlPaused)
		assert.Empty(t, st.ActiveOperatorID)
		assert.Empty(t, st.DrivingConnID)
		expectStreamOpen(t, f.src, agentWS, 0x4d, "the agent's connection was never closed")
		_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'm'))
		time.Sleep(50 * time.Millisecond)
		assert.Empty(t, f.src.InjectedEvents(), "the agent never drove")
	})
}

// countingAdapter wraps the local adapter and counts the host calls a fence
// reconciliation makes.
type countingAdapter struct {
	BrokerAdapter
	disconnects, runDisconnects, pauseAcks atomic.Int32
}

func (a *countingAdapter) DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error {
	a.disconnects.Add(1)
	return a.BrokerAdapter.DisconnectPrincipal(ctx, brokerID, desktopID, principalID)
}

func (a *countingAdapter) DisconnectPrincipalRun(ctx context.Context, brokerID, desktopID, principalID, runID string) error {
	a.runDisconnects.Add(1)
	return a.BrokerAdapter.DisconnectPrincipalRun(ctx, brokerID, desktopID, principalID, runID)
}

func (a *countingAdapter) PauseAndAckControl(ctx context.Context, brokerID, desktopID, allocationID string, newControlGen int64) (desktop.ControlAck, error) {
	a.pauseAcks.Add(1)
	return a.BrokerAdapter.PauseAndAckControl(ctx, brokerID, desktopID, allocationID, newControlGen)
}

func (a *countingAdapter) hostCalls() int32 {
	return a.disconnects.Load() + a.runDisconnects.Load() + a.pauseAcks.Load()
}

// markUnconfirmed drives the fixture into a recorded unconfirmed fence: the
// agent drives, is suspended, and its fence fails against an unreachable
// host; the host is reachable again afterwards. It returns the agent's
// retained stream and a fresh owner connection ID.
func (f *fenceFixture) markUnconfirmed(t *testing.T) (*websocket.Conn, string) {
	t.Helper()
	ownerWS, agentWS, _, _ := f.handoffToAgent(t)
	t.Cleanup(func() { _ = ownerWS.Close() })
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, true)
	f.suspendAgentRow()
	require.Error(t, f.env.handler.FenceAgentRun(context.Background(), fenceAgent, fenceRun1))
	require.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status)
	f.env.adapter.SetBrokerUnreachable(f.broker.ID, false)
	_, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)
	return agentWS, init.ConnectionID
}

// TestComponent_AgentFence_ReconcileClearsOnlyAtSnapshotGeneration: a
// reconciliation (A) clears the unconfirmed-fence record only at the
// generation it read before its host work. Whatever advances the row in that
// window - a new unresolved fence recorded by B, a pause B applies to an
// operator written concurrently, or a deletion - makes A's clear fail and
// the request stays refused with the record intact (or the row deleted); the
// next authorized request reconciles afresh and succeeds, also after a Hub
// restart.
func TestComponent_AgentFence_ReconcileClearsOnlyAtSnapshotGeneration(t *testing.T) {
	type tc struct {
		name   string
		during func(t *testing.T, f *fenceFixture)
	}
	cases := []tc{
		{"new_unresolved_fence_recorded", func(t *testing.T, f *fenceFixture) {
			f.env.handler.recordUnconfirmedFence(context.Background(), f.desk.ID)
		}},
		{"pause_of_concurrent_pending_operator", func(t *testing.T, f *fenceFixture) {
			// A pending operator written concurrently (as a transition that
			// slipped in would) is paused by B; the pause keeps the record.
			cur := f.stored(t)
			_, err := f.env.st.AdvanceDesktopControl(context.Background(), f.desk.ID, cur.ControlGeneration, store.DesktopControlUpdate{
				PendingOperatorID: fenceAgent, PendingOperatorKind: store.DesktopPrincipalAgent,
				ControlPaused: true, Status: store.DesktopStatusFenceUnconfirmed,
			})
			require.NoError(t, err)
			require.NoError(t, f.env.handler.pauseControlIfPrincipalActive(context.Background(), f.desk.ID, f.broker.ID, fenceAgent))
			assert.Empty(t, f.stored(t).PendingOperatorID)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFenceFixture(t, "fence-snap-"+c.name)
			agentWS, ownerConn := f.markUnconfirmed(t)
			genMarked := f.stored(t).ControlGeneration

			var once sync.Once
			var genDuring int64
			f.env.handler.SetBeforeFenceReconcileCommitHook(func() {
				once.Do(func() {
					c.during(t, f)
					genDuring = f.stored(t).ControlGeneration
				})
			})
			take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerConn})
			f.env.handler.SetBeforeFenceReconcileCommitHook(nil)
			assert.Equal(t, http.StatusConflict, take.StatusCode)
			assert.Equal(t, "fence_unconfirmed", f.errCode(t, take))
			assert.Greater(t, genDuring, genMarked, "B advanced the generation during A's window")
			cur := f.stored(t)
			assert.Equal(t, store.DesktopStatusFenceUnconfirmed, cur.Status, "B's record stays intact")
			assert.Equal(t, genDuring, cur.ControlGeneration, "A did not write at a newer generation")
			assert.True(t, cur.ControlPaused)
			assert.Empty(t, cur.ActiveOperatorID)
			expectStreamClosed(t, agentWS, "retained agent stream (A's host work ran)")

			// After a restart the record still holds; the next authorized
			// request reconciles afresh and succeeds.
			f.env.restart(t)
			require.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status)
			_, _, init := dialCorrelatedStream(t, f.env.srv.URL, f.desk.ID, fenceOwner, store.DesktopPrincipalHuman)
			take = f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: init.ConnectionID})
			require.Equal(t, http.StatusOK, take.StatusCode)
			_ = take.Body.Close()
			cur = f.stored(t)
			assert.Equal(t, store.DesktopStatusRunning, cur.Status)
			assert.Equal(t, fenceOwner, cur.ActiveOperatorID)
			assert.Equal(t, cur.ControlGeneration, f.gate().Status().ControlGeneration)
		})
	}

	t.Run("concurrent_deletion_is_never_undone", func(t *testing.T) {
		f := newFenceFixture(t, "fence-snap-delete")
		_, ownerConn := f.markUnconfirmed(t)
		var once sync.Once
		f.env.handler.SetBeforeFenceReconcileCommitHook(func() {
			once.Do(func() {
				_, err := f.env.st.MarkDesktopDeleting(context.Background(), f.desk.ID, time.Now().UTC())
				require.NoError(t, err)
			})
		})
		take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerConn})
		f.env.handler.SetBeforeFenceReconcileCommitHook(nil)
		assert.Equal(t, http.StatusConflict, take.StatusCode)
		assert.Equal(t, "fence_unconfirmed", f.errCode(t, take))
		cur := f.stored(t)
		require.NotNil(t, cur.DeletedAt, "the deletion stands")
		assert.Equal(t, store.DesktopStatusDeleting, cur.Status, "the reconciliation did not rewrite the deleted row")
		assert.True(t, cur.ControlPaused)
	})
}

// TestComponent_AgentFence_UnconfirmedFenceDeniesIneligibleCallersWithoutHostCalls:
// on a desktop with a recorded unconfirmed fence, a caller that is not
// eligible to hold or pass control - unauthorized for the project, not a
// participant, a viewer, or an agent without a live run - is denied before
// any reconciliation, with zero host calls; an eligible caller's request
// then reconciles (host calls happen) and succeeds.
func TestComponent_AgentFence_UnconfirmedFenceDeniesIneligibleCallersWithoutHostCalls(t *testing.T) {
	f := newFenceFixture(t, "fence-zero-calls")
	f.env.seedUser(t, fenceWatcher)
	add := f.env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/participants", fenceOwner, store.DesktopPrincipalHuman, AddParticipantRequest{
		PrincipalID: fenceWatcher, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer,
	})
	require.Equal(t, http.StatusOK, add.StatusCode)
	_ = add.Body.Close()
	f.env.seedUser(t, "denied-1")
	_, ownerConn := f.markUnconfirmed(t)

	counting := &countingAdapter{BrokerAdapter: f.env.adapter}
	f.env.deps.setAdapter(counting)
	f.env.deps.denyProjectAccess("denied-1")

	type attempt struct {
		what, principal, kind, action string
		body                          any
		wantStatus                    int
		wantCode                      string
	}
	attempts := []attempt{
		{"unauthorized take", "denied-1", store.DesktopPrincipalHuman, "take", ControlRequest{ConnectionID: "any"}, http.StatusForbidden, "forbidden"},
		{"non-participant take", "stranger-1", store.DesktopPrincipalHuman, "take", ControlRequest{ConnectionID: "any"}, http.StatusForbidden, "not_a_participant"},
		{"non-participant pass", "stranger-1", store.DesktopPrincipalHuman, "pass", ControlRequest{TargetPrincipalID: fenceOwner, ConnectionID: "any"}, http.StatusForbidden, "not_a_participant"},
		{"non-participant confirm", "stranger-1", store.DesktopPrincipalHuman, "confirm-target", ConfirmTargetRequest{TargetID: "editor-main"}, http.StatusForbidden, "not_a_participant"},
		{"viewer take", fenceWatcher, store.DesktopPrincipalHuman, "take", ControlRequest{ConnectionID: "any"}, http.StatusForbidden, "viewer_cannot_operate"},
		{"viewer pass", fenceWatcher, store.DesktopPrincipalHuman, "pass", ControlRequest{TargetPrincipalID: fenceOwner, ConnectionID: "any"}, http.StatusForbidden, "not_authorized_to_pass"},
		{"viewer confirm", fenceWatcher, store.DesktopPrincipalHuman, "confirm-target", ConfirmTargetRequest{TargetID: "editor-main"}, http.StatusForbidden, "viewer_cannot_operate"},
		{"suspended agent take", fenceAgent, store.DesktopPrincipalAgent, "take", ControlRequest{ConnectionID: "any"}, http.StatusConflict, "agent_not_live"},
		{"suspended agent confirm", fenceAgent, store.DesktopPrincipalAgent, "confirm-target", ConfirmTargetRequest{TargetID: "editor-main"}, http.StatusConflict, "agent_not_live"},
	}
	for _, a := range attempts {
		resp := f.env.doJSONRun(t, http.MethodPost, "/api/v1/desktops/"+f.desk.ID+"/control/"+a.action, a.principal, a.kind, f.runFor(a.principal, a.kind), a.body)
		assert.Equal(t, a.wantStatus, resp.StatusCode, a.what)
		assert.Equal(t, a.wantCode, f.errCode(t, resp), a.what)
		assert.Equal(t, int32(0), counting.hostCalls(), "%s: no host call before eligibility", a.what)
	}
	assert.Equal(t, store.DesktopStatusFenceUnconfirmed, f.stored(t).Status, "the record is untouched")

	// The eligible owner reconciles (host calls happen) and takes control.
	take := f.control(t, "take", fenceOwner, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: ownerConn})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	assert.Greater(t, counting.disconnects.Load(), int32(0), "the suspended agent was disconnected on the host")
	assert.Greater(t, counting.pauseAcks.Load(), int32(0), "the host acknowledged the reconciled generation")
	assert.Equal(t, store.DesktopStatusRunning, f.stored(t).Status)
}
