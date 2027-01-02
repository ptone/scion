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

// Package desktopsettings serves the project's Desktops opt-in
// (ptone/scion#13436):
//
//	GET /api/v1/projects/{id}/desktop-settings
//	PUT /api/v1/projects/{id}/desktop-settings
//
// Only a direct human browser session held by an effective direct project
// owner with project read and update may use it.
//
// Consistency: each request runs in one transaction that locks the actor's
// user row FOR SHARE and then the project row. Actor eligibility is checked
// after the first lock, before the project is looked up, and again after the
// second, before the project is read. The locks serialize actor status writes
// and project membership changes with the decision. Linked external identities
// are not covered by either lock: a change committed after the second check is
// not seen. Indirect inputs (groups, access constraints, custom roles) are
// evaluated at decision time under READ COMMITTED: there is no commit-time
// revocation, no single policy snapshot and no assumption about lock waiter
// order.
//
// The transaction never writes a users row, never upgrades a lock and takes no
// other project, agent, group or guard lock.
package desktopsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxBodyBytes = 1 << 10

// ErrCodeStale is the code of the 409 answered when expectedEnabled no longer
// matches the stored setting.
const ErrCodeStale = "desktop_settings_stale"

// Authority is what one user may do with one project's Desktops setting.
type Authority struct {
	CanRead      bool
	CanConfigure bool
}

// Deps supplies the Hub capabilities the handlers need without importing
// pkg/hub.
type Deps interface {
	Store() store.Store
	ExperimentEnabled() bool
	// Caller reports whether ctx is authenticated and, when it is a direct
	// human browser session, that user's ID (otherwise "").
	Caller(ctx context.Context) (browserUserID string, authenticated bool)
	// CheckOrigin is the cross-site request forgery check for a browser
	// session mutation.
	CheckOrigin(r *http.Request) bool
	// FreshContext hides request-scoped authorization caches, keeping the
	// identity and cancellation of ctx.
	FreshContext(ctx context.Context) context.Context
	// ActorEligible reports whether the account userID, with the caller in
	// ctx, is a direct human account that may act on the setting at all,
	// using only st. An error means the decision could not be made.
	ActorEligible(ctx context.Context, st store.Store, userID string) (bool, error)
	// Authority evaluates the caller in ctx against project using only st. An
	// error means the decision could not be made, not that it was denied.
	Authority(ctx context.Context, st store.Store, userID string, project *store.Project) (Authority, error)
	PublishProjectUpdated(ctx context.Context, project *store.Project)
}

// Settings is the response body of GET and PUT.
type Settings struct {
	Enabled bool `json:"enabled"`
}

type update struct {
	Enabled         *bool `json:"enabled"`
	ExpectedEnabled *bool `json:"expectedEnabled"`
}

var (
	errNotVisible = errors.New("project not visible")
	errForbidden  = errors.New("not permitted to configure desktops")
	errStale      = errors.New("desktop setting changed")
)

// Handle serves /api/v1/projects/{projectID}/desktop-settings. Refusals are
// ordered so that none of them depends on the stored setting: 401, experiment
// off 404, credential 403, then inside the transaction invisible project 404
// and visible but not permitted 403.
func Handle(deps Deps, w http.ResponseWriter, r *http.Request, projectID string) {
	userID, authenticated := deps.Caller(r.Context())
	if !authenticated {
		apierr.Unauthorized(w)
		return
	}
	if !deps.ExperimentEnabled() {
		apierr.WriteError(w, http.StatusNotFound, "experiment_disabled", "hub.desktops experiment is not enabled", nil)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPut)
		return
	}
	if userID == "" || (r.Method == http.MethodPut && !deps.CheckOrigin(r)) {
		apierr.Forbidden(w)
		return
	}

	var req update
	if r.Method == http.MethodPut {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.Enabled == nil || req.ExpectedEnabled == nil || dec.Decode(new(struct{})) != io.EOF {
			apierr.BadRequest(w, "body must be an object with boolean enabled and expectedEnabled")
			return
		}
	}

	ctx := deps.FreshContext(r.Context())
	var (
		project *store.Project
		result  Settings
		changed bool
	)
	err := deps.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRowForShare(ctx, userID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errForbidden
			}
			return err
		}
		// Refused before the project is looked up, so the answer is the same
		// whether or not it exists.
		if err := requireEligible(ctx, deps, tx, userID); err != nil {
			return err
		}
		if err := tx.LockProjectForMembership(ctx, projectID); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return errNotVisible
			}
			return err
		}
		// Again: the account may have changed while the lock was awaited.
		if err := requireEligible(ctx, deps, tx, userID); err != nil {
			return err
		}
		var err error
		if project, err = tx.GetProject(ctx, projectID); err != nil {
			return err
		}
		authority, err := deps.Authority(ctx, tx, userID, project)
		if err != nil {
			return err
		}
		if !authority.CanRead {
			return errNotVisible
		}
		if !authority.CanConfigure {
			return errForbidden
		}
		current := store.ProjectDesktopsOptedIn(project.Labels)
		result.Enabled = current
		if r.Method == http.MethodGet {
			return nil
		}
		if current != *req.ExpectedEnabled {
			return errStale
		}
		if current == *req.Enabled {
			return nil
		}
		if err := tx.SetProjectDesktopsOptIn(ctx, projectID, current, *req.Enabled); err != nil {
			return err
		}
		if project, err = tx.GetProject(ctx, projectID); err != nil {
			return err
		}
		result.Enabled, changed = *req.Enabled, true
		return nil
	})
	switch {
	case errors.Is(err, errNotVisible):
		apierr.NotFound(w, "Project")
	case errors.Is(err, errForbidden):
		apierr.Forbidden(w)
	case errors.Is(err, errStale), errors.Is(err, store.ErrVersionConflict):
		apierr.WriteError(w, http.StatusConflict, ErrCodeStale, "the desktop setting changed; read it again", nil)
	case err != nil:
		// A store or authorization resolution fault is not a denial. Nothing
		// about the resource goes to the caller.
		slog.ErrorContext(ctx, "desktop settings request failed", "project_id", projectID, "error", err)
		apierr.WriteErrorFromErr(w, err, "")
	default:
		// Committed: only now announce or report the new state.
		if changed {
			slog.InfoContext(ctx, "project desktops setting changed",
				"project_id", projectID, "user_id", userID, "enabled", result.Enabled)
			deps.PublishProjectUpdated(ctx, project)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(result)
	}
}

func requireEligible(ctx context.Context, deps Deps, tx store.Store, userID string) error {
	eligible, err := deps.ActorEligible(ctx, tx, userID)
	if err != nil {
		// %v: a lookup fault must not map to a not-found or conflict answer.
		return fmt.Errorf("actor eligibility: %v", err)
	}
	if !eligible {
		return errForbidden
	}
	return nil
}
