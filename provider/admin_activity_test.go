package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
)

func newStoppedActivityServer(t *testing.T, scrobbleStatuses []int, metadataStatus int, metadataViewCount int, metadataLastViewedAt int64) (*Server, *httptest.Server, *int, *int) {
	t.Helper()
	var scrobbleCalls, timelineCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","duration":90000,"viewCount":0,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/status/sessions":
			writeJSON(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/:/timeline":
			timelineCalls++
			if r.Method != http.MethodPost || r.URL.Query().Get("state") != "stopped" {
				http.Error(w, "unexpected timeline request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/:/scrobble":
			scrobbleCalls++
			index := scrobbleCalls - 1
			if index < len(scrobbleStatuses) && scrobbleStatuses[index] != http.StatusOK {
				http.Error(w, "plex failure", scrobbleStatuses[index])
				return
			}
			if r.Method != http.MethodPut || r.URL.Query().Get("viewedAt") == "" {
				http.Error(w, "expected dated scrobble", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/library/metadata/10":
			if metadataStatus != http.StatusOK {
				http.Error(w, "metadata failure", metadataStatus)
				return
			}
			writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d}]}}`, metadataViewCount, metadataLastViewedAt))
		default:
			http.NotFound(w, r)
		}
	}))
	s := NewServer(server.Client())
	s.serverURL = server.URL
	client, _ := newTestHostClient(t)
	s.hostClient = client
	s.sleep = func(context.Context, time.Duration) error { return nil }
	// Advance simulated time so the bounded metadata polling loop completes
	// immediately in tests that intentionally do not confirm the write.
	clock := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time {
		value := clock
		clock = clock.Add(3 * time.Second)
		return value
	}
	return s, server, &scrobbleCalls, &timelineCalls
}

func stoppedHistoryEvent(completed bool) events.SessionEvent {
	endedAt := time.Unix(1_800_000_010, 0).UTC()
	return events.SessionEvent{
		SessionID: "session-1",
		At:        endedAt,
		Session: &events.PlaybackSession{
			SessionID: "session-1", PositionSeconds: 30,
		},
		History: &events.PlaybackHistoryEntry{
			SessionID: "session-1", UserID: "user-7", Username: "alice", ProfileID: "profile-1", ProfileName: "Living room",
			MediaItemID: "media-1", MediaTitle: "Heat", Completed: completed, EndedAt: endedAt,
		},
	}
}

func movieIdentity() mediaIdentity {
	return mediaIdentity{MediaType: "movie", Provider: "imdb", ExternalID: "tt0113277"}
}

func runStoppedActivity(t *testing.T, s *Server, event events.SessionEvent, identity mediaIdentity) ([]activityEntry, error) {
	t.Helper()
	profile := siloProfile{UserID: "user-7", Username: "alice", ProfileID: "profile-1", ProfileName: "Living room"}
	target := plexAccount{url: s.serverURL, pmsToken: "test-only-token", uuid: "plex-user", username: "plex-viewer", sharedUserID: 42}
	var activity []activityEntry
	key := "user-7|profile-1|session-1|history"
	_, err := s.applyAdminStoppedEvent(context.Background(), target, event, identity, func(stage string, diagnostic playbackStageDiagnostic) error {
		if stage == "timeline" {
			key = "user-7|profile-1|session-1|timeline"
		} else {
			key = "user-7|profile-1|session-1|history"
		}
		if recordErr := s.recordPlaybackStage(context.Background(), key, profile, target.username, "Heat", diagnostic); recordErr != nil {
			return recordErr
		}
		state, readErr := s.readAdminSyncState(context.Background())
		if readErr != nil {
			return readErr
		}
		activity = state.Activity
		return nil
	})
	return activity, err
}

func TestStoppedActivitySeparatesTimelineFromHistory(t *testing.T) {
	endedAt := stoppedHistoryEvent(true).History.EndedAt.Unix()
	s, server, scrobbles, timelines := newStoppedActivityServer(t, nil, http.StatusOK, 1, endedAt)
	defer server.Close()

	activity, err := runStoppedActivity(t, s, stoppedHistoryEvent(true), movieIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if *timelines != 0 || *scrobbles != 1 {
		t.Fatalf("Timeline calls=%d, scrobble calls=%d; a completed stop must not write a resume position", *timelines, *scrobbles)
	}
	if len(activity) != 2 {
		t.Fatalf("activity entries=%d; want separate Timeline and history entries: %+v", len(activity), activity)
	}
	byStage := map[string]activityEntry{}
	for _, item := range activity {
		byStage[item.Stage] = item
		if item.User != "alice" || item.Profile != "Living room" || item.PlexAccount != "plex-viewer" || item.Media != "Heat" {
			t.Errorf("missing mapping/media details: %+v", item)
		}
	}
	if got := byStage["Timeline progress"]; got.Code != activityCodeSkipped || got.Result != "Not attempted" || got.EndpointAttempted || got.Endpoint != "/:/timeline" || !strings.Contains(got.Cause, "complete") {
		t.Errorf("Timeline diagnostic = %+v", got)
	}
	if got := byStage["Watched history"]; got.Result != "Confirmed" || !got.EndpointAttempted || got.Endpoint != "/:/scrobble" || got.ViewCount == nil || *got.ViewCount != 1 || got.LastViewedAt == nil || *got.LastViewedAt != endedAt || got.MetadataChecks == 0 {
		t.Errorf("history diagnostic = %+v", got)
	}
}

func TestStoppedActivityRecordsRetryPending(t *testing.T) {
	for _, tc := range []struct {
		name              string
		scrobbleStatuses  []int
		metadataViewCount int
		metadataViewedAt  int64
		wantCause         string
	}{
		{name: "unconfirmed metadata", wantCause: ""},
		{name: "Plex scrobble failure", scrobbleStatuses: []int{http.StatusServiceUnavailable}, wantCause: "plex http 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, server, scrobbles, timelines := newStoppedActivityServer(t, tc.scrobbleStatuses, http.StatusOK, tc.metadataViewCount, tc.metadataViewedAt)
			defer server.Close()

			activity, err := runStoppedActivity(t, s, stoppedHistoryEvent(true), movieIdentity())
			if err == nil {
				t.Fatal("a retry-pending history write must report an error")
			}
			if *timelines != 0 || *scrobbles != 1 {
				t.Fatalf("Timeline calls=%d, scrobble calls=%d; a completed stop must not write a resume position", *timelines, *scrobbles)
			}
			for _, item := range activity {
				if item.Stage != "Watched history" {
					continue
				}
				if item.Result != "Retry pending" || !item.EndpointAttempted {
					t.Fatalf("history diagnostic = %+v", item)
				}
				if tc.wantCause != "" {
					if !strings.Contains(item.Cause, tc.wantCause) {
						t.Fatalf("history cause = %q, want %q", item.Cause, tc.wantCause)
					}
					return
				}
				if item.MetadataChecks == 0 || item.ViewCount == nil || *item.ViewCount != 0 || item.LastViewedAt == nil || *item.LastViewedAt != 0 {
					t.Fatalf("unconfirmed history diagnostic = %+v", item)
				}
				return
			}
			t.Fatalf("history diagnostic missing: %+v", activity)
		})
	}
}

func TestStoppedHistoryRetryUpdatesActivityRows(t *testing.T) {
	endedAt := stoppedHistoryEvent(true).History.EndedAt.Unix()
	s, server, scrobbles, timelines := newStoppedActivityServer(t, []int{http.StatusServiceUnavailable, http.StatusOK}, http.StatusOK, 1, endedAt)
	defer server.Close()
	identity := movieIdentity()

	first, firstErr := runStoppedActivity(t, s, stoppedHistoryEvent(true), identity)
	if firstErr == nil {
		t.Fatal("first Plex failure should leave the event retryable")
	}
	second, secondErr := runStoppedActivity(t, s, stoppedHistoryEvent(true), identity)
	if secondErr != nil {
		t.Fatalf("retry should confirm: %v", secondErr)
	}
	if *scrobbles != 1 || *timelines != 0 {
		t.Fatalf("retry calls: scrobble=%d timeline=%d; a completed stop must not write a resume position", *scrobbles, *timelines)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("retry duplicated activity: first=%d second=%d (%+v)", len(first), len(second), second)
	}
	for _, item := range second {
		if item.Stage == "Watched history" && item.Result != "Confirmed" {
			t.Fatalf("retry did not update history activity to confirmed: %+v", item)
		}
	}
}

func TestIncompleteStopSkipsHistoryWithoutDuplicates(t *testing.T) {
	s, server, scrobbles, timelines := newStoppedActivityServer(t, nil, http.StatusOK, 1, 1_800_000_010)
	defer server.Close()
	identity := movieIdentity()

	first, err := runStoppedActivity(t, s, stoppedHistoryEvent(false), identity)
	if err != nil {
		t.Fatal(err)
	}
	second, err := runStoppedActivity(t, s, stoppedHistoryEvent(false), identity)
	if err != nil {
		t.Fatal(err)
	}
	if *scrobbles != 0 || *timelines != 1 {
		t.Fatalf("scrobble calls=%d timeline calls=%d; want no history call and one timeline call", *scrobbles, *timelines)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("activity rows duplicated across retry: first=%d second=%d (%+v)", len(first), len(second), second)
	}
	for _, item := range second {
		if item.Stage == "Watched history" && (item.Result != "Not attempted" || item.EndpointAttempted || !strings.Contains(item.Cause, "did not consider") || !strings.Contains(item.Cause, "no Plex history write was attempted")) {
			t.Fatalf("incomplete-history diagnostic = %+v", item)
		}
	}
}

func TestActivityDeduplicationSurvivesPersistence(t *testing.T) {
	state := adminSyncState{}
	appendAdminActivity(&state, activityEntry{At: time.Now(), Stage: "Watched history", Outcome: "Retry pending", DeduplicationKey: "mapping:event:history"})
	appendAdminActivity(&state, activityEntry{At: time.Now(), Stage: "Watched history", Outcome: "Other mapping", DeduplicationKey: "other-mapping:event:history"})
	appendAdminActivity(&state, activityEntry{At: time.Now(), Stage: "Watched history", Outcome: "Confirmed", DeduplicationKey: "mapping:event:history"})
	if len(state.Activity) != 2 || state.Activity[1].Outcome != "Confirmed" || state.Activity[0].Outcome != "Other mapping" {
		t.Fatalf("activity upsert failed: %+v", state.Activity)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var restored adminSyncState
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	appendAdminActivity(&restored, activityEntry{At: time.Now(), Stage: "Watched history", Outcome: "Retry pending", DeduplicationKey: "mapping:event:history"})
	if len(restored.Activity) != 2 {
		t.Fatalf("deduplication key did not survive persistence: %+v", restored.Activity)
	}
}

func TestActivityCauseOmitsFullRequestURLs(t *testing.T) {
	cause := safeDiagnosticCause("Plex error at https://plex.example/library/item?X-Plex-Token=secret")
	if strings.Contains(cause, "plex.example") || strings.Contains(cause, "secret") {
		t.Fatalf("unsafe request URL remained in activity cause: %q", cause)
	}
}

func TestStoppedTimelineLostResponseSurvivesRestart(t *testing.T) {
	s, _, _, timelines := newStoppedActivityServer(t, nil, http.StatusOK, 0, 0)
	base := s.http.Transport
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if err == nil && r.URL.Path == "/:/timeline" {
			response.Body.Close()
			return nil, fmt.Errorf("response lost after Plex applied Timeline")
		}
		return response, err
	})
	event := stoppedHistoryEvent(false)
	identity := movieIdentity()
	if _, err := runStoppedActivity(t, s, event, identity); err == nil {
		t.Fatal("expected uncertain first delivery")
	}
	restarted := NewServer(s.http)
	restarted.serverURL, restarted.hostClient = s.serverURL, s.hostClient
	activity, err := runStoppedActivity(t, restarted, event, identity)
	if err != nil || *timelines != 1 {
		t.Fatalf("retry error = %v, Timeline writes = %d", err, *timelines)
	}
	for _, row := range activity {
		if row.Stage == "Timeline progress" && row.Result == "Needs verification" {
			return
		}
	}
	t.Fatalf("missing uncertainty in Activity: %+v", activity)
}

func TestPreviewActivityUsesPreviewCode(t *testing.T) {
	if code := historyActivityCode("ready"); code != activityCodePreview {
		t.Fatalf("ready code = %q, want %q", code, activityCodePreview)
	}
	if code := historyActivityCode("missing_in_plex"); code != activityCodeSkipped {
		t.Fatalf("missing_in_plex code = %q, want %q", code, activityCodeSkipped)
	}
}

func TestLegacyActivityRowsAreClassifiedOnRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  activityEntry
		code string
	}{
		{name: "confirmed watched history", row: activityEntry{Stage: "Watched history", Result: "Confirmed", EndpointAttempted: true}, code: activityCodeWatchedWritten},
		{name: "confirmed timeline progress", row: activityEntry{Stage: "Timeline progress", Result: "Confirmed", EndpointAttempted: true}, code: activityCodeProgressWritten},
		{name: "unmapped profile", row: activityEntry{Outcome: "Skipped: no Plex account is mapped to Silo user 1 / profile 2"}, code: activityCodeUnmappedProfile},
		{name: "refused watched write", row: activityEntry{Stage: "Watched history", Result: "Failed", EndpointAttempted: true}, code: activityCodeWriteRefused},
		{name: "unmatched media", row: activityEntry{Outcome: "Failed: Plex media could not be matched uniquely by external ID"}, code: activityCodeNoMatch},
		{name: "dry-run preview", row: activityEntry{Stage: "Timeline progress", Result: "Not attempted", Cause: "Dry run is enabled."}, code: activityCodePreview},
		{name: "imported history row", row: activityEntry{EventType: "history_import", Status: "imported"}, code: activityCodeWatchedWritten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := tc.row
			classifyLegacyActivity(&row)
			if row.Code != tc.code {
				t.Errorf("%+v classified %q, want %q", tc.row, row.Code, tc.code)
			}
		})
	}
}

func TestLegacyWatchSyncActivityKeepsRequestedDateDistinct(t *testing.T) {
	row := activityEntry{EventType: "Watch sync", Code: activityCodeFailed}
	viewedAt := int64(1_700_000_000)
	row.LastViewedAt = &viewedAt
	classifyLegacyActivity(&row)
	if row.RequestedViewedAt == nil || *row.RequestedViewedAt != viewedAt || row.LastViewedAt != nil {
		t.Fatalf("legacy watch-sync row = %+v; want the requested date moved out of Plex confirmation fields", row)
	}
}

func TestAdminCanClearActivityWithoutLosingSyncState(t *testing.T) {
	s, _ := newPersistenceServer(t)
	if err := s.updateAdminSyncState(t.Context(), func(state *adminSyncState) error {
		state.SettingsRevision = 3
		state.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountID: "1"}}
		state.InboundReceipts = []inboundWebhookReceipt{{Digest: strings.Repeat("a", 64), At: time.Now()}}
		state.Activity = []activityEntry{{EventType: "Plex webhook", Outcome: "Delivered", Code: activityCodeReceived}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/activity/clear", map[string]any{"csrf_token": csrfFor(s)})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("clear activity = %d: %s", response.GetStatusCode(), response.GetBody())
	}
	state := readState(t, s)
	if len(state.Activity) != 0 {
		t.Fatalf("activity was not cleared: %+v", state.Activity)
	}
	if state.SettingsRevision != 3 || len(state.Mappings) != 1 || len(state.InboundReceipts) != 1 {
		t.Fatalf("clearing activity changed sync state: %+v", state)
	}
}

func TestClearActivityRequiresCSRF(t *testing.T) {
	s, _ := newPersistenceServer(t)
	response := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/activity/clear", nil)
	if response.GetStatusCode() != http.StatusForbidden {
		t.Fatalf("clear activity without CSRF = %d, want 403", response.GetStatusCode())
	}
}
