package provider

import (
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
)

func TestFindProfileMappingUsesBothSiloIDs(t *testing.T) {
	mappings := []outboundMapping{
		{UserID: "7", ProfileID: "home", PlexAccountID: "101"},
		{UserID: "8", ProfileID: "home", PlexAccountID: "102"},
	}
	if _, found := findProfileMapping(mappings, siloProfile{UserID: "7", ProfileID: "other"}); found {
		t.Fatal("mapping matched on account ID without profile ID")
	}
	got, found := findProfileMapping(mappings, siloProfile{UserID: "8", ProfileID: "home"})
	if !found || got.PlexAccountID != "102" {
		t.Fatalf("mapping = %#v, found %v", got, found)
	}
}

func TestProfileFromSessionEvent(t *testing.T) {
	session := &events.PlaybackSession{
		UserID: "7", Username: "alice", ProfileID: "p1", ProfileName: "Living room",
		ContentID: "media-1", MediaTitle: "Heat",
	}
	completeHistory := &events.PlaybackHistoryEntry{
		UserID: "8", Username: "bob", ProfileID: "p2", ProfileName: "Kids",
		MediaItemID: "media-2", MediaTitle: "Arrival",
	}

	for _, tc := range []struct {
		name       string
		event      events.SessionEvent
		wantUserID string
		wantProfID string
		wantMedia  string
		wantTitle  string
	}{
		{
			name:       "session payload",
			event:      events.SessionEvent{Session: session},
			wantUserID: "7", wantProfID: "p1", wantMedia: "media-1", wantTitle: "Heat",
		},
		{
			name:       "complete history takes precedence",
			event:      events.SessionEvent{Session: session, History: completeHistory},
			wantUserID: "8", wantProfID: "p2", wantMedia: "media-2", wantTitle: "Arrival",
		},
		{
			name:       "incomplete history falls back to session",
			event:      events.SessionEvent{SessionID: "s1", Session: session, History: &events.PlaybackHistoryEntry{SessionID: "s1"}},
			wantUserID: "7", wantProfID: "p1", wantMedia: "media-1", wantTitle: "Heat",
		},
		{
			name:  "no identity",
			event: events.SessionEvent{SessionID: "s1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile, mediaID, title := profileFromSessionEvent(tc.event)
			if profile.UserID != tc.wantUserID || profile.ProfileID != tc.wantProfID || mediaID != tc.wantMedia || title != tc.wantTitle {
				t.Fatalf("profile = %+v, media = %q, title = %q", profile, mediaID, title)
			}
		})
	}
}
