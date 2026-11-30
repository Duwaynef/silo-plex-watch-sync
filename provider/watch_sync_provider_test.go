package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestLiveDatedScrobbleCreatesPlexTVWatchHistory(t *testing.T) {
	var discoverScrobbles int
	var communityHistoryReads int
	var updated bool
	now := time.Unix(1_800_000_000, 0).UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/:/scrobble":
			w.WriteHeader(http.StatusOK)
		case "/library/metadata/10":
			writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","viewCount":1,"lastViewedAt":%d}]}}`, now.Unix()))
		case "/metadata/library/metadata/matches":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"discover-10","type":"movie","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}] }]}}`)
		case "/discover/actions/scrobble":
			discoverScrobbles++
			// plex.tv's clock matches the fixture clock.
			w.Header().Set("Date", now.Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		case "/community":
			var payload struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if strings.Contains(payload.Query, "updateActivity") {
				updated = true
				writeJSON(w, `{"data":{"updateActivity":{"id":"activity-1"}}}`)
				return
			}
			communityHistoryReads++
			body := `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
			if discoverScrobbles > 0 {
				body = fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, now.Format(time.RFC3339Nano))
			}
			writeJSON(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := NewServer(server.Client())
	s.hostClient, _ = newTestHostClient(t)
	s.now = func() time.Time { return now }
	s.sleep = func(context.Context, time.Duration) error { return nil }
	s.plexTVBase = server.URL
	s.discoverBase = server.URL + "/discover"
	s.communityBase = server.URL + "/community"
	s.metadataBase = server.URL + "/metadata"
	account := plexAccount{url: server.URL, pmsToken: "pms-token", token: "plex-tv-token", uuid: "owner", machineID: "server"}
	item := &plexItem{RatingKey: "10", Type: "movie", Title: "Heat", GUID: "imdb://tt0113277"}
	if err := s.submitAndVerifyDatedScrobble(context.Background(), account, item, now, true, nil); err != nil {
		t.Fatal(err)
	}
	if discoverScrobbles != 1 || communityHistoryReads != 2 || !updated {
		t.Fatalf("Discover scrobbles=%d history reads=%d updated=%t; expected confirmed Plex.tv Watch History entry", discoverScrobbles, communityHistoryReads, updated)
	}
}

func TestWatchSyncResendsAfterAcceptedNoOp(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	const raw = "plexws_accepted_noop"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	watched := false
	discoverScrobbles := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			if scrobbles >= 2 {
				watched = true
			}
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/library/metadata/10":
			viewCount, lastViewedAt := 0, 0
			if watched {
				viewCount, lastViewedAt = 1, 1700000000
			}
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
			return plexFixtureResponse(http.StatusOK, body), nil
		case r.URL.Path == "/metadata/library/metadata/matches":
			return plexFixtureResponse(http.StatusOK, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"discover-10","type":"movie","title":"Heat","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`), nil
		case r.URL.Path == "/discover/actions/scrobble":
			discoverScrobbles++
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				return plexFixtureResponse(http.StatusOK, `{"data":{"updateActivity":{"id":"activity-1"}}}`), nil
			}
			if discoverScrobbles == 0 {
				return plexFixtureResponse(http.StatusOK, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`), nil
			}
			body := fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, time.Now().UTC().Format(time.RFC3339Nano))
			return plexFixtureResponse(http.StatusOK, body), nil
		default:
			return base.RoundTrip(r)
		}
	})

	event := watchSyncTestEvent("accepted-noop", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	first := callWatchSyncApplyEvents(t, s, raw, event)
	if len(first.GetResults()) != 1 || first.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("first result = %+v, want RETRY while Plex reports the item unwatched", first.GetResults())
	}
	if scrobbles != 1 {
		t.Fatalf("scrobbles after first attempt = %d, want 1", scrobbles)
	}

	second := callWatchSyncApplyEvents(t, s, raw, event)
	if len(second.GetResults()) != 1 || second.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("second result = %+v, want APPLIED after re-sending the no-op scrobble", second.GetResults())
	}
	if scrobbles != 2 || discoverScrobbles != 1 {
		t.Fatalf("scrobbles = %d, Discover scrobbles = %d; want one re-send and one dated history write", scrobbles, discoverScrobbles)
	}
	found := false
	for _, entry := range readState(t, s).Activity {
		if entry.EventType != "Watch sync" || entry.Code != activityCodeWatchedWritten {
			continue
		}
		found = true
		if entry.RequestedViewedAt == nil || *entry.RequestedViewedAt != 1700000000 || entry.LastViewedAt != nil {
			t.Fatalf("watch-sync activity = %+v; want the requested date, not a Plex confirmation", entry)
		}
	}
	if !found {
		t.Fatal("watch-sync activity row missing")
	}
}

func TestWatchSyncPollsForDelayedMetadata(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	const raw = "plexws_delayed_metadata"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	metadataReads := 0
	watched := false
	discoverScrobbles := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			watched = true
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/library/metadata/10":
			metadataReads++
			confirmed := watched && metadataReads >= 3
			viewCount, lastViewedAt := 0, 0
			if confirmed {
				viewCount, lastViewedAt = 1, 1700000000
			}
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
			return plexFixtureResponse(http.StatusOK, body), nil
		case r.URL.Path == "/metadata/library/metadata/matches":
			return plexFixtureResponse(http.StatusOK, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"discover-10","type":"movie","title":"Heat","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`), nil
		case r.URL.Path == "/discover/actions/scrobble":
			discoverScrobbles++
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				return plexFixtureResponse(http.StatusOK, `{"data":{"updateActivity":{"id":"activity-1"}}}`), nil
			}
			if discoverScrobbles == 0 {
				return plexFixtureResponse(http.StatusOK, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`), nil
			}
			body := fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, time.Now().UTC().Format(time.RFC3339Nano))
			return plexFixtureResponse(http.StatusOK, body), nil
		default:
			return base.RoundTrip(r)
		}
	})

	event := watchSyncTestEvent("delayed-metadata", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("result = %+v, want APPLIED after metadata catches up", response.GetResults())
	}
	if scrobbles != 1 || metadataReads < 3 {
		t.Fatalf("scrobbles = %d, metadata reads = %d; want one scrobble and a polling confirmation", scrobbles, metadataReads)
	}
}

func TestWatchSyncFallsBackToUndatedScrobbleForRecentPlay(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	const raw = "plexws_undated_fallback"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	watched := false
	undated := false
	discoverScrobbles := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			if r.URL.Query().Get("viewedAt") == "" {
				undated = true
				watched = true
			}
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/library/metadata/10":
			viewCount, lastViewedAt := 0, 0
			if watched {
				viewCount, lastViewedAt = 1, int(time.Now().Unix())
			}
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
			return plexFixtureResponse(http.StatusOK, body), nil
		case r.URL.Path == "/metadata/library/metadata/matches":
			return plexFixtureResponse(http.StatusOK, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"discover-10","type":"movie","title":"Heat","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`), nil
		case r.URL.Path == "/discover/actions/scrobble":
			discoverScrobbles++
			return plexFixtureResponse(http.StatusOK, ""), nil
		case r.URL.Path == "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				return plexFixtureResponse(http.StatusOK, `{"data":{"updateActivity":{"id":"activity-1"}}}`), nil
			}
			if discoverScrobbles == 0 {
				return plexFixtureResponse(http.StatusOK, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`), nil
			}
			body := fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, time.Now().UTC().Format(time.RFC3339Nano))
			return plexFixtureResponse(http.StatusOK, body), nil
		default:
			return base.RoundTrip(r)
		}
	})

	playedAt := time.Now().UTC().Truncate(time.Second)
	event := watchSyncTestEvent("undated-fallback", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, playedAt)
	first := callWatchSyncApplyEvents(t, s, raw, event)
	if len(first.GetResults()) != 1 || first.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("first result = %+v, want RETRY for the ignored dated scrobble", first.GetResults())
	}
	second := callWatchSyncApplyEvents(t, s, raw, event)
	if len(second.GetResults()) != 1 || second.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("second result = %+v, want APPLIED after the undated fallback", second.GetResults())
	}
	if !undated || scrobbles != 2 || discoverScrobbles != 1 {
		t.Fatalf("undated = %t, scrobbles = %d, Discover scrobbles = %d; want an undated retry and one dated history write", undated, scrobbles, discoverScrobbles)
	}
}

func TestWatchSyncApplyWatched(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_watched"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/:/scrobble":
			scrobbles++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case "/library/metadata/10":
			body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":1700000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})

	event := watchSyncTestEvent("watched-1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("result = %+v", response.GetResults())
	}
	if scrobbles != 1 {
		t.Fatalf("scrobbles = %d, want 1", scrobbles)
	}
	state := readState(t, s)
	found := false
	for _, entry := range state.Activity {
		if entry.EventType == "Watch sync" && entry.Code == activityCodeWatchedWritten {
			found = true
		}
	}
	if !found {
		t.Fatalf("watch-sync activity = %+v", state.Activity)
	}
}

func TestWatchSyncOwnerCreatesPlexTVHistory(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	const raw = "plexws_owner_history"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	discoverScrobbles := 0
	discoverHistoryReads := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/:/scrobble":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case r.URL.Path == "/library/metadata/10":
			body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":1700000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case r.URL.Path == "/metadata/library/metadata/matches":
			body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"discover-10","type":"movie","title":"Heat","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case r.URL.Path == "/discover/actions/scrobble":
			discoverScrobbles++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case r.URL.Path == "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				body := `{"data":{"updateActivity":{"id":"activity-1"}}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			discoverHistoryReads++
			body := `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
			if discoverScrobbles > 0 {
				body = fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`,
					time.Now().UTC().Format(time.RFC3339Nano))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})

	event := watchSyncTestEvent("owner-history", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("result = %+v", response.GetResults())
	}
	if discoverScrobbles != 1 || discoverHistoryReads < 2 {
		t.Fatalf("Discover scrobbles = %d history reads = %d", discoverScrobbles, discoverHistoryReads)
	}
}

func TestWatchSyncPlexTVHistoryRetry(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_owner_discover_retry"
	seedWatchSyncKey(t, s, raw)
	now := time.Now().UTC().Truncate(time.Second)
	operationStartedAt := now
	s.now = func() time.Time { return now }
	s.sleep = func(context.Context, time.Duration) error { return nil }
	base := s.http.Transport
	watched := false
	scrobbles, discoverActions := 0, 0
	discoverAccepted := false
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		status := http.StatusOK
		switch {
		case r.URL.Path == "/library/sections/1/all":
			viewCount, lastViewedAt := 0, 0
			if watched {
				viewCount, lastViewedAt = 1, int(now.Unix())
			}
			body = fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
		case r.URL.Path == "/library/metadata/10":
			viewCount, lastViewedAt := 0, 0
			if watched {
				viewCount, lastViewedAt = 1, int(now.Unix())
			}
			body = fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277"}]}}`, viewCount, lastViewedAt)
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			watched = true
		case r.URL.Path == "/metadata/library/metadata/matches":
			body = `{"MediaContainer":{"Metadata":[{"ratingKey":"discover-10","type":"movie","guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
		case r.URL.Path == "/discover/actions/scrobble":
			discoverActions++
			if discoverActions == 1 {
				status = http.StatusServiceUnavailable
			} else {
				discoverAccepted = true
			}
		case r.URL.Path == "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				body = `{"data":{"updateActivity":{"id":"activity-1"}}}`
			} else if discoverAccepted {
				body = fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, operationStartedAt.Format(time.RFC3339Nano))
			} else {
				body = `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
			}
		default:
			return base.RoundTrip(r)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	event := watchSyncTestEvent("owner-discover-retry", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	first := callWatchSyncApplyEvents(t, s, raw, event)
	if len(first.GetResults()) != 1 || first.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("first result = %+v; failed Discover write must remain retryable", first.GetResults())
	}
	now = now.Add(30 * time.Second)
	second := callWatchSyncApplyEvents(t, s, raw, event)
	if len(second.GetResults()) != 1 || second.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("retry result = %+v; Discover retry should complete the event", second.GetResults())
	}
	if scrobbles != 1 || discoverActions != 2 {
		t.Fatalf("Plex scrobbles=%d Discover actions=%d; want one PMS write and two Discover attempts", scrobbles, discoverActions)
	}
}

func TestWatchSyncSharedAccountSkipsPlexTVHistory(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "shared", PlexAccountID: "4242"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const raw = "plexws_shared_history"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	discoverCalls := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/servers/"):
			body := `<SharedServers><SharedServer id="4242" username="alice" accessToken="shared-token"/></SharedServers>`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/xml"}}}, nil
		case r.URL.Path == "/:/scrobble":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case r.URL.Path == "/library/metadata/10":
			body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":1700000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case strings.HasPrefix(r.URL.Path, "/metadata/"), strings.HasPrefix(r.URL.Path, "/discover/"), r.URL.Path == "/community":
			discoverCalls++
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})

	event := watchSyncTestEvent("shared-history", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("result = %+v", response.GetResults())
	}
	if discoverCalls != 0 {
		t.Fatalf("shared account called Discover %d times", discoverCalls)
	}
}

func TestWatchSyncSharedAccountRejectsWrongDatedRetry(t *testing.T) {
	s, _, _ := newLiveServer(t)
	now := time.Now().UTC().Truncate(time.Second)
	s.now = func() time.Time { return now }
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Mappings = []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "shared", PlexAccountID: "4242"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const raw = "plexws_shared_wrong_date"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	watched := false
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/servers/"):
			body := `<SharedServers><SharedServer id="4242" username="alice" accessToken="shared-token"/></SharedServers>`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/xml"}}}, nil
		case r.URL.Path == "/library/sections/1/all":
			viewCount, lastViewedAt := 0, int64(0)
			if watched {
				viewCount, lastViewedAt = 1, now.Unix()
			}
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			watched = true
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case r.URL.Path == "/library/metadata/10":
			viewCount, lastViewedAt := 0, int64(0)
			if watched {
				viewCount, lastViewedAt = 1, now.Unix()
			}
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%d,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})
	event := watchSyncTestEvent("shared-wrong-date", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, now.Add(-time.Hour))
	first := callWatchSyncApplyEvents(t, s, raw, event)
	if len(first.GetResults()) != 1 || first.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("first result = %+v; a current-time stamp must not confirm a historical event", first.GetResults())
	}
	second := callWatchSyncApplyEvents(t, s, raw, event)
	if len(second.GetResults()) != 1 || second.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
		t.Fatalf("retry result = %+v; wrong-date verification must remain pending", second.GetResults())
	}
	if scrobbles != 1 {
		t.Fatalf("scrobbles = %d; retry must not repeat the write", scrobbles)
	}
}

func TestWatchSyncPostedPlayNeverMovesPlexBackwards(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_batch"
	seedWatchSyncKey(t, s, raw)
	base := s.http.Transport
	scrobbles := 0
	lastViewedAt := int64(0)
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/:/scrobble":
			scrobbles++
			lastViewedAt, _ = strconv.ParseInt(r.URL.Query().Get("viewedAt"), 10, 64)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case "/library/metadata/10":
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, lastViewedAt)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})

	newer := watchSyncTestEvent("newer", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000200, 0))
	older := watchSyncTestEvent("older", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000100, 0))
	response := callWatchSyncApplyEvents(t, s, raw, newer, older)
	if len(response.GetResults()) != 2 ||
		response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED ||
		response.GetResults()[1].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("results = %+v", response.GetResults())
	}
	if scrobbles != 1 {
		t.Fatalf("scrobbles = %d, want 1", scrobbles)
	}
}

func TestWatchSyncDryRunRejectsWithoutWrites(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_dry"
	seedWatchSyncKey(t, s, raw)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.DryRun = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/:/scrobble" || r.URL.Path == "/:/unscrobble" {
			t.Fatalf("dry run called %s", r.URL.Path)
		}
		return nil, http.ErrNotSupported
	})

	event := watchSyncTestEvent("dry-1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
		t.Fatalf("dry-run result = %+v", response.GetResults())
	}
}

func TestWatchSyncSkipsPlaysBeforeBaseline(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_baseline_skip"
	seedWatchSyncKeyAt(t, s, raw, time.Unix(1700000000, 0).Add(time.Hour).UTC())
	base := s.http.Transport
	scrobbles := 0
	libraryReads := 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/:/scrobble" {
			scrobbles++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		if strings.HasPrefix(r.URL.Path, "/library/") {
			libraryReads++
		}
		return base.RoundTrip(r)
	})

	event := watchSyncTestEvent("pre-baseline", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))
	response := callWatchSyncApplyEvents(t, s, raw, event)
	if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("result = %+v", response.GetResults())
	}
	if scrobbles != 0 {
		t.Fatalf("scrobbles = %d, want 0: a backfilled play must not touch Plex", scrobbles)
	}
	if libraryReads != 0 {
		t.Fatalf("library reads = %d, want 0: a batch made only of backfill must not read the library", libraryReads)
	}
	found := false
	for _, entry := range readState(t, s).Activity {
		if entry.EventType == "Watch sync" && strings.Contains(entry.Outcome, "predates this watch-sync key baseline") {
			found = true
		}
	}
	if !found {
		t.Fatalf("activity should explain the skipped backfill: %+v", readState(t, s).Activity)
	}
}

func TestWatchSyncMixedBatchPreservesOrder(t *testing.T) {
	s, _, _ := newLiveServer(t)
	s.sleep = func(context.Context, time.Duration) error { return nil }
	const raw = "plexws_baseline_mixed"
	oldPlay := time.Unix(1700000000, 0).UTC()
	newPlay := oldPlay.Add(2 * time.Hour)
	seedWatchSyncKeyAt(t, s, raw, oldPlay.Add(time.Hour))
	base := s.http.Transport
	scrobbles, allReads := 0, 0
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/:/scrobble":
			scrobbles++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		case strings.HasSuffix(r.URL.Path, "/all"):
			allReads++
			return base.RoundTrip(r)
		case r.URL.Path == "/library/metadata/10":
			body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, newPlay.Unix())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})

	response := callWatchSyncApplyEvents(t, s, raw,
		watchSyncTestEvent("old", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, oldPlay),
		watchSyncTestEvent("new", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, newPlay),
	)
	if len(response.GetResults()) != 2 {
		t.Fatalf("results = %+v", response.GetResults())
	}
	if response.GetResults()[0].GetEventId() != "old" || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("old result = %+v", response.GetResults()[0])
	}
	if response.GetResults()[1].GetEventId() != "new" || response.GetResults()[1].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("new result = %+v", response.GetResults()[1])
	}
	if scrobbles != 1 {
		t.Fatalf("scrobbles = %d, want 1", scrobbles)
	}
	if allReads != 1 {
		t.Fatalf("library page reads = %d, want 1 for the whole batch", allReads)
	}
}

func TestWatchSyncAppliesPlayNearBaseline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		baseline time.Duration
	}{
		{name: "exactly at baseline"},
		{name: "five minutes before baseline", baseline: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newLiveServer(t)
			s.sleep = func(context.Context, time.Duration) error { return nil }
			const raw = "plexws_baseline_edge"
			at := time.Unix(1700000100, 0).UTC()
			seedWatchSyncKeyAt(t, s, raw, at.Add(tc.baseline))
			base := s.http.Transport
			scrobbles := 0
			s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/:/scrobble":
					scrobbles++
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
				case "/library/metadata/10":
					body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, at.Unix())
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				default:
					return base.RoundTrip(r)
				}
			})

			event := watchSyncTestEvent("near-baseline", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, at)
			response := callWatchSyncApplyEvents(t, s, raw, event)
			if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
				t.Fatalf("result = %+v", response.GetResults())
			}
			if scrobbles != 1 {
				t.Fatalf("scrobbles = %d, want 1", scrobbles)
			}
		})
	}
}

func TestWatchSyncApplyUnwatched(t *testing.T) {
	for _, tc := range []struct {
		name            string
		lastViewedAt    int64
		eventAt         int64
		wantStatus      pluginv1.WatchSyncApplyStatus
		wantUnscrobbles int
		wantActivity    bool
	}{
		{
			name: "applies and records activity", lastViewedAt: 1_700_000_000, eventAt: 1_700_000_100,
			wantStatus: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, wantUnscrobbles: 1, wantActivity: true,
		},
		{
			name: "skips a newer Plex play", lastViewedAt: 1_700_000_500, eventAt: 1_700_000_000,
			wantStatus: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newLiveServer(t)
			s.sleep = func(context.Context, time.Duration) error { return nil }
			const raw = "plexws_unwatched"
			seedWatchSyncKey(t, s, raw)
			base := s.http.Transport
			unscrobbled := false
			unscrobbleCalls := 0
			method := ""
			s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/:/unscrobble":
					method = r.Method
					unscrobbled = true
					unscrobbleCalls++
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
				case "/library/metadata/10":
					viewCount := "1"
					lastViewedAt := tc.lastViewedAt
					if unscrobbled {
						viewCount = "0"
						lastViewedAt = 0
					}
					body := fmt.Sprintf(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":%s,"viewOffset":0,"lastViewedAt":%d,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`, viewCount, lastViewedAt)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				default:
					return base.RoundTrip(r)
				}
			})

			event := watchSyncTestEvent("unwatched-1", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED, time.Unix(tc.eventAt, 0))
			response := callWatchSyncApplyEvents(t, s, raw, event)
			if len(response.GetResults()) != 1 || response.GetResults()[0].GetStatus() != tc.wantStatus {
				t.Fatalf("result = %+v, want %s", response.GetResults(), tc.wantStatus)
			}
			if unscrobbleCalls != tc.wantUnscrobbles {
				t.Fatalf("unscrobble calls = %d, want %d", unscrobbleCalls, tc.wantUnscrobbles)
			}
			if tc.wantUnscrobbles > 0 && method != http.MethodPut {
				t.Fatalf("unscrobble method = %q, want PUT", method)
			}
			if !tc.wantActivity {
				return
			}
			state := readState(t, s)
			found := false
			for _, entry := range state.Activity {
				if entry.EventType == "Watch sync" && entry.Code == activityCodeUnwatchedWritten {
					found = true
				}
			}
			if !found {
				t.Fatalf("watch-sync activity = %+v", state.Activity)
			}
		})
	}
}

func TestAmbiguousExternalIDIsRejectedWithoutWrite(t *testing.T) {
	writes := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"10","type":"movie","viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]},{"ratingKey":"11","type":"movie","viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		case "/:/scrobble":
			writes++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := NewServer(up.Client())
	a := plexAccount{token: "acct", pmsToken: "pms", url: up.URL, uuid: "plex-user", machineID: "server"}
	res := s.applyWatched(context.Background(), a, watchSyncMovieEvent("ambiguous", "tt1234567", time.Unix(1700000000, 0)), watchSyncApplyResult, false, nil)
	if res.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED || writes != 0 {
		t.Fatalf("ambiguous match result=%v writes=%d", res, writes)
	}
}
func TestFailedPMSWriteIsRetryable(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		case "/:/scrobble":
			http.Error(w, "upstream", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := NewServer(up.Client())
	res := s.applyWatched(context.Background(), plexAccount{token: "acct", pmsToken: "pms", url: up.URL, uuid: "plex-user", machineID: "server"}, watchSyncMovieEvent("retry", "tt1234567", time.Unix(1700000000, 0)), watchSyncApplyResult, false, nil)
	if res.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY || res.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY {
		t.Fatalf("write should retry, got %v", res)
	}
}
