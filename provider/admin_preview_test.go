package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
)

func TestAdminDryRunPreviewsMatch(t *testing.T) {
	var writes int
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","duration":90000,"viewCount":0,"guid":"imdb://tt1234567","Guid":[{"id":"imdb://tt1234567"}]}]}}`)
		default:
			writes++
			http.Error(w, "unexpected write", http.StatusBadRequest)
		}
	}))
	defer plex.Close()

	server := NewServer(plex.Client())
	event := events.SessionEvent{Session: &events.PlaybackSession{PositionSeconds: 15}}
	outcome, err := server.previewAdminPlaybackEvent(context.Background(), plexAccount{url: plex.URL, pmsToken: "pms-token"}, event,
		mediaIdentity{MediaType: "movie", Provider: "imdb", ExternalID: "tt1234567"}, events.SessionStarted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outcome, "Plex match and position verified") {
		t.Fatalf("preview outcome = %q", outcome)
	}
	if writes != 0 {
		t.Fatalf("dry-run made %d unexpected Plex write requests", writes)
	}
}

func TestLivePreviewSelectsLowestItemID(t *testing.T) {
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"10","type":"movie","duration":90000,"guid":"imdb://tt1234567"},{"ratingKey":"2","type":"movie","duration":90000,"guid":"imdb://tt1234567"}]}}`)
		default:
			t.Errorf("unexpected Plex request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	server := NewServer(plex.Client())
	target := plexAccount{url: plex.URL, pmsToken: "test"}
	event := events.SessionEvent{Session: &events.PlaybackSession{PositionSeconds: 15}}
	identity := mediaIdentity{MediaType: "movie", Provider: "imdb", ExternalID: "tt1234567"}
	outcome, err := server.previewAdminPlaybackEvent(context.Background(), target, event, identity, events.SessionPaused)
	if err != nil || !strings.Contains(outcome, "No unique Plex match") {
		t.Fatalf("default preview = %q, %v", outcome, err)
	}
	target.useFirstMatch = true
	outcome, err = server.previewAdminPlaybackEvent(context.Background(), target, event, identity, events.SessionPaused)
	if err != nil || !strings.Contains(outcome, "Selected Plex item ID 2 (lowest ID of 2 matches)") {
		t.Fatalf("enabled preview = %q, %v", outcome, err)
	}
}
