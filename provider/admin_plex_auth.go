package provider

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const adminPlexAuthLifetime = 10 * time.Minute

type plexPin struct {
	ID        int    `json:"id"`
	Code      string `json:"code"`
	AuthToken string `json:"authToken"`
	ExpiresIn int    `json:"expiresIn"`
}

type adminPlexAuthFlow struct {
	AdminID   int
	PinID     int
	PinCode   string
	ExpiresAt time.Time
	Token     string
	Servers   []adminPlexServer
}

type adminPlexServer struct {
	ID       string
	Name     string
	Resource plexResource
}

type adminPlexServerChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type adminPlexAuthRequest struct {
	CSRFToken string `json:"csrf_token"`
	FlowID    string `json:"flow_id"`
	ServerID  string `json:"server_id"`
}

// startAdminPlexAuth starts the same Plex PIN authorization flow used by
// Silo Plex Sign-On. The PIN and resulting token stay on the server.
func (s *Server) startAdminPlexAuth(ctx context.Context, adminID int) *pluginv1.HandleHTTPResponse {
	form := url.Values{"strong": {"true"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.plexTVBase+"/api/v2/pins", strings.NewReader(form.Encode()))
	if err != nil {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Could not start Plex authorization."})
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Plex-Client-Identifier", plexClientIdentifier)
	req.Header.Set("X-Plex-Product", plexProduct)
	req.Header.Set("X-Plex-Version", "1")
	started := time.Now()
	response, err := s.http.Do(req)
	if err != nil {
		s.logHTTP(ctx, "plex", "admin_pin_authorization", req, 0, 0, started, err)
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Plex authorization service is unavailable."})
	}
	defer response.Body.Close()
	var pin plexPin
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
	decodeErr := json.Unmarshal(body, &pin)
	var requestErr error
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		requestErr = &statusError{status: response.StatusCode}
	} else if readErr != nil || decodeErr != nil || pin.ID <= 0 || pin.Code == "" {
		requestErr = errors.New("plex returned an invalid authorization response")
	}
	s.logHTTP(ctx, "plex", "admin_pin_authorization", req, response.StatusCode, len(body), started, requestErr, diagnosticHTTPPayload(req, nil, body, response.Header.Get("Content-Type"), response.Header.Get("X-Plex-Version")))
	if requestErr != nil {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Plex did not return a valid authorization code."})
	}
	flowID, err := randomConnectionScope()
	if err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "Could not create the authorization flow."})
	}
	flow := &adminPlexAuthFlow{AdminID: adminID, PinID: pin.ID, PinCode: pin.Code, ExpiresAt: s.now().Add(adminPlexAuthLifetime)}
	s.mu.Lock()
	if s.adminAuthFlows == nil {
		s.adminAuthFlows = map[string]*adminPlexAuthFlow{}
	}
	for key, current := range s.adminAuthFlows {
		if !s.now().Before(current.ExpiresAt) {
			delete(s.adminAuthFlows, key)
		}
	}
	s.adminAuthFlows[flowID] = flow
	s.mu.Unlock()
	plexURL := "https://app.plex.tv/auth#?clientID=" + url.QueryEscape(plexClientIdentifier) + "&code=" + url.QueryEscape(pin.Code) + "&context%5Bdevice%5D%5Bproduct%5D=" + url.QueryEscape(plexProduct)
	return jsonHTTP(http.StatusOK, map[string]any{"flow_id": flowID, "auth_url": plexURL, "expires_at": flow.ExpiresAt.UTC().Format(time.RFC3339)})
}

func (s *Server) pollAdminPlexAuth(ctx context.Context, adminID int, flowID string) *pluginv1.HandleHTTPResponse {
	flow := s.adminPlexAuthFlow(adminID, flowID)
	if flow == nil {
		return jsonHTTP(http.StatusGone, map[string]string{"error": "This sign-in has expired. Start again."})
	}
	if flow.Token == "" {
		var pin plexPin
		endpoint := fmt.Sprintf("%s/api/v2/pins/%d", s.plexTVBase, flow.PinID)
		if err := s.request(ctx, http.MethodGet, endpoint, "", url.Values{"code": {flow.PinCode}}, nil, &pin); err != nil {
			return jsonHTTP(http.StatusServiceUnavailable, map[string]string{"status": "waiting"})
		}
		if pin.AuthToken == "" {
			return jsonHTTP(http.StatusOK, map[string]string{"status": "waiting"})
		}
		var user plexUser
		if err := s.request(ctx, http.MethodGet, s.plexTVBase+"/api/v2/user", pin.AuthToken, nil, nil, &user); err != nil || user.UUID == "" || user.Restricted {
			s.deleteAdminPlexAuthFlow(flowID)
			return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Could not verify the authorized Plex account."})
		}
		var resources []plexResource
		if err := s.request(ctx, http.MethodGet, s.plexTVBase+"/api/v2/resources?includeHttps=1", pin.AuthToken, nil, nil, &resources); err != nil {
			s.deleteAdminPlexAuthFlow(flowID)
			return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "Could not retrieve this account’s Plex servers."})
		}
		servers := make([]adminPlexServer, 0, len(resources))
		for _, resource := range resources {
			if !resource.Owned || !providesServer(resource.Provides) || resource.ClientIdentifier == "" {
				continue
			}
			servers = append(servers, adminPlexServer{ID: resource.ClientIdentifier, Name: strings.TrimSpace(resource.Name), Resource: resource})
		}
		if len(servers) == 0 {
			s.deleteAdminPlexAuthFlow(flowID)
			return jsonHTTP(http.StatusOK, map[string]any{"status": "no_servers", "servers": []adminPlexServerChoice{}})
		}
		s.mu.Lock()
		if current := s.adminAuthFlows[flowID]; current != nil && current.AdminID == adminID && s.now().Before(current.ExpiresAt) {
			current.Token = pin.AuthToken
			current.Servers = servers
		}
		s.mu.Unlock()
		flow = s.adminPlexAuthFlow(adminID, flowID)
		if flow == nil {
			return jsonHTTP(http.StatusGone, map[string]string{"error": "This sign-in has expired. Start again."})
		}
	}
	choices := make([]adminPlexServerChoice, 0, len(flow.Servers))
	for _, server := range flow.Servers {
		name := server.Name
		if name == "" {
			name = "Unnamed Plex server"
		}
		choices = append(choices, adminPlexServerChoice{ID: server.ID, Name: name})
	}
	return jsonHTTP(http.StatusOK, map[string]any{"status": "choose_server", "servers": choices})
}

func (s *Server) selectAdminPlexServer(ctx context.Context, adminID int, flowID, serverID string) *pluginv1.HandleHTTPResponse {
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	flow := s.adminPlexAuthFlow(adminID, flowID)
	if flow == nil || flow.Token == "" {
		return jsonHTTP(http.StatusGone, map[string]string{"error": "This sign-in has expired. Start again."})
	}
	var selected *adminPlexServer
	for index := range flow.Servers {
		if flow.Servers[index].ID == serverID {
			selected = &flow.Servers[index]
			break
		}
	}
	if selected == nil {
		return jsonHTTP(http.StatusBadRequest, map[string]string{"error": "Select one of the listed Plex servers."})
	}
	connections := selected.Resource.Connections
	if len(connections) == 0 {
		connections = selected.Resource.LegacyConnections
	}
	var serverURL string
	var owner plexAccount
	for _, relay := range []bool{false, true} {
		for _, connection := range connections {
			if connection.Relay != relay {
				continue
			}
			candidate, err := validatePlexURL(connection.URI)
			if err != nil {
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			probe := plexAccount{token: flow.Token, url: candidate}
			err = s.identity(probeCtx, &probe)
			if err == nil && probe.machineID == selected.ID && probe.pmsToken != "" {
				var sections plexContainer
				err = s.request(probeCtx, http.MethodGet, candidate+"/library/sections", probe.pmsToken, nil, nil, &sections)
				if err == nil {
					serverURL, owner = candidate, probe
				}
			}
			cancel()
			if serverURL != "" || ctx.Err() != nil {
				break
			}
		}
		if serverURL != "" || ctx.Err() != nil {
			break
		}
	}
	if serverURL == "" {
		return jsonHTTP(http.StatusBadGateway, map[string]string{"error": "No reachable Plex address could be verified for this server."})
	}
	if err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		sameServer := state.ServerID == selected.ID || (state.ServerID == "" && state.ServerURL == serverURL)
		if !sameServer || (state.OwnerUUID != "" && state.OwnerUUID != owner.uuid) {
			state.Inbound.Enabled = false
			s.queueInboundKeyRevocations(state, s.unusedInboundKeys(state.Inbound.Rows, nil))
			state.Inbound.Rows = nil
			state.Inbound.Revision++
			state.MappingReview = len(state.Mappings) > 0
			state.ExportEnabled = new(bool)
			state.LastWriteAt = nil
		}
		state.ServerID = selected.ID
		state.SettingsRevision++
		state.OwnerToken = flow.Token
		state.OwnerUUID = owner.uuid
		state.ServerURL = serverURL
		state.ServerName = selected.Name
		state.Status = "Connected to Plex server " + selected.Name + "."
		// Selecting the server just proved the authorization reaches it.
		checked := s.now().UTC()
		state.ConnectionCheckedAt = &checked
		state.ConnectionError = ""
		return nil
	}); err != nil {
		return jsonHTTP(http.StatusInternalServerError, map[string]string{"error": "Could not save the Plex connection in plugin state."})
	}
	s.globalMu.Lock()
	s.serverURL = serverURL
	s.globalMu.Unlock()
	s.deleteAdminPlexAuthFlow(flowID)
	s.revokePendingInboundKeys(ctx)
	return jsonHTTP(http.StatusOK, map[string]string{
		"status": "Connected to Plex server " + selected.Name + ".",
	})
}

func (s *Server) adminPlexAuthFlow(adminID int, flowID string) *adminPlexAuthFlow {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow := s.adminAuthFlows[flowID]
	if flow == nil || flow.AdminID != adminID {
		return nil
	}
	if !s.now().Before(flow.ExpiresAt) {
		delete(s.adminAuthFlows, flowID)
		return nil
	}
	copyOfFlow := *flow
	copyOfFlow.Servers = append([]adminPlexServer(nil), flow.Servers...)
	return &copyOfFlow
}

func (s *Server) adminCSRFToken(adminID int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adminCSRF == nil {
		s.adminCSRF = map[int]string{}
	}
	if token := s.adminCSRF[adminID]; token != "" {
		return token
	}
	token, err := randomConnectionScope()
	if err != nil {
		return ""
	}
	s.adminCSRF[adminID] = token
	return token
}

func (s *Server) validAdminCSRF(adminID int, candidate string) bool {
	s.mu.Lock()
	token := s.adminCSRF[adminID]
	s.mu.Unlock()
	return token != "" && candidate != "" && subtle.ConstantTimeCompare([]byte(token), []byte(candidate)) == 1
}

func (s *Server) validAdminCSRFPayload(adminID int, body []byte) bool {
	var payload struct {
		CSRFToken string `json:"csrf_token"`
	}
	return json.Unmarshal(body, &payload) == nil && s.validAdminCSRF(adminID, payload.CSRFToken)
}

func (s *Server) deleteAdminPlexAuthFlow(flowID string) {
	s.mu.Lock()
	delete(s.adminAuthFlows, flowID)
	s.mu.Unlock()
}

func parseAdminPlexAuthRequest(body []byte) (adminPlexAuthRequest, error) {
	var input adminPlexAuthRequest
	if err := json.Unmarshal(body, &input); err != nil || strings.TrimSpace(input.FlowID) == "" {
		return adminPlexAuthRequest{}, errors.New("invalid Plex authorization request")
	}
	return input, nil
}

func providesServer(provides string) bool {
	for _, capability := range strings.Split(provides, ",") {
		if strings.TrimSpace(capability) == "server" {
			return true
		}
	}
	return false
}
