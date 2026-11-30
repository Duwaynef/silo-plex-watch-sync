package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestWatchSyncExchangeAPIKey(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_test-key"
	seedWatchSyncKey(t, s, raw)

	response, err := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{ApiKey: raw})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault() != nil || response.GetCredentials().GetAccessToken() != raw {
		t.Fatalf("credentials = %+v fault = %+v", response.GetCredentials(), response.GetFault())
	}
	if got := response.GetAccount().GetExternalSubject(); got != "plex:1" {
		t.Fatalf("external subject = %q, want plex:1", got)
	}

	unknown, err := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{ApiKey: "plexws_missing"})
	if err != nil {
		t.Fatal(err)
	}
	if unknown.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("unknown key fault = %+v", unknown.GetFault())
	}
}

func TestWatchSyncImportSummary(t *testing.T) {
	s, _, _ := newLiveServer(t)
	const raw = "plexws_summary-test"
	seedWatchSyncKey(t, s, raw)
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key := state.WatchSyncKeys[watchSyncKeyHash(raw)]
	initial := watchSyncImportSummary{
		LastReadAt:   time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
		WatchedItems: 3, ProgressItems: 2, Cursor: "opaque-cursor", SnapshotComplete: true,
	}
	if err := s.recordWatchSyncImportSummary(context.Background(), key, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED, initial); err != nil {
		t.Fatal(err)
	}
	if err := s.recordWatchSyncImportSummary(context.Background(), key, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED, watchSyncImportSummary{
		LastReadAt: time.Date(2026, 11, 29, 12, 1, 0, 0, time.UTC), LastError: "temporary failure",
	}); err != nil {
		t.Fatal(err)
	}
	state, err = s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	summary := state.RemoteStateImports[watchSyncSummaryKey(key)]
	if summary.Cursor != initial.Cursor || summary.WatchedItems != initial.WatchedItems || summary.ProgressItems != initial.ProgressItems || summary.LastError == "" {
		t.Fatalf("summary after fault = %+v; expected last known counts/cursor and the fault", summary)
	}
	if err := s.recordWatchSyncImportSummary(context.Background(), key, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS, watchSyncImportSummary{
		LastReadAt: time.Date(2026, 11, 29, 12, 2, 0, 0, time.UTC), ProgressItems: 5, Cursor: "progress-cursor", SnapshotComplete: true,
	}); err != nil {
		t.Fatal(err)
	}
	state, err = s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	summary = state.RemoteStateImports[watchSyncSummaryKey(key)]
	if summary.WatchedItems != 3 || summary.ProgressItems != 5 || summary.WatchedCursor != "opaque-cursor" || summary.ProgressCursor != "progress-cursor" {
		t.Fatalf("family summaries = %+v; expected both family counts and cursors", summary)
	}
	if _, err := s.revokeWatchSyncKey(context.Background(), state.Mappings[0], state.SettingsRevision); err != nil {
		t.Fatal(err)
	}
	state, err = s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.RemoteStateImports) != 0 {
		t.Fatalf("revoked key left import summaries behind: %+v", state.RemoteStateImports)
	}
}

func TestWatchSyncKeyAdminAPI(t *testing.T) {
	s, _, _ := newLiveServer(t)
	before := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/config", nil)
	var beforeView struct {
		Mappings []struct {
			WatchSyncKeySet bool `json:"watch_sync_key_set"`
		} `json:"mappings"`
	}
	if err := json.Unmarshal(before.GetBody(), &beforeView); err != nil {
		t.Fatal(err)
	}
	if len(beforeView.Mappings) != 1 || beforeView.Mappings[0].WatchSyncKeySet {
		t.Fatalf("initial mapping view = %+v", beforeView.Mappings)
	}
	state := readState(t, s)
	saved := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/watch-key", map[string]any{
		"csrf_token":        csrfFor(s),
		"action":            "create",
		"user_id":           "7",
		"profile_id":        "p1",
		"plex_account_id":   "1",
		"plex_account_type": "owner",
		"revision":          state.SettingsRevision,
	})
	if saved.GetStatusCode() != http.StatusOK {
		t.Fatalf("create key = %d: %s", saved.GetStatusCode(), saved.GetBody())
	}
	var created struct {
		Key      string `json:"key"`
		Revision int    `json:"revision"`
	}
	if err := json.Unmarshal(saved.GetBody(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.Key, watchSyncKeyPrefix) {
		t.Fatalf("key = %q", created.Key)
	}
	fresh := readState(t, s)
	if _, ok := fresh.WatchSyncKeys[watchSyncKeyHash(created.Key)]; !ok {
		t.Fatal("created key was not stored")
	}

	config := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/config", nil)
	var view struct {
		Mappings []struct {
			WatchSyncKeySet bool `json:"watch_sync_key_set"`
		} `json:"mappings"`
	}
	if err := json.Unmarshal(config.GetBody(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Mappings) != 1 || !view.Mappings[0].WatchSyncKeySet {
		t.Fatalf("mapping view = %+v", view.Mappings)
	}

	revoked := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/watch-key", map[string]any{
		"csrf_token":        csrfFor(s),
		"action":            "revoke",
		"user_id":           "7",
		"profile_id":        "p1",
		"plex_account_id":   "1",
		"plex_account_type": "owner",
		"revision":          created.Revision,
	})
	if revoked.GetStatusCode() != http.StatusOK {
		t.Fatalf("revoke key = %d: %s", revoked.GetStatusCode(), revoked.GetBody())
	}
	if len(readState(t, s).WatchSyncKeys) != 0 {
		t.Fatal("key was not revoked")
	}
}

func TestWatchSyncFullResyncForcesOneSnapshot(t *testing.T) {
	s, _, _ := newLiveServer(t)
	if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.Inbound.Enabled = true
		state.Inbound.Rows = []inboundMapping{{PlexID: "1", Aliases: []string{"1"}, SiloID: "7", ProfileID: "p1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	state := readState(t, s)
	created := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/watch-key", map[string]any{
		"csrf_token":        csrfFor(s),
		"action":            "create",
		"user_id":           "7",
		"profile_id":        "p1",
		"plex_account_id":   "1",
		"plex_account_type": "owner",
		"revision":          state.SettingsRevision,
	})
	if created.GetStatusCode() != http.StatusOK {
		t.Fatalf("create key = %d: %s", created.GetStatusCode(), created.GetBody())
	}
	var keyResponse struct {
		Key      string `json:"key"`
		Revision int    `json:"revision"`
	}
	if err := json.Unmarshal(created.GetBody(), &keyResponse); err != nil {
		t.Fatal(err)
	}

	resync := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/watch-resync", map[string]any{
		"csrf_token":        csrfFor(s),
		"user_id":           "7",
		"profile_id":        "p1",
		"plex_account_id":   "1",
		"plex_account_type": "owner",
		"revision":          keyResponse.Revision,
	})
	if resync.GetStatusCode() != http.StatusOK {
		t.Fatalf("full resync = %d: %s", resync.GetStatusCode(), resync.GetBody())
	}
	stored := readState(t, s).WatchSyncKeys[watchSyncKeyHash(keyResponse.Key)]
	if stored.ForceSnapshot == "" {
		t.Fatal("full-resync nonce was not stored")
	}

	response, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    &pluginv1.WatchSyncAuthenticatedContext{Credentials: &pluginv1.WatchSyncCredentials{AccessToken: keyResponse.Key}},
		Cursor:     encodeRemoteStateCursor(100),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !response.GetCompleteSnapshot() || remoteStateCursorNonce(response.GetNextCursor()) != stored.ForceSnapshot {
		t.Fatalf("forced snapshot = %+v, nonce %q; want a complete snapshot carrying %q", response, response.GetNextCursor(), stored.ForceSnapshot)
	}

	// The host persisted the forced cursor: the marker is cleared on the next
	// call, which then resumes an incremental traversal.
	if _, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    &pluginv1.WatchSyncAuthenticatedContext{Credentials: &pluginv1.WatchSyncCredentials{AccessToken: keyResponse.Key}},
		Cursor:     response.GetNextCursor(),
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED},
	}); err != nil {
		t.Fatal(err)
	}
	if cleared := readState(t, s).WatchSyncKeys[watchSyncKeyHash(keyResponse.Key)]; cleared.ForceSnapshot != "" {
		t.Fatalf("full-resync marker was not cleared after the forced cursor returned: %+v", cleared)
	}
}

func TestRemoteStateCursorNonceRoundTrip(t *testing.T) {
	cursor := encodeRemoteStateCursorWithNonce(1700000000, "abc123")
	value, err := decodeRemoteStateCursor(cursor)
	if err != nil || value != 1700000000 {
		t.Fatalf("cursor value = %d, %v", value, err)
	}
	if remoteStateCursorNonce(cursor) != "abc123" {
		t.Fatalf("cursor nonce = %q", remoteStateCursorNonce(cursor))
	}
	if remoteStateCursorNeedsSnapshot(cursor) {
		t.Fatal("a current-schema cursor with a nonce requested a snapshot")
	}
	combined := encodeCombinedRemoteCursor(cursor)
	if nonce := remoteStateCursorNonceForKind(combined, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED); nonce != "abc123" {
		t.Fatalf("combined cursor nonce = %q", nonce)
	}
}

func TestWatchSyncRejectsUnusableKeys(t *testing.T) {
	event := watchSyncTestEvent("key-check", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, time.Unix(1700000000, 0))

	t.Run("revoked", func(t *testing.T) {
		s, _, _ := newLiveServer(t)
		const raw = "plexws_revoked"
		seedWatchSyncKey(t, s, raw)
		state, err := s.readAdminSyncState(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.revokeWatchSyncKey(context.Background(), state.Mappings[0], state.SettingsRevision); err != nil {
			t.Fatal(err)
		}
		response := callWatchSyncApplyEvents(t, s, raw, event)
		if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
			t.Fatalf("revoked key response = %+v", response)
		}
	})

	t.Run("bound to another server", func(t *testing.T) {
		s, _, _ := newLiveServer(t)
		const raw = "plexws_other_server"
		if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
			state.ServerID = "machine-1"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		seedWatchSyncKey(t, s, raw)
		if err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
			key := state.WatchSyncKeys[watchSyncKeyHash(raw)]
			key.ServerID = "other-machine"
			state.WatchSyncKeys[watchSyncKeyHash(raw)] = key
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		response := callWatchSyncApplyEvents(t, s, raw, event)
		if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
			t.Fatalf("cross-server key response = %+v", response)
		}
	})
}
