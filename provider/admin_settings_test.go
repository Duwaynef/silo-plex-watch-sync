package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestWebhookURLIsStableAcrossSaves(t *testing.T) {
	s, _ := newPersistenceServer(t)
	csrf := csrfFor(s)

	// Generating needs no mapping and leaves incoming sync off.
	if got := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{"csrf_token": csrf, "action": "generate"}); got.GetStatusCode() != http.StatusOK {
		t.Fatalf("generate = %d %s", got.GetStatusCode(), got.GetBody())
	}
	first := readState(t, s).Inbound
	if first.Secret == "" || first.Enabled || len(first.Rows) != 0 || first.GeneratedAt == nil {
		t.Fatalf("generate changed more than the URL: %+v", first)
	}

	// Generating again is idempotent: the URL registered in Plex keeps working.
	adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{"csrf_token": csrf, "action": "generate"})
	if readState(t, s).Inbound.Secret != first.Secret {
		t.Fatal("a second generate replaced the URL")
	}

	// An ordinary save keeps the URL.
	if got := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{"csrf_token": csrf, "enabled": false, "rows": []any{}, "revision": first.Revision}); got.GetStatusCode() != http.StatusOK {
		t.Fatalf("save = %d %s", got.GetStatusCode(), got.GetBody())
	}
	saved := readState(t, s).Inbound
	if saved.Secret != first.Secret {
		t.Fatal("saving incoming settings replaced the URL")
	}

	// Only an explicit rotation replaces it.
	adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{"csrf_token": csrf, "action": "rotate"})
	if rotated := readState(t, s).Inbound; rotated.Secret == first.Secret || rotated.Revision != saved.Revision {
		t.Fatalf("rotate did not replace only the URL: %+v", rotated)
	}
}

func TestIncomingSaveRejectsAnOutdatedRevision(t *testing.T) {
	s, _ := newPersistenceServer(t)
	csrf := csrfFor(s)
	save := func(revision int) *pluginv1.HandleHTTPResponse {
		return adminRequest(t, s, http.MethodPost, "/admin/plex-sync/inbound", map[string]any{"csrf_token": csrf, "enabled": false, "rows": []any{}, "revision": revision})
	}
	if got := save(0); got.GetStatusCode() != http.StatusOK {
		t.Fatalf("first save = %d", got.GetStatusCode())
	}
	got := save(0)
	if got.GetStatusCode() != http.StatusConflict || !decodeResponse[map[string]any](t, got)["conflict"].(bool) {
		t.Fatalf("stale save = %d %s, want 409 conflict", got.GetStatusCode(), got.GetBody())
	}
}

func TestOutgoingSaveConflictIsReportedAsConflict(t *testing.T) {
	s, _ := newPersistenceServer(t)
	got := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{"csrf_token": csrfFor(s), "revision": 99, "dry_run": true})
	if got.GetStatusCode() != http.StatusConflict {
		t.Fatalf("stale config save = %d %s, want 409", got.GetStatusCode(), got.GetBody())
	}
}

func TestSharedSavePreservesStateOnFailure(t *testing.T) {
	s, _ := newPersistenceServer(t)
	err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.SettingsRevision = 2
		state.Inbound.Revision = 3
		state.Inbound.Secret = "existing-webhook"
		state.Inbound.Rows = []inboundMapping{{PlexID: "1", SiloID: "2", ProfileID: "3"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"csrf_token": csrfFor(s), "revision": 2, "inbound_revision": 2,
		"inbound_mappings": []any{}, "mappings": []outboundMapping{{PlexAccountID: "invalid"}},
	}
	save := func() int32 {
		return adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", payload).GetStatusCode()
	}
	if got := save(); got != http.StatusConflict {
		t.Fatalf("stale shared save = %d, want conflict", got)
	}
	payload["inbound_revision"] = 3
	if got := save(); got != http.StatusBadRequest {
		t.Fatalf("invalid outgoing save = %d, want bad request", got)
	}
	if state := readState(t, s); len(state.Inbound.Rows) != 1 || state.Inbound.Revision != 3 || state.SettingsRevision != 2 {
		t.Fatal("failed save changed mapping state")
	}
	delete(payload, "mappings")
	if got := save(); got != http.StatusOK {
		t.Fatalf("incoming-only change = %d, want success", got)
	}
	if state := readState(t, s); len(state.Inbound.Rows) != 0 || state.Inbound.Revision != 4 ||
		state.SettingsRevision != 2 || state.Inbound.Secret != "existing-webhook" {
		t.Fatal("incoming-only save changed unrelated settings")
	}
}

func TestPlexWebhookCheckReportsRegistrationWithoutURLs(t *testing.T) {
	var webhooks string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/user/webhooks" && r.Header.Get("X-Plex-Token") == "owner-token" {
			writeJSON(w, webhooks)
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	s, _ := newPersistenceServer(t)
	s.plexTVBase = api.URL
	_ = s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound.Secret = "current-secret"
		return nil
	})
	webhooks = `[{"url":"https://silo.example/api/v2/plugin-content/plugins/x/plex-sync/webhook?key=current-secret"},` +
		`{"url":"https://silo.example/api/v2/plugin-content/plugins/x/plex-sync/webhook?key=old"},` +
		`{"url":"https://silo.example/api/v2/webhook-sync/webhooks/native-token"}]`
	got := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/plex-webhooks", nil)
	if strings.Contains(string(got.GetBody()), "current-secret") || strings.Contains(string(got.GetBody()), "native-token") {
		t.Fatal("webhook check returned a webhook URL secret")
	}
	result := decodeResponse[map[string]any](t, got)
	if result["registered"] != true || result["outdated"] != float64(1) || result["native_silo"] != float64(1) {
		t.Fatalf("webhook check = %v", result)
	}
}

func TestConnectionCheckRecordsTimeAndFailure(t *testing.T) {
	s, _ := newPersistenceServer(t)
	s.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	if got := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/connection/check", map[string]any{"csrf_token": csrfFor(s)}); got.GetStatusCode() != http.StatusOK {
		t.Fatalf("check = %d %s", got.GetStatusCode(), got.GetBody())
	}
	if state := readState(t, s); state.ConnectionCheckedAt == nil || state.ConnectionError != "" {
		t.Fatalf("successful check not recorded: %+v", state.ConnectionCheckedAt)
	}
	s.plexTVBase = "http://127.0.0.1:1"
	if got := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/connection/check", map[string]any{"csrf_token": csrfFor(s)}); got.GetStatusCode() != http.StatusBadGateway {
		t.Fatalf("unreachable check = %d", got.GetStatusCode())
	}
	if state := readState(t, s); state.ConnectionError == "" || state.ConnectionCheckedAt == nil {
		t.Fatal("failed check should keep the last success and record the failure")
	}
}
