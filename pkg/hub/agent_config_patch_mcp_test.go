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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPatchAgent_MCPServicesTelemetryRequireAttach verifies that editing
// config.mcp_servers, config.services, or config.telemetry via agent PATCH
// requires agent.attach and env-view access in addition to agent.update,
// matching config.env (#5599) and config.image (#3402).
func TestPatchAgent_MCPServicesTelemetryRequireAttach(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setBrokerCaps(t, s, broker, &store.BrokerCapabilities{ClearedFields: true, ChangedFields: true})
	ctx := context.Background()
	srv.createProjectMembersGroup(ctx, project)

	projOwner := makeProjectMemberUser(t, s, project, tid("mcp-authz-owner"), "Proj Owner", store.GroupMemberRoleOwner)
	projAdmin := makeProjectMemberUser(t, s, project, tid("mcp-authz-admin"), "Proj Admin", store.GroupMemberRoleAdmin)
	agentOwner := makeProjectMemberUser(t, s, project, tid("mcp-authz-member"), "Agent Owner", store.GroupMemberRoleMember)

	origMCP := map[string]api.MCPServerConfig{
		"docs": {
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "https://docs.example.com/mcp",
			Headers:   map[string]string{"Authorization": "Bearer orig-header"},
		},
		"local": {
			Transport: api.MCPTransportStdio,
			Command:   "mcp-local",
			Args:      []string{"--serve"},
			Env:       map[string]string{"MCP_KEY": "orig-mcp-env"},
		},
	}
	origServices := []api.ServiceSpec{
		{
			Name:    "sidecar",
			Command: []string{"sidecar-bin", "--port", "8080"},
			Env:     map[string]string{"SVC_KEY": "orig-svc-env"},
		},
	}
	telEnabled := true
	origTelemetry := &api.TelemetryConfig{
		Enabled: &telEnabled,
		Cloud: &api.TelemetryCloudConfig{
			Endpoint: "https://otel.example.com:4317",
			Headers:  map[string]string{"Authorization": "Bearer orig-otel-header"},
		},
	}

	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Name = "original-name"
		a.Phase = string(state.PhaseStopped)
		a.OwnerID = agentOwner.ID
		a.CreatedBy = agentOwner.ID
		a.Ancestry = []string{agentOwner.ID}
		a.AppliedConfig.Model = "old-model"
		a.AppliedConfig.InlineConfig = &api.ScionConfig{
			Harness:    "claude",
			Model:      "old-model",
			MCPServers: origMCP,
			Services:   origServices,
			Telemetry:  origTelemetry,
		}
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{
			InlineConfig: &api.ScionConfig{
				MCPServers: origMCP,
				Services:   origServices,
				Telemetry:  origTelemetry,
			},
		}
	})

	assertUnchanged := func(t *testing.T) {
		t.Helper()
		stored, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, "original-name", stored.Name, "name must not mutate on refused PATCH")
		assert.Equal(t, origMCP, stored.AppliedConfig.InlineConfig.MCPServers)
		assert.Equal(t, origServices, stored.AppliedConfig.InlineConfig.Services)
		assert.Equal(t, origTelemetry, stored.AppliedConfig.InlineConfig.Telemetry)
		assert.Equal(t, origMCP, stored.AppliedConfig.CreateInputs.InlineConfig.MCPServers)
		assert.Equal(t, origServices, stored.AppliedConfig.CreateInputs.InlineConfig.Services)
		assert.Equal(t, origTelemetry, stored.AppliedConfig.CreateInputs.InlineConfig.Telemetry)
	}

	// Project owner can still PATCH non-gated fields on another member's agent.
	rec := doRequestAsUser(t, srv, projOwner, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
		"config": map[string]interface{}{"model": "updated-model"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	globalPath := "/api/v1/agents/" + agent.ID
	projectPath := "/api/v1/projects/" + project.ID + "/agents/" + agent.ID

	refusedCases := []struct {
		name string
		path string
		body map[string]interface{}
	}{
		{
			name: "global set mcp_servers + rename",
			path: globalPath,
			body: map[string]interface{}{
				"name": "should-not-stick",
				"config": map[string]interface{}{
					"mcp_servers": map[string]interface{}{
						"new": map[string]interface{}{"transport": "stdio", "command": "echo"},
					},
				},
			},
		},
		{
			name: "global echo mcp_servers",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{
					"mcp_servers": map[string]interface{}{
						"docs": map[string]interface{}{"transport": "streamable-http", "url": "https://docs.example.com/mcp"},
					},
				},
			},
		},
		{
			name: "global clear mcp_servers empty map",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{"mcp_servers": map[string]interface{}{}},
			},
		},
		{
			name: "global clear mcp_servers null",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{"mcp_servers": nil},
			},
		},
		{
			name: "project-scoped set mcp_servers",
			path: projectPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{
					"mcp_servers": map[string]interface{}{
						"new": map[string]interface{}{"transport": "stdio", "command": "echo"},
					},
				},
			},
		},
		{
			name: "global set services + rename",
			path: globalPath,
			body: map[string]interface{}{
				"name": "should-not-stick",
				"config": map[string]interface{}{
					"services": []map[string]interface{}{{"name": "s1", "command": []string{"sleep", "1"}}},
				},
			},
		},
		{
			name: "global clear services empty slice",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{"services": []interface{}{}},
			},
		},
		{
			name: "global clear services null",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{"services": nil},
			},
		},
		{
			name: "project-scoped set services",
			path: projectPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{
					"services": []map[string]interface{}{{"name": "s1", "command": []string{"sleep", "1"}}},
				},
			},
		},
		{
			name: "global set telemetry + rename",
			path: globalPath,
			body: map[string]interface{}{
				"name": "should-not-stick",
				"config": map[string]interface{}{
					"telemetry": map[string]interface{}{"enabled": true, "cloud": map[string]interface{}{"endpoint": "https://other.example:4317"}},
				},
			},
		},
		{
			name: "global clear telemetry null",
			path: globalPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{"telemetry": nil},
			},
		},
		{
			name: "project-scoped set telemetry",
			path: projectPath,
			body: map[string]interface{}{
				"config": map[string]interface{}{
					"telemetry": map[string]interface{}{"enabled": true},
				},
			},
		},
	}

	for _, caller := range []*store.User{projOwner, projAdmin} {
		for _, tc := range refusedCases {
			t.Run(caller.DisplayName+"/"+tc.name, func(t *testing.T) {
				rec := doRequestAsUser(t, srv, caller, http.MethodPatch, tc.path, tc.body)
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assertUnchanged(t)
			})
		}
	}

	// Held edits path also enforces ActionAttach before saving pending config.
	t.Run("held edits refused without attach", func(t *testing.T) {
		cur, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		cur.Phase = string(state.PhaseRunning)
		require.NoError(t, s.UpdateAgent(ctx, cur))
		require.NoError(t, s.UpdateAgentStatus(ctx, cur.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
		var active []experiments.Experiment
		for _, e := range experiments.Default().All() {
			if e.Name == experiments.AgentEditHeld {
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, nil)
		require.NoError(t, err)
		prevReg := srv.experiments
		srv.experiments = reg
		defer func() {
			srv.experiments = prevReg
			cur, _ := s.GetAgent(ctx, agent.ID)
			cur.Phase = string(state.PhaseStopped)
			_ = s.UpdateAgent(ctx, cur)
			_ = s.UpdateAgentStatus(ctx, cur.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
		}()

		for _, tc := range []struct {
			name string
			cfg  map[string]interface{}
		}{
			{"mcp_servers", map[string]interface{}{"mcp_servers": map[string]interface{}{"s": map[string]interface{}{"transport": "stdio", "command": "echo"}}}},
			{"services", map[string]interface{}{"services": []map[string]interface{}{{"name": "s", "command": []string{"echo"}}}}},
			{"telemetry", map[string]interface{}{"telemetry": map[string]interface{}{"enabled": true}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := doRequestAsUser(t, srv, projOwner, http.MethodPatch, globalPath, map[string]interface{}{"config": tc.cfg})
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				stored, err := s.GetAgent(ctx, agent.ID)
				require.NoError(t, err)
				assert.True(t, stored.PendingConfig.IsEmpty(), "no pending config saved on refused PATCH")
			})
		}
	})

	// Delegated agent with canViewAgentEnv == false receives 403 even if it
	// holds an attach/update grant on the target agent.
	t.Run("delegated agent refused when canViewAgentEnv is false", func(t *testing.T) {
		delegated := adtTestIdentityWith(tid("delegated-caller"), project.ID, tid("cred-1"), []string{string(ActionUpdate), string(ActionAttach)})
		for _, tc := range []struct {
			name string
			cfg  map[string]interface{}
		}{
			{"mcp_servers", map[string]interface{}{"mcp_servers": map[string]interface{}{"s": map[string]interface{}{"transport": "stdio", "command": "echo"}}}},
			{"services", map[string]interface{}{"services": []map[string]interface{}{{"name": "s", "command": []string{"echo"}}}}},
			{"telemetry", map[string]interface{}{"telemetry": map[string]interface{}{"enabled": true}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rawBody, err := json.Marshal(map[string]interface{}{"config": tc.cfg})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPatch, globalPath, bytes.NewReader(rawBody))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(contextWithIdentity(req.Context(), delegated))
				rec := httptest.NewRecorder()
				cur, err := s.GetAgent(ctx, agent.ID)
				require.NoError(t, err)
				require.False(t, canViewAgentEnv(req.Context(), srv, cur))
				srv.applyAgentUpdate(rec, req, cur)
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assertUnchanged(t)
			})
		}
	})

	// Agent owner (holds agent.attach and canViewAgentEnv) can set, update, and clear all three.
	t.Run("agent owner set update clear", func(t *testing.T) {
		rec := doRequestAsUser(t, srv, agentOwner, http.MethodPatch, globalPath, map[string]interface{}{
			"config": map[string]interface{}{
				"mcp_servers": map[string]interface{}{
					"updated": map[string]interface{}{
						"transport": "stdio",
						"command":   "mcp-updated",
						"env":       map[string]string{"K": "v"},
					},
				},
				"services": []map[string]interface{}{
					{"name": "svc2", "command": []string{"run-svc2"}, "env": map[string]string{"S": "1"}},
				},
				"telemetry": map[string]interface{}{
					"enabled": true,
					"cloud":   map[string]interface{}{"endpoint": "https://new-otel.example:4317"},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stored, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		require.Contains(t, stored.AppliedConfig.InlineConfig.MCPServers, "updated")
		require.Len(t, stored.AppliedConfig.InlineConfig.Services, 1)
		assert.Equal(t, "svc2", stored.AppliedConfig.InlineConfig.Services[0].Name)
		require.NotNil(t, stored.AppliedConfig.InlineConfig.Telemetry)
		assert.Equal(t, "https://new-otel.example:4317", stored.AppliedConfig.InlineConfig.Telemetry.Cloud.Endpoint)

		// Clear all three.
		rec = doRequestAsUser(t, srv, agentOwner, http.MethodPatch, globalPath, map[string]interface{}{
			"config": map[string]interface{}{
				"mcp_servers": map[string]interface{}{},
				"services":    []interface{}{},
				"telemetry":   nil,
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stored, err = s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.AppliedConfig.InlineConfig.MCPServers)
		assert.Empty(t, stored.AppliedConfig.InlineConfig.Services)
		assert.Nil(t, stored.AppliedConfig.InlineConfig.Telemetry)
	})
}

// TestPatchAgent_MCPServersAndServicesValidation verifies that
// validateAgentConfigPatch validates config.mcp_servers and config.services
// and returns 422 with field details before any persistence.
func TestPatchAgent_MCPServersAndServicesValidation(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	ctx := context.Background()

	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
		a.AppliedConfig.InlineConfig = &api.ScionConfig{
			Harness: "claude",
			MCPServers: map[string]api.MCPServerConfig{
				"keep": {Transport: api.MCPTransportStdio, Command: "keep-cmd"},
			},
			Services: []api.ServiceSpec{
				{Name: "keep-svc", Command: []string{"keep-svc-cmd"}},
			},
		}
	})

	for _, tc := range []struct {
		name      string
		wantField string
		cfg       map[string]interface{}
	}{
		{
			name:      "mcp missing transport",
			wantField: "mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{"bad": map[string]interface{}{"command": "echo"}},
			},
		},
		{
			name:      "mcp invalid transport",
			wantField: "mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{"bad": map[string]interface{}{"transport": "grpc", "url": "https://example.com"}},
			},
		},
		{
			name:      "mcp stdio missing command",
			wantField: "mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{"bad": map[string]interface{}{"transport": "stdio"}},
			},
		},
		{
			name:      "mcp http with env",
			wantField: "mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{
					"bad": map[string]interface{}{
						"transport": "streamable-http",
						"url":       "https://example.com/mcp",
						"env":       map[string]string{"A": "1"},
					},
				},
			},
		},
		{
			name:      "mcp invalid name",
			wantField: "mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{"-bad-": map[string]interface{}{"transport": "stdio", "command": "echo"}},
			},
		},
		{
			name:      "service missing name",
			wantField: "services",
			cfg: map[string]interface{}{
				"services": []map[string]interface{}{{"command": []string{"echo"}}},
			},
		},
		{
			name:      "service missing command",
			wantField: "services",
			cfg: map[string]interface{}{
				"services": []map[string]interface{}{{"name": "svc"}},
			},
		},
		{
			name:      "service duplicate name",
			wantField: "services",
			cfg: map[string]interface{}{
				"services": []map[string]interface{}{
					{"name": "dup", "command": []string{"a"}},
					{"name": "dup", "command": []string{"b"}},
				},
			},
		},
		{
			name:      "service invalid restart policy",
			wantField: "services",
			cfg: map[string]interface{}{
				"services": []map[string]interface{}{{"name": "svc", "command": []string{"a"}, "restart": "sometimes"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := patchAgentConfig(t, srv, agent.ID, tc.cfg)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			var errResp struct {
				Error struct {
					Code    string                 `json:"code"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
			assert.Equal(t, tc.wantField, errResp.Error.Details["field"])

			stored, err := s.GetAgent(ctx, agent.ID)
			require.NoError(t, err)
			assert.Contains(t, stored.AppliedConfig.InlineConfig.MCPServers, "keep")
			require.Len(t, stored.AppliedConfig.InlineConfig.Services, 1)
			assert.Equal(t, "keep-svc", stored.AppliedConfig.InlineConfig.Services[0].Name)
		})
	}
}

// TestPendingReauth_MCPServicesTelemetryRequireAttach verifies that a saver
// who held agent.attach when saving a pending config.mcp_servers,
// config.services, or config.telemetry edit and loses agent.attach before fold
// has the edit dropped with saver_unauthorized, while a saver who retains
// agent.attach has the edit folded cleanly.
func TestPendingReauth_MCPServicesTelemetryRequireAttach(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wireKey string
		cfg     map[string]interface{}
	}{
		{
			name:    "mcp_servers dropped on attach loss",
			wireKey: "config.mcp_servers",
			cfg: map[string]interface{}{
				"mcp_servers": map[string]interface{}{
					"held": map[string]interface{}{"transport": "stdio", "command": "held-mcp"},
				},
			},
		},
		{
			name:    "services dropped on attach loss",
			wireKey: "config.services",
			cfg: map[string]interface{}{
				"services": []map[string]interface{}{
					{"name": "held-svc", "command": []string{"held-cmd"}},
				},
			},
		},
		{
			name:    "telemetry dropped on attach loss",
			wireKey: "config.telemetry",
			cfg: map[string]interface{}{
				"telemetry": map[string]interface{}{
					"enabled": true,
					"cloud":   map[string]interface{}{"endpoint": "https://held-otel.example:4317"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, disp, agent := heldFilterFixture(t, &store.BrokerCapabilities{Reprovision: true, ClearedFields: true, ChangedFields: true})
			a := effectUser(t, s, agent.ProjectID, "attach-saver-"+tc.wireKey)
			setOwner := func(owner string) {
				cur := pendingReloadAgent(t, s, agent.ID)
				cur.OwnerID = owner
				require.NoError(t, s.UpdateAgent(context.Background(), cur))
			}
			setOwner(a.ID)

			origServices := pendingReloadAgent(t, s, agent.ID).AppliedConfig.InlineConfig.Services
			resp := effectPatchAs(t, srv, a, agent.ID, map[string]interface{}{"config": tc.cfg})
			assert.Equal(t, []string{tc.wireKey}, resp.Disposition.Held)

			// Another user becomes the owner: A keeps project-admin (agent.update)
			// but no longer holds agent.attach.
			setOwner(effectUser(t, s, agent.ProjectID, "attach-new-owner-"+tc.wireKey).ID)

			warnings := effectStopStart(t, srv, agent.ID)
			starts := disp.snapshot()
			require.Len(t, starts, 1)
			assert.Empty(t, starts[0].inline.MCPServers)
			assert.Equal(t, origServices, starts[0].inline.Services)
			assert.Nil(t, starts[0].inline.Telemetry)
			assert.Contains(t, warnings, effectDropWarning(pendingDiscardTriggerSaverUnauthorized, tc.wireKey))
			assert.Equal(t, map[string][]string{pendingDiscardTriggerSaverUnauthorized: {tc.wireKey}}, effectDiscards(t, s, agent.ID, 1))
		})
	}

	t.Run("mcp_servers folds when saver retains attach without config.env", func(t *testing.T) {
		srv, s, disp, agent := heldFilterFixture(t, &store.BrokerCapabilities{Reprovision: true, ClearedFields: true, ChangedFields: true})
		owner := effectUser(t, s, agent.ProjectID, "mcp-owner-keeps-attach")
		cur := pendingReloadAgent(t, s, agent.ID)
		cur.OwnerID = owner.ID
		require.NoError(t, s.UpdateAgent(context.Background(), cur))

		resp := effectPatchAs(t, srv, owner, agent.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"mcp_servers": map[string]interface{}{
					"kept": map[string]interface{}{"transport": "stdio", "command": "kept-mcp"},
				},
			},
		})
		assert.Equal(t, []string{"config.mcp_servers"}, resp.Disposition.Held)

		_ = effectStopStart(t, srv, agent.ID)
		starts := disp.snapshot()
		require.Len(t, starts, 1)
		require.Contains(t, starts[0].inline.MCPServers, "kept")
		assert.Equal(t, "kept-mcp", starts[0].inline.MCPServers["kept"].Command)
	})
}

// TestApplyAgentConfigPatch_NoAttachPreservesMCPServicesTelemetry verifies
// defense-in-depth in applyAgentConfigPatch: when canAttachEnv is false,
// mcp_servers, services, and telemetry are excluded from InlineConfig,
// CreateInputs, ClearedFields, and disposition while other fields still apply.
func TestApplyAgentConfigPatch_NoAttachPreservesMCPServicesTelemetry(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	ctx := context.Background()

	origMCP := map[string]api.MCPServerConfig{
		"docs": {Transport: api.MCPTransportStdio, Command: "docs", Env: map[string]string{"K": "v"}},
	}
	origServices := []api.ServiceSpec{
		{Name: "svc", Command: []string{"svc-bin"}, Env: map[string]string{"S": "1"}},
	}
	telOn := true
	origTelemetry := &api.TelemetryConfig{
		Enabled: &telOn,
		Cloud:   &api.TelemetryCloudConfig{Endpoint: "https://otel.example:4317", Headers: map[string]string{"Authorization": "Bearer tok"}},
	}

	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
		a.AppliedConfig.InlineConfig = &api.ScionConfig{
			Harness:    "claude",
			Model:      "old-model",
			MCPServers: origMCP,
			Services:   origServices,
			Telemetry:  origTelemetry,
		}
		a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{
			InlineConfig: &api.ScionConfig{
				MCPServers: origMCP,
				Services:   origServices,
				Telemetry:  origTelemetry,
			},
		}
	})

	p := configPatch{
		cfg: &api.ScionConfig{
			Model:      "new-model",
			MCPServers: map[string]api.MCPServerConfig{},
			Services:   []api.ServiceSpec{},
			Telemetry:  nil,
		},
		raw: map[string]json.RawMessage{
			"model":       json.RawMessage(`"new-model"`),
			"mcp_servers": json.RawMessage(`{}`),
			"services":    json.RawMessage(`[]`),
			"telemetry":   json.RawMessage(`null`),
		},
		present: map[string]bool{
			"model":       true,
			"mcp_servers": true,
			"services":    true,
			"telemetry":   true,
		},
	}

	res, err := srv.applyAgentConfigPatch(ctx, agent, p, false, knownBrokerSupport(brokerStartSupport{ClearedFields: true, ChangedFields: true}))
	require.NoError(t, err)
	assert.Equal(t, []string{"config.model"}, res.applied)
	assert.Empty(t, res.heldForReincarnate)
	assert.Equal(t, "new-model", agent.AppliedConfig.Model)
	assert.Equal(t, origMCP, agent.AppliedConfig.InlineConfig.MCPServers)
	assert.Equal(t, origServices, agent.AppliedConfig.InlineConfig.Services)
	assert.Equal(t, origTelemetry, agent.AppliedConfig.InlineConfig.Telemetry)
	assert.Equal(t, origMCP, agent.AppliedConfig.CreateInputs.InlineConfig.MCPServers)
	assert.Equal(t, origServices, agent.AppliedConfig.CreateInputs.InlineConfig.Services)
	assert.Equal(t, origTelemetry, agent.AppliedConfig.CreateInputs.InlineConfig.Telemetry)
	assert.Empty(t, agent.AppliedConfig.InlineConfig.ClearedFields)
}
