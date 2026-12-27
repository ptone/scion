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
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectClosed asserts that ws was closed by the server (a prompt close
// error, not a read timeout).
func expectClosed(t *testing.T, ws *websocket.Conn, what string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		_, _, err := ws.ReadMessage()
		if err == nil {
			continue
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("%s: expected server close, got read timeout", what)
		}
		return
	}
}

// expectOpen asserts that ws is still served: a pushed upstream frame is
// delivered to it.
func expectOpen(t *testing.T, src *SyntheticCaptureSource, ws *websocket.Conn, marker byte, what string) {
	t.Helper()
	src.PushFrame(MakeLiveTestFrame(32, 24, 1, marker))
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err, "%s: connection must remain open", what)
		if mt == websocket.BinaryMessage && len(data) > 16 && data[16] == marker {
			return
		}
	}
}

// readCurrentMarker drains ws until the observation marker the gate currently
// requires for viewerID arrives (earlier pushed frames and their markers may
// still be queued on the connection).
func readCurrentMarker(t *testing.T, gate *InputGate, ws *websocket.Conn, viewerID string) ObservationMarker {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m))
		_, required, _, ctrlGen := gate.ViewerNeedsRenewal(viewerID)
		if m.ObservationSeq == required && m.ControlGeneration == ctrlGen {
			return m
		}
	}
}

// TestComponent_DisconnectPrincipalRun_IsRunBound drives the real multiplexer
// and WebSocket writer with one agent principal connected under two runs
// (the suspended run r1 driving with Shift held, the replacement run r2
// watching) beside an unrelated human. A fence for r1 closes only r1's
// connection, pauses control, releases the held modifier and leaves r2 and
// the human connected; after r2 receives fresh control, a late fence for r1
// changes nothing and r2 keeps typing; an unbound fence closes every run.
func TestComponent_DisconnectPrincipalRun_IsRunBound(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x31)
	src := NewSyntheticCaptureSource(live)
	const allocID = "alloc-run-fence"
	mux := NewSessionMultiplexer(allocID, "RunFence", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			ViewerID:      q.Get("vid"),
			PrincipalID:   q.Get("principal"),
			PrincipalKind: q.Get("kind"),
			Role:          "operator",
			RunID:         q.Get("run"),
		})
	}))
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	var pauses []ControlAck
	mux.Gate().SetOnHostPause(func(ack ControlAck) { pauses = append(pauses, ack) })

	wsR1, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=ag-r1&principal=ag-1&kind=agent&run=r1")
	wsR2, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=ag-r2&principal=ag-1&kind=agent&run=r2")
	wsHuman, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=h-1&principal=h-1&kind=human")
	require.Equal(t, 3, mux.LiveViewerCount())

	// r1 drives at generation 1 with a confirmed target and Shift held.
	require.NoError(t, mux.ActivateOperator(allocID, 1, "ag-1", "agent", "ag-r1"))
	_, m := readFrameAndMarker(t, wsR1)
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(m.AllocationID, m.ConnectionID, "ag-1", m.CorrelationToken,
		m.ObservationSeq, m.SessionGeneration, m.ControlGeneration, m.Width, m.Height))
	require.NoError(t, mux.Gate().ConfirmViewerTarget(allocID, "ag-r1", "editor"))
	require.NoError(t, wsR1.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, KeysymShiftL)))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 1 }, 2*time.Second, 10*time.Millisecond)

	// Fence r1: only r1's socket closes; control pauses at generation 2
	// with the held Shift released; r2 and the human stay connected.
	mux.DisconnectPrincipalRun("ag-1", "r1")
	expectClosed(t, wsR1, "fenced run r1")
	require.Len(t, pauses, 1)
	assert.Equal(t, int64(2), pauses[0].ControlGeneration)
	assert.Contains(t, pauses[0].ReleasedKeysyms, KeysymShiftL)
	st := mux.Status()
	assert.True(t, st.ControlPaused)
	assert.Empty(t, st.ActiveOperatorID)
	assert.Equal(t, 2, mux.LiveViewerCount())
	events := src.InjectedEvents()
	require.Len(t, events, 2, "the held Shift must be released at the editor")
	assert.False(t, events[1].KeyDown)
	assert.Equal(t, KeysymShiftL, events[1].Keysym)
	expectOpen(t, src, wsR2, 0x32, "replacement run r2")
	expectOpen(t, src, wsHuman, 0x33, "unrelated human")

	// Input from the surviving (not yet transferred) r2 is refused while paused.
	ok, reason := mux.Gate().SubmitInput("ag-r2", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true})
	assert.False(t, ok)
	assert.Equal(t, RejectControlPaused, reason)

	// r2 receives fresh control at generation 2 and types once.
	require.NoError(t, mux.ActivateOperator(allocID, 2, "ag-1", "agent", "ag-r2"))
	m2 := readCurrentMarker(t, mux.Gate(), wsR2, "ag-r2")
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(m2.AllocationID, m2.ConnectionID, "ag-1", m2.CorrelationToken,
		m2.ObservationSeq, m2.SessionGeneration, m2.ControlGeneration, m2.Width, m2.Height))
	require.NoError(t, mux.Gate().ConfirmViewerTarget(allocID, "ag-r2", "editor"))
	require.NoError(t, wsR2.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'b')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 3 }, 2*time.Second, 10*time.Millisecond)

	// A late fence for the old run r1 touches nothing: r2 keeps driving.
	mux.DisconnectPrincipalRun("ag-1", "r1")
	require.Len(t, pauses, 1, "late old-run fence must not pause the replacement")
	st = mux.Status()
	assert.False(t, st.ControlPaused)
	assert.Equal(t, "ag-r2", st.DrivingConnID)
	assert.Equal(t, 2, mux.LiveViewerCount())
	require.NoError(t, wsR2.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(false, 'b')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 4 }, 2*time.Second, 10*time.Millisecond)

	// An unbound fence closes every run of the principal and pauses r2.
	mux.DisconnectPrincipalRun("ag-1", "")
	expectClosed(t, wsR2, "unbound fence r2")
	require.Len(t, pauses, 2)
	assert.True(t, mux.Status().ControlPaused)
	assert.Equal(t, 1, mux.LiveViewerCount())
	expectOpen(t, src, wsHuman, 0x34, "unrelated human after unbound fence")
}

// TestComponent_CheckLiveViewerRun_IsRunBound: a connection is a valid
// transfer target for its principal only when it was authenticated for the
// run the check names; an empty run accepts any connection of the principal.
func TestComponent_CheckLiveViewerRun_IsRunBound(t *testing.T) {
	gate := NewInputGate(1, 1, NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x55)))
	gate.SetInstanceID("alloc-run-check")
	gate.RegisterViewer("conn-run1", "agent-1", "agent", "operator", "run-1")
	gate.RegisterViewer("conn-human", "user-1", "human", "owner", "")

	require.NoError(t, gate.CheckLiveViewerRun("alloc-run-check", "conn-run1", "agent-1", "run-1"))
	require.NoError(t, gate.CheckLiveViewerRun("alloc-run-check", "conn-run1", "agent-1", ""))
	require.NoError(t, gate.CheckLiveViewer("alloc-run-check", "conn-run1", "agent-1"))
	err := gate.CheckLiveViewerRun("alloc-run-check", "conn-run1", "agent-1", "run-2")
	require.ErrorIs(t, err, ErrTargetConnectionUnavailable, "a superseded run's connection is not a target for the current run")
	err = gate.CheckLiveViewerRun("alloc-run-check", "conn-human", "user-1", "run-1")
	require.ErrorIs(t, err, ErrTargetConnectionUnavailable, "a human connection carries no run")
	require.NoError(t, gate.CheckLiveViewerRun("alloc-run-check", "conn-human", "user-1", ""))
}

// TestUnit_SessionMultiplexer_DisconnectPrincipalRun_FiltersByRun pins the
// run filter of DisconnectPrincipalRun on the multiplexer itself: for the
// named principal it closes the connections of the named run and those with
// no run, keeps connections of other runs, and never touches another
// principal; an empty run closes every connection of the principal.
func TestUnit_SessionMultiplexer_DisconnectPrincipalRun_FiltersByRun(t *testing.T) {
	src := NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x11))
	m := NewSessionMultiplexer("alloc-run-filter", "Run Filter", 1, 1, src)
	t.Cleanup(func() { _ = m.Close() })
	add := func(id, principal, kind, runID string) *viewerConn {
		v := &viewerConn{id: id, identity: ViewerIdentity{PrincipalID: principal, PrincipalKind: kind, Role: "operator", RunID: runID}, closedCh: make(chan struct{})}
		m.mu.Lock()
		m.viewers[id] = v
		m.mu.Unlock()
		m.gate.RegisterViewer(id, principal, kind, "operator", runID)
		return v
	}
	closed := func(v *viewerConn) bool {
		select {
		case <-v.closedCh:
			return true
		default:
			return false
		}
	}
	run1 := add("c-run1", "agent-1", "agent", "run-1")
	run2 := add("c-run2", "agent-1", "agent", "run-2")
	noRun := add("c-norun", "agent-1", "agent", "")
	other := add("c-other", "agent-2", "agent", "run-1")
	human := add("c-human", "user-1", "human", "")

	m.DisconnectPrincipalRun("agent-1", "run-1")
	assert.True(t, closed(run1), "the named run's connection is closed")
	assert.True(t, closed(noRun), "a connection without a run is closed with any run of its principal")
	assert.False(t, closed(run2), "another run of the same principal survives")
	assert.False(t, closed(other), "another principal on the same run survives")
	assert.False(t, closed(human))
	assert.NoError(t, m.CheckLiveViewer("alloc-run-filter", "c-run2", "agent-1"), "the surviving run stays registered on the gate")
	assert.ErrorIs(t, m.CheckLiveViewer("alloc-run-filter", "c-run1", "agent-1"), ErrTargetConnectionUnavailable)

	m.DisconnectPrincipalRun("agent-1", "")
	assert.True(t, closed(run2), "an empty run closes every connection of the principal")
	assert.False(t, closed(other))
	assert.False(t, closed(human))
}
