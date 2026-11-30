package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLivePositionTracksLatestAcceptedSequence(t *testing.T) {
	s, _, _ := newLiveServer(t)
	for _, sample := range []struct {
		seq      int
		position float64
	}{{1, 120}, {3, 300}, {2, 200}, {3, 350}} {
		if err := sendLive(t, s, "session.paused", sample.seq, sample.position); err != nil {
			t.Fatalf("sequence %d: %v", sample.seq, err)
		}
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Positions["7:p1:s1"]; got != 300 {
		t.Fatalf("cached position = %v, want 300 for a stop without a session", got)
	}
}

// TestStaleSiloResumeDoesNotReopenWatchedPlexItem covers the Better Call Saul
// S05E08 loop: Silo replays a session that starts mid-episode after Plex has
// already recorded the watch. Writing that stale resume position sets a
// non-zero view offset again, so Plex shows the finished episode as in progress.
func TestStaleSiloResumeDoesNotReopenWatchedPlexItem(t *testing.T) {
	s, _, calls := newLiveServer(t)
	base := s.http.Transport
	s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/library/sections/1/all" {
			body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","duration":7200000,"viewCount":1,"lastViewedAt":1800000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}
		return base.RoundTrip(r)
	})

	// The event predates the Plex watch, so it is a replayed or stale session.
	if err := sendLive(t, s, "session.paused", 1, 1644); err != nil {
		t.Fatalf("stale pause: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("Plex calls = %v, want no write for an already watched item", *calls)
	}
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Activity) == 0 {
		t.Fatal("activity should explain why the stale resume position was skipped")
	}
	last := state.Activity[len(state.Activity)-1]
	if last.Code != activityCodeSkipped || !strings.Contains(last.Outcome, "reopen") {
		t.Fatalf("activity = %+v, want a skipped decision explaining the reopen risk", last)
	}

	// A real rewatch starts after the recorded Plex watch and must still sync.
	if err := sendLiveAt(t, s, "session.paused", 2, 10, "2027-01-16T00:00:00Z"); err != nil {
		t.Fatalf("rewatch pause: %v", err)
	}
	if len(*calls) != 1 || (*calls)[0] != "timeline:stopped" {
		t.Fatalf("Plex calls = %v, want one timeline write for a newer rewatch", *calls)
	}
}

// TestNewerPlexPlayIsSkippedWithoutRetry keeps an older completed Silo play
// from moving the Plex item's last-watched date backwards. The decision is a
// deliberate skip, so it must not surface as a retryable failure.
func TestNewerPlexPlayIsSkippedWithoutRetry(t *testing.T) {
	scrobbles := 0
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			// Plex already recorded a play after the Silo stop below.
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","duration":7200000,"viewCount":1,"lastViewedAt":1800000100,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/:/scrobble":
			scrobbles++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	s := NewServer(plex.Client())
	target := plexAccount{url: plex.URL, pmsToken: "profile-token", uuid: "plex-user", plexAccountID: 1}
	event := &pluginv1.WatchSyncEvent{
		EventId:    "event-1",
		Operation:  pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED,
		OccurredAt: timestamppb.New(time.Unix(1_800_000_010, 0).UTC()),
		Media:      mediaForIdentity(mediaIdentity{MediaType: "movie", Provider: "imdb", ExternalID: "tt0113277"}),
	}
	var observed []playbackStageDiagnostic
	result := s.applyWatched(context.Background(), target, event, func(status pluginv1.WatchSyncApplyStatus, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
		return &pluginv1.WatchSyncApplyResult{Status: status, Fault: fault}
	}, false, func(diagnostic playbackStageDiagnostic) {
		observed = append(observed, diagnostic)
	})
	if result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("status = %v, want NO_CHANGE: an older play must not be retried", result.GetStatus())
	}
	if scrobbles != 0 {
		t.Fatalf("scrobbles = %d, want none", scrobbles)
	}
	found := false
	for _, diagnostic := range observed {
		if strings.Contains(diagnostic.Cause, "newer play") {
			found = true
		}
	}
	if !found {
		t.Fatalf("skip reason was not recorded: %+v", observed)
	}
}

// TestCompletedStopWritesNoResume covers the reported Better Call
// Saul S05E08 regression: Silo marks a session completed and reports a zero
// final position, while Plex already recorded the play. The plugin must not
// reuse a cached mid-playback position for that stop, or Plex reopens the
// finished episode as in progress.
func TestCompletedStopWritesNoResume(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withSession bool
	}{
		{name: "stop without live session"},
		{name: "stop with a stale live session position", withSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newLiveServer(t)
			base := s.http.Transport
			var timelineTimes []string
			s.http.Transport = historyFixtureTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/library/sections/1/all":
					// Plex already has a completed play for this item, so the
					// history decision is a deliberate no-op.
					body := `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","title":"Heat","duration":7200000,"viewCount":1,"lastViewedAt":1800000000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				case "/:/timeline":
					timelineTimes = append(timelineTimes, r.URL.Query().Get("time"))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
				default:
					return base.RoundTrip(r)
				}
			})

			// A legitimate rewatch starts after the recorded Plex watch, so
			// the pause is allowed to write. Only the completed stop must be
			// suppressed.
			if err := sendLiveAt(t, s, "session.paused", 1, 1644, "2027-01-15T09:00:00Z"); err != nil {
				t.Fatalf("pause: %v", err)
			}
			endedAt := time.Unix(1_800_000_000, 0).UTC()
			event := events.SessionEvent{
				SessionID: "s1",
				Seq:       2,
				At:        endedAt,
				History: &events.PlaybackHistoryEntry{
					SessionID: "s1", UserID: "7", Username: "alice", ProfileID: "p1", ProfileName: "Alice",
					MediaItemID: "media-1", MediaTitle: "Heat", MediaType: "movie",
					Completed: true, StartedAt: endedAt.Add(-25 * time.Minute), EndedAt: endedAt,
					WatchedSeconds: 1500,
				},
			}
			if tc.withSession {
				event.Session = &events.PlaybackSession{SessionID: "s1", PositionSeconds: 1644}
			}
			if err := s.exportSiloPlaybackEvent(context.Background(), events.SessionStopped, "e2", event); err != nil {
				t.Fatalf("completed stop: %v", err)
			}

			if len(timelineTimes) != 1 {
				t.Fatalf("Timeline writes = %v, want only the pause write; a completed stop must not write a resume position", timelineTimes)
			}
			stored, err := s.readAdminSyncState(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, entry := range stored.Activity {
				if entry.Stage == "Timeline progress" && entry.Code == activityCodeSkipped && strings.Contains(entry.Cause, "complete") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("activity should explain why no resume position was written: %+v", stored.Activity)
			}
		})
	}
}
