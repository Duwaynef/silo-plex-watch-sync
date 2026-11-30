package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type watchSyncKeyRequest struct {
	CSRFToken       string `json:"csrf_token"`
	Action          string `json:"action"`
	UserID          string `json:"user_id"`
	ProfileID       string `json:"profile_id"`
	PlexAccountID   string `json:"plex_account_id"`
	PlexAccountType string `json:"plex_account_type"`
	Revision        int    `json:"revision"`
}

type watchSyncResyncRequest struct {
	CSRFToken       string `json:"csrf_token"`
	UserID          string `json:"user_id"`
	ProfileID       string `json:"profile_id"`
	PlexAccountID   string `json:"plex_account_id"`
	PlexAccountType string `json:"plex_account_type"`
	Revision        int    `json:"revision"`
}

// handleAdminWatchSyncKey creates or revokes the opaque API key the Silo host
// uses for its native watch-sync connection to one mapped Plex account.
func (s *Server) handleAdminWatchSyncKey(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var input watchSyncKeyRequest
	if json.Unmarshal(req.GetBody(), &input) != nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid watch-sync key request."})
	}
	kind := strings.TrimSpace(input.PlexAccountType)
	if kind == "" {
		kind = "shared"
	}
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Plex configuration is unavailable."})
	}
	var mapping outboundMapping
	found := false
	for _, candidate := range state.Mappings {
		candidateKind := strings.TrimSpace(candidate.PlexAccountType)
		if candidateKind == "" {
			candidateKind = "shared"
		}
		if candidate.UserID == input.UserID && candidate.ProfileID == input.ProfileID &&
			candidate.PlexAccountID == input.PlexAccountID && candidateKind == kind {
			mapping, found = candidate, true
			break
		}
	}
	if !found {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Save this Plex account mapping before creating a watch-sync key."})
	}
	if state.OwnerToken == "" || state.ServerURL == "" {
		if strings.TrimSpace(input.Action) != "revoke" {
			return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Connect Plex before creating a watch-sync key."})
		}
	}
	switch strings.TrimSpace(input.Action) {
	case "create", "rotate":
		target, err := s.resolveMappedAccount(ctx, state.OwnerToken, mapping, state.ServerURL)
		if err != nil {
			return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "The Plex account could not be verified: " + safeActivityMessage(err)})
		}
		if state.ServerID != "" && target.machineID != state.ServerID {
			return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "The Plex server identity differs from the saved connection."})
		}
		raw, revision, err := s.issueWatchSyncKey(ctx, mapping, input.Revision)
		if err != nil {
			if errors.Is(err, errSettingsConflict) {
				return jsonHTTP(http.StatusConflict, map[string]string{"error": err.Error()})
			}
			return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "The watch-sync key could not be saved: " + safeActivityMessage(err)})
		}
		return jsonHTTP(http.StatusOK, map[string]any{
			"key": raw, "account": target.username, "revision": revision,
		})
	case "revoke":
		revision, err := s.revokeWatchSyncKey(ctx, mapping, input.Revision)
		if err != nil {
			if errors.Is(err, errSettingsConflict) {
				return jsonHTTP(http.StatusConflict, map[string]string{"error": err.Error()})
			}
			return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "The watch-sync key could not be revoked."})
		}
		return jsonHTTP(http.StatusOK, map[string]any{"status": "revoked", "revision": revision})
	default:
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Unknown watch-sync key action."})
	}
}

// handleAdminWatchSyncResync schedules one complete Plex snapshot for a single
// watch-sync connection. The nonce makes the request retry-safe: the flag is
// cleared only when Silo sends back the cursor produced by the snapshot.
func (s *Server) handleAdminWatchSyncResync(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var input watchSyncResyncRequest
	if json.Unmarshal(req.GetBody(), &input) != nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid full-resync request."})
	}
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Plex configuration is unavailable."})
	}
	mapping, ok := findWatchSyncMapping(state, input.UserID, input.ProfileID, input.PlexAccountID, input.PlexAccountType)
	if !ok {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Save this Plex account mapping before forcing a full resync."})
	}
	hash, found := watchSyncKeyForMapping(state, mapping)
	if !found {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Create and connect this profile's watch-sync key before forcing a full resync."})
	}
	nonce, err := randomConnectionScope()
	if err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "The full-resync marker could not be generated."})
	}
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	err = s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
		if input.Revision != 0 && current.SettingsRevision != input.Revision {
			return errSettingsConflict
		}
		key, ok := current.WatchSyncKeys[hash]
		if !ok {
			return errWatchSyncKeyUnknown
		}
		key.ForceSnapshot = nonce
		current.WatchSyncKeys[hash] = key
		return nil
	})
	if err != nil {
		if errors.Is(err, errSettingsConflict) {
			return jsonHTTP(http.StatusConflict, map[string]string{"error": err.Error()})
		}
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "The full-resync request could not be saved."})
	}
	return jsonHTTP(http.StatusOK, map[string]string{"status": "scheduled"})
}

func findWatchSyncMapping(state adminSyncState, userID, profileID, plexAccountID, plexAccountType string) (outboundMapping, bool) {
	kind := strings.TrimSpace(plexAccountType)
	if kind == "" {
		kind = "shared"
	}
	for _, candidate := range state.Mappings {
		candidateKind := strings.TrimSpace(candidate.PlexAccountType)
		if candidateKind == "" {
			candidateKind = "shared"
		}
		if candidate.UserID == userID && candidate.ProfileID == profileID &&
			candidate.PlexAccountID == plexAccountID && candidateKind == kind {
			return candidate, true
		}
	}
	return outboundMapping{}, false
}

func (s *Server) clearWatchSyncForceSnapshot(ctx context.Context, raw string) error {
	hash := watchSyncKeyHash(strings.TrimSpace(raw))
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		key, found := state.WatchSyncKeys[hash]
		if !found || key.ForceSnapshot == "" {
			return nil
		}
		key.ForceSnapshot = ""
		state.WatchSyncKeys[hash] = key
		return nil
	})
}
