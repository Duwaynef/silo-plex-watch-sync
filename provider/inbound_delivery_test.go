package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInboundReceiptSuppressesAndReleases(t *testing.T) {
	s, _ := newPersistenceServer(t)
	s.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	payload := []byte(`{"event":"media.scrobble"}`)
	if claimed, _, err := s.claimInboundDelivery(t.Context(), payload); err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	if claimed, _, err := s.claimInboundDelivery(t.Context(), payload); err != nil || claimed {
		t.Fatalf("duplicate claim = %v, %v", claimed, err)
	}
	s.releaseInboundPayload(t.Context(), payload)
	if claimed, _, err := s.claimInboundDelivery(t.Context(), payload); err != nil || !claimed {
		t.Fatalf("claim after release = %v, %v", claimed, err)
	}
}

func TestInboundFailureReplayability(t *testing.T) {
	s, _ := newPersistenceServer(t)
	var writes int
	api := inboundFixture(t, true, func(w http.ResponseWriter) {
		writes++
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.URL, api.URL, "admin"
	if err := s.updateAdminSyncState(t.Context(), func(state *adminSyncState) error {
		state.OwnerToken, state.ServerID, state.ServerURL = "owner-token", "machine-1", api.URL+"/unknown"
		state.Inbound = plexInboundSettings{Enabled: true, Secret: "secret", Rows: []inboundMapping{
			{PlexID: "42", SiloID: "2", ProfileID: "p2", WriteKey: "account-key"},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const payload = `{"event":"media.scrobble","Server":{"uuid":"machine-1"},"Account":{"id":42},"Metadata":{"type":"movie","ratingKey":"123"}}`
	if status := sendPlexDelivery(t, s, "secret", payload); status != http.StatusServiceUnavailable {
		t.Fatalf("resolution failure status = %d", status)
	}
	if err := s.updateAdminSyncState(t.Context(), func(state *adminSyncState) error {
		state.ServerURL = api.URL
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if status := sendPlexDelivery(t, s, "secret", payload); status != http.StatusBadGateway {
		t.Fatalf("replay status = %d", status)
	}
	if status := sendPlexDelivery(t, s, "secret", payload); status != http.StatusNoContent || writes != 1 {
		t.Fatalf("uncertain write replay status = %d, writes = %d", status, writes)
	}
}

// TestInboundForwardFailureKeepsDeliveryRetryable proves that a failed
// forward to Silo releases the payload claim. Plex retries the same bytes,
// and that retry must reach Silo instead of being discarded as a duplicate.
func TestInboundForwardFailureKeepsDeliveryRetryable(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.siloAPIOrigin = "https://silo.test"
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.ServerID = "machine-1"
		state.Inbound = plexInboundSettings{
			Enabled: true,
			Secret:  "secretsecretsecret1234",
			Rows: []inboundMapping{{
				PlexID: "2", SiloID: "7", ProfileID: "p1",
				Receiver: "receiverreceiver1234",
			}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	forwards := 0
	base := s.http.Transport
	s.http.Transport = historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/v2/webhook-sync/webhooks/") {
			forwards++
			status := http.StatusNoContent
			if forwards == 1 {
				status = http.StatusBadGateway
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return base.RoundTrip(req)
	})
	payload := `{"event":"media.pause","timestamp":100,"Server":{"uuid":"machine-1"},` +
		`"Player":{"uuid":"player-1","machineIdentifier":"player-1"},` +
		`"Account":{"id":2,"title":"alice"},"Metadata":{"ratingKey":"10","type":"movie",` +
		`"title":"Heat","viewOffset":30000,"duration":600000}}`

	if status := sendPlexDelivery(t, s, "secretsecretsecret1234", payload); status != http.StatusBadGateway {
		t.Fatalf("first delivery status = %d, want 502", status)
	}
	if status := sendPlexDelivery(t, s, "secretsecretsecret1234", payload); status != http.StatusNoContent {
		t.Fatalf("retry status = %d, want 204", status)
	}
	if forwards != 2 {
		t.Fatalf("forward attempts = %d, want 2: a failed forward must release the deduplication claim", forwards)
	}
	// Once the retry succeeds the payload is recorded again and a later
	// duplicate is ignored.
	if status := sendPlexDelivery(t, s, "secretsecretsecret1234", payload); status != http.StatusNoContent {
		t.Fatalf("duplicate status = %d, want 204", status)
	}
	if forwards != 2 {
		t.Fatalf("forward attempts = %d, want 2 after a duplicate", forwards)
	}
}

// TestInboundObservedTimeSurvivesRetry proves that a retry of the same
// Plex payload keeps its first-seen time. Silo uses that time as its
// last-write-wins event_at, so a retry must not look newer than progress a
// user recorded while the forward was failing.
func TestInboundObservedTimeSurvivesRetry(t *testing.T) {
	s, _, _ := newLiveServer(t)
	firstSeen := time.Unix(1_800_000_000, 0).UTC()
	now := firstSeen
	s.now = func() time.Time { return now }
	payload := []byte(`{"event":"media.pause","timestamp":0}`)

	claimed, observedAt, err := s.claimInboundDelivery(context.Background(), payload)
	if err != nil || !claimed || !observedAt.Equal(firstSeen) {
		t.Fatalf("first claim = claimed %v at %v, err %v", claimed, observedAt, err)
	}
	s.releaseInboundPayload(context.Background(), payload)
	now = firstSeen.Add(10 * time.Minute)
	claimed, retryAt, err := s.claimInboundDelivery(context.Background(), payload)
	if err != nil || !claimed {
		t.Fatalf("retry claim = claimed %v, err %v", claimed, err)
	}
	if !retryAt.Equal(firstSeen) {
		t.Fatalf("retry observed at = %v, want the first-seen time %v", retryAt, firstSeen)
	}
}

// TestInboundProgressUsesOriginalObservationTime checks the wire value Silo
// receives: updated_at must be the Plex event time, not the retry time.
func TestInboundProgressUsesOriginalObservationTime(t *testing.T) {
	var progress map[string]any
	api := inboundFixtureRequest(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/sync/progress" {
			if err := json.NewDecoder(r.Body).Decode(&progress); err != nil {
				t.Errorf("decode progress body: %v", err)
			}
			writeJSON(w, `{"items":[{"status":"success","media_item_id":"movie-tmdb-321"}],"summary":{"total":1,"succeeded":1,"failed":0}}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	s, _ := newPersistenceServer(t)
	s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.URL, api.URL, "admin"
	observedAt := time.Unix(1_700_000_000, 0).UTC()
	result := s.writePlexPlaybackToSilo(context.Background(),
		adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: api.URL, OwnerToken: "owner-token"}},
		inboundMapping{SiloID: "2", ProfileID: "p2", WriteKey: "k"}, "media.pause",
		plexItem{RatingKey: "123", Type: "movie", ViewOffset: 1000, Duration: 5000}, false, observedAt)
	if result.Code != activityCodeProgressWritten {
		t.Fatalf("result = %+v", result)
	}
	items, ok := progress["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("progress body = %+v", progress)
	}
	first, ok := items[0].(map[string]any)
	if !ok || first["updated_at"] != observedAt.Format(time.RFC3339Nano) {
		t.Fatalf("updated_at = %v, want %v", first["updated_at"], observedAt.Format(time.RFC3339Nano))
	}
}

// TestInboundRetryRequiresProofOfLoss covers Silo's
// non-retryable write classification: a lost scrobble response must not be
// replayed blindly, but a destination read can prove whether it applied.
func TestInboundRetryRequiresProofOfLoss(t *testing.T) {
	for _, tc := range []struct {
		name          string
		event         string
		playedAfter   bool
		catalogFailed bool
		wantCode      string
		wantStatus    int
		wantRetryable bool
	}{
		{"scrobble applied despite lost response", "media.scrobble", true, false, activityCodeWatchedWritten, http.StatusNoContent, false},
		{"scrobble lost and still unwatched", "media.scrobble", false, false, activityCodeFailed, http.StatusBadGateway, true},
		{"scrobble read-back unavailable", "media.scrobble", false, true, activityCodeFailed, http.StatusBadGateway, false},
		{"progress lost can be retried safely", "media.pause", false, false, activityCodeFailed, http.StatusBadGateway, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := inboundFixtureRequest(t, true, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			s, _ := newPersistenceServer(t)
			s.plexTVBase, s.siloAPIOrigin, s.siloAPIKey = api.URL, "https://silo.test", "admin"
			base := s.http.Transport
			catalogCalls := 0
			s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/v2/admin/sessions":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"items":[]}`)), Header: make(http.Header)}, nil
				case "/api/v2/admin/catalog/items":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"items":[{"type":"movie","content_id":"movie-tmdb-321"}]}`)), Header: make(http.Header)}, nil
				case "/api/v2/watched/movie-tmdb-321", "/api/v2/sync/progress":
					return nil, errors.New("simulated lost response")
				case "/api/v2/catalog/items/movie-tmdb-321":
					catalogCalls++
					if catalogCalls == 1 {
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"user_state":{"played":false}}`)), Header: make(http.Header)}, nil
					}
					if tc.catalogFailed {
						return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
					}
					body := fmt.Sprintf(`{"user_state":{"played":%t}}`, tc.playedAfter)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				default:
					return base.RoundTrip(r)
				}
			})
			result := s.writePlexPlaybackToSilo(context.Background(),
				adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: api.URL, OwnerToken: "owner-token"}},
				inboundMapping{SiloID: "2", ProfileID: "p2", WriteKey: "k"}, tc.event,
				plexItem{RatingKey: "123", Type: "movie", ViewOffset: 1000, Duration: 5000}, false)
			if result.Code != tc.wantCode || result.HTTPStatus != tc.wantStatus || result.Retryable != tc.wantRetryable {
				t.Fatalf("result = %+v, want code=%s status=%d retryable=%v", result, tc.wantCode, tc.wantStatus, tc.wantRetryable)
			}
		})
	}
}

// TestInboundMappingChangeDuringDeliveryIsRechecked covers a mapping removed
// by another API server after the delivery was parsed. The stale snapshot must
// not write to the old destination.
func TestInboundMappingChangeDuringDeliveryIsRechecked(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.siloAPIOrigin = "https://silo.test"
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.ServerID = "machine-1"
		state.Inbound = plexInboundSettings{
			Enabled: true,
			Secret:  "secretsecretsecret1234",
			Rows: []inboundMapping{{
				PlexID: "2", SiloID: "7", ProfileID: "p1",
				Receiver: "receiverreceiver1234",
			}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stale := readState(t, s)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound.Rows = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	forwarded := 0
	base := s.http.Transport
	s.http.Transport = historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/v2/webhook-sync/webhooks/") {
			forwarded++
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return base.RoundTrip(req)
	})
	payload := `{"event":"media.pause","timestamp":100,"Server":{"uuid":"machine-1"},` +
		`"Player":{"uuid":"player-1","machineIdentifier":"player-1"},` +
		`"Account":{"id":2,"title":"alice"},"Metadata":{"ratingKey":"10","type":"movie",` +
		`"title":"Heat","viewOffset":30000,"duration":600000}}`
	response := s.routePlexInbound(context.Background(), stale, []byte(payload))
	if response.GetStatusCode() != http.StatusNoContent || forwarded != 0 {
		t.Fatalf("status=%d forwarded=%d, want a skipped delivery", response.GetStatusCode(), forwarded)
	}
	found := false
	for _, activity := range readState(t, s).Activity {
		if strings.Contains(activity.Outcome, "mapping changed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("mapping change was not recorded in activity: %+v", readState(t, s).Activity)
	}
}

func TestInboundWriteProceedsWhenDestinationCannotBeRead(t *testing.T) {
	writes := 0
	var origin string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"plex-token","connections":[{"uri":%q}]}]`, origin))
		case "/library/metadata/123":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"type":"movie","ratingKey":"123","Guid":[{"id":"tmdb://321"}]}]}}`)
		case "/api/v2/admin/catalog/items":
			writeJSON(w, `{"items":[{"type":"movie","content_id":"movie-tmdb-321"}]}`)
		case "/api/v2/admin/sessions":
			writeJSON(w, `{"items":[]}`)
		case "/api/v2/catalog/items/movie-tmdb-321":
			http.Error(w, "key lacks catalog scope", http.StatusForbidden)
		case "/api/v2/watched/movie-tmdb-321":
			writes++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	origin = api.URL
	s, _ := newPersistenceServer(t)
	s.http = api.Client()
	s.plexTVBase = origin
	s.siloAPIOrigin, s.siloAPIKey = origin, "admin"
	result := s.writePlexPlaybackToSilo(context.Background(),
		adminSyncState{syncConfiguration: syncConfiguration{ServerID: "machine-1", ServerURL: origin, OwnerToken: "owner-token"}},
		inboundMapping{SiloID: "2", ProfileID: "profile-two", WriteKey: "account-two"},
		"media.scrobble", plexItem{RatingKey: "123", Type: "movie"}, false)
	if result.Code != activityCodeWatchedWritten || result.HTTPStatus != http.StatusNoContent || writes != 1 {
		t.Fatalf("result = %+v, writes = %d", result, writes)
	}
}
