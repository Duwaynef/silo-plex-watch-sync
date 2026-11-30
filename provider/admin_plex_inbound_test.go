package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPlexWebhookRoutesToSiloAccount(t *testing.T) {
	server, _ := newPersistenceServer(t)
	const destination = "destination-account-2"
	const payload = `{"event":"media.scrobble","Server":{"uuid":"plex-server"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123"}}`
	var paths, forwarded []string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		forwarded = append(forwarded, r.FormValue("payload"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	server.siloAPIOrigin = receiver.URL
	if err := server.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.ServerID = "plex-server"
		state.Inbound = plexInboundSettings{
			Enabled: true, Secret: "relay-secret",
			Rows: []inboundMapping{
				{PlexID: "1", SiloID: "1", Receiver: "destination-account-1"},
				{PlexID: "9", Aliases: []string{"42"}, SiloID: "2", Receiver: destination},
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	send := func(key, body string) int32 {
		query, err := structpb.NewStruct(map[string]any{"key": key})
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
			Method: http.MethodPost, Path: plexInboundPath, Query: query,
			Body:    []byte("--test\r\nContent-Disposition: form-data; name=\"payload\"\r\n\r\n" + body + "\r\n--test--\r\n"),
			Headers: map[string]string{"Content-Type": "multipart/form-data; boundary=test"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return response.GetStatusCode()
	}
	if status := send("wrong", payload); status != http.StatusNotFound {
		t.Fatalf("wrong secret returned %d", status)
	}
	if status := send("relay-secret", `{"event":"media.play","Server":{"uuid":"different"},"Account":{"id":42},"Metadata":{"type":"movie"}}`); status != http.StatusNoContent {
		t.Fatalf("event for different server returned %d", status)
	}
	if status := send("relay-secret", payload); status != http.StatusNoContent {
		t.Fatalf("mapped event returned %d", status)
	}
	if status := send("relay-secret", payload); status != http.StatusNoContent {
		t.Fatalf("duplicate event returned %d", status)
	}
	const distinctPayload = `{"event":"media.scrobble","Server":{"uuid":"plex-server"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"124"}}`
	if status := send("relay-secret", distinctPayload); status != http.StatusNoContent {
		t.Fatalf("distinct event returned %d", status)
	}
	if len(paths) != 2 || paths[0] != siloReceiverPath+destination || forwarded[0] != payload || forwarded[1] != distinctPayload {
		t.Fatalf("receiver paths = %v", paths)
	}
	config := adminRequest(t, server, http.MethodGet, "/admin/plex-sync/inbound", nil)
	if bytes.Contains(config.GetBody(), []byte(destination)) {
		t.Fatal("configuration returned the destination secret")
	}
}

func TestPlexWebhookWritesToMappedProfile(t *testing.T) {
	var origin string
	writes := 0
	progressWrites := 0
	active, watched := false, false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"plex-token","connections":[{"uri":%q}]}]`, origin))
		case "/library/metadata/123":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"type":"movie","ratingKey":"123","Guid":[{"id":"tmdb://321"}]}]}}`)
		case "/api/v2/admin/catalog/items":
			if r.URL.Query().Get("content_ids") != "movie-tmdb-321" {
				t.Error("unexpected media match")
			}
			writeJSON(w, `{"items":[{"type":"movie","content_id":"movie-tmdb-321"}]}`)
		case "/api/v2/admin/sessions":
			if active {
				writeJSON(w, `{"items":[{"user_id":"2","profile_id":"profile-two","media_item_id":"movie-tmdb-321"}]}`)
			} else {
				writeJSON(w, `{"items":[]}`)
			}
		case "/api/v2/catalog/items/movie-tmdb-321":
			writeJSON(w, fmt.Sprintf(`{"user_state":{"played":%t}}`, watched))
		case "/status/sessions":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"123","type":"movie","viewOffset":12000,"duration":60000,"User":{"id":42},"Player":{"machineIdentifier":"player","state":"paused"}}]}}`)
		case "/api/v2/watched/movie-tmdb-321":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer account-two" || r.Header.Get("X-Profile-Id") != "profile-two" {
				t.Error("write did not target the mapped account and profile")
			}
			writes++
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/sync/progress":
			progressWrites++
			writeJSON(w, `{"items":[{"status":"success","media_item_id":"movie-tmdb-321"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	origin = api.URL
	server, hostState := newPersistenceServer(t)
	server.plexTVBase = origin
	server.siloAPIOrigin = origin
	server.siloAPIKey = "admin"
	result := server.writePlexPlaybackToSilo(context.Background(), adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: origin, OwnerToken: "owner-token"}}, inboundMapping{SiloID: "2", ProfileID: "profile-two", WriteKey: "account-two"}, "media.scrobble", plexItem{RatingKey: "123", Type: "movie"}, false)
	if result.HTTPStatus != http.StatusNoContent || writes != 1 {
		t.Fatalf("direct write = %d %q, writes = %d", result.HTTPStatus, result.Outcome, writes)
	}

	state := adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: origin, OwnerToken: "owner-token"}}
	mapping := inboundMapping{SiloID: "2", ProfileID: "profile-two", WriteKey: "account-two", PlexID: "42"}
	item := plexItem{RatingKey: "123", Type: "movie"}
	server.recoverInboundPlexPosition(t.Context(), state, 99, "player", "media.pause", "", &item)
	if item.ViewOffset != 0 {
		t.Fatal("position recovered from another Plex account")
	}
	server.recoverInboundPlexPosition(t.Context(), state, 42, "player", "media.pause", "", &item)
	if item.ViewOffset != 12000 || item.Duration != 60000 {
		t.Fatalf("position not recovered: %+v", item)
	}
	active = true
	if result := server.writePlexPlaybackToSilo(t.Context(), state, mapping, "media.scrobble", item, false); result.Code != activityCodeSkipped || writes != 1 {
		t.Fatalf("active destination: %+v, writes=%d", result, writes)
	}
	active, watched = false, true
	if result := server.writePlexPlaybackToSilo(t.Context(), state, mapping, "media.scrobble", item, false); result.Code != activityCodeSkipped || writes != 1 {
		t.Fatalf("watched destination: %+v, writes=%d", result, writes)
	}
	if result := server.writePlexPlaybackToSilo(t.Context(), state, mapping, "media.scrobble", item, true); result.Code != activityCodeWatchedWritten || writes != 2 {
		t.Fatalf("watched destination rewatch: %+v, writes=%d", result, writes)
	}
	if result := server.writePlexPlaybackToSilo(t.Context(), state, mapping, "media.pause", item, false); result.Code != activityCodeProgressWritten || progressWrites != 1 {
		t.Fatalf("watched destination progress: %+v, progress writes=%d", result, progressWrites)
	}
	state.Inbound.Rows = []inboundMapping{mapping}
	// routePlexInbound re-reads instance state immediately before processing,
	// so the mapping used by this test must be the persisted one too.
	persisted, _ := json.Marshal(adminSyncState{
		syncConfiguration: syncConfiguration{
			ServerID: "machine-1", ServerURL: origin, OwnerToken: "owner-token",
			Inbound: plexInboundSettings{Enabled: true, Secret: "secretsecretsecret1234", Rows: []inboundMapping{mapping}},
		},
	})
	hostState.mu.Lock()
	hostState.values[adminSyncStateKey], hostState.vers[adminSyncStateKey] = persisted, hostState.vers[adminSyncStateKey]+1
	hostState.mu.Unlock()
	payload := []byte(`{"event":"media.resume","Server":{"uuid":"machine-1"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123"}}`)
	if response := server.routePlexInbound(t.Context(), state, payload); response.GetStatusCode() != http.StatusNoContent || writes != 2 {
		t.Fatalf("resume status=%d, writes=%d", response.GetStatusCode(), writes)
	}
	watched = false
	for _, payload := range []string{
		`{"event":"media.scrobble","SessionKey":7,"Server":{"uuid":"machine-1"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123"}}`,
		`{"event":"media.scrobble","Server":{"uuid":"machine-1"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123","sessionKey":"7"}}`,
		`{"event":"media.pause","SessionKey":"7","Server":{"uuid":"machine-1"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123","viewOffset":3000,"duration":60000}}`,
	} {
		if response := server.routePlexInbound(t.Context(), state, []byte(payload)); response.GetStatusCode() != http.StatusNoContent {
			t.Fatalf("session delivery returned %d", response.GetStatusCode())
		}
	}
	if writes != 3 {
		t.Fatalf("expected one additional write for session 7, got %d total", writes)
	}
	activities := readState(t, server).Activity
	last := activities[len(activities)-1]
	if last.Code != activityCodeSkipped || !strings.Contains(last.Outcome, "already ended") {
		t.Fatalf("late pause activity = %+v", last)
	}

}

func TestInboundSkipsAmbiguousAliasAndOwnPlayer(t *testing.T) {
	s, _ := newPersistenceServer(t)
	s.http.Transport = historyFixtureTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("ambiguous or self-originated delivery made an external request")
		return nil, nil
	})
	state := adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine", Inbound: plexInboundSettings{
		Rows: []inboundMapping{
			{PlexID: "1", Receiver: "first-test-receiver"},
			{PlexID: "2", Aliases: []string{"1"}, Receiver: "second-test-receiver"},
		},
	}}}
	ambiguous := []byte(`{"event":"media.scrobble","server":{"uuid":"machine"},"account":{"id":1},"metadata":{"type":"movie","ratingKey":"10"}}`)
	if got := s.routePlexInbound(t.Context(), state, ambiguous).GetStatusCode(); got != http.StatusNoContent {
		t.Fatalf("ambiguous delivery got HTTP %d", got)
	}
	state.Inbound.Rows = state.Inbound.Rows[:1]
	own := []byte(`{"event":"media.scrobble","server":{"uuid":"machine"},"player":{"uuid":"silo-plex-watch-sync"},"account":{"id":1},"metadata":{"type":"movie","ratingKey":"10"}}`)
	if got := s.routePlexInbound(t.Context(), state, own).GetStatusCode(); got != http.StatusNoContent {
		t.Fatalf("self-originated delivery got HTTP %d", got)
	}
	saved, err := s.readAdminSyncState(t.Context())
	if err != nil || len(saved.Activity) != 1 || saved.Activity[0].Code != activityCodeSkipped {
		t.Fatalf("activity = %+v, err = %v", saved.Activity, err)
	}
}

func TestRemovingInboundMappingRevokesItsScopedKey(t *testing.T) {
	s, _ := newPersistenceServer(t)
	var deleted int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v2/admin/api-keys/789" || r.Header.Get("Authorization") != "Bearer admin-key" || r.Header.Get("If-Match") != "*" {
			t.Errorf("unexpected key revocation request: %s %s", r.Method, r.URL.String())
		}
		deleted++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	s.siloAPIOrigin = api.URL
	s.siloAPIKey = "admin-key"
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.ServerID = "machine-1"
		state.Inbound.Rows = []inboundMapping{{SiloID: "2", ProfileID: "p2", PlexID: "4242", WriteKey: "account-key", WriteKeyID: "789"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{
		"csrf_token": csrfFor(s), "revision": 0, "enabled": false, "rows": []any{},
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("remove mapping status = %d, body = %s", response.GetStatusCode(), response.GetBody())
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Inbound.Rows) != 0 || len(state.PendingInboundKeyRevocations) != 0 || deleted != 1 {
		t.Fatalf("rows=%d pending revocations=%v delete requests=%d", len(state.Inbound.Rows), state.PendingInboundKeyRevocations, deleted)
	}
}

func TestInboundRejectsContradictoryIdentifiers(t *testing.T) {
	var origin string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"plex-token","connections":[{"uri":%q}]}]`, origin))
		case "/library/metadata/123":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"type":"movie","ratingKey":"123","Guid":[{"id":"imdb://tt0133093"},{"id":"tmdb://603"},{"id":"tmdb://999"}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	origin = api.URL
	server := NewServer(api.Client())
	server.plexTVBase = origin
	_, err := server.resolveInboundMedia(t.Context(), adminSyncState{
		syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: origin, OwnerToken: "owner-token"},
	}, plexItem{RatingKey: "123", Type: "movie"})
	if err == nil || !strings.Contains(err.Error(), "contradictory external media identifiers") {
		t.Fatalf("resolution error = %v; want contradictory identifiers rejected", err)
	}
}

func TestServerChangeRetriesKeyRevocation(t *testing.T) {
	s, _ := newPersistenceServer(t)
	var origin string
	var attempts int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"new","provides":"server","accessToken":"plex-token","connections":[{"uri":%q}]}]`, origin))
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{}}`)
		case "/api/v2/admin/api-keys/789":
			attempts++
			if attempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	origin = api.URL
	s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = origin, origin, "admin"
	s.adminAuthFlows = map[string]*adminPlexAuthFlow{
		"flow": {AdminID: 42, Token: "owner-token", ExpiresAt: s.now().Add(time.Minute), Servers: []adminPlexServer{
			{ID: "new", Resource: plexResource{Connections: []plexConnection{{URI: origin}}}},
		}},
	}
	if err := s.updateAdminSyncState(t.Context(), func(state *adminSyncState) error {
		state.ServerID = "old"
		state.Inbound = plexInboundSettings{Enabled: true, Revision: 3, Rows: []inboundMapping{{WriteKeyID: "789"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if response := s.selectAdminPlexServer(t.Context(), 42, "flow", "new"); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("server selection = %d %s", response.GetStatusCode(), response.GetBody())
	}
	state := readState(t, s)
	if state.Inbound.Enabled || len(state.Inbound.Rows) != 0 || state.Inbound.Revision != 4 || len(state.PendingInboundKeyRevocations) != 1 || state.InboundRevocationError == "" {
		t.Fatalf("saved inbound state = %+v, pending = %v, error = %q", state.Inbound, state.PendingInboundKeyRevocations, state.InboundRevocationError)
	}
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{
		"csrf_token": csrfFor(s), "action": "retry_revocations",
	})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("retry = %d %s", response.GetStatusCode(), response.GetBody())
	}
	state = readState(t, s)
	if attempts != 2 || len(state.PendingInboundKeyRevocations) != 0 || state.InboundRevocationError != "" {
		t.Fatalf("attempts = %d, pending = %v, error = %q", attempts, state.PendingInboundKeyRevocations, state.InboundRevocationError)
	}
}

func TestInboundKeysDistinguishOrigins(t *testing.T) {
	server := NewServer(nil)
	old := inboundMapping{WriteKeyOrigin: "https://silo-a.test", WriteKeyID: "42"}
	replacement := inboundMapping{WriteKeyOrigin: "https://silo-b.test", WriteKeyID: "42"}
	unused := server.unusedInboundKeys([]inboundMapping{old}, []inboundMapping{replacement})
	if len(unused) != 1 || unused[0] != server.inboundKeyReference(old) {
		t.Fatalf("expected only the key on the old instance, got %v", unused)
	}
}

// TestUndatedFallbackOnlyForParameterRejection keeps an unrelated 400 from
// turning into an undated "watched" mark.
func TestInboundKeyRequestsReadScopes(t *testing.T) {
	var scopes []string
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/v2/admin/api-keys" || req.Method != http.MethodPost {
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		var payload struct {
			Scopes []string `json:"scopes"`
		}
		body, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(body, &payload)
		scopes = payload.Scopes
		return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(`{"id":"key-1","key":"secret","user_id":"7"}`)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	s.globalMu.Lock()
	s.siloAPIKey, s.siloAPIOrigin = "admin-key", "https://silo.test"
	s.globalMu.Unlock()
	if _, _, err := s.createInboundWriteKey(context.Background(), "7"); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"watch:write", "watch:read", "catalog:read"} {
		if !slices.Contains(scopes, scope) {
			t.Fatalf("key scopes = %v, missing %s", scopes, scope)
		}
	}
}

func TestUnmappedAccountRecordedOnce(t *testing.T) {
	s, _ := newPersistenceServer(t)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.ServerID = "machine-1"
		state.Inbound = plexInboundSettings{Enabled: true, Secret: "hook-secret"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	payload := `{"event":"media.scrobble","Server":{"uuid":"machine-1"},"Account":{"id":77,"title":"Jordan"},"Metadata":{"type":"episode","ratingKey":"9","title":"Pilot","grandparentTitle":"Severance","parentIndex":1,"index":1}}`
	for range 2 {
		if status := sendPlexDelivery(t, s, "hook-secret", payload); status != http.StatusNoContent {
			t.Fatalf("delivery = %d", status)
		}
	}
	state := readState(t, s)
	if len(state.Activity) != 1 {
		t.Fatalf("repeated unmapped deliveries should update one row, got %d", len(state.Activity))
	}
	row := state.Activity[0]
	if row.Code != activityCodeUnmappedAccount || row.PlexAccountID != "77" || row.PlexAccount != "Jordan" || row.SeriesTitle != "Severance" || *row.EpisodeNumber != 1 {
		t.Fatalf("unmapped row = %+v", row)
	}
	if state.Inbound.LastDeliveryAt == nil {
		t.Fatal("an authenticated delivery was not recorded")
	}
}

func TestWrongWebhookKeyIsNotRecordedAsDelivery(t *testing.T) {
	s, _ := newPersistenceServer(t)
	_ = s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound = plexInboundSettings{Secret: "hook-secret"}
		return nil
	})
	if status := sendPlexDelivery(t, s, "wrong", `{}`); status != http.StatusNotFound {
		t.Fatalf("wrong key = %d", status)
	}
	if readState(t, s).Inbound.LastDeliveryAt != nil {
		t.Fatal("an unauthenticated request was recorded as a delivery")
	}
}

func TestIncomingWriteResultsAreDistinguished(t *testing.T) {
	for _, tc := range []struct {
		name         string
		catalogMatch bool
		event        string
		write        func(http.ResponseWriter)
		code         string
		status       int
	}{
		{"watched confirmed", true, "media.scrobble", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }, activityCodeWatchedWritten, http.StatusNoContent},
		{"progress confirmed", true, "media.pause", func(w http.ResponseWriter) {
			writeJSON(w, `{"items":[{"status":"success","media_item_id":"movie-tmdb-321"}]}`)
		}, activityCodeProgressWritten, http.StatusNoContent},
		{"watched refused", true, "media.scrobble", func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }, activityCodeWriteRefused, http.StatusBadGateway},
		{"progress refused per item", true, "media.pause", func(w http.ResponseWriter) {
			writeJSON(w, `{"items":[{"status":"forbidden","media_item_id":"movie-tmdb-321"}]}`)
		}, activityCodeWriteRefused, http.StatusBadGateway},
		{"no catalog match", false, "media.scrobble", func(w http.ResponseWriter) { t.Error("no write expected without a match") }, activityCodeNoMatch, http.StatusNoContent},
		{"play only", true, "media.play", func(w http.ResponseWriter) { t.Error("play must not write") }, activityCodeReceived, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := inboundFixture(t, tc.catalogMatch, tc.write)
			s, _ := newPersistenceServer(t)
			s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.URL, api.URL, "admin"
			result := s.writePlexPlaybackToSilo(context.Background(),
				adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: api.URL, OwnerToken: "owner-token"}},
				inboundMapping{SiloID: "2", ProfileID: "p2", WriteKey: "k"}, tc.event,
				plexItem{RatingKey: "123", Type: "movie", ViewOffset: 1000, Duration: 5000}, false)
			if result.Code != tc.code || result.HTTPStatus != tc.status {
				t.Fatalf("code=%q status=%d, want %q %d", result.Code, result.HTTPStatus, tc.code, tc.status)
			}
		})
	}
}

func TestIncomingPlaybackSkipsUnusableMediaID(t *testing.T) {
	api := inboundFixture(t, true, func(w http.ResponseWriter) { t.Error("invalid media ID must not write") })
	s, _ := newPersistenceServer(t)
	s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.URL, api.URL, "admin"
	result := s.writePlexPlaybackToSilo(context.Background(),
		adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: api.URL, OwnerToken: "owner-token"}},
		inboundMapping{SiloID: "2", ProfileID: "p2", WriteKey: "k"}, "media.scrobble",
		plexItem{RatingKey: "invalid", Type: "movie"}, false)
	if result.Code != activityCodeSkipped || result.HTTPStatus != http.StatusNoContent || result.Retryable ||
		result.Outcome != "Skipped: Plex did not supply a usable media identifier." {
		t.Fatalf("unexpected result for unusable media ID: %+v", result)
	}
}
