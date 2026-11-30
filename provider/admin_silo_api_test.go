package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestValidatedSiloOrigin(t *testing.T) {
	for _, raw := range []string{"https://silo.example/admin", "https://user:pass@silo.example", "file:///tmp"} {
		if _, err := validatedSiloOrigin(raw); err == nil {
			t.Errorf("validatedSiloOrigin(%q) accepted an invalid origin", raw)
		}
	}
	if got, err := validatedSiloOrigin("https://silo.example/"); err != nil || got != "https://silo.example" {
		t.Fatalf("validatedSiloOrigin() = %q, %v", got, err)
	}
}

func TestPrivateDialIP(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "::1", "10.0.0.2", "192.168.1.4", "169.254.1.2", "fd00::1"} {
		if !isPrivateDialIP(net.ParseIP(raw)) {
			t.Errorf("private dial policy rejected %q", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2606:4700:4700::1111", "0.0.0.0", "224.0.0.1"} {
		if isPrivateDialIP(net.ParseIP(raw)) {
			t.Errorf("private dial policy accepted %q", raw)
		}
	}
}

func TestPrivateHTTPTransportSkipsProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	transport, err := privateHTTPTransport(http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	if transport.(*http.Transport).Proxy != nil {
		t.Fatal("private HTTP transport retained environment proxying")
	}
	client := &http.Client{Transport: transport, Timeout: time.Second}
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("loopback request failed: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("loopback status = %d", response.StatusCode)
	}
}

func TestAllowedAdminSiloAPIPaths(t *testing.T) {
	for _, path := range []string{"/admin/users", "/admin/users/42/profiles", "/admin/playback-history"} {
		if !allowedAdminSiloPath(path) {
			t.Errorf("expected allowed Silo API path %q", path)
		}
	}
	for _, path := range []string{"/admin/users/../../secrets", "/admin/users/4/profiles?x=y", "/admin/api-keys", "https://evil.example/"} {
		if allowedAdminSiloPath(path) {
			t.Errorf("unexpectedly allowed Silo API path %q", path)
		}
	}
}

func TestAdminSiloAPIQueryFilters(t *testing.T) {
	values, err := validateAdminSiloQuery("/admin/playback-history", map[string]string{"user_id": "7", "profile_id": "p1", "completed": "true", "limit": "200"})
	if err != nil || values.Get("user_id") != "7" || values.Get("completed") != "true" {
		t.Fatalf("valid history filters = %v, %v", values, err)
	}
	if _, err := validateAdminSiloQuery("/admin/playback-history", map[string]string{"token": "leak"}); err == nil {
		t.Fatal("unexpected Silo API query key accepted")
	}
	if _, err := validateAdminSiloQuery("/admin/users", map[string]string{"limit": "201"}); err == nil {
		t.Fatal("oversized page limit accepted")
	}
}

func TestSiloTransportErrorIsRedacted(t *testing.T) {
	err := describeSiloTransportError(&url.Error{Op: "Get", URL: "https://silo.example/api/v2/admin/users?token=secret", Err: errors.New("dial tcp: lookup silo.example: no such host")})
	if err != "DNS lookup failed for the Silo server" {
		t.Fatalf("transport diagnostic = %q", err)
	}
	if strings.Contains(err, "silo.example") || strings.Contains(err, "secret") {
		t.Fatalf("transport diagnostic leaked request details: %q", err)
	}
}

func TestConfigureSiloAPIOrigin(t *testing.T) {
	server := NewServer(nil)
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{}); err != nil {
		t.Fatalf("Configure() with empty config error = %v", err)
	}
	if got := server.configuredSiloAPIOrigin(); got != "http://localhost:8080" {
		t.Fatalf("default Silo API address = %q", got)
	}
	config, err := structpb.NewStruct(map[string]any{"api_key": "admin-key", "api_origin": "http://silo:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "silo_admin", Value: config}}}); err != nil {
		t.Fatalf("Configure() error = %v", err)
	}
	if got := server.configuredSiloAPIOrigin(); got != "http://silo:8080" {
		t.Fatalf("configured Silo API address = %q", got)
	}
}

func TestConfigureRejectsInvalidSiloAPIAddress(t *testing.T) {
	config, err := structpb.NewStruct(map[string]any{"api_origin": "http://silo:8080/api"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewServer(nil).Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "silo_admin", Value: config}}}); err == nil {
		t.Fatal("Configure() accepted an Silo API URL containing a path")
	}
}
