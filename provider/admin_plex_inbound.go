package provider

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type inboundMapping struct {
	Aliases        []string `json:"aliases,omitempty"`
	PlexID         string   `json:"plex_id"`
	SiloID         string   `json:"silo_id"`
	ProfileID      string   `json:"profile_id,omitempty"`
	WriteKey       string   `json:"write_key,omitempty"`
	WriteKeyOrigin string   `json:"write_key_origin,omitempty"`
	WriteKeyID     string   `json:"write_key_id,omitempty"`
	Receiver       string   `json:"receiver,omitempty"`
}

type plexInboundSettings struct {
	Enabled bool             `json:"enabled"`
	Secret  string           `json:"secret,omitempty"`
	Rows    []inboundMapping `json:"rows"`
	// Revision changes on every save so two admin sessions cannot silently
	// overwrite each other's incoming mappings.
	Revision int `json:"revision,omitempty"`
	// LastDeliveryAt is the last authenticated delivery from Plex, whether or
	// not it produced a write. It proves the URL is registered in Plex.
	LastDeliveryAt *time.Time `json:"last_delivery_at,omitempty"`
	// GeneratedAt is when the current URL was generated or replaced.
	GeneratedAt *time.Time `json:"generated_at,omitempty"`
}

// errInboundConflict reports an incoming save based on an outdated revision.
var errInboundConflict = errors.New("incoming mappings changed in another session")

type inboundSettingsRequest struct {
	// Action is "generate" (create the URL once), "rotate" (replace it),
	// or empty to save the enabled switch and the mappings. Generating or
	// replacing the URL never touches mappings, and saving keeps the URL.
	Action   string           `json:"action"`
	Rotate   bool             `json:"rotate"`
	Enabled  bool             `json:"enabled"`
	Revision *int             `json:"revision"`
	Rows     []inboundMapping `json:"rows"`
}

func (s *Server) managePlexInbound(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Webhook settings are unavailable."})
	}
	settings := state.Inbound
	if req.GetMethod() == http.MethodGet {
		rows := make([]inboundMapping, 0, len(settings.Rows))
		for _, row := range settings.Rows {
			row.Receiver = ""
			row.WriteKey = ""
			row.WriteKeyID = ""
			row.WriteKeyOrigin = ""
			row.Aliases = nil
			rows = append(rows, row)
		}
		settings.Rows = rows
		return jsonHTTP(http.StatusOK, struct {
			plexInboundSettings
			PendingRevocations int    `json:"pending_revocations"`
			RevocationError    string `json:"revocation_error,omitempty"`
		}{settings, len(state.PendingInboundKeyRevocations), state.InboundRevocationError})
	}

	var input inboundSettingsRequest
	if json.Unmarshal(req.GetBody(), &input) != nil || len(input.Rows) > 200 {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Invalid webhook settings."})
	}
	if input.Rotate {
		input.Action = "rotate"
	}
	switch input.Action {
	case "generate", "rotate":
		if input.Action == "rotate" || settings.Secret == "" {
			secret, err := randomConnectionScope()
			if err != nil {
				return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "Could not generate the Plex webhook URL."})
			}
			now := s.now().UTC()
			if err := s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
				if input.Action == "rotate" || current.Inbound.Secret == "" {
					current.Inbound.Secret = secret
					current.Inbound.GeneratedAt = &now
					current.Inbound.LastDeliveryAt = nil
				}
				return nil
			}); err != nil {
				return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Could not save the webhook URL."})
			}
		}
		return jsonHTTP(http.StatusOK, map[string]string{"status": "Webhook URL ready."})
	case "retry_revocations":
		s.revokePendingInboundKeys(ctx)
		return jsonHTTP(http.StatusOK, map[string]string{"status": "Revocation attempt completed."})
	case "", "save_options":
	default:
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Unknown webhook action."})
	}
	if input.Revision != nil && *input.Revision != settings.Revision {
		return jsonHTTP(http.StatusConflict, map[string]any{"error": errInboundConflict.Error(), "conflict": true})
	}
	settings.Enabled = input.Enabled
	var provisioned []string
	if settings.Enabled && (state.ServerID == "" || state.OwnerToken == "" || (input.Action != "save_options" && len(input.Rows) == 0)) {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Connect or reconnect Plex and save at least one incoming mapping first."})
	}
	if input.Action != "save_options" {
		settings.Rows, err = s.prepareInboundMappings(ctx, state, input.Rows, &provisioned)
		if err != nil {
			return jsonHTTP(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	}
	if settings.Enabled && (state.ServerID == "" || state.OwnerToken == "" || len(settings.Rows) == 0) {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Connect or reconnect Plex and save at least one incoming mapping first."})
	}
	connectionRevision := state.SettingsRevision
	settings.Revision++
	if err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		if state.Inbound.Revision != settings.Revision-1 || state.SettingsRevision != connectionRevision {
			return errInboundConflict
		}
		// Keep URL and delivery facts that may have changed since the read.
		settings.Secret, settings.GeneratedAt, settings.LastDeliveryAt = state.Inbound.Secret, state.Inbound.GeneratedAt, state.Inbound.LastDeliveryAt
		s.queueInboundKeyRevocations(state, s.unusedInboundKeys(state.Inbound.Rows, settings.Rows))
		state.Inbound = settings
		pruneWatchSyncKeys(state)
		return nil
	}); err != nil {
		s.revokeUnusedInboundKeys(ctx, provisioned)
		if errors.Is(err, errInboundConflict) {
			return jsonHTTP(http.StatusConflict, map[string]any{"error": err.Error(), "conflict": true})
		}
		return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"error": "Could not save webhook settings."})
	}
	s.revokePendingInboundKeys(ctx)
	return jsonHTTP(http.StatusOK, map[string]any{"status": "Incoming settings saved.", "revision": settings.Revision})
}

func (s *Server) prepareInboundMappings(ctx context.Context, state adminSyncState, rows []inboundMapping, provisioned *[]string) ([]inboundMapping, error) {
	if len(rows) > 200 {
		return nil, errors.New("the 200-mapping limit has been exceeded")
	}
	var directory []plexAccountChoice
	var err error
	if len(rows) > 0 {
		directory, err = s.listAdminPlexAccounts(ctx, state.OwnerToken, state.ServerURL)
		if err != nil {
			return nil, errors.New("could not verify the Plex account directory")
		}
	}
	previous := make(map[string]inboundMapping, len(state.Inbound.Rows))
	for _, row := range state.Inbound.Rows {
		if row.WriteKey != "" {
			previous[row.SiloID] = row
		}
	}
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		row := &rows[i]
		plexID, plexErr := strconv.ParseInt(row.PlexID, 10, 64)
		siloID, siloErr := strconv.ParseInt(row.SiloID, 10, 64)
		if plexErr != nil || siloErr != nil || plexID < 1 || siloID < 1 ||
			row.PlexID != strconv.FormatInt(plexID, 10) || row.SiloID != strconv.FormatInt(siloID, 10) {
			return nil, errors.New("choose one Silo account for each distinct Plex account")
		}
		row.Aliases = nil
		for _, plexAccount := range directory {
			if plexAccount.AccountID == row.PlexID {
				row.Aliases = plexAccount.AccountIDs
				break
			}
		}
		if len(row.Aliases) == 0 {
			return nil, errors.New("choose an available Plex account for each mapping")
		}
		for _, id := range uniqueStrings(append([]string{row.PlexID}, row.Aliases...)) {
			if seen[id] {
				return nil, errors.New("a Plex account can have only one destination")
			}
			seen[id] = true
		}
		row.Receiver = ""
		row.WriteKey = ""
		row.WriteKeyID = ""
		row.WriteKeyOrigin = ""
		if err := s.verifyInboundProfile(ctx, row.SiloID, row.ProfileID); err != nil {
			return nil, errors.New(err.Error())
		}
	}
	for i := range rows {
		row := &rows[i]
		if prior, exists := previous[row.SiloID]; exists && (prior.WriteKeyOrigin == "" || prior.WriteKeyOrigin == s.configuredSiloAPIOrigin()) {
			row.WriteKey, row.WriteKeyID, row.WriteKeyOrigin = prior.WriteKey, prior.WriteKeyID, prior.WriteKeyOrigin
		}
		if row.WriteKey == "" {
			row.WriteKey, row.WriteKeyID, err = s.createInboundWriteKey(ctx, row.SiloID)
			if err != nil {
				s.revokeUnusedInboundKeys(ctx, *provisioned)
				return nil, err
			}
			row.WriteKeyOrigin = s.configuredSiloAPIOrigin()
			*provisioned = append(*provisioned, row.WriteKeyID)
			previous[row.SiloID] = *row
		}
	}
	return rows, nil
}

// checkPlexWebhooks reads the webhook list Plex keeps for the server owner and
// reports, without returning any URL, whether this plugin's URL is registered
// and whether Silo's native receiver is registered too. The list endpoint is
// what Plex Web uses; it is undocumented, so failures are reported as unknown.
func (s *Server) checkPlexWebhooks(ctx context.Context) *pluginv1.HandleHTTPResponse {
	state, err := s.readAdminSyncState(ctx)
	if err != nil || state.OwnerToken == "" {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Connect Plex first."})
	}
	var raw json.RawMessage
	if err := s.request(ctx, http.MethodGet, s.plexTVBase+"/api/v2/user/webhooks", state.OwnerToken, nil, nil, &raw); err != nil {
		message := "Plex did not return its webhook list. Check it in Plex Web → Settings → Webhooks."
		var status *statusError
		if errors.As(err, &status) && (status.status == http.StatusForbidden || status.status == http.StatusUnauthorized) {
			message = "Plex refused to list webhooks. Webhooks require Plex Pass on the server owner account."
		}
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": message})
	}
	var urls []string
	var objects []struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &objects) == nil {
		for _, entry := range objects {
			urls = append(urls, entry.URL)
		}
	} else if json.Unmarshal(raw, &urls) != nil {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Plex returned a webhook list in an unexpected format. Check it in Plex Web → Settings → Webhooks."})
	}
	result := struct {
		Total      int  `json:"total"`
		Registered bool `json:"registered"`
		Outdated   int  `json:"outdated"`
		NativeSilo int  `json:"native_silo"`
	}{Total: len(urls)}
	for _, entry := range urls {
		parsed, err := url.Parse(strings.TrimSpace(entry))
		if err != nil {
			continue
		}
		switch {
		case strings.HasSuffix(parsed.Path, plexInboundPath):
			if state.Inbound.Secret != "" && subtle.ConstantTimeCompare([]byte(parsed.Query().Get("key")), []byte(state.Inbound.Secret)) == 1 {
				result.Registered = true
			} else {
				result.Outdated++
			}
		case strings.Contains(parsed.Path, siloReceiverPath):
			result.NativeSilo++
		}
	}
	return jsonHTTP(http.StatusOK, result)
}
