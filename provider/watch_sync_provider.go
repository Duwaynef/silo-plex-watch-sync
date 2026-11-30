package provider

import (
	"context"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func (s *Server) watchSyncPlexAccount(ctx context.Context, state adminSyncState, key watchSyncKey, mapping outboundMapping) (plexAccount, *pluginv1.WatchSyncFault) {
	if strings.TrimSpace(state.OwnerToken) == "" {
		return plexAccount{}, invalidCredential("Plex is not connected.")
	}
	target, err := s.resolveMappedAccount(ctx, state.OwnerToken, mapping, state.ServerURL)
	if err != nil {
		return plexAccount{}, faultFor(err)
	}
	if state.ServerID != "" && target.machineID != state.ServerID {
		return plexAccount{}, invalidCredential("The Plex server identity differs from the saved connection.")
	}
	return target, nil
}

func watchSyncAccount(key watchSyncKey, target plexAccount) *pluginv1.WatchSyncAccount {
	name := strings.TrimSpace(target.username)
	if name == "" {
		name = "Plex account " + key.PlexAccountID
	}
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: "plex:" + key.PlexAccountID,
		Username:        name,
		DisplayName:     name,
	}
}

func permanentFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, SafeMessage: message}
}

var _ pluginv1.WatchSyncProviderServer = (*Server)(nil)

// ExchangeAPIKey validates the per-mapping key created on the plugin admin page
// and returns the Plex account identity Silo shows on the watch-sync
// connection.
func (s *Server) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	state, key, mapping, err := s.lookupWatchSyncKey(ctx, req.GetApiKey())
	if err != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: invalidCredential("Unknown or revoked Plex watch-sync key.")}, nil
	}
	target, fault := s.watchSyncPlexAccount(ctx, state, key, mapping)
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	if err := s.markWatchSyncKeyExchanged(ctx, req.GetApiKey(), s.now()); err != nil {
		s.logger.WarnContext(ctx, "Plex watch-sync key exchange could not be recorded", "component", "watch_sync", "operation", "exchange_api_key", "plex_account_id", key.PlexAccountID, "silo_user_id", key.UserID, "silo_profile_id", key.ProfileID, "error", safeDiagnosticCause(err.Error()))
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken: strings.TrimSpace(req.GetApiKey()),
			TokenType:   "Bearer",
		},
		Account: watchSyncAccount(key, target),
	}, nil
}

// InitAuthorize and ExchangeCode exist because the host interface requires
// them; this provider advertises API-key authentication only.
func (s *Server) InitAuthorize(context.Context, *pluginv1.WatchSyncInitAuthorizeRequest) (*pluginv1.WatchSyncInitAuthorizeResponse, error) {
	return &pluginv1.WatchSyncInitAuthorizeResponse{Fault: &pluginv1.WatchSyncFault{
		Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, SafeMessage: "Plex watch sync uses an API key created in the Plex Watch Sync admin page.",
	}}, nil
}

func (s *Server) ExchangeCode(context.Context, *pluginv1.WatchSyncExchangeCodeRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return &pluginv1.WatchSyncCredentialResponse{Fault: &pluginv1.WatchSyncFault{
		Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT, SafeMessage: "Plex watch sync uses an API key created in the Plex Watch Sync admin page.",
	}}, nil
}

// RefreshCredentials is a no-op: the admin-issued key does not expire.
func (s *Server) RefreshCredentials(context.Context, *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return &pluginv1.WatchSyncCredentialResponse{}, nil
}

func (s *Server) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	state, key, mapping, err := s.lookupWatchSyncKey(ctx, req.GetContext().GetCredentials().GetAccessToken())
	if err != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: invalidCredential("Unknown or revoked Plex watch-sync key.")}, nil
	}
	target, fault := s.watchSyncPlexAccount(ctx, state, key, mapping)
	if fault != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: fault}, nil
	}
	if err := s.markWatchSyncKeyExchanged(ctx, req.GetContext().GetCredentials().GetAccessToken(), s.now()); err != nil {
		s.logger.WarnContext(ctx, "Plex watch-sync key use could not be recorded", "component", "watch_sync", "operation", "get_account", "plex_account_id", key.PlexAccountID, "silo_user_id", key.UserID, "silo_profile_id", key.ProfileID, "error", safeDiagnosticCause(err.Error()))
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: watchSyncAccount(key, target)}, nil
}
