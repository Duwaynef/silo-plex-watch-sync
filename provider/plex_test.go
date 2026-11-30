package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestPlexAccountResourceSelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"uuid":"user-uuid","username":"viewer"}`)
		case "/api/v2/resources":
			writeJSON(w, `[{"clientIdentifier":"machine-a","provides":"server","accessToken":"pms-token","connections":[{"uri":"http://plex.local:32400","relay":false}]}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := NewServer(server.Client())
	s.plexTVBase = server.URL
	a := plexAccount{token: "account-token", url: "http://plex.local:32400"}
	if err := s.identity(context.Background(), &a); err != nil {
		t.Fatal(err)
	}
	if a.uuid != "user-uuid" || a.machineID != "machine-a" || a.pmsToken != "pms-token" {
		t.Fatalf("resolved account %#v", a)
	}
}

func TestPlexWriteEndpoints(t *testing.T) {
	var calls []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Example","viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		case "/:/scrobble":
			if r.Method != "PUT" || r.URL.Query().Get("viewedAt") == "" {
				http.Error(w, "expected dated PUT", 400)
				return
			}
			w.WriteHeader(200)
		case "/library/metadata/10":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","title":"Example","viewCount":1,"lastViewedAt":1700000000,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := NewServer(up.Client())
	s.now = func() time.Time { return time.Unix(1700000000, 0) }
	s.sleep = func(context.Context, time.Duration) error { return nil }
	a := plexAccount{token: "acct", pmsToken: "pms", url: up.URL, uuid: "user", machineID: "machine"}
	ev := watchSyncMovieEvent("history-1", "tt1234567", time.Unix(1700000000, 0))
	res := s.applyWatched(context.Background(), a, ev, watchSyncApplyResult, false, nil)
	if res.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("result: %v", res)
	}
	if strings.Join(calls, ",") != "GET /library/sections,GET /library/sections/1/all,PUT /:/scrobble,GET /library/metadata/10" {
		t.Fatalf("calls: %v", calls)
	}
}

func TestPlexMatchingRejectsContradictoryExternalIDs(t *testing.T) {
	media := &pluginv1.WatchSyncMedia{
		MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
		ExternalIds: map[string]string{"imdb": "tt0133093", "tmdb": "603"},
	}
	for _, tc := range []struct {
		name    string
		item    plexItem
		wantKey string
	}{
		{
			name:    "matching IDs",
			item:    plexItem{RatingKey: "10", Type: "movie", GUID: "imdb://tt0133093", GUIDs: []plexGUID{{ID: "tmdb://603"}}},
			wantKey: "10",
		},
		{
			name: "one matching and one conflicting ID",
			item: plexItem{RatingKey: "11", Type: "movie", GUID: "imdb://tt0133093", GUIDs: []plexGUID{{ID: "tmdb://999"}}},
		},
		{
			name: "contradictory Plex GUID entries",
			item: plexItem{RatingKey: "12", Type: "movie", GUIDs: []plexGUID{{ID: "imdb://tt0133093"}, {ID: "imdb://tt9999999"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item, count, _, _ := matchPlexLibraryWithCandidates([]plexItem{tc.item}, false, media, false)
			if tc.wantKey == "" {
				if item != nil || count != 0 {
					t.Fatalf("selected contradictory candidate: item=%+v candidates=%d", item, count)
				}
				return
			}
			if item == nil || item.RatingKey != tc.wantKey || count != 1 {
				t.Fatalf("match = %+v candidates=%d; want rating key %s", item, count, tc.wantKey)
			}
		})
	}
}

func TestDiscoverLimiterAllowsBurstThenPaces(t *testing.T) {
	l := &limiter{}
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < 6; i++ {
		if d := l.take(now); d != 0 {
			t.Fatalf("early rate limit %v", d)
		}
	}
	if d := l.take(now); d <= 0 {
		t.Fatal("expected account rate limit")
	}
}

func TestDryRunDoesNotWriteToPlex(t *testing.T) {
	var writes int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		case "/:/scrobble", "/actions/scrobble":
			writes++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := NewServer(up.Client())
	a := plexAccount{token: "acct", pmsToken: "pms", url: up.URL, uuid: "user", machineID: "machine", dryRun: true}
	ev := &pluginv1.WatchSyncEvent{
		EventId:    "dry-run",
		Operation:  pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED,
		OccurredAt: timestamppb.New(time.Unix(1700000000, 0)),
		Media:      &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, ExternalIds: map[string]string{"imdb": "tt1234567"}},
	}
	res := s.applyWatched(context.Background(), a, ev, watchSyncApplyResult, false, nil)
	if res.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY || res.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY || writes != 0 {
		t.Fatalf("dry run result=%v writes=%d", res, writes)
	}
}

func TestStoppedTimelineSessionGuard(t *testing.T) {
	t.Run("sessions unreadable", func(t *testing.T) {
		var writes int
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status/sessions":
				w.WriteHeader(http.StatusForbidden)
			case "/:/timeline":
				writes++
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		server := NewServer(upstream.Client())
		target := plexAccount{url: upstream.URL, pmsToken: "test-profile-token"}
		submission, err := server.submitStoppedTimeline(t.Context(), target, &plexItem{RatingKey: "10"}, 30, 90, nil)
		if err == nil || submission.attempted || writes != 0 {
			t.Fatalf("session refusal: attempt = %t, writes = %d, error = %v", submission.attempted, writes, err)
		}
		if message := timelineFailureMessage(err); !strings.HasPrefix(message, "could not check active Plex sessions:") {
			t.Fatalf("unexpected session check diagnostic: %q", message)
		}
	})

	for _, tc := range []struct {
		name          string
		home          bool
		sessions      string
		wantAttempted bool
	}{
		{"no active playback", false, `[]`, true},
		{"another shared account is playing", false, `[{"ratingKey":"10","User":{"id":44},"Player":{"state":"playing"}}]`, true},
		{"mapped shared account is playing", false, `[{"ratingKey":"10","User":{"id":42},"Player":{"state":"playing"}}]`, false},
		{"home account has a different session ID", true, `[{"ratingKey":"10","User":{"id":44},"Player":{"state":"playing"}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := r.Header.Get("X-Plex-Token")
				switch r.URL.Path {
				case "/status/sessions":
					if token == "profile-token" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if token != "owner-token" || r.Method != http.MethodGet {
						t.Errorf("unexpected session read credentials or method")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writeJSON(w, `{"MediaContainer":{"Metadata":`+tc.sessions+`}}`)
				case "/:/timeline":
					if token != "profile-token" || r.Method != http.MethodPost {
						t.Errorf("unexpected Timeline write credentials or method")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			target := plexAccount{url: upstream.URL, pmsToken: "profile-token", ownerSessionToken: "owner-token", plexAccountID: 42}
			if tc.home {
				target.homeUserID = 43
			} else {
				target.sharedUserID = 42
			}
			server := NewServer(upstream.Client())
			submission, err := server.submitStoppedTimeline(t.Context(), target, &plexItem{RatingKey: "10"}, 30, 90, nil)
			if err != nil || submission.attempted != tc.wantAttempted {
				t.Fatalf("attempt = %t, want %t, error = %v", submission.attempted, tc.wantAttempted, err)
			}
		})
	}
}

func TestPlexRequestRejectsOversizedResponse(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := strings.Repeat(" ", 1<<20)
		_, _ = w.Write([]byte("{}"))
		for range maxResponseBytes / len(chunk) {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	defer endpoint.Close()

	server := NewServer(endpoint.Client())
	var response plexContainer
	err := server.request(t.Context(), http.MethodGet, endpoint.URL, "", nil, nil, &response)
	if _, ok := err.(decodeError); !ok {
		t.Fatalf("oversized successful response returned %v, want decode error", err)
	}
}

func TestPlexRetryAfterDoesNotOverflow(t *testing.T) {
	const seconds = "9223372037"
	if wait := parseRetryAfter(seconds); wait < defaultRetryAfter {
		t.Fatalf("Retry-After %s returned %s", seconds, wait)
	}
}

// TestHomeSessionGuardAcceptsBothHomeIDs covers a Home profile whose switch
// ID and token ID differ. Plex has reported either on /status/sessions, and a
// missed match would let the plugin overwrite a live resume position.
func TestHomeSessionGuardAcceptsBothHomeIDs(t *testing.T) {
	for _, sessionUserID := range []int64{55, 126131536, 777} {
		writes := 0
		plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status/sessions":
				writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"10","User":{"id":%d},"Player":{"machineIdentifier":"player","state":"playing"}}]}}`, sessionUserID))
			case "/:/timeline":
				writes++
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		s := NewServer(plex.Client())
		target := plexAccount{
			url: plex.URL, pmsToken: "profile-token",
			plexAccountID: 126131536, homeUserID: 55,
		}
		submission, err := s.submitStoppedTimeline(context.Background(), target, &plexItem{RatingKey: "10"}, 30, 90, nil)
		plex.Close()
		if err != nil {
			t.Fatalf("session user %d: %v", sessionUserID, err)
		}
		wantAttempted := sessionUserID == 777
		if submission.attempted != wantAttempted || (writes > 0) != wantAttempted {
			t.Fatalf("session user %d: attempted=%t writes=%d, want attempted=%t", sessionUserID, submission.attempted, writes, wantAttempted)
		}
	}
}
