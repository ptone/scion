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

package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktopsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var errDesktopAuthorityUnresolved = errors.New("project authority could not be resolved")

// desktopSettingsDeps implements desktopsettings.Deps.
type desktopSettingsDeps struct{ s *Server }

func (d desktopSettingsDeps) Store() store.Store { return d.s.store }

func (d desktopSettingsDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.Desktops)
}

// Caller admits only a human user whose interactive (or workstation dev)
// credential arrived on a browser cookie session. Bearer tokens, access
// tokens, agents and delegated credentials get no user ID.
func (d desktopSettingsDeps) Caller(ctx context.Context) (string, bool) {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return "", false
	}
	user, ok := identity.(UserIdentity)
	if !ok || isDelegatedAgentIdentity(identity) || !sessionCredentialAllowed(ctx) || !authctx.IsCookieBridged(ctx) {
		return "", true
	}
	return user.ID(), true
}

func (d desktopSettingsDeps) CheckOrigin(r *http.Request) bool { return checkVoiceOrigin(r) }

func (d desktopSettingsDeps) FreshContext(ctx context.Context) context.Context {
	return maskAllAuthzMemo(ctx)
}

// ActorEligible requires an active human account that is not a transport,
// driver, reserved test or service account identity, by its own address, the
// caller's address or a verified linked identity. The caller's address must be
// the account's or one of its verified linked ones. Every read goes to st.
func (d desktopSettingsDeps) ActorEligible(ctx context.Context, st store.Store, userID string) (bool, error) {
	user, err := st.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !userAccountActive(user) || !user.IsHumanKind() || d.disallowedEmail(user.Email) {
		return false, nil
	}
	callerEmail := ""
	if identity, ok := GetIdentityFromContext(ctx).(UserIdentity); ok {
		callerEmail = identity.Email()
	}
	if callerEmail != "" && d.disallowedEmail(callerEmail) {
		return false, nil
	}
	bindings, err := st.GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		return false, err
	}
	callerEmailKnown := callerEmail == "" || strings.EqualFold(callerEmail, user.Email)
	for _, b := range bindings {
		// An unverified address is neither proof nor a veto.
		if !b.EmailVerified {
			continue
		}
		if d.disallowedEmail(b.Email) {
			return false, nil
		}
		callerEmailKnown = callerEmailKnown || strings.EqualFold(callerEmail, b.Email)
	}
	return callerEmailKnown, nil
}

func (d desktopSettingsDeps) disallowedEmail(email string) bool {
	return d.s.isTransportIdentity(email) || isReservedTestIdentityEmail(email) || isServiceAccountDomainEmail(email)
}

// Authority requires an active account, project read and update, and a direct
// effective project-owner binding. Every read goes to st.
func (d desktopSettingsDeps) Authority(ctx context.Context, st store.Store, userID string, project *store.Project) (desktopsettings.Authority, error) {
	var none desktopsettings.Authority
	user, err := st.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	if !userAccountActive(user) {
		return none, nil
	}
	authz := d.s.authzService
	if st != d.s.store {
		authz = authz.WithStore(st)
	}
	identity := GetIdentityFromContext(ctx)
	var allowed [2]bool
	for i, action := range []Action{ActionRead, ActionUpdate} {
		decision := authz.CheckAccess(ctx, identity, projectResource(project), action)
		if decision.IsIndeterminate() {
			return none, fmt.Errorf("%w: %s", errDesktopAuthorityUnresolved, action)
		}
		if allowed[i] = decision.Allowed; !allowed[i] && i == 0 {
			return none, nil
		}
	}
	owner, err := d.s.membershipService.isActorDirectOwnerFromStore(ctx, st, userID, project.ID)
	if err != nil {
		return none, err
	}
	return desktopsettings.Authority{CanRead: true, CanConfigure: allowed[1] && owner}, nil
}

func (d desktopSettingsDeps) PublishProjectUpdated(ctx context.Context, project *store.Project) {
	d.s.events.PublishProjectUpdated(ctx, project)
}

// canConfigureDesktops is the advisory project-detail capability: a read
// outside any settings transaction, never reused for a write. It is false
// whenever the settings endpoint would not serve the caller, and on any fault.
func canConfigureDesktops(ctx context.Context, d desktopSettingsDeps, project *store.Project) bool {
	userID, _ := d.Caller(ctx)
	if userID == "" || !d.ExperimentEnabled() {
		return false
	}
	if eligible, err := d.ActorEligible(ctx, d.s.store, userID); err != nil || !eligible {
		return false
	}
	authority, err := d.Authority(ctx, d.s.store, userID, project)
	return err == nil && authority.CanConfigure
}
