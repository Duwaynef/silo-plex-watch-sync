package provider

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// TestAdminSyncStateFlatJSONContract guards the persisted state layout.
// The configuration, runtime, and status groups are embedded so the wire shape
// stays flat for installations created before the groups existed.
func TestAdminSyncStateFlatJSONContract(t *testing.T) {
	state := adminSyncState{
		syncConfiguration: syncConfiguration{
			OwnerToken: "owner-token",
			ServerURL:  "https://plex.test",
			Mappings: []outboundMapping{{
				UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1",
			}},
		},
		syncRuntime: syncRuntime{LastSeq: map[string]int64{"session": 3}},
		syncStatus:  syncStatus{EventsApplied: 2, Activity: []activityEntry{{Outcome: "ok"}}},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"owner_token", "server_url", "mappings", "last_seq", "events_applied", "activity"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("marshaled state is missing flat key %q: %s", key, data)
		}
	}
	for _, key := range []string{"syncConfiguration", "syncRuntime", "syncStatus"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("embedded group leaked into JSON as %q: %s", key, data)
		}
	}

	var decoded adminSyncState
	legacy := []byte(`{"owner_token":"owner-token","server_url":"https://plex.test","last_seq":{"session":3},"events_applied":2}`)
	if err := json.Unmarshal(legacy, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.OwnerToken != "owner-token" || decoded.ServerURL != "https://plex.test" ||
		decoded.LastSeq["session"] != 3 || decoded.EventsApplied != 2 {
		t.Fatalf("legacy state decoded incorrectly: %+v", decoded)
	}
}

// TestFreshInstallationDoesNotExportBeforeEnabled keeps a new installation
// from writing to Plex as soon as a mapping exists, while preserving the
// default-on behavior of installations that stored state before the switch
// existed.
func TestFreshInstallationDoesNotExportBeforeEnabled(t *testing.T) {
	s := NewServer(nil)
	fresh, err := s.decodeAdminSyncState(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ExportEnabled == nil || *fresh.ExportEnabled || adminExportEnabled(fresh) {
		t.Fatalf("fresh state export_enabled = %v, want an explicit false", fresh.ExportEnabled)
	}
	legacyData, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token"}})
	legacy, err := s.decodeAdminSyncState(legacyData, true)
	if err != nil {
		t.Fatal(err)
	}
	if !adminExportEnabled(legacy) {
		t.Fatal("an installation that stored state before the switch existed lost its previous behavior")
	}
}

func TestSafeAdminMappingsHideHomePIN(t *testing.T) {
	secretPIN := "7319"
	encoded, err := json.Marshal(safeAdminMappings([]outboundMapping{{
		UserID: "7", ProfileID: "p1", PlexAccountID: "42", PlexAccountType: "home", PlexHomePIN: secretPIN,
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secretPIN) || strings.Contains(string(encoded), "plex_home_pin\":") {
		t.Fatalf("Plex Home PIN leaked in mapping response: %s", encoded)
	}
	if !strings.Contains(string(encoded), "plex_home_pin_set") {
		t.Fatalf("mapping response does not indicate a stored PIN: %s", encoded)
	}
}

func TestAdminConfigResponseOmitsSecrets(t *testing.T) {
	body, err := json.Marshal(adminSyncConfigResponse{
		Configured:    true,
		Mappings:      []adminMappingView{{UserID: "7", ProfileID: "p1", PlexAccountID: "42"}},
		Status:        "ready",
		ExportEnabled: true,
		DryRun:        true,
		SiloAPIKeySet: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "owner_token") || strings.Contains(string(body), `"silo_api_key":`) {
		t.Fatalf("admin config response contains a secret field: %s", body)
	}
}

func TestExportEnabledDefaultsByInstallationAge(t *testing.T) {
	if !adminExportEnabled(adminSyncState{}) {
		t.Fatal("unset export option disabled existing installation")
	}
	disabled := false
	if adminExportEnabled(adminSyncState{syncConfiguration: syncConfiguration{ExportEnabled: &disabled}}) {
		t.Fatal("explicitly disabled export was reported as enabled")
	}
	enabled := true
	if !adminExportEnabled(adminSyncState{syncConfiguration: syncConfiguration{ExportEnabled: &enabled}}) {
		t.Fatal("explicitly enabled export was reported as disabled")
	}
}

func TestAppendAdminActivityKeepsNewestEntries(t *testing.T) {
	state := adminSyncState{}
	for index := 0; index < adminActivityLimit+5; index++ {
		appendAdminActivity(&state, activityEntry{Media: strconv.Itoa(index)})
	}
	if len(state.Activity) != adminActivityLimit {
		t.Fatalf("activity entries = %d, want %d", len(state.Activity), adminActivityLimit)
	}
	if state.Activity[0].Media != "5" || state.Activity[len(state.Activity)-1].Media != strconv.Itoa(adminActivityLimit+4) {
		t.Fatalf("activity ring retained wrong range: first=%q last=%q", state.Activity[0].Media, state.Activity[len(state.Activity)-1].Media)
	}
}
