package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestAdminPageContract guards the user-visible contract of the embedded page:
// Silo theming, native Watch Provider vocabulary, and no duplicate import UI.
func TestAdminPageContract(t *testing.T) {
	page := adminSyncPageText("test-csrf", "midnight-cinema")

	for _, marker := range []string{
		`name="color-scheme" content="light dark"`,
		`data-theme="midnight-cinema"`,
		`data-theme="cinema-light"`,
		`data-theme="cobalt-studio"`,
		`data-theme="oxblood-noir"`,
		`data-theme="evergreen-studio"`,
		"focus-visible",
		"Profile mappings",
		"Profile mappings choose which Plex accounts receive playback",
	} {
		if !strings.Contains(page, marker) {
			t.Errorf("admin page is missing design-system marker %q", marker)
		}
	}

	for _, forbidden := range []string{"import-enabled", "run-import"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("admin page contains unsupported control/API %q", forbidden)
		}
	}

	for _, marker := range []string{
		"verify-silo",
		"silo_api_key_set",
		"plugin Configuration",
		"encrypted",
		"Refresh lists",
		"plex-connect",
		"Connect Plex",
	} {
		if !strings.Contains(page, marker) {
			t.Errorf("admin page is missing direct Silo API loading marker %q", marker)
		}
	}

	if !strings.Contains(page, "Plex → Silo") || !strings.Contains(page, "Watch Providers") {
		t.Error("admin page should direct Plex → Silo imports to the native Watch Provider")
	}
	if strings.Contains(page, "X-Plex-Sync-CSRF") || !strings.Contains(page, "csrf_token: csrfToken") {
		t.Error("admin POST requests must send the CSRF token in JSON for the Silo proxy to forward it")
	}
	if strings.Contains(page, "Watch Sync du fournisseur Plex") {
		t.Error("admin page should point only to Silo's native Plex history import")
	}
}

func TestConfigureKeepsSiloAdminSecretServerSide(t *testing.T) {
	server := NewServer(nil)
	secret := "silo-admin-secret-value"
	value, err := structpb.NewStruct(map[string]any{"api_key": secret})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "silo_admin", Value: value}}}); err != nil {
		t.Fatalf("Configure() error = %v", err)
	}
	if got := server.configuredSiloAPIKey(); got != secret {
		t.Fatalf("configured Silo API key = %q, want configured secret", got)
	}
	page := adminSyncPageText("csrf", "cinema-light")
	if !strings.Contains(page, `data-theme="cinema-light"`) {
		t.Fatal("admin page did not receive the selected Silo theme")
	}
	if strings.Contains(page, secret) || strings.Contains(page, `id="silo-api-key"`) {
		t.Fatal("admin page exposed or accepted the configured Silo API key")
	}
}

func TestAdminPageUsesRouteTheme(t *testing.T) {
	server := NewServer(nil)
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
		Method: "GET", Path: "/admin/plex-sync",
		Headers: map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin", "X-Silo-Theme": "cinema-light"},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if response.GetStatusCode() != http.StatusOK || !strings.Contains(string(response.GetBody()), `data-theme="cinema-light"`) {
		t.Fatalf("theme was not passed to admin page (status %d)", response.GetStatusCode())
	}
}

func TestSafeAdminTheme(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "missing", input: "", want: "midnight-cinema"},
		{name: "legacy dark", input: "dark", want: "midnight-cinema"},
		{name: "injection", input: "<script>", want: "midnight-cinema"},
		{name: "padded and upper case", input: " CINEMA-LIGHT ", want: "cinema-light"},
		{name: "mixed case", input: "Oxblood-Noir", want: "oxblood-noir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeAdminTheme(tc.input); got != tc.want {
				t.Errorf("safeAdminTheme(%q) = %q; want %q", tc.input, got, tc.want)
			}
		})
	}
}
