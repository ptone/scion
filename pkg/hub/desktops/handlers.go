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
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Handlers serves all Project Desktops HTTP and WebSocket endpoints.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs a Desktops Handlers instance.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

// CreateDesktopRequest is the JSON payload for POST /api/v1/projects/{projectId}/desktops.
type CreateDesktopRequest struct {
	Name     string `json:"name"`
	BrokerID string `json:"broker_id,omitempty"`
}

// AddParticipantRequest is the JSON payload for POST /api/v1/desktops/{id}/participants.
type AddParticipantRequest struct {
	PrincipalID   string `json:"principal_id"`
	PrincipalKind string `json:"principal_kind"` // "human" or "agent"
	Role          string `json:"role"`           // "owner", "operator", "viewer"
	GrantSource   string `json:"grant_source,omitempty"`
}

// ControlRequest is the optional JSON payload for /control/take, /control/pass,
// and /control/pause.
type ControlRequest struct {
	ExpectedGeneration *int64 `json:"expected_generation,omitempty"`
	TargetPrincipalID  string `json:"target_principal_id,omitempty"`
}

// DesktopResponse is the sanitized JSON representation of a Desktop.
// It intentionally never exposes raw broker or host URLs.
type DesktopResponse struct {
	ID                  string                      `json:"id"`
	ProjectID           string                      `json:"project_id"`
	Name                string                      `json:"name"`
	Status              string                      `json:"status"`
	BrokerID            string                      `json:"broker_id,omitempty"`
	TargetID            string                      `json:"target_id,omitempty"`
	AllocationID        string                      `json:"allocation_id,omitempty"`
	SessionGeneration   int64                       `json:"session_generation"`
	ControlGeneration   int64                       `json:"control_generation"`
	ActiveOperatorID    string                      `json:"active_operator_id,omitempty"`
	ActiveOperatorKind  string                      `json:"active_operator_kind,omitempty"`
	PendingOperatorID   string                      `json:"pending_operator_id,omitempty"`
	PendingOperatorKind string                      `json:"pending_operator_kind,omitempty"`
	ControlPaused       bool                        `json:"control_paused"`
	FrameReady          bool                        `json:"frame_ready"`
	GrayScreenDetected  bool                        `json:"gray_screen_detected"`
	ViewerCount         int                         `json:"viewer_count"`
	StreamPath          string                      `json:"stream_path"`
	Participants        []*store.DesktopParticipant `json:"participants"`
	ControlAck          *desktop.ControlAck         `json:"control_ack,omitempty"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg}})
}

// enforceExperimentAndProjectEligibility enforces design ruling D1:
//  1. Hub-wide `hub.desktops` experiment MUST be enabled (404 when off).
//  2. Project eligibility (`project.Labels["scion.dev/desktops"] == "true"`)
//     is enforced SEPARATELY from the Hub-wide experiment flag (403 when a
//     project is not eligible, even when `hub.desktops` is on Hub-wide).
func (h *Handlers) enforceExperimentAndProjectEligibility(w http.ResponseWriter, project *store.Project) bool {
	if !h.deps.GlobalDesktopsExperimentEnabled() {
		writeErr(w, http.StatusNotFound, "experiment_disabled", "hub.desktops experiment is not enabled")
		return false
	}
	if project == nil || project.Labels == nil || !strings.EqualFold(project.Labels[ProjectExperimentOptInLabel], "true") {
		writeErr(w, http.StatusForbidden, "project_desktops_not_eligible", "project is not eligible for desktops")
		return false
	}
	return true
}

// HandleProjectDesktops handles:
//   - GET  /api/v1/projects/{projectId}/desktops
//   - POST /api/v1/projects/{projectId}/desktops
func (h *Handlers) HandleProjectDesktops(w http.ResponseWriter, r *http.Request, projectID string) {
	caller, ok := h.deps.CallerIdentity(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	project, err := h.deps.Store().GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "project not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if !h.enforceExperimentAndProjectEligibility(w, project) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !h.deps.AuthorizeProjectAccess(w, r, project, false) {
			return
		}
		h.listProjectDesktops(w, r, project.ID)
	case http.MethodPost:
		if !h.deps.AuthorizeProjectAccess(w, r, project, true) {
			return
		}
		h.createProjectDesktop(w, r, project, caller)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// HandleDesktopByID handles:
//   - GET    /api/v1/desktops/{id}
//   - DELETE /api/v1/desktops/{id}
//   - POST   /api/v1/desktops/{id}/participants
//   - DELETE /api/v1/desktops/{id}/participants/{principalId}
//   - POST   /api/v1/desktops/{id}/control/take
//   - POST   /api/v1/desktops/{id}/control/pass
//   - POST   /api/v1/desktops/{id}/control/pause
//   - GET    /api/v1/desktops/{id}/stream
func (h *Handlers) HandleDesktopByID(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.deps.CallerIdentity(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/desktops/")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		writeErr(w, http.StatusNotFound, "not_found", "desktop id required")
		return
	}
	parts := strings.Split(trimmed, "/")
	desktopID := parts[0]

	d, err := h.deps.Store().GetDesktop(r.Context(), desktopID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	project, err := h.deps.Store().GetProject(r.Context(), d.ProjectID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "desktop project not found")
		return
	}
	if !h.enforceExperimentAndProjectEligibility(w, project) {
		return
	}

	// Route subpaths.
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			if d.DeletedAt != nil {
				writeErr(w, http.StatusNotFound, "not_found", "desktop deleted")
				return
			}
			if !h.requireDesktopReadAccess(w, r, project, d, caller) {
				return
			}
			resp, err := h.buildDesktopResponse(r.Context(), d, nil)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
				return
			}
			writeJSON(w, http.StatusOK, resp)
		case http.MethodDelete:
			if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
				return
			}
			h.deleteDesktop(w, r, d)
		default:
			w.Header().Set("Allow", "GET, DELETE")
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		}
		return
	}

	// Deleted desktops refuse all stream, participant, and control operations.
	if d.DeletedAt != nil {
		writeErr(w, http.StatusGone, "desktop_deleted", "desktop has been deleted")
		return
	}

	switch parts[1] {
	case "participants":
		if len(parts) == 2 && r.Method == http.MethodPost {
			if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
				return
			}
			h.addParticipant(w, r, d)
			return
		}
		if len(parts) == 3 && r.Method == http.MethodDelete {
			if !h.requireDesktopOwnerOrAdmin(w, r, project, d, caller) {
				return
			}
			h.removeParticipant(w, r, d, parts[2])
			return
		}
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	case "control":
		if len(parts) == 3 && r.Method == http.MethodPost {
			switch parts[2] {
			case "take":
				h.handleControlTake(w, r, d, caller)
				return
			case "pass":
				h.handleControlPass(w, r, d, caller)
				return
			case "pause":
				h.handleControlPause(w, r, d, caller)
				return
			}
		}
		writeErr(w, http.StatusNotFound, "not_found", "unknown control action")
	case "stream":
		if len(parts) == 2 && r.Method == http.MethodGet {
			h.handleStream(w, r, d, caller)
			return
		}
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	default:
		writeErr(w, http.StatusNotFound, "not_found", "unknown desktop route")
	}
}

func (h *Handlers) listProjectDesktops(w http.ResponseWriter, r *http.Request, projectID string) {
	items, err := h.deps.Store().ListDesktopsByProject(r.Context(), projectID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	out := make([]DesktopResponse, 0, len(items))
	for _, d := range items {
		resp, err := h.buildDesktopResponse(r.Context(), d, nil)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		out = append(out, resp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"desktops": out})
}

func (h *Handlers) createProjectDesktop(w http.ResponseWriter, r *http.Request, project *store.Project, caller Caller) {
	var req CreateDesktopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "desktop name is required")
		return
	}

	broker, errCode, errMsg, status := h.resolveEligibleBroker(r.Context(), project.ID, req.BrokerID)
	if errCode != "" {
		writeErr(w, status, errCode, errMsg)
		return
	}

	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter is not configured")
		return
	}

	desktopID := uuid.NewString()
	targetID := broker.ID
	if broker.RuntimeTarget != nil && broker.RuntimeTarget.Type != "" {
		targetID = broker.RuntimeTarget.Type + ":" + broker.ID
	}

	allocationID, err := adapter.CreateDesktop(r.Context(), broker.ID, targetID, desktopID, req.Name, 1, 1)
	if err != nil {
		switch {
		case errors.Is(err, desktop.ErrDesktopWorkloadUnsupported):
			writeErr(w, http.StatusUnprocessableEntity, "desktop_workload_unsupported", err.Error())
		case errors.Is(err, desktop.ErrDesktopWorkloadDisabled):
			writeErr(w, http.StatusUnprocessableEntity, "desktop_workload_disabled", err.Error())
		case errors.Is(err, desktop.ErrDesktopCapacityExhausted):
			writeErr(w, http.StatusConflict, "desktop_capacity_exhausted", err.Error())
		default:
			writeErr(w, http.StatusBadGateway, "broker_create_failed", err.Error())
		}
		return
	}

	d := &store.Desktop{
		ID:                desktopID,
		ProjectID:         project.ID,
		Name:              req.Name,
		Status:            store.DesktopStatusRunning,
		BrokerID:          broker.ID,
		TargetID:          targetID,
		AllocationID:      allocationID,
		SessionGeneration: 1,
		ControlGeneration: 1,
		ControlPaused:     true,
		CreatedByID:       caller.PrincipalID,
	}
	if err := h.deps.Store().CreateDesktop(r.Context(), d); err != nil {
		_, _ = adapter.DeleteDesktop(r.Context(), broker.ID, allocationID)
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	owner := &store.DesktopParticipant{
		DesktopID:     d.ID,
		PrincipalID:   caller.PrincipalID,
		PrincipalKind: caller.PrincipalKind,
		Role:          store.DesktopRoleOwner,
		GrantSource:   "creator",
	}
	if err := h.deps.Store().UpsertDesktopParticipant(r.Context(), owner); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	resp, err := h.buildDesktopResponse(r.Context(), d, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// resolveEligibleBroker enforces:
// eligibility = target support ∩ local opt-in ∩ project permission ∩ readiness.
// An agent-only broker MUST be rejected with a structured error; a desktop-only
// opted-in broker MUST be admitted even when the project has zero agents.
func (h *Handlers) resolveEligibleBroker(ctx context.Context, projectID, explicitBrokerID string) (broker *store.RuntimeBroker, errCode, errMsg string, status int) {
	providers, err := h.deps.Store().GetProjectProviders(ctx, projectID)
	if err != nil {
		return nil, "store_error", err.Error(), http.StatusInternalServerError
	}

	if explicitBrokerID != "" {
		linked := false
		for _, p := range providers {
			if p.BrokerID == explicitBrokerID {
				linked = true
				break
			}
		}
		if !linked {
			return nil, "broker_not_linked", fmt.Sprintf("runtime broker %q is not linked to project %q", explicitBrokerID, projectID), http.StatusForbidden
		}
		b, err := h.deps.Store().GetRuntimeBroker(ctx, explicitBrokerID)
		if err != nil {
			return nil, "broker_not_found", fmt.Sprintf("runtime broker %q not found", explicitBrokerID), http.StatusNotFound
		}
		if code, msg, st := checkBrokerDesktopEligibility(b); code != "" {
			return nil, code, msg, st
		}
		return b, "", "", http.StatusOK
	}

	var firstReasonCode, firstReasonMsg string
	var firstReasonStatus int
	for _, p := range providers {
		b, err := h.deps.Store().GetRuntimeBroker(ctx, p.BrokerID)
		if err != nil {
			continue
		}
		if code, msg, st := checkBrokerDesktopEligibility(b); code != "" {
			if firstReasonCode == "" {
				firstReasonCode, firstReasonMsg, firstReasonStatus = code, msg, st
			}
			continue
		}
		return b, "", "", http.StatusOK
	}

	if firstReasonCode != "" {
		return nil, firstReasonCode, firstReasonMsg, firstReasonStatus
	}
	return nil, "no_eligible_broker", "no runtime broker is linked to this project for desktops", http.StatusUnprocessableEntity
}

func checkBrokerDesktopEligibility(b *store.RuntimeBroker) (errCode, errMsg string, status int) {
	if b.Status != store.BrokerStatusOnline {
		return "broker_offline", fmt.Sprintf("runtime broker %q is not online (status=%s)", b.ID, b.Status), http.StatusServiceUnavailable
	}
	if !b.Capabilities.SupportsWorkload(store.BrokerWorkloadDesktops) {
		return "desktop_workload_unsupported", fmt.Sprintf("runtime broker %q does not support desktops workload (supported=%v)", b.ID, b.Capabilities.EffectiveSupportedWorkloads()), http.StatusUnprocessableEntity
	}
	if !b.Capabilities.EnablesWorkload(store.BrokerWorkloadDesktops) {
		return "desktop_workload_disabled", fmt.Sprintf("runtime broker %q has not locally opted in to desktops workload (enabled=%v)", b.ID, b.Capabilities.EffectiveEnabledWorkloads()), http.StatusUnprocessableEntity
	}
	return "", "", http.StatusOK
}

func (h *Handlers) deleteDesktop(w http.ResponseWriter, r *http.Request, d *store.Desktop) {
	updated, claimedRelease, err := h.deps.Store().MarkDesktopDeletingAndClaimCapacityRelease(r.Context(), d.ID, h.deps.Now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	brokerReleased := false
	if claimedRelease && h.deps.BrokerAdapter() != nil && updated.BrokerID != "" && updated.AllocationID != "" {
		brokerReleased, _ = h.deps.BrokerAdapter().DeleteDesktop(r.Context(), updated.BrokerID, updated.AllocationID)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                updated.ID,
		"status":            updated.Status,
		"capacity_released": claimedRelease && brokerReleased,
		"already_deleted":   !claimedRelease,
	})
}

func (h *Handlers) addParticipant(w http.ResponseWriter, r *http.Request, d *store.Desktop) {
	var req AddParticipantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "invalid request body")
		return
	}
	req.PrincipalID = strings.TrimSpace(req.PrincipalID)
	if req.PrincipalID == "" || !store.IsValidDesktopRole(req.Role) || !store.IsValidDesktopPrincipalKind(req.PrincipalKind) {
		writeErr(w, http.StatusBadRequest, "invalid_input", "valid principal_id, principal_kind (human|agent), and role (owner|operator|viewer) are required")
		return
	}
	p := &store.DesktopParticipant{
		DesktopID:     d.ID,
		PrincipalID:   req.PrincipalID,
		PrincipalKind: req.PrincipalKind,
		Role:          req.Role,
		GrantSource:   req.GrantSource,
	}
	if err := h.deps.Store().UpsertDesktopParticipant(r.Context(), p); err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handlers) removeParticipant(w http.ResponseWriter, r *http.Request, d *store.Desktop, principalID string) {
	if err := h.deps.Store().DeleteDesktopParticipant(r.Context(), d.ID, principalID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "participant not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	// If the revoked participant held or was pending active control, pause
	// control atomically and fence the host input gate.
	if d.ActiveOperatorID == principalID || d.PendingOperatorID == principalID {
		paused, err := h.deps.Store().AdvanceDesktopControl(r.Context(), d.ID, d.ControlGeneration, store.DesktopControlUpdate{
			ControlPaused: true,
			Status:        store.DesktopStatusPaused,
		})
		if err == nil && h.deps.BrokerAdapter() != nil {
			_, _ = h.deps.BrokerAdapter().PauseAndAckControl(r.Context(), d.BrokerID, d.ID, paused.ControlGeneration)
		}
	}

	// Immediately close any live viewer/input stream for the revoked principal.
	if h.deps.BrokerAdapter() != nil {
		_ = h.deps.BrokerAdapter().DisconnectPrincipal(r.Context(), d.BrokerID, d.ID, principalID)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"desktop_id":   d.ID,
		"principal_id": principalID,
		"revoked":      true,
	})
}

func (h *Handlers) handleControlTake(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req ControlRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	part, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID)
	if err != nil {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if !store.DesktopRoleCanOperate(part.Role) {
		writeErr(w, http.StatusForbidden, "viewer_cannot_operate", "viewers cannot hold active control")
		return
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	h.executeControlTransition(w, r, d, expectedGen, part.PrincipalID, part.PrincipalKind, false)
}

func (h *Handlers) handleControlPass(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req ControlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.TargetPrincipalID) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_input", "target_principal_id is required")
		return
	}
	callerPart, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID)
	if err != nil {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	// Only the current active operator or an Owner may pass control.
	if callerPart.Role != store.DesktopRoleOwner && d.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_authorized_to_pass", "only the active operator or desktop owner may pass control")
		return
	}

	targetPart, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, req.TargetPrincipalID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "target_not_found", "target participant not found on this desktop")
		return
	}
	if !store.DesktopRoleCanOperate(targetPart.Role) {
		writeErr(w, http.StatusForbidden, "viewer_cannot_operate", "cannot pass control to a viewer")
		return
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	h.executeControlTransition(w, r, d, expectedGen, targetPart.PrincipalID, targetPart.PrincipalKind, false)
}

func (h *Handlers) handleControlPause(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	var req ControlRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	callerPart, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID)
	if err != nil {
		writeErr(w, http.StatusForbidden, "not_a_participant", "caller is not a participant on this desktop")
		return
	}
	if callerPart.Role != store.DesktopRoleOwner && d.ActiveOperatorID != caller.PrincipalID {
		writeErr(w, http.StatusForbidden, "not_authorized_to_pause", "only the active operator or desktop owner may pause control")
		return
	}

	expectedGen := d.ControlGeneration
	if req.ExpectedGeneration != nil {
		expectedGen = *req.ExpectedGeneration
	}
	h.executeControlTransition(w, r, d, expectedGen, "", "", true)
}

// executeControlTransition implements the two-phase host-acknowledged control
// transition:
//  1. Atomically CAS control_generation == expectedGen -> expectedGen+1 with
//     control_paused=true and pending_operator=target. Competing concurrent
//     requests fail with 409 Conflict.
//  2. Require host acknowledgment (PauseAndAckControl) before enabling the new
//     operator. If the host is unreachable, state stays control_paused=true
//     with zero active operators and returns 503.
//  3. Unless pauseOnly, activate the new operator on the host gate and then
//     commit active_operator + control_paused=false in the store.
func (h *Handlers) executeControlTransition(w http.ResponseWriter, r *http.Request, d *store.Desktop, expectedGen int64, targetID, targetKind string, pauseOnly bool) {
	pendingStatus := store.DesktopStatusPaused
	updated, err := h.deps.Store().AdvanceDesktopControl(r.Context(), d.ID, expectedGen, store.DesktopControlUpdate{
		ActiveOperatorID:    "",
		ActiveOperatorKind:  "",
		PendingOperatorID:   targetID,
		PendingOperatorKind: targetKind,
		ControlPaused:       true,
		Status:              pendingStatus,
	})
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			writeErr(w, http.StatusConflict, "control_generation_conflict", err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "desktop not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "host_ack_failed", "desktop broker adapter unavailable; control remains paused")
		return
	}

	ack, err := adapter.PauseAndAckControl(r.Context(), updated.BrokerID, updated.ID, updated.ControlGeneration)
	if err != nil {
		// Fail closed: control remains paused in DB with zero active operators.
		writeErr(w, http.StatusServiceUnavailable, "host_ack_failed", fmt.Sprintf("host failed to acknowledge paused control generation %d: %v", updated.ControlGeneration, err))
		return
	}

	if pauseOnly {
		resp, err := h.buildDesktopResponse(r.Context(), updated, &ack)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Enable the new operator on the host gate AFTER host pause acknowledgment.
	if err := adapter.ActivateControl(r.Context(), updated.BrokerID, updated.ID, updated.ControlGeneration, targetID, targetKind); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "host_activate_failed", fmt.Sprintf("host failed to activate operator on generation %d: %v", updated.ControlGeneration, err))
		return
	}

	updated.ActiveOperatorID = targetID
	updated.ActiveOperatorKind = targetKind
	updated.PendingOperatorID = ""
	updated.PendingOperatorKind = ""
	updated.ControlPaused = false
	updated.Status = store.DesktopStatusRunning
	if err := h.deps.Store().UpdateDesktop(r.Context(), updated); err != nil {
		// Roll back host to paused so DB and host cannot disagree.
		_, _ = adapter.PauseAndAckControl(r.Context(), updated.BrokerID, updated.ID, updated.ControlGeneration+1)
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}

	resp, err := h.buildDesktopResponse(r.Context(), updated, &ack)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handlers) handleStream(w http.ResponseWriter, r *http.Request, d *store.Desktop, caller Caller) {
	part, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID)
	if err != nil {
		writeErr(w, http.StatusForbidden, "not_a_participant", "only authorized desktop participants may open the stream")
		return
	}
	adapter := h.deps.BrokerAdapter()
	if adapter == nil {
		writeErr(w, http.StatusServiceUnavailable, "broker_unavailable", "desktop broker adapter unavailable")
		return
	}
	_ = adapter.ServeStream(w, r, d.BrokerID, d.ID, desktop.ViewerIdentity{
		PrincipalID:   part.PrincipalID,
		PrincipalKind: part.PrincipalKind,
		Role:          part.Role,
	})
}

func (h *Handlers) requireDesktopReadAccess(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) bool {
	if _, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID); err == nil {
		return true
	}
	return h.deps.AuthorizeProjectAccess(w, r, project, false)
}

func (h *Handlers) requireDesktopOwnerOrAdmin(w http.ResponseWriter, r *http.Request, project *store.Project, d *store.Desktop, caller Caller) bool {
	if caller.IsAdmin {
		return true
	}
	if part, err := h.deps.Store().GetDesktopParticipant(r.Context(), d.ID, caller.PrincipalID); err == nil && part.Role == store.DesktopRoleOwner {
		return true
	}
	writeErr(w, http.StatusForbidden, "owner_required", "desktop owner role is required for this action")
	return false
}

func (h *Handlers) buildDesktopResponse(ctx context.Context, d *store.Desktop, ack *desktop.ControlAck) (DesktopResponse, error) {
	participants, err := h.deps.Store().ListDesktopParticipants(ctx, d.ID)
	if err != nil {
		return DesktopResponse{}, err
	}
	var frameReady bool
	grayDetected := true
	var viewerCount int
	if adapter := h.deps.BrokerAdapter(); adapter != nil && d.BrokerID != "" {
		if st, ok := adapter.StreamStatus(ctx, d.BrokerID, d.ID); ok {
			frameReady = st.FrameReady
			grayDetected = st.GrayScreenDetected
			viewerCount = st.ViewerCount
		}
	}
	return DesktopResponse{
		ID:                  d.ID,
		ProjectID:           d.ProjectID,
		Name:                d.Name,
		Status:              d.Status,
		BrokerID:            d.BrokerID,
		TargetID:            d.TargetID,
		AllocationID:        d.AllocationID,
		SessionGeneration:   d.SessionGeneration,
		ControlGeneration:   d.ControlGeneration,
		ActiveOperatorID:    d.ActiveOperatorID,
		ActiveOperatorKind:  d.ActiveOperatorKind,
		PendingOperatorID:   d.PendingOperatorID,
		PendingOperatorKind: d.PendingOperatorKind,
		ControlPaused:       d.ControlPaused,
		FrameReady:          frameReady,
		GrayScreenDetected:  grayDetected,
		ViewerCount:         viewerCount,
		StreamPath:          "/api/v1/desktops/" + d.ID + "/stream",
		Participants:        participants,
		ControlAck:          ack,
	}, nil
}
