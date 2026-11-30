package main

import (
	"context"
	_ "embed"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/buzzromain/silo-plex-watch-sync/provider"
)

//go:embed manifest.json
var manifestJSON []byte

var version = "0.1.0-rc5"

func main() {
	server := provider.NewServer(nil)
	server.SetPluginVersion(version)
	// Register only the capabilities advertised in manifest.json.
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{
		EventConsumer:     server,
		HttpRoutes:        server,
		WatchSyncProvider: server,
	}, runtime.WithConfigure(func(ctx context.Context, entries []*pluginv1.ConfigEntry) error {
		_, err := server.Configure(ctx, &pluginv1.ConfigureRequest{Config: entries})
		return err
	}))
}
