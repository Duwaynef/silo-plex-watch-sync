package provider

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
)

// Server handles Plex Watch Sync's Silo capabilities and coordinates plugin state.
type Server struct {
	pluginv1.UnimplementedEventConsumerServer
	pluginv1.UnimplementedHttpRoutesServer
	http               *http.Client
	logger             *slog.Logger
	logLevel           *slog.LevelVar
	pluginVersion      string
	operationCounter   atomic.Uint64
	diagnosticPayloads atomic.Bool
	logBuffer          *diagnosticLogBuffer
	plexTVBase         string
	discoverBase       string
	communityBase      string
	metadataBase       string
	now                func() time.Time
	sleep              func(context.Context, time.Duration) error
	// adminWrites serializes state and mapping changes with external writes.
	// It is intentionally global: narrowing it to a per-profile lock requires
	// re-reading and re-validating the mapping inside every write path.
	adminWrites      sync.Mutex
	mu               sync.Mutex
	libraryCacheMu   sync.Mutex
	libraryCache     map[string]plexLibraryCacheEntry
	seriesMu         sync.Mutex
	seriesCache      map[string]plexSeriesCacheEntry
	remoteStateMu    sync.Mutex
	remoteStatePages map[string]watchSyncRemoteTraversal
	limiters         map[string]*limiter
	globalMu         sync.RWMutex
	serverURL        string
	siloAPIKey       string
	siloAPIOrigin    string
	adminAuthFlows   map[string]*adminPlexAuthFlow
	adminCSRF        map[int]string
	hostClient       *runtimehost.Client // set by tests; production uses the broker client
	testSessionsJSON string              // set by tests to override /status/sessions
}

// NewServer creates a Plex Watch Sync server with an optional HTTP client.
func NewServer(client *http.Client) *Server {
	if client == nil {
		client = newHTTPClient(20 * time.Second)
	}
	logBuffer := &diagnosticLogBuffer{}
	logLevel := &slog.LevelVar{}
	logLevel.Set(slog.LevelInfo)
	logger := newDiagnosticLogger(logBuffer, logLevel)
	server := &Server{
		http: client, logger: logger, logLevel: logLevel, logBuffer: logBuffer,
		plexTVBase: plexDefaultTVBaseURL, discoverBase: plexDefaultDiscoverBaseURL,
		communityBase: plexDefaultCommunityBaseURL, metadataBase: plexDefaultMetadataBaseURL,
		now: time.Now, sleep: sleepContext, limiters: map[string]*limiter{},
		adminAuthFlows: map[string]*adminPlexAuthFlow{}, adminCSRF: map[int]string{},
	}
	logger.Info("Plex Watch Sync diagnostic logging started")
	return server
}

// SetPluginVersion records the build version for host-visible diagnostics.
func (s *Server) SetPluginVersion(version string) {
	s.pluginVersion = strings.TrimSpace(version)
	if s.pluginVersion != "" {
		s.logger.Info("Plugin version identified", "component", "lifecycle", "plugin_version", s.pluginVersion)
	}
}
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Configure applies global settings supplied by the Silo runtime.
func (s *Server) Configure(ctx context.Context, req *pluginv1.ConfigureRequest) (*pluginv1.ConfigureResponse, error) {
	var url string
	var siloAPIKey string
	logLevel := slog.LevelInfo
	captureJSONPayloads := false
	siloAPIOrigin := defaultSiloAPIOrigin
	for _, entry := range req.GetConfig() {
		if entry == nil || entry.GetValue() == nil {
			continue
		}
		switch entry.GetKey() {
		case "plex":
			fields := entry.GetValue().GetFields()
			if value := fields["server_url"]; value != nil {
				url = value.GetStringValue()
			}
		case "silo_admin":
			fields := entry.GetValue().GetFields()
			if value := fields["api_key"]; value != nil {
				siloAPIKey = strings.TrimSpace(value.GetStringValue())
			}
			if value := fields["api_origin"]; value != nil {
				configuredOrigin := strings.TrimSpace(value.GetStringValue())
				if configuredOrigin != "" {
					siloAPIOrigin = configuredOrigin
				}
			}
		case "logging":
			fields := entry.GetValue().GetFields()
			if value := fields["level"]; value != nil {
				switch strings.ToLower(strings.TrimSpace(value.GetStringValue())) {
				case "debug":
					logLevel = slog.LevelDebug
				case "warn", "warning":
					logLevel = slog.LevelWarn
				case "error":
					logLevel = slog.LevelError
				case "info", "":
					logLevel = slog.LevelInfo
				default:
					return nil, fmt.Errorf("unsupported log level %q", value.GetStringValue())
				}
			}
			if value := fields["capture_json_payloads"]; value != nil {
				captureJSONPayloads = value.GetBoolValue()
			}
		}
	}
	validatedOrigin, err := validatedSiloOrigin(siloAPIOrigin)
	if err != nil {
		return nil, fmt.Errorf("invalid Silo API address: %w", err)
	}
	siloAPIOrigin = validatedOrigin
	if url != "" {
		validated, err := validatePlexURL(url)
		if err != nil {
			return nil, err
		}
		url = validated
	}
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	s.globalMu.Lock()
	s.serverURL = url
	s.siloAPIKey = siloAPIKey
	s.siloAPIOrigin = siloAPIOrigin
	s.globalMu.Unlock()
	s.logLevel.Set(logLevel)
	s.diagnosticPayloads.Store(captureJSONPayloads)
	s.logger.InfoContext(ctx, "Plugin configuration applied", "component", "configuration", "plugin_version", s.pluginVersion, "plex_server_configured", url != "", "silo_api_key_configured", siloAPIKey != "", "silo_api_origin", siloAPIOrigin, "log_level", logLevel.String(), "capture_json_payloads", captureJSONPayloads)
	return &pluginv1.ConfigureResponse{}, nil
}

func (s *Server) host() *runtimehost.Client {
	if s.hostClient != nil {
		return s.hostClient
	}
	return sdkruntime.Host()
}
