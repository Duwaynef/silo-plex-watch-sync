package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSiloAPIOrigin = "http://localhost:8080"
)

type adminSiloAPIRequest struct {
	CSRFToken string            `json:"csrf_token"`
	Path      string            `json:"path"`
	Query     map[string]string `json:"query"`
}

func validatedSiloOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid Silo origin")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (s *Server) configuredSiloAPIKey() string {
	s.globalMu.RLock()
	key := strings.TrimSpace(s.siloAPIKey)
	s.globalMu.RUnlock()
	return key
}

func (s *Server) configuredSiloAPIOrigin() string {
	s.globalMu.RLock()
	origin := strings.TrimSpace(s.siloAPIOrigin)
	s.globalMu.RUnlock()
	if origin == "" {
		return defaultSiloAPIOrigin
	}
	return origin
}

func (s *Server) siloAPIHTTPClient() (*http.Client, error) {
	client := *s.http
	if strings.HasPrefix(s.configuredSiloAPIOrigin(), "http://") {
		transport, err := privateHTTPTransport(client.Transport)
		if err != nil {
			return nil, errors.New("unencrypted Silo API connections are allowed only to private network addresses")
		}
		client.Transport = transport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client, nil
}

func allowedAdminSiloPath(path string) bool {
	if path == "/admin/sessions" || path == "/admin/users" || path == "/admin/playback-history" || path == "/admin/catalog/items" {
		return true
	}
	const prefix, suffix = "/admin/users/", "/profiles"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	userID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if userID == "" || strings.Contains(userID, "/") {
		return false
	}
	for _, char := range userID {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_') {
			return false
		}
	}
	return true
}

func validateAdminSiloQuery(path string, query map[string]string) (url.Values, error) {
	allowed := map[string]bool{"limit": true, "cursor": true, "content_ids": true}
	if path == "/admin/sessions" {
		allowed["user_id"] = true
	}
	if path == "/admin/playback-history" {
		allowed["ended_after"], allowed["ended_before"] = true, true
		allowed["user_id"], allowed["profile_id"], allowed["media_item_id"], allowed["completed"] = true, true, true, true
	}
	values := url.Values{}
	for key, value := range query {
		if !allowed[key] || len(value) > 2048 {
			return nil, errors.New("unsupported Silo API query")
		}
		values.Set(key, value)
	}
	if limit := values.Get("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 || n > 200 {
			return nil, errors.New("invalid Silo API page limit: expected a value between 1 and 200")
		}
	}
	if completed := values.Get("completed"); completed != "" && completed != "true" && completed != "false" && completed != "all" {
		return nil, errors.New("invalid completed filter")
	}
	return values, nil
}

func (s *Server) proxyAdminSiloAPI(ctx context.Context, path string, query map[string]string) ([]byte, string, int, error) {
	if !allowedAdminSiloPath(path) {
		return nil, "", 0, errors.New("requested Silo API path is not allowed")
	}
	values, err := validateAdminSiloQuery(path, query)
	if err != nil {
		return nil, "", 0, err
	}
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return nil, "", 0, errors.New("could not read the Silo plugin state")
	}
	apiKey := s.configuredSiloAPIKey()
	if apiKey == "" { // Compatibility for installations upgrading from versions that stored this key in plugin state.
		apiKey = strings.TrimSpace(state.SiloAPIKey)
	}
	origin := s.configuredSiloAPIOrigin()
	if apiKey == "" {
		s.logger.WarnContext(ctx, "Silo admin API request is unavailable", "component", "silo_api", "operation", "admin_api", "reason", "admin_api_key_missing", "path", path)
		return nil, "", 0, errors.New("no Silo administrator API key configured")
	}
	endpoint := origin + "/api/v2" + path
	if len(values) > 0 {
		endpoint += "?" + values.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", 0, errors.New("could not create the Silo API request")
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Accept", "application/json")
	client, err := s.siloAPIHTTPClient()
	if err != nil {
		s.logger.WarnContext(ctx, "Silo admin API client could not be configured", "component", "silo_api", "operation", "admin_api", "reason", "invalid_silo_api_transport", "path", path, "error", safeDiagnosticCause(err.Error()))
		return nil, "", 0, err
	}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		s.logHTTP(ctx, "silo", "admin_api", request, 0, 0, started, err)
		return nil, "", 0, fmt.Errorf("request to the Silo API failed: %s", describeSiloTransportError(err))
	}
	defer response.Body.Close()
	contentType := response.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		s.logHTTP(ctx, "silo", "admin_api", request, response.StatusCode, 0, started, err, diagnosticHTTPPayload(request, nil, nil, contentType))
		return nil, "", 0, errors.New("could not read the Silo API response")
	}
	var requestErr error
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		requestErr = &statusError{status: response.StatusCode}
	}
	s.logHTTP(ctx, "silo", "admin_api", request, response.StatusCode, len(body), started, requestErr, diagnosticHTTPPayload(request, nil, body, contentType))
	return body, contentType, response.StatusCode, nil
}

// privateHTTPTransport pins each HTTP connection to a resolved private address.
// This prevents a configurable HTTP origin from forwarding the bearer key to a
// public host, including when a hostname changes its DNS answer between calls.
func privateHTTPTransport(base http.RoundTripper) (http.RoundTripper, error) {
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return nil, errors.New("unsupported HTTP transport")
	}
	clone := transport.Clone()
	clone.Proxy = nil
	dialer := &net.Dialer{}
	clone.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, candidate := range ips {
			ip := candidate.IP
			if !isPrivateDialIP(ip) {
				continue
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errors.New("HTTP destination did not resolve to a private address")
	}
	return clone, nil
}

func isPrivateDialIP(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) && !ip.IsUnspecified()
}

func describeSiloTransportError(err error) string {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "DNS lookup failed for the Silo server"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "connection to the Silo server timed out"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "no such host") || strings.Contains(message, "name resolution"):
		return "DNS lookup failed for the Silo server"
	case strings.Contains(message, "connection refused"):
		return "connection to the Silo server was refused"
	case strings.Contains(message, "certificate") || strings.Contains(message, "tls") || strings.Contains(message, "x509"):
		return "TLS certificate verification failed for the Silo server"
	case strings.Contains(message, "no route to host"):
		return "the plugin cannot route to the Silo server"
	default:
		return "the plugin could not reach the Silo server"
	}
}
