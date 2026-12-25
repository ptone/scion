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
	"bufio"
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dialRFBViewer connects a WebSocket RFB 3.8 client to wsURL and completes the
// RFB handshake, returning the connected socket and the first FramebufferUpdate
// received.
func dialRFBViewer(t *testing.T, wsURL string) (*websocket.Conn, []byte) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	// 1. Server ProtocolVersion
	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, RFBProtocolVersion38, string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(RFBProtocolVersion38)))

	// 2. Security types -> select None (1)
	_, secTypes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.True(t, len(secTypes) >= 2 && secTypes[1] == RFBSecurityNone)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{RFBSecurityNone}))

	// 3. SecurityResult OK
	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, uint32(0), binary.BigEndian.Uint32(secRes))

	// 4. ClientInit (shared=1) -> ServerInit
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, srvInit, err := ws.ReadMessage()
	require.NoError(t, err)
	require.True(t, len(srvInit) >= 24)

	// 5. Initial FramebufferUpdate pushed by multiplexer
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, frame, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, RFBMsgFramebufferUpdate, frame[0])
	_ = ws.SetReadDeadline(time.Time{})
	return ws, frame
}

func TestSimulation_GrayScreenNegativeControl(t *testing.T) {
	src := NewSyntheticCaptureSource(nil)
	mux := NewSessionMultiplexer("desk-gray", "Gray Test", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	// Before any frame: gray/unready.
	st := mux.Status()
	assert.False(t, st.FrameReady)
	assert.True(t, st.GrayScreenDetected)

	// Push uniform flat gray screen (WayVNC 0.9.1 negative control).
	src.PushFrame(MakeGrayTestFrame(64, 48, 1))
	st = mux.Status()
	assert.False(t, st.FrameReady)
	assert.True(t, st.GrayScreenDetected)

	// Register active operator and activate control; input MUST still be blocked.
	gate := mux.Gate()
	gate.RegisterViewer("v-op", "user-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator(1, "user-1", "human"))
	assert.Error(t, gate.AckViewerObservation("v-op"), "must not ack observation on gray screen")

	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectGrayScreen, reason)
	assert.Empty(t, src.InjectedEvents())

	// Output power-off after a live frame also reverts to gray/unready.
	src.PushFrame(MakeLiveTestFrame(64, 48, 1, 0xAA))
	assert.True(t, mux.Status().FrameReady)
	assert.False(t, mux.Status().GrayScreenDetected)

	src.PushFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: 1})
	assert.False(t, mux.Status().FrameReady)
	assert.True(t, mux.Status().GrayScreenDetected)
}

func TestSimulation_BlindInputBlockingAndFocusRenewal(t *testing.T) {
	live := MakeLiveTestFrame(64, 48, 1, 0xCC)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.UpdateFrame(live)
	gate.RegisterViewer("v-op", "op-1", "agent", "operator")
	require.NoError(t, gate.ActivateOperator(1, "op-1", "agent"))

	// Even as active operator with a live frame, blind input is blocked until
	// this viewer receives the frame AND acknowledges observation readiness.
	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)
	assert.Error(t, gate.AckViewerObservation("v-op"))

	// Deliver frame to this viewer and acknowledge observation.
	gate.RecordFrameDeliveredToViewer("v-op", live)
	require.NoError(t, gate.AckViewerObservation("v-op"))

	// D2 gate #4: agent operator must also explicitly confirm target on handback.
	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectTargetUnconfirmed, reason)
	require.NoError(t, gate.ConfirmViewerTarget("v-op", "editor-orchid"))

	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok)
	assert.Empty(t, reason)

	// After focus/target change (or geometry resize), blind input is blocked again
	// until renewed observation and renewed target confirmation.
	gate.RequireFreshObservation()
	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'y', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)

	// Geometry change also requires fresh frame delivery at the new geometry.
	resized := MakeLiveTestFrame(80, 60, 1, 0xDD)
	gate.UpdateFrame(resized)
	assert.Error(t, gate.AckViewerObservation("v-op"))
	gate.RecordFrameDeliveredToViewer("v-op", resized)
	require.NoError(t, gate.AckViewerObservation("v-op"))
	require.NoError(t, gate.ConfirmViewerTarget("v-op", "editor-orchid"))

	ok, _ = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok)
}

func TestSimulation_D2_CaptureHealth_HealthyUniformGray_And_StalledNonGray(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	src := NewSyntheticCaptureSource(nil)
	gate := NewInputGate(1, 1, src)
	gate.SetClock(func() time.Time { return now })
	gate.SetCaptureStaleTimeout(5 * time.Second)
	gate.RegisterViewer("v-op", "user-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator(1, "user-1", "human"))

	// (a) Healthy uniform-gray content MUST NOT false-fail (pixel color alone
	// cannot establish failure).
	healthyGray := MakeHealthyUniformGrayTestFrame(64, 48, 1)
	healthyGray.CapturedAt = now
	gate.UpdateFrame(healthyGray)
	st := gate.Status()
	assert.True(t, st.FrameReady, "healthy uniform-gray content must be ready")
	assert.True(t, st.CaptureHealthy)
	assert.False(t, st.CaptureStalled)
	assert.False(t, st.GrayScreenDetected)

	gate.RecordFrameDeliveredToViewer("v-op", healthyGray)
	require.NoError(t, gate.AckViewerObservation("v-op"))
	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'g', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok, "healthy uniform-gray content must accept observed input (reason=%s)", reason)

	// (b) Stalled capture holding an old non-gray image MUST FAIL readiness and
	// block input even though pixels are colorful.
	colorful := MakeLiveTestFrame(64, 48, 1, 0xCC)
	colorful.CapturedAt = now
	gate.UpdateFrame(colorful)
	gate.RecordFrameDeliveredToViewer("v-op", colorful)
	require.NoError(t, gate.AckViewerObservation("v-op"))
	assert.True(t, gate.Status().FrameReady)

	// Advance clock past stale timeout without any fresh frame from upstream.
	now = now.Add(10 * time.Second)
	st = gate.Status()
	assert.False(t, st.FrameReady, "stalled capture holding old non-gray image must fail readiness")
	assert.True(t, st.CaptureStalled)

	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 's', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectCaptureStalled, reason)
}

func TestSimulation_ObserverExclusionAndExclusiveHandoffWithModifierRelease(t *testing.T) {
	live := MakeLiveTestFrame(64, 48, 1, 0xAB)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.UpdateFrame(live)

	gate.RegisterViewer("v-op1", "op-1", "agent", "operator")
	gate.RegisterViewer("v-op2", "op-2", "human", "owner")
	gate.RegisterViewer("v-view", "viewer-1", "human", "viewer")

	require.NoError(t, gate.ActivateOperator(1, "op-1", "agent"))
	gate.RecordFrameDeliveredToViewer("v-op1", live)
	gate.RecordFrameDeliveredToViewer("v-op2", live)
	gate.RecordFrameDeliveredToViewer("v-view", live)
	require.NoError(t, gate.AckViewerObservation("v-op1"))
	require.NoError(t, gate.ConfirmViewerTarget("v-op1", "editor-cobalt"))
	require.NoError(t, gate.AckViewerObservation("v-op2"))
	require.NoError(t, gate.AckViewerObservation("v-view"))

	// Observer (viewer role) and inactive operator (op-2) cannot inject Key, Pointer, or CutText.
	for _, ev := range []InputEvent{
		{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1},
		{Kind: InputKindPointer, ButtonMask: 1, X: 10, Y: 10, ControlGeneration: 1},
		{Kind: InputKindClipboard, Text: "pasted", ControlGeneration: 1},
	} {
		ok, reason := gate.SubmitInput("v-view", ev)
		assert.False(t, ok)
		assert.Equal(t, RejectViewerRole, reason)

		ok, reason = gate.SubmitInput("v-op2", ev)
		assert.False(t, ok)
		assert.Equal(t, RejectNotActiveOperator, reason)
	}

	// Active operator op-1 presses Shift_L and queues a delayed key event for gen 1.
	ok, _ := gate.SubmitInput("v-op1", InputEvent{
		Kind: InputKindKey, Keysym: KeysymShiftL, KeyDown: true, ControlGeneration: 1,
	})
	require.True(t, ok)
	gate.EnqueueInput("v-op1", InputEvent{
		Kind: InputKindKey, Keysym: 'Q', KeyDown: true, ControlGeneration: 1,
	})

	// Handoff cutoff: pause & advance to gen 2.
	ack := gate.PauseAndAcknowledge(2)
	assert.Equal(t, int64(2), ack.ControlGeneration)
	assert.True(t, ack.Paused)
	assert.Equal(t, 1, ack.DiscardedQueued)
	assert.Contains(t, ack.ReleasedModifiers, "Shift_L")
	assert.Contains(t, ack.ReleasedKeysyms, KeysymShiftL)

	// Verify Shift_L key-up was synthesized to upstream and queued 'Q' was discarded.
	injected := src.InjectedEvents()
	require.Len(t, injected, 2)
	assert.Equal(t, KeysymShiftL, injected[0].Keysym)
	assert.True(t, injected[0].KeyDown)
	assert.Equal(t, KeysymShiftL, injected[1].Keysym)
	assert.False(t, injected[1].KeyDown)

	// While paused (host acked gen 2, not yet activated), ZERO participants can type.
	ok, reason := gate.SubmitInput("v-op1", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1})
	assert.False(t, ok)
	assert.Equal(t, RejectStaleGeneration, reason)

	ok, reason = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.False(t, ok)
	assert.Equal(t, RejectControlPaused, reason)

	// Activate op-2 on gen 2; op-2 must observe a fresh frame on gen 2 before typing.
	require.NoError(t, gate.ActivateOperator(2, "op-2", "human"))
	ok, reason = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)

	gate.RecordFrameDeliveredToViewer("v-op2", live)
	require.NoError(t, gate.AckViewerObservation("v-op2"))
	ok, _ = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.True(t, ok)

	// Check per-generation metrics & trace.
	metrics := gate.MetricsSnapshot()
	assert.Equal(t, int64(1), metrics[1].Accepted)
	assert.Equal(t, int64(1), metrics[2].Accepted)
	assert.NotNil(t, metrics[2].PauseAckedAt)
	assert.NotNil(t, metrics[2].ActivatedAt)
	assert.NotEmpty(t, gate.TraceSnapshot())
}

func TestSimulation_SingleCaptureFanOut_BothConnectionOrdersAndReconnect(t *testing.T) {
	for _, order := range []string{"driver-first", "observer-first"} {
		t.Run(order, func(t *testing.T) {
			live := MakeLiveTestFrame(32, 24, 1, 0x11)
			src := NewSyntheticCaptureSource(live)
			mux := NewSessionMultiplexer("desk-"+order, "Order Test", 1, 1, src)
			mux.Start(context.Background())
			t.Cleanup(func() { _ = mux.Close() })

			require.NoError(t, mux.Gate().ActivateOperator(1, "driver", "human"))

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role := r.URL.Query().Get("role")
				principal := r.URL.Query().Get("principal")
				_ = mux.ServeViewerWS(w, r, ViewerIdentity{
					PrincipalID:   principal,
					PrincipalKind: "human",
					Role:          role,
				})
			}))
			t.Cleanup(srv.Close)
			wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

			var driverWS, observerWS *websocket.Conn
			var driverFrame, observerFrame []byte
			if order == "driver-first" {
				driverWS, driverFrame = dialRFBViewer(t, wsBase+"?principal=driver&role=owner")
				observerWS, observerFrame = dialRFBViewer(t, wsBase+"?principal=observer&role=viewer")
			} else {
				observerWS, observerFrame = dialRFBViewer(t, wsBase+"?principal=observer&role=viewer")
				driverWS, driverFrame = dialRFBViewer(t, wsBase+"?principal=driver&role=owner")
			}
			// Both viewers saw the initial non-gray marker pixel (0x11 at offset 16).
			assert.Equal(t, byte(0x11), driverFrame[16])
			assert.Equal(t, byte(0x11), observerFrame[16])

			// Push a new frame marker (0x77); both viewers must receive it.
			src.PushFrame(MakeLiveTestFrame(32, 24, 1, 0x77))
			for _, ws := range []*websocket.Conn{driverWS, observerWS} {
				_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
				_, upd, err := ws.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, byte(0x77), upd[16])
			}

			// Wait for WS writer to complete frame write, then send explicit correlated observation ack.
			require.Eventually(t, func() bool {
				obs := mux.Gate().PrincipalObservations("driver")
				if len(obs) == 0 || obs[0].DeliveredObservationSeq != obs[0].RequiredObservationSeq {
					return false
				}
				return mux.Gate().AckObservationByPrincipal("driver", obs[0].DeliveredObservationSeq, obs[0].SessionGeneration, obs[0].ControlGeneration, obs[0].Width, obs[0].Height) == nil
			}, 2*time.Second, 10*time.Millisecond)
			require.Eventually(t, func() bool {
				obs := mux.Gate().PrincipalObservations("observer")
				if len(obs) == 0 || obs[0].DeliveredObservationSeq != obs[0].RequiredObservationSeq {
					return false
				}
				return mux.Gate().AckObservationByPrincipal("observer", obs[0].DeliveredObservationSeq, obs[0].SessionGeneration, obs[0].ControlGeneration, obs[0].Width, obs[0].Height) == nil
			}, 2*time.Second, 10*time.Millisecond)

			// Observer keystroke is dropped; driver keystroke is accepted.
			require.NoError(t, observerWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'O')))
			require.NoError(t, driverWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, KeysymShiftL)))
			require.NoError(t, driverWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'D')))

			require.Eventually(t, func() bool {
				return len(src.InjectedEvents()) == 2
			}, 2*time.Second, 10*time.Millisecond)
			evs := src.InjectedEvents()
			assert.Equal(t, KeysymShiftL, evs[0].Keysym)
			assert.Equal(t, uint32('D'), evs[1].Keysym)

			// Disconnect driver: allocation stays alive, control pauses, Shift_L is released!
			require.NoError(t, driverWS.Close())
			require.Eventually(t, func() bool {
				return mux.Status().ControlPaused
			}, 2*time.Second, 10*time.Millisecond)
			assert.Equal(t, 1, mux.LiveViewerCount(), "observer remains connected")

			// D3: Ordinary last-viewer disconnect (both viewers leaving) preserves
			// the live allocation and upstream capture until explicit DELETE.
			require.NoError(t, observerWS.Close())
			require.Eventually(t, func() bool {
				return mux.LiveViewerCount() == 0
			}, 2*time.Second, 10*time.Millisecond)
			assert.True(t, mux.Status().FrameReady, "upstream capture remains alive after last viewer disconnects")
			assert.True(t, mux.Status().ControlPaused)

			// Reconnecting driver receives full live frame and does NOT auto-resume control.
			driverWS2, reconnectFrame := dialRFBViewer(t, wsBase+"?principal=driver&role=owner")
			_ = driverWS2
			assert.Equal(t, byte(0x77), reconnectFrame[16], "reconnecting viewer receives latest full frame")
			assert.True(t, mux.Status().ControlPaused)
		})
	}
}

func TestComponent_RFBCaptureSource_RealTCPLoopbackFanOut(t *testing.T) {
	// Minimal real TCP RFB 3.8 server on loopback.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var receivedKeys []uint32
	var keysMu sync.Mutex
	frame := MakeLiveTestFrame(16, 16, 1, 0x55)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte(RFBProtocolVersion38))
		ver := make([]byte, 12)
		if _, err := bufio.NewReader(br).Read(ver); err != nil {
			return
		}
		_, _ = conn.Write([]byte{1, RFBSecurityNone})
		_, _ = br.ReadByte()
		_, _ = conn.Write([]byte{0, 0, 0, 0})
		_, _ = br.ReadByte() // ClientInit
		_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Loopback RFB"))

		for {
			msgType, err := br.ReadByte()
			if err != nil {
				return
			}
			switch msgType {
			case RFBMsgSetEncodings:
				var hdr [3]byte
				_, _ = br.Read(hdr[:])
				n := int(binary.BigEndian.Uint16(hdr[1:3]))
				enc := make([]byte, n*4)
				_, _ = br.Read(enc)
			case RFBMsgFramebufferUpdateRequest:
				var req [9]byte
				_, _ = br.Read(req[:])
				if req[0] == 0 {
					_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
				}
			case RFBMsgKeyEvent:
				var ev [7]byte
				_, _ = br.Read(ev[:])
				ks := binary.BigEndian.Uint32(ev[3:7])
				keysMu.Lock()
				receivedKeys = append(receivedKeys, ks)
				keysMu.Unlock()
			}
		}
	}()

	src := NewRFBCaptureSource(ln.Addr().String(), 1)
	mux := NewSessionMultiplexer("desk-rfb", "Loopback", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })

	require.Eventually(t, func() bool {
		return mux.Status().FrameReady && !mux.Status().GrayScreenDetected
	}, 3*time.Second, 20*time.Millisecond)

	gate := mux.Gate()
	gate.RegisterViewer("v1", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator(1, "op-1", "human"))
	gate.RecordFrameDeliveredToViewer("v1", src.LatestFrame())
	require.NoError(t, gate.AckViewerObservation("v1"))

	ok, _ := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'K', KeyDown: true, ControlGeneration: 1})
	require.True(t, ok)

	require.Eventually(t, func() bool {
		keysMu.Lock()
		defer keysMu.Unlock()
		return len(receivedKeys) == 1 && receivedKeys[0] == 'K'
	}, 2*time.Second, 20*time.Millisecond)
}

func TestComponent_BrokerDesktopManager_EligibilityCapacityAndIdempotentDelete(t *testing.T) {
	// 1. Agent-only broker MUST reject desktop placement.
	agentOnly := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "broker-agents-only",
		TargetID: "docker-1",
	})
	_, err := agentOnly.ReserveAndCreate(context.Background(), "d1", "Desktop 1", 1, 1)
	assert.ErrorIs(t, err, ErrDesktopWorkloadUnsupported)

	// 2. Supported but not locally opted-in MUST reject.
	disabled := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-disabled",
		TargetID:           "docker-2",
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents"},
	})
	_, err = disabled.ReserveAndCreate(context.Background(), "d2", "Desktop 2", 1, 1)
	assert.ErrorIs(t, err, ErrDesktopWorkloadDisabled)

	// 3. Desktop-only broker admits desktop with zero agents, enforces atomic
	// capacity cap, and releases capacity strictly ONCE under concurrent deletes.
	desktopOnly := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-desktops-only",
		TargetID:           "linux-vm-1",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        1,
	})
	var wg sync.WaitGroup
	var wins int
	var winMu sync.Mutex
	var allocID string
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "desk-" + string(rune('a'+idx))
			alloc, err := desktopOnly.ReserveAndCreate(context.Background(), id, id, 1, 1)
			if err == nil {
				winMu.Lock()
				wins++
				allocID = alloc.AllocationID
				winMu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, wins, "atomic capacity reservation must admit strictly 1 desktop for max=1")
	used, maxSlots, releases := desktopOnly.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Equal(t, 1, maxSlots)
	assert.Equal(t, 0, releases)

	// Concurrent + repeated DeleteAllocation calls MUST release strictly ONCE.
	var delWins int
	var delMu sync.Mutex
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := desktopOnly.DeleteAllocation(allocID)
			assert.NoError(t, err)
			if rel {
				delMu.Lock()
				delWins++
				delMu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, delWins, "concurrent deletes must release capacity strictly once")
	used, _, releases = desktopOnly.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases)
}

func TestComponent_WebSocketOriginCheckAndReadLimit(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x22)
	src := NewSyntheticCaptureSource(live)
	mux := NewSessionMultiplexer("desk-ws-sec", "WS Security", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   "user-1",
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Foreign Origin header MUST be rejected with 403 Forbidden.
	foreignHdr := http.Header{"Origin": []string{"https://evil.example"}}
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, foreignHdr)
	assert.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// 2. Same-origin succeeds, and sending an oversize WS frame (>64 KiB)
	// closes the connection.
	sameOriginHdr := http.Header{"Origin": []string{srv.URL}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, sameOriginHdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	// Complete RFB handshake.
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{RFBSecurityNone}))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	_, _, err = ws.ReadMessage() // initial frame
	require.NoError(t, err)

	// Send oversize binary frame exceeding DefaultWSReadLimit (64 KiB).
	oversize := make([]byte, DefaultWSReadLimit+1024)
	_ = ws.WriteMessage(websocket.BinaryMessage, oversize)
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, readErr := ws.ReadMessage()
	assert.Error(t, readErr, "oversize WS frame must close connection")

	// 3. Oversize ClientCutText rejected by parser.
	oversizeCut := EncodeRFBClientCutText(strings.Repeat("a", int(MaxClientCutTextBytes)+1))
	_, _, parseErr := ParseRFBClientInput(oversizeCut, 1)
	assert.Error(t, parseErr)
}

func TestComponent_RFBCaptureSource_IdleLivenessAndStalledServer(t *testing.T) {
	t.Run("idle-alive-server-accepts-input-past-stale-timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		frame := MakeLiveTestFrame(16, 16, 1, 0x33)
		probeFrame := &Framebuffer{
			Width: 1, Height: 1, SessionGeneration: 1,
			Pixels: []byte{0x33, 0xEE, 0x11, 0xFF},
		}
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = conn.Write([]byte(RFBProtocolVersion38))
			ver := make([]byte, 12)
			_, _ = br.Read(ver)
			_, _ = conn.Write([]byte{1, RFBSecurityNone})
			_, _ = br.ReadByte()
			_, _ = conn.Write([]byte{0, 0, 0, 0})
			_, _ = br.ReadByte()
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Idle Live RFB"))
			for {
				msgType, err := br.ReadByte()
				if err != nil {
					return
				}
				switch msgType {
				case RFBMsgSetEncodings:
					var hdr [3]byte
					_, _ = br.Read(hdr[:])
					n := int(binary.BigEndian.Uint16(hdr[1:3]))
					_, _ = br.Read(make([]byte, n*4))
				case RFBMsgFramebufferUpdateRequest:
					var req [9]byte
					_, _ = br.Read(req[:])
					if req[0] == 0 {
						rw := binary.BigEndian.Uint16(req[5:7])
						if rw == 1 {
							_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(probeFrame))
						} else {
							_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
						}
					}
				case RFBMsgKeyEvent:
					_, _ = br.Read(make([]byte, 7))
				}
			}
		}()

		src := NewRFBCaptureSource(ln.Addr().String(), 1)
		src.SetLivenessTiming(50*time.Millisecond, 200*time.Millisecond)
		mux := NewSessionMultiplexer("desk-idle-live", "Idle Live", 1, 1, src)
		mux.Gate().SetCaptureStaleTimeout(150 * time.Millisecond)
		mux.Start(context.Background())
		t.Cleanup(func() { _ = mux.Close() })

		require.Eventually(t, func() bool {
			return mux.Status().FrameReady
		}, 2*time.Second, 15*time.Millisecond)

		gate := mux.Gate()
		gate.RegisterViewer("v1", "op-1", "human", "owner")
		require.NoError(t, gate.ActivateOperator(1, "op-1", "human"))
		gate.RecordFrameDeliveredToViewer("v1", src.LatestFrame())
		require.NoError(t, gate.AckViewerObservation("v1"))

		// Wait LONGER than captureStaleTimeout (150ms) with zero pixel changes;
		// live 1x1 RFB liveness probes must keep capture ready and accept input!
		time.Sleep(300 * time.Millisecond)
		st := mux.Status()
		assert.True(t, st.FrameReady, "idle live RFB server must stay ready past stale timeout")
		assert.False(t, st.CaptureStalled)
		ok, reason := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1})
		assert.True(t, ok, "input on idle live RFB desktop must be accepted (reason=%s)", reason)
	})

	t.Run("stalled-unresponsive-server-blocks-input", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		frame := MakeLiveTestFrame(16, 16, 1, 0x44)
		stopCh := make(chan struct{})
		t.Cleanup(func() { close(stopCh) })

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = conn.Write([]byte(RFBProtocolVersion38))
			ver := make([]byte, 12)
			_, _ = br.Read(ver)
			_, _ = conn.Write([]byte{1, RFBSecurityNone})
			_, _ = br.ReadByte()
			_, _ = conn.Write([]byte{0, 0, 0, 0})
			_, _ = br.ReadByte()
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Stalled RFB"))

			// Send one initial colorful frame, then freeze (stop answering probes).
			for {
				msgType, err := br.ReadByte()
				if err != nil {
					return
				}
				switch msgType {
				case RFBMsgSetEncodings:
					var hdr [3]byte
					_, _ = br.Read(hdr[:])
					n := int(binary.BigEndian.Uint16(hdr[1:3]))
					_, _ = br.Read(make([]byte, n*4))
				case RFBMsgFramebufferUpdateRequest:
					var req [9]byte
					_, _ = br.Read(req[:])
					_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
					<-stopCh
					return
				}
			}
		}()

		src := NewRFBCaptureSource(ln.Addr().String(), 1)
		src.SetLivenessTiming(40*time.Millisecond, 80*time.Millisecond)
		mux := NewSessionMultiplexer("desk-stalled", "Stalled", 1, 1, src)
		mux.Gate().SetCaptureStaleTimeout(120 * time.Millisecond)
		mux.Start(context.Background())
		t.Cleanup(func() { _ = mux.Close() })

		require.Eventually(t, func() bool {
			return mux.Status().FrameReady
		}, 2*time.Second, 15*time.Millisecond)

		gate := mux.Gate()
		gate.RegisterViewer("v1", "op-1", "human", "owner")
		require.NoError(t, gate.ActivateOperator(1, "op-1", "human"))
		gate.RecordFrameDeliveredToViewer("v1", src.LatestFrame())
		require.NoError(t, gate.AckViewerObservation("v1"))

		// Wait for unresponsive server to fail liveness probe and mark stalled.
		require.Eventually(t, func() bool {
			st := mux.Status()
			return !st.FrameReady && st.CaptureStalled
		}, 2*time.Second, 20*time.Millisecond)

		ok, reason := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 1})
		assert.False(t, ok)
		assert.Equal(t, RejectCaptureStalled, reason)
	})
}

func TestSimulation_MultiTabOperatorDisconnect(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x55)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.UpdateFrame(live)

	var hostPauses int
	gate.SetOnHostPause(func(ack ControlAck) {
		hostPauses++
	})

	gate.RegisterViewer("tab-1", "op-1", "human", "owner")
	gate.RegisterViewer("tab-2", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator(1, "op-1", "human"))

	// Closing second tab MUST NOT pause active operator while tab-1 remains connected.
	ack := gate.UnregisterViewer("tab-2")
	assert.Nil(t, ack)
	assert.False(t, gate.Status().ControlPaused)
	assert.Equal(t, 0, hostPauses)

	// Closing the last tab MUST pause control and invoke host-pause callback.
	ack = gate.UnregisterViewer("tab-1")
	require.NotNil(t, ack)
	assert.True(t, gate.Status().ControlPaused)
	assert.Equal(t, 1, hostPauses)
}

func TestSimulation_DuplicatePauseOnActivatedGenerationNeverUndoesActivation(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x66)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.UpdateFrame(live)

	ack2 := gate.PauseAndAcknowledge(2)
	assert.True(t, ack2.Applied)
	assert.True(t, ack2.Paused)

	require.NoError(t, gate.ActivateOperator(2, "op-winner", "human"))
	gate.RegisterViewer("v-win", "op-winner", "human", "operator")
	gate.RecordFrameDeliveredToViewer("v-win", live)
	require.NoError(t, gate.AckViewerObservation("v-win"))

	// Duplicate pause for already-activated generation 2 and lower generation 1
	// MUST NEVER undo activation.
	dup2 := gate.PauseAndAcknowledge(2)
	assert.False(t, dup2.Applied)
	assert.False(t, dup2.Paused)

	low1 := gate.PauseAndAcknowledge(1)
	assert.False(t, low1.Applied)
	assert.False(t, low1.Paused)

	st := gate.Status()
	assert.Equal(t, int64(2), st.ControlGeneration)
	assert.Equal(t, "op-winner", st.ActiveOperatorID)
	assert.False(t, st.ControlPaused)

	ok, reason := gate.SubmitInput("v-win", InputEvent{Kind: InputKindKey, Keysym: 'k', KeyDown: true, ControlGeneration: 2})
	assert.True(t, ok, "winning operator input must remain accepted (reason=%s)", reason)
}

func TestComponent_IdleDesktopObservationRenewal_RealMuxAndWSWriter(t *testing.T) {
	// Idle healthy source: delivers ONE initial frame and NEVER changes pixels
	// during the idle renewal scenarios. ZERO direct calls to RecordFrameDeliveredToViewer.
	live := MakeLiveTestFrame(32, 24, 1, 0x3A)
	src := NewSyntheticCaptureSource(live)
	mux := NewSessionMultiplexer("desk-idle-renew", "Idle Renew", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   "op-1",
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Connect viewer BEFORE activation (late activation scenario).
	ws, initFrame := dialRFBViewer(t, wsURL)
	require.Equal(t, byte(0x3A), initFrame[16])

	// Send an incremental RFB request BEFORE activation; must NOT confer readiness on its own.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBFramebufferUpdateRequest(true, 0, 0, 32, 24)))
	time.Sleep(25 * time.Millisecond)

	// Late activation at gen 1: invalidates observation and schedules full-frame
	// renewal on the idle desktop without upstream pixel change.
	require.NoError(t, mux.ActivateOperator(1, "op-1", "human"))

	// Read the renewed full frame pushed by activation (still same idle pixels 0x3A).
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, renewedFrame, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, byte(0x3A), renewedFrame[16])
	_ = ws.SetReadDeadline(time.Time{})

	// Wait until WS writer records delivery, verify input is STILL blocked before correlated ack.
	var snap ViewerObservationSnapshot
	require.Eventually(t, func() bool {
		obs := mux.Gate().PrincipalObservations("op-1")
		if len(obs) == 1 && obs[0].DeliveredObservationSeq == obs[0].RequiredObservationSeq && !obs[0].NeedsRenewal {
			snap = obs[0]
			return true
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	// Input before correlated ack MUST be rejected.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'X')))
	time.Sleep(30 * time.Millisecond)
	assert.Empty(t, src.InjectedEvents(), "input before correlated observation ack must be rejected")

	// Correlated observation ack unlocks exactly one edit without upstream pixel change.
	require.NoError(t, mux.Gate().AckObservationByPrincipal("op-1", snap.DeliveredObservationSeq, snap.SessionGeneration, snap.ControlGeneration, snap.Width, snap.Height))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'A')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('A'), src.InjectedEvents()[0].Keysym)

	// Same-generation reset (RequireFreshObservation): advances observation_seq
	// within gen 1, blocks input, and reissues full frame on idle desktop.
	prevSeq := snap.RequiredObservationSeq
	mux.RequireFreshObservation()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resetFrame, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, byte(0x3A), resetFrame[16])
	_ = ws.SetReadDeadline(time.Time{})

	// Incremental request AFTER reset also does NOT confer readiness without correlated ack.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBFramebufferUpdateRequest(true, 0, 0, 32, 24)))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'B')))
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, src.InjectedEvents(), 1, "input after same-gen reset must stay blocked until new correlated ack")

	// Old observation_seq ack MUST fail; new observation_seq ack succeeds.
	assert.Error(t, mux.Gate().AckObservationByPrincipal("op-1", prevSeq, snap.SessionGeneration, snap.ControlGeneration, snap.Width, snap.Height))
	require.Eventually(t, func() bool {
		obs := mux.Gate().PrincipalObservations("op-1")
		if len(obs) == 1 && obs[0].DeliveredObservationSeq == obs[0].RequiredObservationSeq && obs[0].RequiredObservationSeq > prevSeq {
			snap = obs[0]
			return true
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, mux.Gate().AckObservationByPrincipal("op-1", snap.DeliveredObservationSeq, snap.SessionGeneration, snap.ControlGeneration, snap.Width, snap.Height))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'C')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 2 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('C'), src.InjectedEvents()[1].Keysym)

	// Blocked WS writer + early ack attempt + superseded refresh:
	// Block the writer before WriteMessage; attempt early ack (MUST fail);
	// supersede with RequireFreshObservation while old write is blocked;
	// release old write (MUST confer ZERO readiness); then read and ack the
	// superseding refresh!
	writeEntered := make(chan struct{}, 4)
	releaseWrite := make(chan struct{})
	var blockOnce sync.Once
	mux.SetBeforeWriteHook(func(viewerID string) {
		blockOnce.Do(func() {
			writeEntered <- struct{}{}
			<-releaseWrite
		})
	})

	mux.RequireFreshObservation()
	<-writeEntered
	blockedSnap := mux.Gate().PrincipalObservations("op-1")[0]
	// Early ack before WriteMessage completes MUST fail!
	assert.Error(t, mux.Gate().AckObservationByPrincipal("op-1", blockedSnap.RequiredObservationSeq, blockedSnap.SessionGeneration, blockedSnap.ControlGeneration, blockedSnap.Width, blockedSnap.Height))

	// Supersede while the old write is still blocked.
	mux.RequireFreshObservation()
	supersededSeq := blockedSnap.RequiredObservationSeq
	close(releaseWrite)

	// Drain frames until the superseding refresh write completes.
	for i := 0; i < 2; i++ {
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, _ = ws.ReadMessage()
	}
	_ = ws.SetReadDeadline(time.Time{})
	mux.SetBeforeWriteHook(nil)

	// Superseded seq ack MUST fail; current seq ack succeeds.
	assert.Error(t, mux.Gate().AckObservationByPrincipal("op-1", supersededSeq, blockedSnap.SessionGeneration, blockedSnap.ControlGeneration, blockedSnap.Width, blockedSnap.Height))
	require.Eventually(t, func() bool {
		obs := mux.Gate().PrincipalObservations("op-1")
		if len(obs) == 1 && obs[0].DeliveredObservationSeq == obs[0].RequiredObservationSeq && obs[0].RequiredObservationSeq > supersededSeq {
			snap = obs[0]
			return true
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, mux.Gate().AckObservationByPrincipal("op-1", snap.DeliveredObservationSeq, snap.SessionGeneration, snap.ControlGeneration, snap.Width, snap.Height))

	// Capture lost (OutputPowerOff) invalidates readiness and blocks input.
	src.PushFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: 1})
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'L')))
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, src.InjectedEvents(), 2, "capture loss must block input")

	// Geometry change (48x32) requires fresh write + new-geometry correlated ack.
	resized := MakeLiveTestFrame(48, 32, 1, 0x5B)
	src.PushFrame(resized)
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, resizedFrame, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, byte(0x5B), resizedFrame[16])
	_ = ws.SetReadDeadline(time.Time{})

	require.Eventually(t, func() bool {
		obs := mux.Gate().PrincipalObservations("op-1")
		if len(obs) == 1 && obs[0].DeliveredObservationSeq == obs[0].RequiredObservationSeq && obs[0].Width == 48 && obs[0].Height == 32 {
			snap = obs[0]
			return true
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	// Old geometry (32x24) ack MUST fail; new geometry (48x32) ack succeeds!
	assert.Error(t, mux.Gate().AckObservationByPrincipal("op-1", snap.DeliveredObservationSeq, snap.SessionGeneration, snap.ControlGeneration, 32, 24))
	require.NoError(t, mux.Gate().AckObservationByPrincipal("op-1", snap.DeliveredObservationSeq, snap.SessionGeneration, snap.ControlGeneration, 48, 32))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'R')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 3 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('R'), src.InjectedEvents()[2].Keysym)
}
