// Copyright 2027 Google LLC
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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Cleanup states of a CleanupItem.
const (
	CleanupStateActive  = "active"  // not deleted yet
	CleanupStatePending = "pending" // deleted, release not yet confirmed
)

// CleanupItem is all the cleanup listing says about a desktop: no viewer
// links, participants or broker data.
type CleanupItem struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	CleanupState string `json:"cleanup_state"`
}

// CleanupResponse is the body of GET .../desktop-cleanup.
type CleanupResponse struct {
	Items []CleanupItem `json:"items"`
}

// HandleProjectDesktopCleanup serves
// GET /api/v1/projects/{projectId}/desktop-cleanup: the desktops of a project
// that is not opted in which the caller may DELETE (project update AND desktop
// owner or Hub admin) and whose capacity is not yet released. It needs project
// read, not permission to change the setting. Nothing is counted before
// filtering, and nothing is deleted here.
func (h *Handlers) HandleProjectDesktopCleanup(w http.ResponseWriter, r *http.Request, projectID string) {
	caller, ok := h.deps.CallerIdentity(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !h.requireExperiment(w) {
		return
	}
	project, ok := h.loadVisibleProject(w, r, projectID)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	resp := CleanupResponse{Items: []CleanupItem{}}
	if !h.deps.ProjectUpdateAllowed(r.Context(), project) {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if store.ProjectDesktopsOptedIn(project.Labels) {
		writeErr(w, http.StatusConflict, "desktops_enabled", "desktops are enabled for this project; use the desktop list")
		return
	}
	items, err := h.deps.Store().ListUnreleasedDesktopsByProject(r.Context(), project.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", "failed to list desktops")
		return
	}
	for _, d := range items {
		mine, err := h.isDesktopOwnerOrAdmin(r.Context(), d, caller)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "store_error", "failed to verify desktop owner eligibility")
			return
		}
		if !mine {
			continue
		}
		state := CleanupStateActive
		if d.DeletedAt != nil {
			state = CleanupStatePending
		}
		resp.Items = append(resp.Items, CleanupItem{ID: d.ID, Name: d.Name, CleanupState: state})
	}
	writeJSON(w, http.StatusOK, resp)
}
