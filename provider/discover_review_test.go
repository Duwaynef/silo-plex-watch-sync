package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// A Discover activity that never becomes uniquely identifiable must stop
// retrying after a bounded window, and must never trigger a second Discover
// scrobble (which would create a second Plex.tv Watch History entry).
func TestDiscoverUnidentifiedBecomesTerminal(t *testing.T) {
	var discoverScrobbles, updates int
	now := time.Unix(1_800_000_000, 0).UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata/library/metadata/matches":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"discover-10","type":"movie","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/discover/actions/scrobble":
			discoverScrobbles++
			w.WriteHeader(http.StatusOK)
		case "/community":
			var payload struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if strings.Contains(payload.Query, "updateActivity") {
				updates++
			}
			// plex.tv never exposes the new activity.
			writeJSON(w, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := NewServer(server.Client())
	s.hostClient, _ = newTestHostClient(t)
	clock := now
	s.now = func() time.Time { return clock }
	s.sleep = func(context.Context, time.Duration) error { return nil }
	s.discoverBase = server.URL + "/discover"
	s.communityBase = server.URL + "/community"
	s.metadataBase = server.URL + "/metadata"
	account := plexAccount{url: server.URL, token: "plex-tv-token", uuid: "owner", machineID: "server"}
	item := plexItem{RatingKey: "10", Type: "movie", Title: "Heat", GUID: "imdb://tt0113277"}
	want := now.Add(-365 * 24 * time.Hour)

	err := s.writeDiscover(t.Context(), account, item, want)
	if err == nil || errors.Is(err, errDiscoverManualReview) {
		t.Fatalf("first attempt error = %v; want a retryable pending error", err)
	}
	if fault := faultFor(err); fault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY {
		t.Fatalf("pending fault = %v; want TEMPORARY", fault)
	}

	clock = now.Add(discoverPendingTimeout + time.Minute)
	err = s.writeDiscover(t.Context(), account, item, want)
	if !errors.Is(err, errDiscoverManualReview) {
		t.Fatalf("expired attempt error = %v; want manual review", err)
	}
	if fault := faultFor(watchSyncDiscoverError{cause: err}); fault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT {
		t.Fatalf("manual review fault = %v; want PERMANENT so the SDK stops retrying", fault)
	}

	// A later redelivery stays terminal and performs no Plex.tv write.
	clock = clock.Add(24 * time.Hour)
	if err := s.writeDiscover(t.Context(), account, item, want); !errors.Is(err, errDiscoverManualReview) {
		t.Fatalf("redelivery error = %v; want manual review", err)
	}
	if discoverScrobbles != 1 || updates != 0 {
		t.Fatalf("Discover scrobbles=%d updates=%d; want exactly one scrobble and no date update", discoverScrobbles, updates)
	}
}

// The plugin host clock may drift from plex.tv. The new activity must be
// matched against plex.tv's own clock (Date header of the scrobble response),
// otherwise a skew above the match window leaves a valid write unidentified.
func TestDiscoverMatchUsesPlexTVClockDespiteHostSkew(t *testing.T) {
	remote := time.Unix(1_800_000_000, 0).UTC()
	host := remote.Add(-10 * time.Minute) // host clock is 10 minutes late
	var discoverScrobbles, updates, historyReads int
	seenDate := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata/library/metadata/matches":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"discover-10","type":"movie","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/discover/actions/scrobble":
			discoverScrobbles++
			seenDate = remote.Format(http.TimeFormat)
			w.Header().Set("Date", seenDate)
			w.WriteHeader(http.StatusOK)
		case "/community":
			var payload struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if strings.Contains(payload.Query, "updateActivity") {
				updates++
				writeJSON(w, `{"data":{"updateActivity":{"id":"activity-1"}}}`)
				return
			}
			historyReads++
			if historyReads == 1 {
				writeJSON(w, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
				return
			}
			writeJSON(w, `{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":"`+remote.Add(20*time.Second).Format(time.RFC3339Nano)+`","metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := NewServer(server.Client())
	s.hostClient, _ = newTestHostClient(t)
	s.now = func() time.Time { return host }
	s.sleep = func(context.Context, time.Duration) error { return nil }
	s.discoverBase = server.URL + "/discover"
	s.communityBase = server.URL + "/community"
	s.metadataBase = server.URL + "/metadata"
	account := plexAccount{url: server.URL, token: "plex-tv-token", uuid: "owner", machineID: "server"}
	item := plexItem{RatingKey: "10", Type: "movie", Title: "Heat", GUID: "imdb://tt0113277"}

	if err := s.writeDiscover(t.Context(), account, item, host.Add(-365*24*time.Hour)); err != nil {
		state, stateErr := s.readDiscoverJournal(context.Background(), discoverStateKey(account))
		t.Fatalf("writeDiscover error = %v; skewed host must not hide activity (seen response Date %q, saved op %+v, state error %v)", err, seenDate, state.Pending, stateErr)
	}
	if discoverScrobbles != 1 || updates != 1 {
		t.Fatalf("Discover scrobbles=%d updates=%d; want exactly one of each", discoverScrobbles, updates)
	}
}
