package provider

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
)

type siloProfile struct {
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	ProfileID   string `json:"profile_id"`
	ProfileName string `json:"profile_name"`
}

type outboundMapping struct {
	UserID          string `json:"user_id"`
	ProfileID       string `json:"profile_id"`
	PlexAccountID   string `json:"plex_account_id"`
	PlexAccountType string `json:"plex_account_type,omitempty"`
	PlexHomePIN     string `json:"plex_home_pin,omitempty"`
}

type adminMappingView struct {
	UserID                   string                  `json:"user_id"`
	ProfileID                string                  `json:"profile_id"`
	PlexAccountID            string                  `json:"plex_account_id"`
	PlexAccountType          string                  `json:"plex_account_type,omitempty"`
	PlexHomePINSet           bool                    `json:"plex_home_pin_set,omitempty"`
	WatchSyncKeySet          bool                    `json:"watch_sync_key_set"`
	WatchSyncLastExchangedAt *time.Time              `json:"watch_sync_last_exchanged_at,omitempty"`
	WatchSyncImport          *watchSyncImportSummary `json:"watch_sync_import,omitempty"`
}

func (s *Server) rememberSiloProfile(ctx context.Context, profile siloProfile) error {
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		for index := range state.Profiles {
			if state.Profiles[index].UserID == profile.UserID && state.Profiles[index].ProfileID == profile.ProfileID {
				state.Profiles[index] = profile
				return nil
			}
		}
		if len(state.Profiles) < 500 {
			state.Profiles = append(state.Profiles, profile)
		}
		return nil
	})
}

func profileFromSessionEvent(event events.SessionEvent) (siloProfile, string, string) {
	if event.History != nil && event.History.UserID != "" && event.History.ProfileID != "" {
		return siloProfile{UserID: event.History.UserID, Username: event.History.Username, ProfileID: event.History.ProfileID, ProfileName: event.History.ProfileName}, event.History.MediaItemID, event.History.MediaTitle
	}
	if event.Session != nil {
		return siloProfile{UserID: event.Session.UserID, Username: event.Session.Username, ProfileID: event.Session.ProfileID, ProfileName: event.Session.ProfileName}, event.Session.ContentID, event.Session.MediaTitle
	}
	if event.History != nil {
		return siloProfile{UserID: event.History.UserID, Username: event.History.Username, ProfileID: event.History.ProfileID, ProfileName: event.History.ProfileName}, event.History.MediaItemID, event.History.MediaTitle
	}
	return siloProfile{}, "", ""
}

func findProfileMapping(mappings []outboundMapping, profile siloProfile) (outboundMapping, bool) {
	for _, mapping := range mappings {
		if mapping.UserID == profile.UserID && mapping.ProfileID == profile.ProfileID {
			return mapping, true
		}
	}
	return outboundMapping{}, false
}
