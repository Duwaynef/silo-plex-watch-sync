package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"
)

// Handle dispatches Silo HTTP routes and enforces admin access and CSRF checks.
func (s *Server) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (response *pluginv1.HandleHTTPResponse, handlerErr error) {
	ctx, started := s.beginOperation(ctx, "admin_http", "admin_route")
	defer func() {
		outcome := "completed"
		if handlerErr != nil {
			outcome = "failed"
		}
		s.finishOperation(ctx, "admin_http", started, outcome, handlerErr)
	}()
	if req == nil {
		return jsonHTTP(http.StatusForbidden, map[string]string{"error": "admin access required"}), nil
	}
	if req.GetMethod() == http.MethodPost && req.GetPath() == plexInboundPath {
		return s.receivePlexInbound(ctx, req), nil
	}
	viewer, ok := httproute.ViewerOf(req)
	if !ok || !viewer.Admin {
		return jsonHTTP(http.StatusForbidden, map[string]string{"error": "admin access required"}), nil
	}
	path := strings.TrimRight(req.GetPath(), "/")
	if req.GetMethod() == http.MethodPost && strings.HasPrefix(path, "/admin/plex-sync/") && !s.validAdminCSRFPayload(viewer.UserID, req.GetBody()) {
		return jsonHTTP(http.StatusForbidden, map[string]string{"error": "admin request token is invalid"}), nil
	}
	switch {
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync/logs":
		return s.handleAdminLogs(), nil
	case path == "/admin/plex-sync/inbound" && (req.GetMethod() == http.MethodGet || req.GetMethod() == http.MethodPost):
		return s.managePlexInbound(ctx, req), nil
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync":
		return s.handleAdminPage(viewer.UserID, viewer.Theme), nil
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync/config":
		return s.handleAdminConfigGet(ctx), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/silo-api":
		return s.handleAdminSiloAPI(ctx, req), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/auth/start":
		return s.startAdminPlexAuth(ctx, viewer.UserID), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/auth/poll":
		return s.handleAdminAuthPoll(ctx, req, viewer.UserID), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/auth/select-server":
		return s.handleAdminAuthSelectServer(ctx, req, viewer.UserID), nil
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync/profiles":
		return s.handleAdminProfiles(ctx), nil
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync/plex-accounts":
		return s.handleAdminPlexAccounts(ctx), nil
	case req.GetMethod() == http.MethodGet && path == "/admin/plex-sync/plex-webhooks":
		return s.checkPlexWebhooks(ctx), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/connection/check":
		return s.handleAdminConnectionCheck(ctx), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/connection/disconnect":
		return s.handleAdminDisconnect(ctx), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/activity/clear":
		return s.handleAdminActivityClear(ctx), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/config":
		return s.handleAdminConfigSave(ctx, req), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/watch-key":
		return s.handleAdminWatchSyncKey(ctx, req), nil
	case req.GetMethod() == http.MethodPost && path == "/admin/plex-sync/watch-resync":
		return s.handleAdminWatchSyncResync(ctx, req), nil
	default:
		return jsonHTTP(http.StatusNotFound, map[string]string{"error": "not found"}), nil
	}
}

func (s *Server) handleAdminLogs() *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Headers: map[string]string{
		"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store",
		"Content-Disposition": "attachment; filename=plex-sync-plugin.log",
	}, Body: []byte(s.logBuffer.String())}
}

func (s *Server) handleAdminPage(userID int, theme string) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Headers: map[string]string{"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store"}, Body: []byte(adminSyncPageText(s.adminCSRFToken(userID), theme))}
}

func (s *Server) handleAdminConfigGet(ctx context.Context) *pluginv1.HandleHTTPResponse {
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "configuration could not be read"})
	}
	serverKeySet := s.configuredSiloAPIKey() != ""
	// Rows written before result codes existed are classified on read.
	activity := make([]activityEntry, len(state.Activity))
	for index, row := range state.Activity {
		classifyLegacyActivity(&row)
		activity[index] = row
	}
	mappings := safeAdminMappings(state.Mappings)
	for index, mapping := range state.Mappings {
		if index < len(mappings) {
			if hash, found := watchSyncKeyForMapping(state, mapping); found {
				mappings[index].WatchSyncKeySet = true
				key := state.WatchSyncKeys[hash]
				if !key.LastExchangedAt.IsZero() {
					lastExchanged := key.LastExchangedAt
					mappings[index].WatchSyncLastExchangedAt = &lastExchanged
				}
				if summary, found := state.RemoteStateImports[watchSyncSummaryKey(key)]; found {
					mappings[index].WatchSyncImport = &summary
				}
			}
		}
	}
	return jsonHTTP(http.StatusOK, adminSyncConfigResponse{
		Revision: state.SettingsRevision, MappingReview: state.MappingReview, LastWriteAt: state.LastWriteAt,
		Configured: state.OwnerToken != "" && state.ServerURL != "", ServerName: state.ServerName,
		Mappings: mappings, Status: state.Status, ExportEnabled: adminExportEnabled(state),
		DryRun: state.DryRun, UseFirstPlexMatch: state.UseFirstPlexMatch, SiloAPIKeySet: serverKeySet || state.SiloAPIKey != "", Activity: activity,
		EventsReceived: state.EventsReceived, EventsApplied: state.EventsApplied, EventsSkipped: state.EventsSkipped,
		LastEventAt: state.LastEventAt, LastSkipReason: state.LastSkipReason,
		ServerID: state.ServerID, ConnectionCheckedAt: state.ConnectionCheckedAt, ConnectionError: state.ConnectionError,
		SiloAPIOrigin: s.configuredSiloAPIOrigin(),
	})
}

func (s *Server) handleAdminSiloAPI(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var input adminSiloAPIRequest
	if err := json.Unmarshal(req.GetBody(), &input); err != nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid Silo API request."})
	}
	if input.Path == "/admin/sessions" {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Silo API path is not allowed"})
	}
	body, contentType, status, err := s.proxyAdminSiloAPI(ctx, input.Path, input.Query)
	if err != nil {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Headers: map[string]string{"Content-Type": contentType, "Cache-Control": "no-store"}, Body: body}
}

func (s *Server) handleAdminAuthPoll(ctx context.Context, req *pluginv1.HandleHTTPRequest, userID int) *pluginv1.HandleHTTPResponse {
	input, err := parseAdminPlexAuthRequest(req.GetBody())
	if err != nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid Plex authorization request."})
	}
	return s.pollAdminPlexAuth(ctx, userID, input.FlowID)
}

func (s *Server) handleAdminAuthSelectServer(ctx context.Context, req *pluginv1.HandleHTTPRequest, userID int) *pluginv1.HandleHTTPResponse {
	input, err := parseAdminPlexAuthRequest(req.GetBody())
	if err != nil || input.ServerID == "" {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid Plex server selection."})
	}
	return s.selectAdminPlexServer(ctx, userID, input.FlowID, input.ServerID)
}

func (s *Server) handleAdminProfiles(ctx context.Context) *pluginv1.HandleHTTPResponse {
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "profile list could not be read"})
	}
	profiles := state.Profiles
	if profiles == nil {
		profiles = []siloProfile{}
	}
	return jsonHTTP(http.StatusOK, profiles)
}

func (s *Server) handleAdminPlexAccounts(ctx context.Context) *pluginv1.HandleHTTPResponse {
	state, err := s.readAdminSyncState(ctx)
	if err != nil || state.OwnerToken == "" {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Plex is not configured"})
	}
	accounts, err := s.listAdminPlexAccounts(ctx, state.OwnerToken, state.ServerURL)
	if err != nil {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Plex invited accounts are unavailable"})
	}
	return jsonHTTP(http.StatusOK, accounts)
}

func (s *Server) handleAdminConnectionCheck(ctx context.Context) *pluginv1.HandleHTTPResponse {
	state, err := s.readAdminSyncState(ctx)
	if err != nil || state.OwnerToken == "" || state.ServerURL == "" {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Connect a Plex server first."})
	}
	owner := plexAccount{token: state.OwnerToken, url: state.ServerURL}
	var sections plexContainer
	failure := ""
	if err := s.identity(ctx, &owner); err != nil {
		failure = "Plex rejected the saved authorization. Reconnect Plex."
		var status *statusError
		if !errors.As(err, &status) {
			failure = "plex.tv could not be reached. Check the plugin host's network, then test again."
		}
	} else if owner.pmsToken == "" || (state.ServerID != "" && owner.machineID != state.ServerID) {
		failure = "The authorized Plex account no longer has access to the saved server. Reconnect Plex or change server."
	} else if s.request(ctx, http.MethodGet, owner.url+"/library/sections", owner.pmsToken, nil, nil, &sections) != nil {
		failure = "The Plex server did not answer at its saved address. Check that it is online, then test again."
	}
	now := s.now().UTC()
	s.adminWrites.Lock()
	saveErr := s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
		if current.SettingsRevision != state.SettingsRevision || current.OwnerToken != state.OwnerToken || current.ServerURL != state.ServerURL {
			return errSettingsConflict
		}
		current.ConnectionError = failure
		if failure == "" {
			current.ConnectionCheckedAt = &now
		}
		return nil
	})
	s.adminWrites.Unlock()
	if errors.Is(saveErr, errSettingsConflict) {
		return jsonHTTP(http.StatusConflict, map[string]string{"error": "The Plex connection changed during verification."})
	}
	if saveErr != nil {
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Could not save the connection verification."})
	}
	if failure != "" {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": failure})
	}
	return jsonHTTP(http.StatusOK, map[string]any{"status": "Connection verified.", "checked_at": now})
}

func (s *Server) handleAdminDisconnect(ctx context.Context) *pluginv1.HandleHTTPResponse {
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		state.OwnerToken = ""
		state.ConnectionCheckedAt = nil
		state.ConnectionError = ""
		state.Inbound.Enabled = false
		state.MappingReview = len(state.Mappings) > 0
		state.ExportEnabled = new(bool)
		state.DryRun = false
		state.UseFirstPlexMatch = false
		state.SettingsRevision++
		state.Status = "Plex disconnected."
		return nil
	})
	if err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "Could not disconnect Plex."})
	}
	return jsonHTTP(http.StatusOK, map[string]string{"status": "Plex disconnected."})
}

func (s *Server) handleAdminConfigSave(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var input adminSyncConfigRequest
	if err := json.Unmarshal(req.GetBody(), &input); err != nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "invalid configuration"})
	}
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	if err := s.saveAdminSyncConfig(ctx, input); err != nil {
		if errors.Is(err, errSettingsConflict) {
			return jsonHTTP(http.StatusConflict, map[string]any{"error": err.Error(), "conflict": true})
		}
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return jsonHTTP(http.StatusOK, map[string]string{"status": "Settings saved."})
}

func (s *Server) handleAdminActivityClear(ctx context.Context) *pluginv1.HandleHTTPResponse {
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	if err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		state.Activity = nil
		return nil
	}); err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "activity could not be cleared"})
	}
	return jsonHTTP(http.StatusOK, map[string]string{"status": "Activity cleared."})
}

func jsonHTTP(status int, value any) *pluginv1.HandleHTTPResponse {
	body, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"response encoding failed"}`)
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Headers: map[string]string{"Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store"}, Body: body}
}
