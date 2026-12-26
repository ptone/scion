//go:build !no_sqlite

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

package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

func testAppBindingKeys(t *testing.T) AppBindingKeys {
	t.Helper()
	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	return AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
}

func publishTestAppVersion(t *testing.T, ctx context.Context, st Store, artID string, seq int, base int, now time.Time) (*Version, string) {
	t.Helper()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           seq,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	files := []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      16,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}
	if seq == 1 {
		if err := st.CreatePending(ctx, &Artifact{
			ID:         artID,
			ScopeKind:  ScopeKindProject,
			ScopeRef:   "proj-1",
			OwnerKind:  PrincipalKindAgent,
			OwnerRef:   "agent-1",
			SponsorRef: "user-sponsor",
			Title:      "Timechat App",
			CreatedAt:  now,
			UpdatedAt:  now,
		}, v, files, []Grant{
			{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectScope,
				SubjectRef:   "proj-1",
				Permission:   GrantRead,
				CreatedByRef: PrincipalRef(PrincipalKindAgent, "agent-1"),
				CreatedAt:    now,
			},
			{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectPrincipal,
				SubjectRef:   PrincipalRef(PrincipalKindUser, "user-sponsor"),
				Permission:   GrantReview,
				CreatedByRef: SponsorReviewCreator,
				CreatedAt:    now,
			},
		}); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
	} else {
		if err := st.CreateVersion(ctx, v, files, 10); err != nil {
			t.Fatalf("CreateVersion v%d: %v", seq, err)
		}
	}
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize v%d: %v", v.Seq, err)
	}
	manifest := []byte(`{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"reply":{"type":"string","maxLength":100}}}]}`)
	_, digest, canonical, err := ParseAndValidateAppManifest(manifest, "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, base, &AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: digest,
		ContractJSON:   canonical,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp v%d: %v", v.Seq, err)
	}
	return v, digest
}

func TestAppModify_GrantLadderAndLifecycle(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID := uuid.NewString()
			publishTestAppVersion(t, ctx, st, artID, 1, 0, now)

			// Explicit review grant for user-reviewer.
			adminActor := &Actor{Kind: PrincipalKindUser, Ref: "user-admin", Authority: AuthorityOwner}
			if _, err := st.PutGrant(ctx, &Grant{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectPrincipal,
				SubjectRef:   PrincipalRef(PrincipalKindUser, "user-reviewer"),
				Permission:   GrantReview,
				CreatedByRef: PrincipalRef(PrincipalKindUser, "user-admin"),
				CreatedAt:    now,
			}, MaxGrantsPerArtifact, false, adminActor); err != nil {
				t.Fatalf("PutGrant reviewer: %v", err)
			}

			keys := testAppBindingKeys(t)
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			host := &appTestHost{
				kind: PrincipalKindUser,
				ref:  "user-reader",
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionCreate:     true,
					PermissionAppInvoke:  true,
					PermissionAppRespond: true,
				},
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			ah := &stubAppHost{
				enabled:           true,
				keys:              keys,
				ownerAvailability: AppOwnerAvailabilityAvailable,
				deferredAllowed:   true,
			}
			svc.SetAppHost(ah)
			h := svc.Handler()

			doLoad := func(userID string, seq int, mountID string) appLoadResponse {
				t.Helper()
				host.kind, host.ref, host.home = PrincipalKindUser, userID, ""
				body, _ := json.Marshal(map[string]any{"seq": seq, "mountId": mountID, "surface": "web"})
				req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewReader(body))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("load(%s, seq=%d) = %d %s", userID, seq, rec.Code, rec.Body.String())
				}
				var out appLoadResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("decode load: %v", err)
				}
				return out
			}

			doModify := func(userID, binding, mountID, opID, instructions string) *httptest.ResponseRecorder {
				t.Helper()
				host.kind, host.ref, host.home = PrincipalKindUser, userID, ""
				body, _ := json.Marshal(map[string]any{
					"binding":      binding,
					"mountId":      mountID,
					"operationId":  opID,
					"instructions": instructions,
				})
				req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}

			// 1. Default-off: read-only user, automatic sponsor review, and explicit review all get canModify=false and 403.
			for _, u := range []string{"user-reader", "user-sponsor", "user-reviewer"} {
				loadResp := doLoad(u, 1, "m-"+u)
				if !loadResp.Enabled || loadResp.CurrentSeq != 1 {
					t.Fatalf("load(%s) = %+v, want enabled=true currentSeq=1", u, loadResp)
				}
				if loadResp.CanModify {
					t.Fatalf("load(%s) canModify = true, want false before write grant", u)
				}
				rec := doModify(u, loadResp.Binding, "m-"+u, uuid.NewString(), "Add flag emojis")
				if rec.Code != http.StatusForbidden {
					t.Fatalf("modify(%s) = %d %s, want 403", u, rec.Code, rec.Body.String())
				}
			}

			// 2. Grant write to user-sponsor -> canModify=true, modify admitted with reserved $scion_modify_app.
			if _, err := st.PutGrant(ctx, &Grant{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectPrincipal,
				SubjectRef:   PrincipalRef(PrincipalKindUser, "user-sponsor"),
				Permission:   GrantWrite,
				CreatedByRef: PrincipalRef(PrincipalKindUser, "user-sponsor"),
				CreatedAt:    now,
			}, MaxGrantsPerArtifact, false, adminActor); err != nil {
				t.Fatalf("PutGrant write: %v", err)
			}

			sponsorLoad := doLoad("user-sponsor", 1, "m-sponsor-v1")
			if !sponsorLoad.CanModify {
				t.Fatalf("sponsor load after write grant: canModify = false, want true")
			}

			opID := uuid.NewString()
			modRec := doModify("user-sponsor", sponsorLoad.Binding, "m-sponsor-v1", opID, "Add country flag emojis")
			if modRec.Code != http.StatusAccepted {
				t.Fatalf("modify(sponsor) = %d %s, want 202", modRec.Code, modRec.Body.String())
			}
			var admitted appCreateRequestResponse
			if err := json.Unmarshal(modRec.Body.Bytes(), &admitted); err != nil {
				t.Fatalf("decode modify response: %v", err)
			}
			if admitted.Seq != 1 || admitted.State != AppRequestStateQueued {
				t.Fatalf("admitted = %+v, want seq=1 queued", admitted)
			}

			// 3. Agent claims and fetches the $scion_modify_app request.
			claimed, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", AppRequestLeaseTTL, now.Add(time.Second))
			if err != nil || claimed == nil || claimed.ID != admitted.ID {
				t.Fatalf("ClaimNextAppRequest = (%+v, %v), want %s", claimed, err, admitted.ID)
			}
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-1", "proj-1"
			fetchReq := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+admitted.ID, nil)
			fetchRec := httptest.NewRecorder()
			h.ServeHTTP(fetchRec, fetchReq)
			if fetchRec.Code != http.StatusOK {
				t.Fatalf("agent fetch = %d %s, want 200", fetchRec.Code, fetchRec.Body.String())
			}
			var active appAgentActiveProjection
			if err := json.Unmarshal(fetchRec.Body.Bytes(), &active); err != nil {
				t.Fatalf("decode active: %v", err)
			}
			if active.Action != AppActionModify {
				t.Fatalf("active.Action = %q, want %q", active.Action, AppActionModify)
			}
			if !strings.Contains(string(active.Input), "Add country flag emojis") {
				t.Fatalf("active.Input = %s, want instructions", string(active.Input))
			}

			// 4. Agent publishes v2 before responding to the v1 modify request.
			publishTestAppVersion(t, ctx, st, artID, 2, 1, now.Add(2*time.Second))

			// 5. Attaching "state" to a modify response is rejected with 400.
			badRespReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+admitted.ID+"/response",
				bytes.NewBufferString(`{"result":{"summary":"Updated"},"state":{"foo":"bar"}}`))
			badRespRec := httptest.NewRecorder()
			h.ServeHTTP(badRespRec, badRespReq)
			if badRespRec.Code != http.StatusBadRequest {
				t.Fatalf("respond with state = %d %s, want 400", badRespRec.Code, badRespRec.Body.String())
			}

			// 6. Agent responds with plain-text summary -> succeeds even though current_seq is now 2!
			respReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+admitted.ID+"/response",
				bytes.NewBufferString(`{"result":{"summary":"Added country flag emojis next to each city."}}`))
			respRec := httptest.NewRecorder()
			h.ServeHTTP(respRec, respReq)
			if respRec.Code != http.StatusOK {
				t.Fatalf("agent respond = %d %s, want 200", respRec.Code, respRec.Body.String())
			}

			// 7. Viewer wait/get sees completed summary AND currentSeq=2 so chrome can show reload banner.
			host.kind, host.ref, host.home = PrincipalKindUser, "user-sponsor", ""
			waitReq := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+admitted.ID+"/wait?after=0", nil)
			waitRec := httptest.NewRecorder()
			h.ServeHTTP(waitRec, waitReq)
			if waitRec.Code != http.StatusOK {
				t.Fatalf("viewer wait = %d %s, want 200", waitRec.Code, waitRec.Body.String())
			}
			var proj appViewerRequestProjection
			if err := json.Unmarshal(waitRec.Body.Bytes(), &proj); err != nil {
				t.Fatalf("decode projection: %v", err)
			}
			if proj.State != AppRequestStateCompleted || proj.CurrentSeq != 2 || proj.Seq != 1 || proj.Action != AppActionModify {
				t.Fatalf("projection = %+v, want completed seq=1 currentSeq=2 action=%s", proj, AppActionModify)
			}
			if !strings.Contains(string(proj.Result), "Added country flag emojis") {
				t.Fatalf("projection.Result = %s", string(proj.Result))
			}

			// 8. Submitting another modify against stale v1 binding returns 409 stale_version.
			staleRec := doModify("user-sponsor", sponsorLoad.Binding, "m-sponsor-v1", uuid.NewString(), "One more tweak")
			if staleRec.Code != http.StatusConflict || !strings.Contains(staleRec.Body.String(), "stale_version") {
				t.Fatalf("stale modify = %d %s, want 409 stale_version", staleRec.Code, staleRec.Body.String())
			}

			// 9. Admin grant also authorizes modify on v2.
			if _, err := st.PutGrant(ctx, &Grant{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectPrincipal,
				SubjectRef:   PrincipalRef(PrincipalKindUser, "user-admin"),
				Permission:   GrantAdmin,
				CreatedByRef: PrincipalRef(PrincipalKindUser, "user-admin"),
				CreatedAt:    now,
			}, MaxGrantsPerArtifact, false, adminActor); err != nil {
				t.Fatalf("PutGrant admin: %v", err)
			}
			adminLoad := doLoad("user-admin", 2, "m-admin-v2")
			if !adminLoad.CanModify || adminLoad.CurrentSeq != 2 {
				t.Fatalf("admin load v2 = %+v, want canModify=true currentSeq=2", adminLoad)
			}
			adminModRec := doModify("user-admin", adminLoad.Binding, "m-admin-v2", uuid.NewString(), "Use compact spacing")
			if adminModRec.Code != http.StatusAccepted {
				t.Fatalf("modify(admin) = %d %s, want 202", adminModRec.Code, adminModRec.Body.String())
			}

			// 10. Lowering user-sponsor back to review immediately revokes modify access.
			if _, err := st.PutGrant(ctx, &Grant{
				ID:           uuid.NewString(),
				ArtifactID:   artID,
				SubjectKind:  SubjectPrincipal,
				SubjectRef:   PrincipalRef(PrincipalKindUser, "user-sponsor"),
				Permission:   GrantReview,
				CreatedByRef: PrincipalRef(PrincipalKindUser, "user-admin"),
				CreatedAt:    now,
			}, MaxGrantsPerArtifact, false, adminActor); err != nil {
				t.Fatalf("PutGrant lower to review: %v", err)
			}
			sponsorLoadV2 := doLoad("user-sponsor", 2, "m-sponsor-v2")
			if sponsorLoadV2.CanModify {
				t.Fatalf("sponsor load after lowering to review: canModify = true, want false")
			}
			revokedRec := doModify("user-sponsor", sponsorLoadV2.Binding, "m-sponsor-v2", uuid.NewString(), "Should be blocked")
			if revokedRec.Code != http.StatusForbidden {
				t.Fatalf("modify after downgrade = %d %s, want 403", revokedRec.Code, revokedRec.Body.String())
			}
		})
	}
}

func TestAppModify_ValidationAuthzAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	publishTestAppVersion(t, ctx, st, artID, 1, 0, now)
	adminActor := &Actor{Kind: PrincipalKindUser, Ref: "user-admin", Authority: AuthorityOwner}
	if _, err := st.PutGrant(ctx, &Grant{
		ID:           uuid.NewString(),
		ArtifactID:   artID,
		SubjectKind:  SubjectPrincipal,
		SubjectRef:   PrincipalRef(PrincipalKindUser, "user-editor"),
		Permission:   GrantWrite,
		CreatedByRef: PrincipalRef(PrincipalKindUser, "user-admin"),
		CreatedAt:    now,
	}, MaxGrantsPerArtifact, false, adminActor); err != nil {
		t.Fatalf("PutGrant editor: %v", err)
	}

	keys := testAppBindingKeys(t)
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "user-editor",
		perms: map[string]bool{
			PermissionRead:       true,
			PermissionCreate:     true,
			PermissionAppInvoke:  true,
			PermissionAppRespond: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	ah := &stubAppHost{enabled: true, keys: keys, deferredAllowed: true}
	svc.SetAppHost(ah)
	h := svc.Handler()

	// Reserved action name cannot be declared in scion-app.json.
	badManifest := []byte(`{"schemaVersion":1,"entry":"index.html","actions":[{"name":"$scion_modify_app","label":"Bad","mode":"typed","input":{},"output":{}}]}`)
	if _, _, _, err := ParseAndValidateAppManifest(badManifest, "index.html"); err == nil {
		t.Fatalf("expected ParseAndValidateAppManifest to reject reserved %s", AppActionModify)
	}

	// Load valid binding for user-editor.
	loadRec := httptest.NewRecorder()
	h.ServeHTTP(loadRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
		bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`)))
	var loaded appLoadResponse
	if err := json.Unmarshal(loadRec.Body.Bytes(), &loaded); err != nil || !loaded.CanModify {
		t.Fatalf("load = %d %s", loadRec.Code, loadRec.Body.String())
	}

	// Agent caller is forbidden.
	host.kind, host.ref, host.home = PrincipalKindAgent, "agent-1", "proj-1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify",
		bytes.NewBufferString(`{"binding":"x","mountId":"m1","operationId":"`+uuid.NewString()+`","instructions":"hi"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent caller = %d, want 403", rec.Code)
	}

	// Method not allowed on GET.
	host.kind, host.ref, host.home = PrincipalKindUser, "user-editor", ""
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/modify", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /app/modify = %d, want 405", rec.Code)
	}

	// Whitespace-only instructions rejected.
	body, _ := json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "m1",
		"operationId":  uuid.NewString(),
		"instructions": "   \n\t ",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("blank instructions = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Unknown field rejected.
	body, _ = json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "m1",
		"operationId":  uuid.NewString(),
		"instructions": "Change header",
		"extra":        true,
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Mismatched mountId rejected with 403 invalid_binding.
	body, _ = json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "wrong-mount",
		"operationId":  uuid.NewString(),
		"instructions": "Change header",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "invalid_binding") {
		t.Fatalf("wrong mountId = %d %s, want 403 invalid_binding", rec.Code, rec.Body.String())
	}

	// Policy denial returns 403 policy_denied.
	ah.policyErr = ErrAppPolicyDenied
	body, _ = json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "m1",
		"operationId":  uuid.NewString(),
		"instructions": "Change header",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "policy_denied") {
		t.Fatalf("policy denied = %d %s, want 403 policy_denied", rec.Code, rec.Body.String())
	}
	ah.policyErr = nil

	// Stopped owner returns 503 agent_temporarily_unavailable on first admission.
	ah.stoppedOwner = true
	body, _ = json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "m1",
		"operationId":  uuid.NewString(),
		"instructions": "Change header",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "agent_temporarily_unavailable") {
		t.Fatalf("stopped owner = %d %s, want 503", rec.Code, rec.Body.String())
	}

	// Admit while running, then replay while stopped -> 202 idempotent replay.
	ah.stoppedOwner = false
	opID := uuid.NewString()
	body, _ = json.Marshal(map[string]any{
		"binding":      loaded.Binding,
		"mountId":      "m1",
		"operationId":  opID,
		"instructions": "Change header",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first admit = %d %s, want 202", rec.Code, rec.Body.String())
	}
	ah.stoppedOwner = true
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/modify", bytes.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("idempotent replay while stopped = %d %s, want 202", rec.Code, rec.Body.String())
	}
}

func TestAppModify_WildcardHandlerDoesNotCaptureModifyAction(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	publishTestAppVersion(t, ctx, st, artID, 1, 0, now)

	// Register a wildcard "*" deterministic exec handler on the artifact.
	if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
		ArtifactID:   artID,
		Action:       AppHandlerWildcardAction,
		OwnerAgentID: "agent-1",
		ProjectID:    "proj-1",
		Argv:         []string{"/home/scion/handlers/all.sh"},
		ArgvDigest:   strings.Repeat("b", 64),
		Workdir:      DefaultAppHandlerWorkdir,
		TimeoutS:     30,
		Now:          now,
	}); err != nil {
		t.Fatalf("UpsertAppHandler(*): %v", err)
	}

	// Declared action resolves to the wildcard handler.
	resolved, err := st.ResolveAppHandler(ctx, artID, "ping")
	if err != nil || resolved == nil || resolved.Action != AppHandlerWildcardAction {
		t.Fatalf("ResolveAppHandler(ping) = (%+v, %v), want wildcard handler", resolved, err)
	}

	// Reserved $scion_modify_app action must never resolve to any exec handler.
	if modHandler, err := st.ResolveAppHandler(ctx, artID, AppActionModify); err != ErrNotFound || modHandler != nil {
		t.Fatalf("ResolveAppHandler(%s) = (%+v, %v), want (nil, ErrNotFound)", AppActionModify, modHandler, err)
	}
}
