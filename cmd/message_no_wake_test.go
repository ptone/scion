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

package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetNoWakeTestGlobals(t *testing.T) {
	t.Helper()
	origWake := msgWake
	origNoWake := msgNoWake
	origAttach := msgAttach
	origAttachUpload := msgAttachUpload
	origArtifacts := msgArtifacts
	origArtifactRefs := msgArtifactRefs
	origDecisions := msgDecisions
	origDecisionsFile := msgDecisionsFile
	origSecretReqs := msgSecretRequests
	origSecretReqFile := msgSecretRequestFile
	origCmdReqKey := msgCommandRequestKey
	origCmdInline := msgCommandInline
	origCmdFile := msgCommandFile
	origWait := msgWait
	origWaitEnabled := msgWaitEnabled
	origBody := msgBody
	origBodyFile := msgBodyFile
	t.Cleanup(func() {
		msgWake = origWake
		msgNoWake = origNoWake
		msgAttach = origAttach
		msgAttachUpload = origAttachUpload
		msgArtifacts = origArtifacts
		msgArtifactRefs = origArtifactRefs
		msgDecisions = origDecisions
		msgDecisionsFile = origDecisionsFile
		msgSecretRequests = origSecretReqs
		msgSecretRequestFile = origSecretReqFile
		msgCommandRequestKey = origCmdReqKey
		msgCommandInline = origCmdInline
		msgCommandFile = origCmdFile
		msgWait = origWait
		msgWaitEnabled = origWaitEnabled
		msgBody = origBody
		msgBodyFile = origBodyFile
	})
	msgWake = false
	msgNoWake = false
	msgAttach = nil
	msgAttachUpload = nil
	msgArtifacts = nil
	msgArtifactRefs = nil
	msgDecisions = ""
	msgDecisionsFile = ""
	msgSecretRequests = nil
	msgSecretRequestFile = ""
	msgCommandRequestKey = ""
	msgCommandInline = ""
	msgCommandFile = ""
	msgWait = ""
	msgWaitEnabled = false
	msgBody = ""
	msgBodyFile = ""
}

func TestMessageNoWakeFlag_Registered(t *testing.T) {
	flag := messageCmd.Flags().Lookup("no-wake")
	require.NotNil(t, flag, "--no-wake flag must be registered on messageCmd")
	assert.Equal(t, "false", flag.DefValue)
}

func TestMessageNoWakeFlag_RejectsWakeConflict(t *testing.T) {
	resetNoWakeTestGlobals(t)
	msgWake = true
	msgNoWake = true

	err := messageCmd.RunE(messageCmd, []string{"builder", "hello"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--wake")
	assert.Contains(t, err.Error(), "--no-wake")
}

func TestMessageNoWakeFlag_RejectsUserRecipient(t *testing.T) {
	resetNoWakeTestGlobals(t)
	msgNoWake = true

	err := messageCmd.RunE(messageCmd, []string{"user:alice", "hello"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--no-wake")
}

func TestMessageNoWakeFlag_RejectsPromptCombinations(t *testing.T) {
	t.Run("decisions", func(t *testing.T) {
		resetNoWakeTestGlobals(t)
		t.Setenv("SCION_AGENT_NAME", "sender")
		msgNoWake = true
		msgDecisions = `[{"question":"Continue?","choices":["Yes","No"]}]`
		err := validateDecisionFlags(false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--no-wake")
	})

	t.Run("secret-request", func(t *testing.T) {
		resetNoWakeTestGlobals(t)
		t.Setenv("SCION_AGENT_NAME", "sender")
		msgNoWake = true
		msgSecretRequests = []string{"API_KEY"}
		err := validateSecretRequestFlags(false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--no-wake")
	})

	t.Run("command-request", func(t *testing.T) {
		resetNoWakeTestGlobals(t)
		t.Setenv("SCION_AGENT_NAME", "sender")
		msgNoWake = true
		msgCommandRequestKey = "deploy"
		msgCommandInline = "echo hi"
		err := validateCommandRequestFlags(false, false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--no-wake")
	})
}

func TestSendMessageViaHub_NoWakePayload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		noWake     bool
		wantNoWake bool
	}{
		{name: "no_wake_true", noWake: true, wantNoWake: true},
		{name: "no_wake_false_omitted", noWake: false, wantNoWake: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetNoWakeTestGlobals(t)
			t.Setenv("SCION_AGENT_NAME", "sender")
			msgNoWake = tc.noWake

			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
					Status:    "accepted",
					MessageID: "msg-nowake-1",
					Held:      tc.noWake,
				})
			}))
			defer srv.Close()

			client, err := hubclient.New(srv.URL)
			require.NoError(t, err)
			hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

			var sendErr error
			stdout, _ := captureStdoutStderr(t, func() {
				sendErr = sendMessageViaHub(hubCtx, "builder", "FYI capacity notice", false, false)
			})
			require.NoError(t, sendErr)
			if tc.wantNoWake {
				assert.Equal(t, true, gotBody["no_wake"])
				assert.Contains(t, stdout, "held")
			} else {
				_, exists := gotBody["no_wake"]
				assert.False(t, exists, "no_wake should be omitted when false")
			}
		})
	}
}

func TestSendMessageViaConversation_NoWakePayload(t *testing.T) {
	t.Run("conv_outbound", func(t *testing.T) {
		resetNoWakeTestGlobals(t)
		t.Setenv("SCION_AGENT_NAME", "sender")
		msgNoWake = true

		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "sent",
				"message_id": "msg-conv-1",
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		ref, err := messaging.ParseReference("conv:11111111-1111-1111-1111-111111111111")
		require.NoError(t, err)
		var sendErr error
		captureStdoutStderr(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "FYI @idle-agent", false, false, nil)
		})
		require.NoError(t, sendErr)
		assert.Equal(t, true, gotBody["no_wake"])
	})

	t.Run("at_agent_from_agent", func(t *testing.T) {
		resetNoWakeTestGlobals(t)
		t.Setenv("SCION_AGENT_NAME", "sender")
		msgNoWake = true

		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
				Status:    "accepted",
				MessageID: "msg-at-1",
				Held:      true,
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		ref, err := messaging.ParseReference("@idle-agent")
		require.NoError(t, err)
		var sendErr error
		captureStdoutStderr(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "FYI notice", false, false, nil)
		})
		require.NoError(t, sendErr)
		assert.Equal(t, true, gotBody["no_wake"])
	})
}

func TestSendGroupMessageViaHub_NoWakePayload(t *testing.T) {
	resetNoWakeTestGlobals(t)
	t.Setenv("SCION_AGENT_NAME", "sender")
	msgNoWake = true

	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&b))
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
			Status:    "accepted",
			MessageID: "msg-grp-1",
			Held:      true,
		})
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

	recips := []messages.GroupRecipient{
		{Kind: messages.RecipientAgent, Name: "agent-a"},
		{Kind: messages.RecipientAgent, Name: "agent-b"},
	}
	var sendErr error
	captureStdoutStderr(t, func() {
		sendErr = sendGroupMessageViaHub(hubCtx, recips, "capacity notice", false)
	})
	require.NoError(t, sendErr)
	require.Len(t, bodies, 2)
	for _, b := range bodies {
		assert.Equal(t, true, b["no_wake"])
	}
}
