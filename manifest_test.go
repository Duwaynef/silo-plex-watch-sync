package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestVersionMatchesManifest(t *testing.T) {
	var embedded struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifestJSON, &embedded); err != nil {
		t.Fatalf("decode embedded manifest: %v", err)
	}
	if embedded.Version != version {
		t.Fatalf("embedded manifest version = %q, main.go version = %q; bump both together", embedded.Version, version)
	}
}

func TestCatalogPresentation(t *testing.T) {
	const canonicalRepositoryURL = "https://github.com/buzzromain/silo-plex-watch-sync"
	got, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.ValidateCatalogPresentation(got, canonicalRepositoryURL); err != nil {
		t.Fatalf("catalog presentation is invalid: %v", err)
	}
}

func TestRuntimeManifest(t *testing.T) {
	const buildVersion = "0.1.99"
	got, err := manifest.LoadWithChecksum(manifestJSON, buildVersion)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetPluginId() != "community.silo-plex-watch-sync" || got.GetVersion() != buildVersion ||
		got.GetChecksum() != fmt.Sprintf("%x", sha256.Sum256(binary)) || got.GetSiloApiVersion() != "v1" {
		t.Fatal("runtime manifest identity, version, checksum, or API version differs from the build contract")
	}
	capabilities := got.GetCapabilities()
	if len(capabilities) != 3 ||
		capabilities[0].GetId() != "plex-live-sync" || capabilities[0].GetType() != "event_consumer.v1" ||
		capabilities[1].GetId() != "plex-admin-sync" || capabilities[1].GetType() != "http_routes.v1" ||
		capabilities[2].GetId() != "plex" || capabilities[2].GetType() != "watch_sync_provider.v1" {
		t.Fatal("runtime manifest capability registration differs from the plugin implementation")
	}
	if want := []string{"session.started", "session.paused", "session.resumed", "session.stopped"}; !slices.Equal(capabilities[0].GetSubscriptions(), want) {
		t.Fatalf("subscriptions = %v, want %v", capabilities[0].GetSubscriptions(), want)
	}
	watchSyncCapability := capabilities[2].GetWatchSyncProvider()
	if watchSyncCapability == nil || !watchSyncCapability.GetExportWatched() || !watchSyncCapability.GetImportWatched() || !watchSyncCapability.GetImportProgress() {
		t.Fatal("watch-sync provider must advertise watched import, progress import, and watched export")
	}
	platforms := got.GetSupportedPlatforms()
	if len(platforms) != 2 || platforms[0].GetOs() != "linux" || platforms[0].GetArch() != "amd64" ||
		platforms[1].GetOs() != "linux" || platforms[1].GetArch() != "arm64" {
		t.Fatal("runtime manifest must advertise Linux amd64 and arm64")
	}

	routes := got.GetHttpRoutes()
	wantRouteIDs := []string{
		"plex-sync-page", "plex-sync-config-get", "plex-sync-logs-get", "plex-sync-config-post", "plex-sync-watch-key", "plex-sync-watch-resync",
		"plex-sync-silo-api", "plex-sync-auth-start", "plex-sync-auth-poll", "plex-sync-auth-select-server",
		"plex-sync-profiles", "plex-sync-plex-accounts", "plex-sync-plex-webhooks",
		"plex-sync-connection-check", "plex-sync-connection-disconnect", "plex-sync-activity-clear", "plex-sync-incoming-webhook",
		"plex-sync-inbound-get", "plex-sync-inbound-post",
	}
	if len(routes) != len(wantRouteIDs) {
		t.Fatalf("HTTP route count = %d, want %d", len(routes), len(wantRouteIDs))
	}
	for index, route := range routes {
		if route.GetId() != wantRouteIDs[index] {
			t.Fatalf("route %d ID = %q, want %q", index, route.GetId(), wantRouteIDs[index])
		}
		wantAccess := "admin"
		if route.GetId() == "plex-sync-incoming-webhook" {
			wantAccess = "public"
		}
		if route.GetAccess() != wantAccess {
			t.Errorf("route %q access = %q, want %q", route.GetId(), route.GetAccess(), wantAccess)
		}
	}

	configSchemas := got.GetGlobalConfigSchema()
	if len(configSchemas) != 2 || configSchemas[0].GetKey() != "silo_admin" || configSchemas[1].GetKey() != "logging" {
		t.Fatalf("global config schema = %+v, want silo_admin and logging", configSchemas)
	}
	fields := configSchemas[0].GetAdminForm().GetFields()
	if len(fields) != 2 || fields[0].GetKey() != "api_key" || !fields[0].GetSecret() || fields[0].GetRequired() {
		t.Fatalf("Silo API key form field does not preserve its secret/optional contract: %+v", fields)
	}
	if fields[1].GetKey() != "api_origin" || fields[1].GetRequired() || fields[1].GetDefaultValue().GetStringValue() != "http://localhost:8080" {
		t.Fatalf("Silo API origin form field does not preserve its optional default: %+v", fields[1])
	}
	loggingFields := configSchemas[1].GetAdminForm().GetFields()
	if len(loggingFields) != 2 || loggingFields[0].GetKey() != "level" || loggingFields[0].GetDefaultValue().GetStringValue() != "info" || loggingFields[0].GetControl().String() != "ADMIN_FORM_CONTROL_SELECT" {
		t.Fatalf("logging form field does not preserve its default level: %+v", loggingFields)
	}
	if loggingFields[1].GetKey() != "capture_json_payloads" || loggingFields[1].GetControl().String() != "ADMIN_FORM_CONTROL_SWITCH" || loggingFields[1].GetDefaultValue().GetBoolValue() {
		t.Fatalf("diagnostic payload capture must be an off-by-default switch: %+v", loggingFields[1])
	}
	watchSync := capabilities[2].GetWatchSyncProvider()
	if watchSync == nil || !watchSync.GetExportWatched() || !watchSync.GetExportUnwatched() || watchSync.GetMaxBatchSize() != 20 {
		t.Fatalf("watch sync descriptor = %+v", watchSync)
	}
	if len(watchSync.GetAuthMethods()) != 1 || watchSync.GetAuthMethods()[0] != pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY {
		t.Fatalf("watch sync auth methods = %v", watchSync.GetAuthMethods())
	}
	if len(watchSync.GetSupportedMediaTypes()) != 2 ||
		watchSync.GetSupportedMediaTypes()[0] != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE ||
		watchSync.GetSupportedMediaTypes()[1] != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE {
		t.Fatalf("watch sync media types = %v", watchSync.GetSupportedMediaTypes())
	}
}
