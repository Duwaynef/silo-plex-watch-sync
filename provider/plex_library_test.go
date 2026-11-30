package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestLibraryPaginationWithoutTotalSize keeps media matching complete when
// Plex omits totalSize from a section listing. Treating 0 as the total would
// silently stop after the first 200 items.
func TestLibraryPaginationWithoutTotalSize(t *testing.T) {
	rows := func(start, count int) string {
		var entries []string
		for index := start; index < start+count; index++ {
			entries = append(entries, fmt.Sprintf(`{"ratingKey":"%d","type":"movie","title":"Movie %d","duration":600000,"guid":"imdb://tt%07d","Guid":[{"id":"imdb://tt%07d"}]}`, index+1, index+1, index+1, index+1))
		}
		return `{"MediaContainer":{"Metadata":[` + strings.Join(entries, ",") + `]}}`
	}
	requests := 0
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			requests++
			start := 0
			if _, err := fmt.Sscanf(r.URL.Query().Get("X-Plex-Container-Start"), "%d", &start); err != nil {
				t.Errorf("parse container start: %v", err)
			}
			switch start {
			case 0:
				writeJSON(w, rows(0, pageSize))
			case pageSize:
				writeJSON(w, rows(pageSize, 1))
			default:
				writeJSON(w, `{"MediaContainer":{"Metadata":[]}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	s := NewServer(plex.Client())
	items, err := s.readPlexLibrary(context.Background(), plexAccount{url: plex.URL, pmsToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != pageSize+1 || requests != 2 {
		t.Fatalf("library items = %d, requests = %d; want %d items over 2 pages", len(items), requests, pageSize+1)
	}
}

func TestLibraryPaginationRejectsChangingTotal(t *testing.T) {
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			if r.URL.Query().Get("X-Plex-Container-Start") == "0" {
				writeJSON(w, `{"MediaContainer":{"totalSize":201,"Metadata":[{"ratingKey":"1","type":"movie"}]}}`)
				return
			}
			writeJSON(w, `{"MediaContainer":{"totalSize":202,"Metadata":[{"ratingKey":"2","type":"movie"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	s := NewServer(plex.Client())
	if _, err := s.readPlexLibrary(context.Background(), plexAccount{url: plex.URL, pmsToken: "token"}); err == nil || !strings.Contains(err.Error(), "changed during pagination") {
		t.Fatalf("unstable library traversal error = %v, want pagination-change error", err)
	}
}
