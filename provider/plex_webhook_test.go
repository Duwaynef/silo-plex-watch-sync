package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlexWebhookTimeUnits(t *testing.T) {
	want := time.Unix(1_700_000_000, 0).UTC()
	for _, tc := range []struct {
		name  string
		value int64
		ok    bool
	}{
		{name: "absent", value: 0},
		{name: "seconds", value: 1_700_000_000, ok: true},
		{name: "milliseconds", value: 1_700_000_000_000, ok: true},
		{name: "microseconds", value: 1_700_000_000_000_000, ok: true},
		{name: "nanoseconds", value: 1_700_000_000_000_000_000, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := plexWebhookTime(tc.value)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && !got.Equal(want) {
				t.Fatalf("time = %v, want %v", got, want)
			}
		})
	}
}

func TestPlexWebhookAllowsSameSecondEvents(t *testing.T) {
	var progressWrites, watchedWrites int
	api := inboundFixtureRequest(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/progress":
			progressWrites++
			writeJSON(w, `{"items":[{"status":"success","media_item_id":"movie-tmdb-321"}]}`)
		case "/api/v2/watched/movie-tmdb-321":
			watchedWrites++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Silo write %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	s, _ := newPersistenceServer(t)
	s.http, s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.Client(), api.URL, api.URL, "admin"
	if err := s.updateAdminSyncState(t.Context(), func(state *adminSyncState) error {
		state.ServerID, state.ServerURL, state.OwnerToken = "machine-1", api.URL, "owner-token"
		state.Inbound = plexInboundSettings{Enabled: true, Secret: "secret", Rows: []inboundMapping{{
			PlexID: "42", SiloID: "2", ProfileID: "p2", WriteKey: "account-key",
		}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	base := `"timestamp":1800000000,"Server":{"uuid":"machine-1"},"Player":{"uuid":"player-1","machineIdentifier":"player-1","playSessionId":"session-1"},"Account":{"id":42},"Metadata":{"ratingKey":"123","type":"movie","viewOffset":30000,"duration":600000}`
	for _, event := range []string{"media.pause", "media.scrobble"} {
		payload := `{"event":"` + event + `",` + base + `}`
		if status := sendPlexDelivery(t, s, "secret", payload); status != http.StatusNoContent {
			t.Fatalf("%s delivery returned %d", event, status)
		}
	}
	if progressWrites != 1 || watchedWrites != 1 {
		t.Fatalf("same-second pause/scrobble writes = progress:%d watched:%d; want one each", progressWrites, watchedWrites)
	}
}

// TestPlexSessionUserIDTypes covers the documented
// /status/sessions shape: User.id is a string there, while other Plex
// responses use a number. A strict int64 field made the whole session list
// unreadable and blocked every resume write while someone was watching.
func TestPlexSessionUserIDTypes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		id         string
		wantActive bool
	}{
		{name: "number", id: `1`, wantActive: true},
		{name: "string", id: `"1"`, wantActive: true},
		{name: "other account", id: `"2"`, wantActive: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/status/sessions" {
					http.NotFound(w, r)
					return
				}
				writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"10","User":{"id":%s},"Player":{"machineIdentifier":"device","state":"playing"}}]}}`, tc.id))
			}))
			defer server.Close()
			s := NewServer(server.Client())
			active, err := s.plexItemIsStreaming(context.Background(), plexAccount{url: server.URL, pmsToken: "token", plexAccountID: 1}, "10")
			if err != nil {
				t.Fatalf("session check: %v", err)
			}
			if active != tc.wantActive {
				t.Fatalf("active = %v, want %v", active, tc.wantActive)
			}
		})
	}
}
