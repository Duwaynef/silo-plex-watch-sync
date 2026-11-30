package provider

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// TestHistoryDeltaProbesAlternateAccountID covers Plex Home profiles whose
// plex.tv ID returns no history while the server account row does. The
// watched delta must probe the alternate ID instead of importing nothing.
func TestHistoryDeltaProbesAlternateAccountID(t *testing.T) {
	queries := []string{}
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/status/sessions/history/all" {
			return nil, io.ErrUnexpectedEOF
		}
		accountID := req.URL.Query().Get("accountID")
		queries = append(queries, accountID)
		body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
		if accountID == "888" {
			body = `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":1700000000,"accountID":888}]}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	target := plexAccount{url: "https://plex.test", pmsToken: "token", plexAccountID: 777, homeUserID: 888}
	rows, err := s.readPlexHistoryDelta(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].RatingKey != "10" {
		t.Fatalf("history rows = %+v, want the Home account row", rows)
	}
	if len(queries) != 2 || queries[0] != "777" || queries[1] != "888" {
		t.Fatalf("history account queries = %v, want plex.tv ID then Home ID", queries)
	}
}

// TestHistoryDeltaSkipsRejectedAccountProbe keeps a Plex HTTP rejection for
// one of a profile's IDs from failing the whole watched import; the library
// delta can still deliver watched state.
func TestHistoryDeltaSkipsRejectedAccountProbe(t *testing.T) {
	queries := []string{}
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/status/sessions/history/all" {
			return nil, io.ErrUnexpectedEOF
		}
		accountID := req.URL.Query().Get("accountID")
		queries = append(queries, accountID)
		if accountID == "888" {
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	target := plexAccount{url: "https://plex.test", pmsToken: "token", plexAccountID: 777, homeUserID: 888}
	rows, err := s.readPlexHistoryDelta(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("history rows = %+v, want none", rows)
	}
	if len(queries) != 2 || queries[0] != "777" || queries[1] != "888" {
		t.Fatalf("history account queries = %v", queries)
	}
}

// TestLegacyWatchedCursorTriggersFullSnapshot makes an installed plugin
// re-read Plex state once after an import fix, instead of resuming a cursor
// that already skipped the affected episodes.
func TestLegacyWatchedCursorTriggersFullSnapshot(t *testing.T) {
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":1700000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	s := NewServer(plex.Client())
	target := plexAccount{machineID: "machine", url: plex.URL, pmsToken: "token"}
	legacy := base64.RawURLEncoding.EncodeToString([]byte("v1:1600000000"))
	items, next, complete, _, err := s.buildWatchSyncRemoteState(context.Background(), target, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !complete || len(items) != 1 {
		t.Fatalf("complete = %t, items = %+v; want a full snapshot", complete, items)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(next)
	if err != nil || !strings.HasPrefix(string(decoded), "v3:") {
		t.Fatalf("next cursor = %q (%s), want a v3 cursor", next, decoded)
	}
	if value, err := decodeRemoteStateCursor(next); err != nil || value != 1700000000 {
		t.Fatalf("decoded cursor = %d, %v", value, err)
	}
}

// TestWatchedDeltaImportsHomeEpisode exercises the full path for a Plex Home
// profile: history is probed under the profile's alternate server ID and the
// watched episode gets its series identity from the show listing.
func TestWatchedDeltaImportsHomeEpisode(t *testing.T) {
	historyQueries := []string{}
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"show"}]}}`)
		case "/library/sections/1/all":
			switch r.URL.Query().Get("type") {
			case "4":
				writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"100","type":"episode","title":"Good News About Hell","grandparentRatingKey":"50","grandparentGuid":"plex://show/abc","grandparentTitle":"Severance","parentIndex":1,"index":1,"viewCount":1,"lastViewedAt":1700000000,"guid":"plex://episode/def","Guid":[{"id":"tvdb://9000001"}]}]}}`)
			case "2":
				writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"50","type":"show","title":"Severance","guid":"plex://show/abc","Guid":[{"id":"imdb://tt11280740"},{"id":"tmdb://95396"},{"id":"tvdb://371980"}]}]}}`)
			default:
				http.NotFound(w, r)
			}
		case "/status/sessions/history/all":
			accountID := r.URL.Query().Get("accountID")
			historyQueries = append(historyQueries, accountID)
			body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
			if accountID == "888" {
				body = `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"100","viewedAt":1700000000,"accountID":888}]}}`
			}
			writeJSON(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	s := NewServer(plex.Client())
	target := plexAccount{machineID: "machine", url: plex.URL, pmsToken: "token", plexAccountID: 777, homeUserID: 888}
	items, _, complete, warnings, err := s.buildWatchSyncRemoteState(context.Background(), target, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED, encodeRemoteStateCursor(1600000000))
	if err != nil {
		t.Fatal(err)
	}
	if complete {
		t.Fatal("incremental import was reported as a complete snapshot")
	}
	if len(items) != 1 || items[0].GetWatched() == nil {
		t.Fatalf("watched items = %+v, want the episode", items)
	}
	if items[0].GetMedia().GetSeriesExternalIds()["tvdb"] != "371980" || items[0].GetMedia().GetSeasonNumber() != 1 || items[0].GetMedia().GetEpisodeNumber() != 1 {
		t.Fatalf("episode media = %+v", items[0].GetMedia())
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	if len(historyQueries) != 2 || historyQueries[0] != "777" || historyQueries[1] != "888" {
		t.Fatalf("history queries = %v", historyQueries)
	}
}

// TestWatchedDeltaUsesFilteredLibraryQuery covers the incremental path: Plex
// is asked only for items at or after the cursor instead of a full traversal.
func TestWatchedDeltaUsesFilteredLibraryQuery(t *testing.T) {
	requests := []string{}
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/status/sessions/history/all":
			requests = append(requests, "history")
			body := `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":200}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/library/all":
			requests = append(requests, "library:"+req.URL.Query().Get("lastViewedAt>>"))
			body := `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":200,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return nil, io.ErrUnexpectedEOF
		}
	})
	s := NewServer(&http.Client{Transport: transport})
	target := plexAccount{machineID: "machine", url: "https://plex.test", pmsToken: "token"}
	items, next, complete, warnings, err := s.buildWatchedDelta(context.Background(), target, encodeRemoteStateCursor(150))
	if err != nil {
		t.Fatal(err)
	}
	if complete || len(items) != 1 || len(warnings) != 0 {
		t.Fatalf("complete = %t, items = %+v, warnings = %v", complete, items, warnings)
	}
	if len(requests) != 2 || requests[0] != "history" || requests[1] != "library:149" {
		t.Fatalf("requests = %v, want history then a filtered library query at 149", requests)
	}
	if value, err := decodeRemoteStateCursor(next); err != nil || value != 200 {
		t.Fatalf("next cursor = %d, %v", value, err)
	}
}

// TestWatchedDeltaHydratesEpisodeSeriesFromMetadata covers servers whose show
// listing omits GUIDs: the episode is hydrated from the show's metadata and
// carries the series year Silo uses as a last-resort match.
func TestWatchedDeltaHydratesEpisodeSeriesFromMetadata(t *testing.T) {
	metadataLookups := 0
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/status/sessions/history/all":
			body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/library/all":
			body := `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"100","type":"episode","title":"Good News About Hell","grandparentRatingKey":"50","grandparentGuid":"plex://show/abc","grandparentTitle":"Severance","parentIndex":1,"index":1,"viewCount":1,"lastViewedAt":200,"guid":"plex://episode/def","Guid":[{"id":"tvdb://9000001"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/library/metadata/50":
			metadataLookups++
			body := `{"MediaContainer":{"Metadata":[{"ratingKey":"50","type":"show","title":"Severance","year":2022,"guid":"plex://show/abc","Guid":[{"id":"imdb://tt11280740"},{"id":"tmdb://95396"},{"id":"tvdb://371980"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return nil, io.ErrUnexpectedEOF
		}
	})
	s := NewServer(&http.Client{Transport: transport})
	target := plexAccount{machineID: "machine", url: "https://plex.test", pmsToken: "token"}
	items, _, _, warnings, err := s.buildWatchedDelta(context.Background(), target, encodeRemoteStateCursor(150))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 || len(items) != 1 {
		t.Fatalf("items = %+v, warnings = %v", items, warnings)
	}
	media := items[0].GetMedia()
	if media.GetSeriesExternalIds()["tvdb"] != "371980" || media.GetSeriesYear() != 2022 || media.GetSeasonNumber() != 1 || media.GetEpisodeNumber() != 1 {
		t.Fatalf("episode media = %+v", media)
	}
	if metadataLookups != 1 {
		t.Fatalf("show metadata lookups = %d, want 1", metadataLookups)
	}
}

// TestCombinedIncrementalUsesStoredWatchedCursor covers older hosts that ask
// for every state family at once. Their combined cursor wraps the watched
// cursor and must be read, not shadowed, on the incremental path.
func TestCombinedIncrementalUsesStoredWatchedCursor(t *testing.T) {
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/status/sessions/history/all" {
			return nil, io.ErrUnexpectedEOF
		}
		body := `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":1700000000}]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	library := []plexItem{{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 1, LastViewedAt: 1700000000, GUID: "imdb://tt0113277"}}
	cursor := encodeCombinedRemoteCursor(encodeRemoteStateCursor(1600000000))
	items, next, complete, warnings, err := combinedWatchSyncRemoteState(context.Background(), s, plexAccount{machineID: "machine"}, library, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if complete || len(items) != 1 || len(warnings) != 0 {
		t.Fatalf("complete = %t, items = %+v, warnings = %v", complete, items, warnings)
	}
	watchedCursor, err := decodeCombinedRemoteCursor(next)
	if err != nil {
		t.Fatal(err)
	}
	if value, err := decodeRemoteStateCursor(watchedCursor); err != nil || value != 1700000000 {
		t.Fatalf("watched cursor = %d, %v", value, err)
	}
}

func TestWatchSyncTraversalScopeIncludesPlexAccountType(t *testing.T) {
	base := watchSyncKey{UserID: "7", ProfileID: "p1", PlexAccountID: "42", ServerID: "server", PlexAccountType: "shared"}
	home := base
	home.PlexAccountType = "home"
	if watchSyncTraversalScope(base) == watchSyncTraversalScope(home) {
		t.Fatal("different Plex account types share a remote-state traversal scope")
	}
}

func TestWatchSyncRemoteStateWatchedSnapshot(t *testing.T) {
	items, warnings, watermark := watchedSnapshotRemoteStates(plexAccount{machineID: "machine"}, []plexItem{
		{RatingKey: "watched", Type: "movie", Title: "Heat", ViewCount: 2, LastViewedAt: 200, GUID: "imdb://tt0113277"},
		{RatingKey: "unmatchable", Type: "movie", ViewCount: 1, LastViewedAt: 300},
		{RatingKey: "unwatched", Type: "movie", LastViewedAt: 400, GUID: "imdb://tt0113277"},
	}, 100)
	if len(items) != 1 || items[0].GetWatched().GetPlayCount() != 2 || items[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 200 {
		t.Fatalf("watched snapshot = %+v", items)
	}
	if len(warnings) != 1 || watermark != 300 {
		t.Fatalf("warnings = %v watermark = %d, want one warning and the complete observed bound 300", warnings, watermark)
	}
	cursor := encodeRemoteStateCursor(watermark)
	if strings.Contains(cursor, "300") {
		t.Fatalf("cursor should be opaque, got %q", cursor)
	}
	if got, err := decodeRemoteStateCursor(cursor); err != nil || got != watermark {
		t.Fatalf("decoded cursor = %d, err = %v", got, err)
	}
	if _, err := decodeRemoteStateCursor("v1:300"); err == nil {
		t.Fatal("accepted a malformed cursor")
	}
}

func TestWatchSyncRemoteStateHistoryDelta(t *testing.T) {
	item := plexItem{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 3, GUID: "imdb://tt0113277"}
	items, warnings, newest := aggregatePlexHistoryDelta([]plexHistoryDeltaRow{
		{RatingKey: "10", ViewedAt: 199},
		{RatingKey: "10", ViewedAt: 200},
		{RatingKey: "10", ViewedAt: 250},
		{RatingKey: "missing", ViewedAt: 300},
	}, map[string]plexItem{"10": item}, 200, "machine")
	if len(items) != 1 || items[0].GetWatched().GetPlayCount() != 3 || items[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 250 {
		t.Fatalf("aggregated delta = %+v", items)
	}
	if newest != 300 || len(warnings) != 1 || !strings.Contains(warnings[0], "could not be matched") {
		t.Fatalf("newest = %d warnings = %v; unmatched history must advance the checkpoint with a warning", newest, warnings)
	}
	staleMetadata := item
	staleMetadata.ViewCount = 0
	staleMetadata.LastViewedAt = 0
	states, warnings, _ := aggregatePlexHistoryDelta([]plexHistoryDeltaRow{{RatingKey: "10", ViewedAt: 250}}, map[string]plexItem{"10": staleMetadata}, 200, "machine")
	if len(states) != 1 || states[0].GetWatched().GetPlayCount() != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 250 || len(warnings) != 0 {
		t.Fatalf("history row with stale library metadata = %+v warnings=%v", states, warnings)
	}
}

func TestWatchedLibraryDeltaCatchesManualMark(t *testing.T) {
	library := []plexItem{
		{RatingKey: "10", Type: "movie", Title: "Inception", ViewCount: 1, LastViewedAt: 250, GUID: "imdb://tt1375666"},
		{RatingKey: "11", Type: "movie", Title: "Old", ViewCount: 1, LastViewedAt: 150, GUID: "imdb://tt0113277"},
		{RatingKey: "12", Type: "movie", Title: "Unwatched", ViewCount: 0, GUID: "imdb://tt0133093"},
	}
	items, warnings, newest := watchedLibraryDelta(plexAccount{machineID: "machine"}, library, 200)
	if len(items) != 1 || items[0].GetProviderItemKey() != "machine:10" || items[0].GetWatched().GetPlayCount() != 1 || items[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 250 {
		t.Fatalf("library delta = %+v", items)
	}
	if newest != 250 || len(warnings) != 0 {
		t.Fatalf("newest = %d warnings = %v", newest, warnings)
	}
}

func TestWatchSyncWatchedSnapshotKeepsStateWithoutTimestamp(t *testing.T) {
	items, warnings, watermark := watchedSnapshotRemoteStates(plexAccount{machineID: "machine"}, []plexItem{
		{RatingKey: "watched", Type: "movie", Title: "Heat", ViewCount: 2, GUID: "imdb://tt0113277"},
	}, 100)
	if len(items) != 1 || items[0].GetWatched().GetPlayCount() != 2 || items[0].GetWatched().GetLastWatchedAt() != nil {
		t.Fatalf("watched state without provider timestamp = %+v", items)
	}
	if len(warnings) != 0 || watermark != 100 {
		t.Fatalf("warnings = %v watermark = %d; want no warning and fallback watermark 100", warnings, watermark)
	}
}

func TestWatchedSnapshotResolvesMissingTimestamps(t *testing.T) {
	library := []plexItem{{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 1, GUID: "imdb://tt0113277"}}
	states, _, _, missing := watchedSnapshotRemoteStatesAt(plexAccount{machineID: "machine"}, library, map[string]int64{"10": 200}, 100, 500)
	if missing != 0 || len(states) != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 200 {
		t.Fatalf("history timestamp states=%+v missing=%d", states, missing)
	}
	states, _, _, missing = watchedSnapshotRemoteStatesAt(plexAccount{machineID: "machine"}, library, nil, 100, 500)
	if missing != 1 || len(states) != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 500 {
		t.Fatalf("fallback timestamp states=%+v missing=%d", states, missing)
	}
}

func TestWatchedSnapshotUsesHistoryTimestamps(t *testing.T) {
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/status/sessions/history/all" {
			return nil, io.ErrUnexpectedEOF
		}
		body := `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":200}]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	s.now = func() time.Time { return time.Unix(1000, 0) }
	library := []plexItem{{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 1, GUID: "imdb://tt0113277"}}
	states, warnings, _ := s.watchedSnapshot(context.Background(), plexAccount{machineID: "machine", url: "https://plex.test", pmsToken: "token"}, library)
	if len(warnings) != 0 || len(states) != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 200 {
		t.Fatalf("history timestamp states=%+v warnings=%v", states, warnings)
	}
}

func TestWatchedSnapshotUsesItemMetadataTimestamp(t *testing.T) {
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/status/sessions/history/all":
			body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/library/metadata/10":
			body := `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"lastViewedAt":300,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return nil, io.ErrUnexpectedEOF
		}
	})
	s := NewServer(&http.Client{Transport: transport})
	s.now = func() time.Time { return time.Unix(1000, 0) }
	library := []plexItem{{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 1, GUID: "imdb://tt0113277"}}
	states, warnings, _ := s.watchedSnapshot(context.Background(), plexAccount{machineID: "machine", url: "https://plex.test", pmsToken: "token"}, library)
	if len(warnings) != 0 || len(states) != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 300 {
		t.Fatalf("metadata timestamp states=%+v warnings=%v", states, warnings)
	}
}

func TestWatchedSnapshotFallsBackWhenMetadataHasNoTimestamp(t *testing.T) {
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/status/sessions/history/all":
			body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/library/metadata/10":
			body := `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":1,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return nil, io.ErrUnexpectedEOF
		}
	})
	s := NewServer(&http.Client{Transport: transport})
	s.now = func() time.Time { return time.Unix(1000, 0) }
	library := []plexItem{{RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 1, GUID: "imdb://tt0113277"}}
	states, warnings, _ := s.watchedSnapshot(context.Background(), plexAccount{machineID: "machine", url: "https://plex.test", pmsToken: "token"}, library)
	if len(states) != 1 || states[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 1000 {
		t.Fatalf("fallback timestamp states=%+v", states)
	}
	if !strings.Contains(strings.Join(warnings, " "), "after Plex history and metadata") {
		t.Fatalf("warnings = %v, want the final fallback warning", warnings)
	}
}

func TestWatchSyncRemoteStateProgress(t *testing.T) {
	items, warnings, cursor := progressRemoteStates(plexAccount{machineID: "machine"}, []plexItem{
		{RatingKey: "ok", Type: "movie", Title: "Heat", ViewOffset: 500, Duration: 1000, LastViewedAt: 123, GUID: "imdb://tt0113277"},
		{RatingKey: "zero", Type: "movie", ViewOffset: 0, Duration: 1000, LastViewedAt: 123, GUID: "imdb://tt0113277"},
		{RatingKey: "finished", Type: "movie", ViewOffset: 1000, Duration: 1000, LastViewedAt: 123, GUID: "imdb://tt0113277"},
		{RatingKey: "missing-date", Type: "movie", ViewOffset: 500, Duration: 1000, GUID: "imdb://tt0113277"},
	}, time.Unix(100, 0))
	if len(items) != 1 || items[0].GetProgress().GetProgressPercent() != 50 || items[0].GetProgress().GetPausedAt().AsTime().Unix() != 123 {
		t.Fatalf("progress snapshot = %+v", items)
	}
	if len(warnings) != 0 || cursor == "" {
		t.Fatalf("warnings = %v cursor = %q", warnings, cursor)
	}
}

func TestWatchSyncRemoteStateRejectsInvalidTimestamps(t *testing.T) {
	const invalidTimestamp = int64(253402300800)
	target := plexAccount{machineID: "machine"}
	item := plexItem{RatingKey: "invalid-time", Type: "movie", Title: "Heat", ViewCount: 1,
		LastViewedAt: invalidTimestamp, ViewOffset: 500, Duration: 1000, GUID: "imdb://tt0113277"}
	watched, warnings, watermark := watchedSnapshotRemoteStates(target, []plexItem{item}, 123)
	if len(watched) != 1 || watched[0].GetWatched().GetLastWatchedAt() != nil || watermark != 123 || len(warnings) != 1 {
		t.Fatalf("invalid watched timestamp produced states=%+v warnings=%v watermark=%d", watched, warnings, watermark)
	}
	progress, warnings, _ := progressRemoteStates(target, []plexItem{item}, time.Unix(123, 0))
	if len(progress) != 0 || len(warnings) != 1 {
		t.Fatalf("invalid progress timestamp produced states=%+v warnings=%v", progress, warnings)
	}
	if validPlexTimestamp(invalidTimestamp) || !validPlexTimestamp(123) {
		t.Fatal("Plex timestamp validation did not enforce the protobuf timestamp range")
	}
}

func TestWatchSyncRemoteStateRejectsContradictoryExternalIDs(t *testing.T) {
	media, warning := watchSyncMediaFromPlexItem(plexItem{
		Type: "movie", Title: "Heat", GUIDs: []plexGUID{{ID: "tmdb://1"}, {ID: "tmdb://2"}},
	})
	if media != nil || !strings.Contains(warning, "contradictory") {
		t.Fatalf("media = %+v warning = %q", media, warning)
	}
}

func TestWatchSyncRemoteStateSupportsAllAdvertisedFamilies(t *testing.T) {
	kind, ok := requestedRemoteStateKind(nil)
	if !ok || kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		t.Fatalf("empty state kinds = %v, %t; want all advertised families", kind, ok)
	}
	kind, ok = requestedRemoteStateKind([]pluginv1.WatchSyncRemoteStateKind{
		pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED,
		pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS,
	})
	if !ok || kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		t.Fatalf("both state kinds = %v, %t; want combined family traversal", kind, ok)
	}
	if _, err := decodeCombinedRemoteCursor(encodeCombinedRemoteCursor(encodeRemoteStateCursor(123))); err != nil {
		t.Fatalf("combined cursor failed round trip: %v", err)
	}
	if _, err := decodeCombinedRemoteCursor("all:invalid"); err == nil {
		t.Fatal("malformed combined cursor accepted")
	}
	states, _, complete, _, err := combinedWatchSyncRemoteState(context.Background(), NewServer(nil), plexAccount{machineID: "machine"}, []plexItem{{
		RatingKey: "10", Type: "movie", Title: "Heat", ViewCount: 2, LastViewedAt: 123,
		ViewOffset: 500, Duration: 1000, GUID: "imdb://tt0113277",
	}}, "")
	if err != nil || !complete || len(states) != 1 || states[0].GetWatched() == nil || states[0].GetProgress() == nil {
		t.Fatalf("combined watched/progress snapshot = %+v, complete=%t, err=%v", states, complete, err)
	}
}

func TestWatchSyncPageCacheBoundsAggregateItems(t *testing.T) {
	s := NewServer(nil)
	_, err := s.storeWatchSyncRemotePage(watchSyncRemoteTraversal{
		createdAt: s.now(), items: make([]*pluginv1.WatchSyncRemoteState, watchSyncRemoteCacheItems),
	})
	if err != nil {
		t.Fatalf("store maximum-size traversal: %v", err)
	}
	if _, err := s.storeWatchSyncRemotePage(watchSyncRemoteTraversal{createdAt: s.now(), items: []*pluginv1.WatchSyncRemoteState{{}}}); err == nil {
		t.Fatal("remote-state cache accepted more than its aggregate item limit")
	}
}

func TestWatchSyncPageCacheCountsSharedTraversalOnce(t *testing.T) {
	s := NewServer(nil)
	items := make([]*pluginv1.WatchSyncRemoteState, watchSyncRemoteCacheItems/2+1)
	traversal := watchSyncRemoteTraversal{createdAt: s.now(), items: items}
	if _, err := s.storeWatchSyncRemotePage(traversal); err != nil {
		t.Fatalf("store first page token: %v", err)
	}
	if _, err := s.storeWatchSyncRemotePage(traversal); err != nil {
		t.Fatalf("store retryable page token for shared traversal: %v", err)
	}
}

func TestWatchSyncListRemoteStateSkipsPlexWhenDisabled(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_disabled-import"
	seedWatchSyncKey(t, s, raw)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound.Enabled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requests := 0
	base := http.DefaultTransport
	s.http.Transport = historyFixtureTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		return base.RoundTrip(request)
	})
	response, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    &pluginv1.WatchSyncAuthenticatedContext{Credentials: &pluginv1.WatchSyncCredentials{AccessToken: raw}},
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT || requests != 0 {
		t.Fatalf("disabled import response = %+v, Plex requests = %d; want fail-closed with no Plex request", response, requests)
	}
}

func TestWatchSyncListRemoteStatePagination(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_remote_state"
	seedWatchSyncKey(t, s, raw)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound.Enabled = true
		state.Inbound.Rows = []inboundMapping{{PlexID: "1", Aliases: []string{"1"}, SiloID: "7", ProfileID: "p1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	base := s.http.Transport
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/library/sections/1/all":
			body := `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","viewCount":2,"lastViewedAt":120,"guid":"imdb://tt0113277"},{"ratingKey":"11","type":"movie","title":"Other","viewCount":1,"lastViewedAt":130,"guid":"tmdb://603"}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		case "/status/sessions/history/all":
			if r.URL.Query().Get("accountID") != "1" {
				t.Errorf("history accountID = %q, want server-local owner ID 1", r.URL.Query().Get("accountID"))
			}
			body := `{"MediaContainer":{"totalSize":2,"offset":0,"Metadata":[{"ratingKey":"10","accountID":1,"viewedAt":200},{"ratingKey":"11","accountID":1,"viewedAt":220}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return base.RoundTrip(r)
		}
	})
	call := func(cursor, pageToken string, pageSize int32) *pluginv1.WatchSyncListRemoteStateResponse {
		t.Helper()
		response, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
			Context: &pluginv1.WatchSyncAuthenticatedContext{Credentials: &pluginv1.WatchSyncCredentials{AccessToken: raw}},
			Cursor:  cursor, PageToken: pageToken, PageSize: pageSize,
			StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED},
		})
		if err != nil {
			t.Fatal(err)
		}
		if response.GetFault() != nil {
			t.Fatalf("remote-state fault = %+v", response.GetFault())
		}
		return response
	}
	first := call("", "", 1)
	if !first.GetCompleteSnapshot() || len(first.GetItems()) != 1 || first.GetNextPageToken() == "" || first.GetNextCursor() != "" {
		t.Fatalf("first snapshot page = %+v", first)
	}
	second := call("", first.GetNextPageToken(), 1)
	if !second.GetCompleteSnapshot() || len(second.GetItems()) != 1 || second.GetNextPageToken() != "" {
		t.Fatalf("second snapshot page = %+v", second)
	}
	retry := call("", first.GetNextPageToken(), 1)
	if len(retry.GetItems()) != 1 || retry.GetItems()[0].GetProviderItemKey() != second.GetItems()[0].GetProviderItemKey() || retry.GetNextCursor() != second.GetNextCursor() {
		t.Fatalf("retried snapshot page = %+v, want the same result as %+v", retry, second)
	}
	watermark, err := decodeRemoteStateCursor(second.GetNextCursor())
	if err != nil || watermark != 130 {
		t.Fatalf("snapshot cursor = %q (%d, %v), want watermark 130", second.GetNextCursor(), watermark, err)
	}
	delta := call(second.GetNextCursor(), "", 20)
	if delta.GetCompleteSnapshot() || len(delta.GetItems()) != 2 || delta.GetNextCursor() == "" {
		t.Fatalf("history delta = %+v", delta)
	}
	if delta.GetItems()[0].GetWatched().GetPlayCount() != 2 || delta.GetItems()[0].GetWatched().GetLastWatchedAt().AsTime().Unix() != 200 || delta.GetItems()[1].GetWatched().GetPlayCount() != 1 || delta.GetItems()[1].GetWatched().GetLastWatchedAt().AsTime().Unix() != 220 {
		t.Fatalf("aggregated delta contents = %+v", delta.GetItems())
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key := state.WatchSyncKeys[watchSyncKeyHash(raw)]
	summary := state.RemoteStateImports[watchSyncSummaryKey(key)]
	if summary.SnapshotComplete {
		t.Fatalf("delta traversal was recorded as a complete snapshot: %+v", summary)
	}
	foundImportActivity := false
	for _, entry := range state.Activity {
		if entry.EventType == "Watch sync import" && entry.Code == activityCodeCompleted {
			foundImportActivity = true
			if !strings.Contains(entry.Outcome, "watched item") {
				t.Fatalf("import activity outcome = %q", entry.Outcome)
			}
		}
	}
	if !foundImportActivity {
		t.Fatalf("activity = %+v; want a Plex import entry", state.Activity)
	}
	s.http.Transport = historyFixtureTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/library/all" {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"30"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return base.RoundTrip(request)
	})
	limited, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context: &pluginv1.WatchSyncAuthenticatedContext{Credentials: &pluginv1.WatchSyncCredentials{AccessToken: raw}},
		Cursor:  second.GetNextCursor(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{
			pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED,
		},
	})
	if err != nil || limited.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED || limited.GetFault().GetRetryAfter().AsDuration() != 30*time.Second {
		t.Fatalf("rate-limited remote-state response = %+v, err=%v", limited, err)
	}
}

func TestWatchSyncPageTokenReplayableAndScoped(t *testing.T) {
	s := NewServer(nil)
	traversal := watchSyncRemoteTraversal{
		createdAt: s.now(),
		kind:      pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED,
		cursor:    "cursor",
		scope:     "profile-a",
		items:     []*pluginv1.WatchSyncRemoteState{{ProviderItemKey: "machine:1"}},
		nextIndex: 1,
	}
	token, err := s.storeWatchSyncRemotePage(traversal)
	if err != nil {
		t.Fatal(err)
	}
	kind := pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED
	if _, found := s.takeWatchSyncRemotePage(token, kind, "cursor", "profile-b"); found {
		t.Fatal("page token accepted for another profile")
	}
	if _, found := s.takeWatchSyncRemotePage(token, kind, "cursor", "profile-a"); !found {
		t.Fatal("invalid scoped lookup consumed the valid page token")
	}
	secondToken, err := s.storeWatchSyncRemotePage(traversal)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := s.takeWatchSyncRemotePage(secondToken, kind, "cursor", "profile-a"); !found {
		t.Fatal("valid scoped page token was rejected")
	}
	if _, found := s.takeWatchSyncRemotePage(secondToken, kind, "cursor", "profile-a"); !found {
		t.Fatal("page token could not be replayed after an uncertain RPC response")
	}
}
