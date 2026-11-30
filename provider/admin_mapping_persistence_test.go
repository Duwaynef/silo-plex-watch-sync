package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestSaveMappingPersistsOtherProfiles(t *testing.T) {
	s, _ := newPersistenceServer(t)
	save := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "shared", "plex_account_id": "4242"}},
	})
	if save.GetStatusCode() != http.StatusOK {
		t.Fatalf("save status = %d body = %s", save.GetStatusCode(), save.GetBody())
	}

	reread := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/config", nil)
	var config adminSyncConfigResponse
	if err := json.Unmarshal(reread.GetBody(), &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Mappings) != 1 || config.Mappings[0].UserID != "7" || config.Mappings[0].ProfileID != "p1" || config.Mappings[0].PlexAccountID != "4242" {
		t.Fatalf("saved mapping did not persist: %+v", config.Mappings)
	}
	if !config.Configured {
		t.Fatal("saving a mapping must not drop the Plex connection")
	}
}

func TestMappingsSurviveUnrelatedSaves(t *testing.T) {
	s, _ := newPersistenceServer(t)
	first := map[string]any{"csrf_token": csrfFor(s), "mappings": []map[string]string{
		{"user_id": "7", "profile_id": "p1", "plex_account_type": "shared", "plex_account_id": "4242"},
		{"user_id": "8", "profile_id": "p2", "plex_account_type": "shared", "plex_account_id": "4343"},
	}}
	if r := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", first); r.GetStatusCode() != http.StatusOK {
		t.Fatalf("first save: %s", r.GetBody())
	}
	// Removing one mapping and keeping the other is an explicit choice.
	second := map[string]any{"csrf_token": csrfFor(s), "mappings": []map[string]string{
		{"user_id": "8", "profile_id": "p2", "plex_account_type": "shared", "plex_account_id": "4343"},
	}}
	if r := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", second); r.GetStatusCode() != http.StatusOK {
		t.Fatalf("second save: %s", r.GetBody())
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Mappings) != 1 || state.Mappings[0].ProfileID != "p2" {
		t.Fatalf("mappings = %+v, want only p2", state.Mappings)
	}
	if state.OwnerToken != "owner-token" {
		t.Fatal("owner authorization must be preserved across mapping saves")
	}
}

func TestSaveRejectionNamesTheFailingPlexAccount(t *testing.T) {
	s, state := newPersistenceServer(t)
	before := string(state.values[adminSyncStateKey])
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "shared", "plex_account_id": "9999"}},
	})
	if response.GetStatusCode() != http.StatusBadRequest || !strings.Contains(string(response.GetBody()), "9999") {
		t.Fatalf("status = %d body = %s, want 400 naming the Plex account", response.GetStatusCode(), response.GetBody())
	}
	if string(state.values[adminSyncStateKey]) != before {
		t.Fatal("a rejected save must not change stored state")
	}
}

// homeAwareServer extends the persistence fixture with plex.tv Home endpoints.
func newHomePINServer(t *testing.T, wantPIN string) (*Server, *memoryInstanceState) {
	t.Helper()
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			if r.Header.Get("X-Plex-Token") == "kid-token" {
				writeJSON(w, `{"id":126131536,"uuid":"kid-uuid","username":"kid","restricted":true}`)
				return
			}
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			token := "owner-pms-token"
			if r.Header.Get("X-Plex-Token") == "kid-token" {
				token = "kid-pms-token"
			}
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":%q,"connections":[{"uri":%q,"relay":false}]}]`, token, plexURL))
		case "/api/v2/home/users":
			writeJSON(w, `[{"id":1,"uuid":"owner-uuid","username":"owner","admin":true},{"id":55,"uuid":"kid-uuid","username":"kid","admin":false}]`)
		case "/api/home/users/55/switch":
			if r.URL.Query().Get("pin") != wantPIN {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			writeJSON(w, `{"authenticationToken":"kid-token"}`)
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":55,"name":"kid"}]}}`)
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1
	return s, state
}

func TestLegacyServerOwnerMappingIsCorrected(t *testing.T) {
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":12619069,"uuid":"owner-uuid","username":"buzzromain"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/api/v2/home/users":
			writeJSON(w, `[{"id":55,"username":"buzzromain","admin":true}]`)
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"buzzromain"},{"id":12619069,"name":"buzzromain"}]}}`)
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1

	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "shared", "plex_account_id": "1"}},
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("legacy mapping should save as owner: %s", response.GetBody())
	}
	stored, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Mappings) != 1 || stored.Mappings[0].PlexAccountType != "owner" || stored.Mappings[0].PlexAccountID != "12619069" {
		t.Fatalf("legacy mapping type was not corrected: %+v", stored.Mappings)
	}
}

func TestHomeProfileMappingUsesPINAndNeverReturnsIt(t *testing.T) {
	s, state := newHomePINServer(t, "1234")
	save := func(pin string) *pluginv1.HandleHTTPResponse {
		return adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
			"csrf_token": csrfFor(s),
			"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "home", "plex_account_id": "55", "plex_home_pin": pin}},
		})
	}
	wrong := save("0000")
	if wrong.GetStatusCode() != http.StatusBadRequest || !strings.Contains(string(wrong.GetBody()), "PIN") || strings.Contains(string(wrong.GetBody()), "0000") {
		t.Fatalf("wrong PIN: status=%d body=%s", wrong.GetStatusCode(), wrong.GetBody())
	}
	if ok := save("1234"); ok.GetStatusCode() != http.StatusOK {
		t.Fatalf("right PIN rejected: %s", ok.GetBody())
	}
	config := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/config", nil)
	if strings.Contains(string(config.GetBody()), "1234") {
		t.Fatalf("config response leaked the PIN: %s", config.GetBody())
	}
	if !strings.Contains(string(config.GetBody()), `"plex_home_pin_set":true`) {
		t.Fatalf("config should report that a PIN is saved: %s", config.GetBody())
	}
	// Re-saving with the field left blank keeps the stored PIN.
	if again := save(""); again.GetStatusCode() != http.StatusOK {
		t.Fatalf("blank PIN should keep the saved one: %s", again.GetBody())
	}
	if stored, _ := s.readAdminSyncState(context.Background()); len(stored.Mappings) != 1 || stored.Mappings[0].PlexHomePIN != "1234" {
		t.Fatalf("stored PIN lost: %+v (state=%s)", stored.Mappings, state.values[adminSyncStateKey])
	}
}

func TestOwnerCanBeMappedWithoutAPIN(t *testing.T) {
	s, _ := newHomePINServer(t, "1234")
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "1", "profile_id": "p0", "plex_account_type": "owner", "plex_account_id": "1"}},
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("owner mapping rejected: %s", response.GetBody())
	}
}

func TestLegacyOwnerMappingIsCorrectedBeforeVerification(t *testing.T) {
	s, _ := newHomePINServer(t, "1234")
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "shared", "plex_account_id": "1"}},
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("legacy owner mapping should be corrected and saved: %s", response.GetBody())
	}
	stored, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Mappings) != 1 || stored.Mappings[0].PlexAccountType != "owner" {
		t.Fatalf("legacy mapping type was not corrected: %+v", stored.Mappings)
	}
}

// newSplitIDServer models a real server: the PMS /accounts ID of a Home profile
// differs from its plex.tv Home user ID.
func newSplitIDServer(t *testing.T, protected bool) (*Server, *[]string) {
	t.Helper()
	var calls []string
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			if r.Header.Get("X-Plex-Token") == "kid-token" {
				writeJSON(w, `{"id":126131536,"uuid":"kid-uuid","username":"kid","restricted":true}`)
				return
			}
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			token := "owner-pms-token"
			if r.Header.Get("X-Plex-Token") == "kid-token" {
				token = "kid-pms-token"
			}
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":%q,"connections":[{"uri":%q,"relay":false}]}]`, token, plexURL))
		case "/api/v2/home/users":
			writeJSON(w, fmt.Sprintf(`[{"id":1,"username":"owner","admin":true},{"id":55,"uuid":"kid-uuid","username":"kid","protected":%v}]`, protected))
		case "/api/home/users/55/switch":
			calls = append(calls, "switch:"+r.URL.Query().Get("pin"))
			if r.URL.Query().Get("pin") != "" && r.URL.Query().Get("pin") != "1234" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if protected && r.URL.Query().Get("pin") == "" {
				http.Error(w, "pin required", http.StatusUnauthorized)
				return
			}
			writeJSON(w, `{"authenticationToken":"kid-token"}`)
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":126131536,"name":"kid","home":true}]}}`)
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1
	return s, &calls
}

func TestHomeProfileResolvedByNameWhenIDsDiffer(t *testing.T) {
	s, calls := newSplitIDServer(t, false)
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "home", "plex_account_id": "126131536"}},
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("a Home profile without PIN must save: %s", response.GetBody())
	}
	if fmt.Sprint(*calls) != "[switch:]" {
		t.Fatalf("Plex calls = %v, want a PIN-less switch to Home user 55", *calls)
	}
}

func TestProtectedHomeProfileWithoutPINAsksForIt(t *testing.T) {
	s, _ := newSplitIDServer(t, true)
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "p1", "plex_account_type": "home", "plex_account_id": "126131536"}},
	})
	body := string(response.GetBody())
	if response.GetStatusCode() != http.StatusBadRequest || !strings.Contains(body, "has a PIN") {
		t.Fatalf("status=%d body=%s, want a PIN request naming the profile", response.GetStatusCode(), body)
	}
}

func sendStop(t *testing.T, s *Server, seq int, withSession bool, position float64) error {
	t.Helper()
	payload := map[string]any{
		"session_id": "s1", "seq": float64(seq), "at": "2026-11-26T20:05:00Z", "state": "stopped",
		"history": map[string]any{"session_id": "s1", "user_id": "7", "username": "alice", "profile_id": "p1", "profile_name": "Alice",
			"media_item_id": "media-1", "media_title": "Heat", "media_type": "movie", "completed": false,
			"started_at": "2026-11-26T20:00:00Z", "ended_at": "2026-11-26T20:05:00Z", "watched_seconds": 1800.0},
	}
	if withSession {
		payload["session"] = map[string]any{"session_id": "s1", "user_id": "7", "username": "alice", "profile_id": "p1",
			"content_id": "media-1", "media_title": "Heat", "media_type": "movie", "position_seconds": position}
	}
	body, _ := structpb.NewStruct(payload)
	_, err := s.HandleEvent(context.Background(), &pluginv1.HandleEventRequest{EventName: "session.stopped", EventId: fmt.Sprintf("e%d", seq), Payload: body})
	return err
}
