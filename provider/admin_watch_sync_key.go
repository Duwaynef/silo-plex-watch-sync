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
