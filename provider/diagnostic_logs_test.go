package provider

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestAdminLogExport(t *testing.T) {
	server := NewServer(nil)
	server.logger.InfoContext(context.Background(), "test diagnostic entry", "stage", "history preview")

	response := adminRequest(t, server, http.MethodGet, "/admin/plex-sync/logs", nil)
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("log export status = %d", response.GetStatusCode())
	}
	if response.GetHeaders()["Content-Disposition"] == "" {
		t.Fatal("log export is missing its download filename")
	}
	if logs := string(response.GetBody()); !strings.Contains(logs, "Plex Watch Sync diagnostic logging started") || !strings.Contains(logs, "test diagnostic entry") {
		t.Fatalf("log export does not include captured entries: %q", logs)
	}
}

func TestConfigureDiagnosticLogging(t *testing.T) {
	server := NewServer(nil)
	if server.diagnosticPayloads.Load() {
		t.Fatal("JSON payload capture must be disabled by default")
	}
	value, err := structpb.NewStruct(map[string]any{"level": "debug", "capture_json_payloads": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "logging", Value: value}}}); err != nil {
		t.Fatal(err)
	}
	if !server.logger.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("DEBUG level was not enabled by plugin configuration")
	}
	if !server.diagnosticPayloads.Load() {
		t.Fatal("JSON payload capture was not enabled by plugin configuration")
	}
	value, err = structpb.NewStruct(map[string]any{"level": "verbose"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "logging", Value: value}}}); err == nil {
		t.Fatal("unsupported diagnostic log level was accepted")
	}
}

func TestPlexHTTPDiagnosticsAreRedacted(t *testing.T) {
	plex := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/payload" {
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write([]byte(`{"authToken":"response-secret","result":"ok"}`))
			return
		}
		response.WriteHeader(http.StatusNoContent)
	}))
	defer plex.Close()

	server := NewServer(plex.Client())
	request, err := http.NewRequest(http.MethodGet, plex.URL+"/library/sections?X-Plex-Token=secret-token&section_id=7", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.sendPlexRequest(request, "application/json", "auth-token", nil); err != nil {
		t.Fatal(err)
	}
	if logs := server.logBuffer.String(); strings.Contains(logs, "External HTTP request completed") {
		t.Fatalf("INFO logging unexpectedly included successful HTTP diagnostics: %s", logs)
	}

	server.logLevel.Set(slog.LevelDebug)
	request, err = http.NewRequest(http.MethodGet, plex.URL+"/library/sections?X-Plex-Token=secret-token&section_id=7", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.sendPlexRequest(request, "application/json", "auth-token", nil); err != nil {
		t.Fatal(err)
	}
	logs := server.logBuffer.String()
	if !strings.Contains(logs, "External HTTP request completed") || !strings.Contains(logs, `"http_status":204`) {
		t.Fatalf("DEBUG logging omitted HTTP request diagnostics: %s", logs)
	}
	for _, secret := range []string{"secret-token", "auth-token"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("HTTP diagnostics exposed %q: %s", secret, logs)
		}
	}
	if !strings.Contains(logs, "section_id=%3Credacted%3E") {
		t.Fatalf("unknown query parameters were not redacted: %s", logs)
	}
	webhookRequest, err := http.NewRequest(http.MethodPost, "https://silo.test/api/v2/webhook-sync/webhooks/receiver-secret-value", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.logHTTP(context.Background(), "silo", "webhook_forward", webhookRequest, http.StatusNoContent, 0, time.Now(), nil)
	if strings.Contains(server.logBuffer.String(), "receiver-secret-value") {
		t.Fatal("webhook receiver secret was exposed in the HTTP endpoint log")
	}
	config, err := structpb.NewStruct(map[string]any{"level": "debug", "capture_json_payloads": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "logging", Value: config}}}); err != nil {
		t.Fatal(err)
	}
	request, err = http.NewRequest(http.MethodPost, plex.URL+"/payload", strings.NewReader(`{"token":"request-secret","title":"safe-title"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := server.sendPlexRequest(request, "application/json", "", &struct {
		Result string `json:"result"`
	}{}); err != nil {
		t.Fatal(err)
	}
	logs = server.logBuffer.String()
	for _, secret := range []string{"request-secret", "response-secret"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("payload diagnostics exposed %q: %s", secret, logs)
		}
	}
	if !strings.Contains(logs, "safe-title") || !strings.Contains(logs, `"response_payload":`) || !strings.Contains(logs, `authToken`) {
		t.Fatalf("enabled diagnostics did not capture redacted JSON payloads: %s", logs)
	}
}

func TestDiagnosticLogBufferBounded(t *testing.T) {
	buffer := &diagnosticLogBuffer{}
	_, _ = buffer.Write([]byte(strings.Repeat("x", diagnosticLogLimit+128)))
	if got := len(buffer.String()); got > diagnosticLogLimit {
		t.Fatalf("diagnostic buffer size = %d, exceeds %d bytes", got, diagnosticLogLimit)
	}
}

func TestDiagnosticJSONRedaction(t *testing.T) {
	data := []byte(`{"items":[{"title":"safe","token":"nested-secret","credentials":{"api_key":"admin-secret"}}],"code":"pin-secret"}`)
	redacted := redactDiagnosticJSON(data, "application/json")
	for _, secret := range []string{"nested-secret", "admin-secret", "pin-secret"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redacted diagnostic JSON exposed %q: %s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "safe") || !strings.Contains(redacted, `"token":`) {
		t.Fatalf("redacted diagnostic JSON lost useful fields: %s", redacted)
	}
	if got := redactDiagnosticJSON([]byte(strings.Repeat("x", diagnosticPayloadLimit+1)), "application/json"); !strings.Contains(got, "payload_too_large") {
		t.Fatalf("oversized diagnostic JSON was not omitted: %s", got)
	}
}
