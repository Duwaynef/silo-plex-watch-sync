package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestLiveSessionEventsReachPlexTimelineOnce(t *testing.T) {
	var mu sync.Mutex
	var timelineStates []string
	libraryScans := 0
	var plexURL string
	siloSessionReads := 0
	silo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/admin/catalog/items":
			writeJSON(w, `{"items":[{"content_id":"media-1","type":"movie","imdb_id":"tt0113277"}]}`)
		case "/api/v2/admin/sessions":
			if r.URL.Query().Get("user_id") != "7" {
				t.Errorf("Silo session request user_id = %q, want 7", r.URL.Query().Get("user_id"))
			}
			mu.Lock()
			siloSessionReads++
			mu.Unlock()
			writeJSON(w, `{"items":[{"session_id":"s1","user_id":"7","profile_id":"p1","media_item_id":"media-1","position_seconds":300,"is_paused":true}],"page":{"has_more":false}}`)
		default:
			t.Errorf("unexpected Silo API request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer silo.Close()
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			libraryScans++
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","duration":7200000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/status/sessions":
			writeJSON(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/:/timeline":
			timelineStates = append(timelineStates, r.URL.Query().Get("state")+"@"+r.URL.Query().Get("time"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL

	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	siloConfig, _ := structpb.NewStruct(map[string]any{"api_key": "silo-admin-key", "api_origin": silo.URL})
	if _, err := s.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "silo_admin", Value: siloConfig}}}); err != nil {
		t.Fatalf("configure Silo admin API: %v", err)
	}
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL,
		Mappings: []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}}}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1

	send := func(name string, seq int, position float64) error {
		payload, _ := structpb.NewStruct(map[string]any{
			"session_id": "s1", "seq": float64(seq), "at": "2026-11-26T20:00:00Z", "state": "playing",
			"session": map[string]any{"session_id": "s1", "user_id": "7", "username": "alice", "profile_id": "p1", "profile_name": "Alice",
				"content_id": "media-1", "media_title": "Heat", "media_type": "movie", "position_seconds": position},
		})
		_, err := s.HandleEvent(context.Background(), &pluginv1.HandleEventRequest{EventName: name, EventId: fmt.Sprintf("e%d", seq), Payload: payload})
		return err
	}
	if err := send("session.started", 1, 12); err != nil {
		t.Fatalf("session.started failed: %v", err)
	}
	if err := send("session.paused", 2, 0); err != nil {
		t.Fatalf("session.paused failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(timelineStates) != "[stopped@12000 stopped@300000]" {
		t.Fatalf("Plex timeline calls = %v, want a stopped position update per event", timelineStates)
	}
	if siloSessionReads != 1 {
		t.Fatalf("Silo live-session reads = %d, want one fallback lookup for the zero-position pause", siloSessionReads)
	}
	if libraryScans > 2 {
		t.Fatalf("library was fully scanned %d times for 2 events; each event should cost at most one scan", libraryScans)
	}
}

func TestLiveEventsUseTimelineOnlyAndNeverReportFakeProgress(t *testing.T) {
	s, _, calls := newLiveServer(t)
	if err := sendLive(t, s, "session.started", 1, 12); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := sendLive(t, s, "session.paused", 2, 300); err != nil {
		t.Fatalf("pause: %v", err)
	}
	want := []string{"timeline:stopped", "timeline:stopped"}
	if fmt.Sprint(*calls) != fmt.Sprint(want) {
		t.Fatalf("Plex calls = %v, want %v", *calls, want)
	}
}

func TestLiveFailureIsRecordedInActivityInsteadOfVanishing(t *testing.T) {
	s, _, _ := newLiveServer(t)
	state, _ := s.readAdminSyncState(context.Background())
	state.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "shared", PlexAccountID: "4242"}}
	if err := s.updateAdminSyncState(context.Background(), func(current *adminSyncState) error {
		current.Mappings = state.Mappings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sendLive(t, s, "session.started", 1, 12); err == nil {
		t.Fatal("an unverifiable mapped account must return an error so Silo retries")
	}
	stored, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range stored.Activity {
		if strings.HasPrefix(entry.Outcome, "Failed:") && entry.Media == "Heat" {
			found = true
		}
	}
	if !found {
		t.Fatalf("activity should explain the failed live event: %+v", stored.Activity)
	}
}

func TestEveryLiveEventLeavesAVisibleTrace(t *testing.T) {
	s, _, _ := newLiveServer(t)
	if err := s.updateAdminSyncState(context.Background(), func(st *adminSyncState) error {
		st.Mappings = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sendLive(t, s, "session.started", 1, 12); err != nil {
		t.Fatalf("an unmapped event must be ignored without error: %v", err)
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.EventsSkipped != 1 || state.EventsReceived != 1 || state.LastEventAt == nil {
		t.Fatalf("counters = received %d skipped %d last %v", state.EventsReceived, state.EventsSkipped, state.LastEventAt)
	}
	if !strings.Contains(state.LastSkipReason, "no Plex account is mapped") {
		t.Fatalf("skip reason = %q", state.LastSkipReason)
	}
	response := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/config", nil)
	var config adminSyncConfigResponse
	if err := json.Unmarshal(response.GetBody(), &config); err != nil {
		t.Fatal(err)
	}
	if config.EventsSkipped != 1 || !strings.Contains(config.LastSkipReason, "no Plex account is mapped") {
		t.Fatalf("config surface = %+v", config)
	}
}

func TestAppliedLiveEventIsCountedAndShown(t *testing.T) {
	s, _, _ := newLiveServer(t)
	if err := s.updateAdminSyncState(context.Background(), func(st *adminSyncState) error {
		st.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sendLive(t, s, "session.started", 1, 12); err != nil {
		t.Fatal(err)
	}
	state, _ := s.readAdminSyncState(context.Background())
	if state.EventsReceived != 1 || state.EventsApplied != 1 || state.EventsSkipped != 0 {
		t.Fatalf("counters = %+v", state)
	}
}

func TestLiveEventResolvesMediaThroughAdminCatalog(t *testing.T) {
	var timelines []string
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","duration":7200000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/status/sessions":
			writeJSON(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/:/timeline":
			timelines = append(timelines, r.URL.Query().Get("state"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL

	silo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/admin/catalog/items" || r.Header.Get("Authorization") != "Bearer admin-key" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("content_ids") != "media-1" {
			writeJSON(w, `{"items":[]}`)
			return
		}
		writeJSON(w, `{"items":[{"content_id":"media-1","type":"movie","title":"Heat","imdb_id":"tt0113277"}]}`)
	}))
	defer silo.Close()

	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	client, state := newTestHostClient(t) // no ListLibraryMedia: gRPC answers Unimplemented
	s.hostClient = client
	s.globalMu.Lock()
	s.siloAPIKey, s.siloAPIOrigin = "admin-key", silo.URL
	s.globalMu.Unlock()
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL,
		Mappings: []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}}}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1

	if err := sendLive(t, s, "session.paused", 1, 12); err != nil {
		t.Fatalf("live event with catalog fallback: %v", err)
	}
	if fmt.Sprint(timelines) != "[stopped]" {
		t.Fatalf("timelines = %v", timelines)
	}
	stored, _ := s.readAdminSyncState(context.Background())
	if stored.EventsApplied != 1 || stored.EventsSkipped != 0 {
		t.Fatalf("counters = received %d applied %d skipped %d reason %q", stored.EventsReceived, stored.EventsApplied, stored.EventsSkipped, stored.LastSkipReason)
	}
}

func TestResumeSkippedWhilePlexIsPlaying(t *testing.T) {
	s, state, calls := newLiveServerWithSessions(t, []string{"10"})
	if err := sendLive(t, s, "session.paused", 1, 300); err != nil {
		t.Fatalf("pause with an active Plex session must not fail: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("Plex calls = %v, want none while the item is playing in Plex", *calls)
	}
	stored, _ := s.readAdminSyncState(context.Background())
	_ = state
	if len(stored.Activity) == 0 || !strings.Contains(stored.Activity[len(stored.Activity)-1].Outcome, "being played in Plex") {
		t.Fatalf("activity should explain the skip: %+v", stored.Activity)
	}
}

func TestStopUsesLastKnownPosition(t *testing.T) {
	s, _, calls := newLiveServer(t)
	if err := sendLive(t, s, "session.paused", 1, 120); err != nil {
		t.Fatal(err)
	}
	if err := sendStop(t, s, 2, false, 0); err != nil {
		t.Fatalf("stop without session: %v", err)
	}
	want := []string{"timeline:stopped", "timeline:stopped"}
	if fmt.Sprint(*calls) != fmt.Sprint(want) {
		t.Fatalf("Plex calls = %v, want a resume write at pause and at stop", *calls)
	}
}

func TestStopWithNoKnownPositionSaysSo(t *testing.T) {
	s, _, calls := newLiveServer(t)
	if err := sendStop(t, s, 1, false, 0); err != nil {
		t.Fatalf("stop without any position must not fail: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("Plex calls = %v, want none", *calls)
	}
	stored, _ := s.readAdminSyncState(context.Background())
	var timeline, history bool
	for _, activity := range stored.Activity {
		if activity.Stage == "Timeline progress" && strings.Contains(activity.Cause, "Silo did not provide a valid final playback position") {
			timeline = true
		}
		if activity.Stage == "Watched history" && activity.Result == "Not attempted" && strings.Contains(activity.Cause, "no Plex history write was attempted") {
			history = true
		}
	}
	if !timeline || !history {
		t.Fatalf("missing explicit stop diagnostics: %+v", stored.Activity)
	}
}

func TestLiveZeroPositionWritesNothing(t *testing.T) {
	s, _, calls := newLiveServer(t)
	if err := sendLive(t, s, "session.started", 1, 0); err != nil {
		t.Fatalf("zero position: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("Plex calls = %v; a zero position must not clear the resume point", *calls)
	}
	stored, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Activity) == 0 || !strings.Contains(stored.Activity[len(stored.Activity)-1].Outcome, "position is zero") {
		t.Fatalf("activity should explain the zero-position skip: %+v", stored.Activity)
	}
}

func TestOwnTimelineSessionDoesNotBlockLaterWrites(t *testing.T) {
	s, _, calls := newLiveServerWithSessions(t, nil)
	state, _ := s.readAdminSyncState(context.Background())
	state.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}}
	if err := s.updateAdminSyncState(context.Background(), func(current *adminSyncState) error {
		current.Mappings = state.Mappings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a session list where the only entry is this plugin's own client.
	s.testSessionsJSON = `{"MediaContainer":{"Metadata":[{"ratingKey":"10","Player":{"machineIdentifier":"` + plexClientIdentifier + `","state":"playing"}}]}}`
	if err := sendLive(t, s, "session.paused", 1, 120); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if len(*calls) == 0 {
		t.Fatal("our own Timeline session must not block the resume write")
	}
}
