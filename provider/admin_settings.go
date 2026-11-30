package provider

import (
	"context"
	"errors"
	"strings"
	"time"
)

// errSettingsConflict reports a save based on an outdated revision.
var errSettingsConflict = errors.New("settings changed in another session")

type adminSyncConfigRequest struct {
	InboundRevision   *int              `json:"inbound_revision"`
	InboundMappings   []inboundMapping  `json:"inbound_mappings"`
	Revision          *int              `json:"revision"`
	CSRFToken         string            `json:"csrf_token"`
	OwnerToken        string            `json:"owner_token"`
	Mappings          []outboundMapping `json:"mappings"`
	ExportEnabled     *bool             `json:"export_enabled"`
	DryRun            *bool             `json:"dry_run"`
	UseFirstPlexMatch *bool             `json:"use_first_plex_match"`
}

type adminSyncConfigResponse struct {
	Revision            int                `json:"revision"`
	MappingReview       bool               `json:"mapping_review"`
	LastWriteAt         *time.Time         `json:"last_write_at,omitempty"`
	Configured          bool               `json:"configured"`
	ServerName          string             `json:"server_name,omitempty"`
	Mappings            []adminMappingView `json:"mappings"`
	Status              string             `json:"status"`
	ExportEnabled       bool               `json:"export_enabled"`
	DryRun              bool               `json:"dry_run"`
	UseFirstPlexMatch   bool               `json:"use_first_plex_match"`
	SiloAPIKeySet       bool               `json:"silo_api_key_set"`
	Activity            []activityEntry    `json:"activity"`
	EventsReceived      int64              `json:"events_received"`
	EventsApplied       int64              `json:"events_applied"`
	EventsSkipped       int64              `json:"events_skipped"`
	LastEventAt         *time.Time         `json:"last_event_at,omitempty"`
	LastSkipReason      string             `json:"last_skip_reason,omitempty"`
	ServerID            string             `json:"server_id,omitempty"`
	ConnectionCheckedAt *time.Time         `json:"connection_checked_at,omitempty"`
	ConnectionError     string             `json:"connection_error,omitempty"`
	SiloAPIOrigin       string             `json:"silo_api_origin"`
}

func safeAdminMappings(mappings []outboundMapping) []adminMappingView {
	out := make([]adminMappingView, 0, len(mappings))
	for _, mapping := range mappings {
		kind := mapping.PlexAccountType
		if kind == "" {
			kind = "shared"
		}
		out = append(out, adminMappingView{
			UserID: mapping.UserID, ProfileID: mapping.ProfileID, PlexAccountID: mapping.PlexAccountID,
			PlexAccountType: kind, PlexHomePINSet: mapping.PlexHomePIN != "",
		})
	}
	return out
}

func (s *Server) saveAdminSyncConfig(ctx context.Context, input adminSyncConfigRequest) error {
	stateBeforeSave, stateErr := s.readAdminSyncState(ctx)
	if stateErr != nil {
		return errors.New("could not read Plex configuration")
	}
	checkRevision := func(state *adminSyncState) error {
		if state.SettingsRevision != stateBeforeSave.SettingsRevision ||
			(input.InboundMappings != nil || input.InboundRevision != nil) && state.Inbound.Revision != stateBeforeSave.Inbound.Revision ||
			input.Revision != nil && *input.Revision != state.SettingsRevision ||
			input.InboundRevision != nil && *input.InboundRevision != state.Inbound.Revision {
			return errSettingsConflict
		}
		return nil
	}
	if err := checkRevision(&stateBeforeSave); err != nil {
		return err
	}
	if input.InboundMappings != nil {
		if input.Revision == nil || input.InboundRevision == nil {
			return errors.New("reload the profile mappings before saving")
		}
		if stateBeforeSave.Inbound.Enabled && len(input.InboundMappings) == 0 {
			return errors.New("turn off Plex → Silo before removing its last mapping")
		}
	}
	var provisioned []string
	prepareInbound := func() error {
		if input.InboundMappings == nil {
			return nil
		}
		var err error
		input.InboundMappings, err = s.prepareInboundMappings(ctx, stateBeforeSave, input.InboundMappings, &provisioned)
		return err
	}
	commit := func(update func(*adminSyncState) error) error {
		err := s.updateAdminSyncState(ctx, update)
		if err != nil {
			s.revokeUnusedInboundKeys(ctx, provisioned)
			return err
		}
		if err == nil {
			s.revokePendingInboundKeys(ctx)
		}
		return err
	}
	applyInbound := func(state *adminSyncState) {
		if input.InboundMappings != nil {
			s.queueInboundKeyRevocations(state, s.unusedInboundKeys(state.Inbound.Rows, input.InboundMappings))
			state.Inbound.Rows = input.InboundMappings
			state.Inbound.Revision++
		}
		pruneWatchSyncKeys(state)
	}

	if input.Mappings == nil && input.OwnerToken == "" {
		if err := prepareInbound(); err != nil {
			return err
		}
		return commit(func(state *adminSyncState) error {
			if err := checkRevision(state); err != nil {
				return err
			}
			if err := applySettingsFlags(state, input); err != nil {
				return err
			}
			if settingsFlagsChanged(input) {
				state.SettingsRevision++
			}
			applyInbound(state)
			return nil
		})
	}
	if input.Mappings == nil {
		input.Mappings = stateBeforeSave.Mappings
	}
	if strings.TrimSpace(input.OwnerToken) == "" {
		input.OwnerToken = stateBeforeSave.OwnerToken
	}
	if strings.TrimSpace(input.OwnerToken) == "" {
		return errors.New("authorization from the Plex server owner is required")
	}
	serverURL := stateBeforeSave.ServerURL
	if serverURL == "" {
		s.globalMu.RLock()
		serverURL = s.serverURL
		s.globalMu.RUnlock()
	}
	owner := plexAccount{token: strings.TrimSpace(input.OwnerToken), url: serverURL}
	if owner.url == "" || s.identity(ctx, &owner) != nil || owner.pmsToken == "" {
		return errors.New("owner authorization does not grant access to the configured Plex server")
	}
	normalized, err := s.validateOutgoingMappings(ctx, owner, stateBeforeSave.Mappings, input.Mappings)
	if err != nil {
		return err
	}
	input.Mappings = normalized
	if err := prepareInbound(); err != nil {
		return err
	}
	return commit(func(state *adminSyncState) error {
		if err := checkRevision(state); err != nil {
			return err
		}
		state.OwnerToken = strings.TrimSpace(input.OwnerToken)
		state.ServerURL = serverURL
		state.Mappings = input.Mappings
		applyInbound(state)
		state.MappingReview = false
		state.SettingsRevision++
		if err := applySettingsFlags(state, input); err != nil {
			return err
		}
		state.Status = "Settings saved."
		return nil
	})
}

func adminExportEnabled(state adminSyncState) bool {
	// Existing installations predate this setting; preserve their previous
	// behavior until an administrator explicitly turns the export off.
	return state.ExportEnabled == nil || *state.ExportEnabled
}
