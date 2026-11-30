package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Shared test fixtures for the provider package. Keep these minimal and typed;
// behavior-specific setup belongs in the test file that exercises it.

// memoryInstanceState is a host that stores instance state with versions, like
// a current Silo server.
type memoryInstanceState struct {
	pluginv1.UnimplementedRuntimeHostServer
	mu           sync.Mutex
	values       map[string][]byte
	vers         map[string]int64
	catalogCalls int
}

func (m *memoryInstanceState) ReadInstanceState(_ context.Context, req *pluginv1.ReadInstanceStateRequest) (*pluginv1.ReadInstanceStateResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[req.GetKey()]
	return &pluginv1.ReadInstanceStateResponse{Value: value, Found: ok, Version: m.vers[req.GetKey()], Versioned: true}, nil
}

func (m *memoryInstanceState) WriteInstanceState(_ context.Context, req *pluginv1.WriteInstanceStateRequest) (*pluginv1.WriteInstanceStateResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if expected := req.ExpectedVersion; expected != nil && *expected != m.vers[req.GetKey()] {
		return nil, status.Error(codes.Aborted, "instance state version conflict")
	}
	m.values[req.GetKey()] = append([]byte(nil), req.GetValue()...)
	m.vers[req.GetKey()]++
	return &pluginv1.WriteInstanceStateResponse{Version: m.vers[req.GetKey()]}, nil
}

func newTestHostClient(t *testing.T) (*runtimehost.Client, *memoryInstanceState) {
	t.Helper()
	state := &memoryInstanceState{values: map[string][]byte{}, vers: map[string]int64{}}
	client, err := newTestHostClientWithState(t, state)
	if err != nil {
		t.Fatal(err)
	}
	return client, state
}

func newTestHostClientWithState(t *testing.T, state pluginv1.RuntimeHostServer) (*runtimehost.Client, error) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	pluginv1.RegisterRuntimeHostServer(grpcServer, state)
	go func() { _ = grpcServer.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcServer.Stop()
		listener.Close()
		return nil, err
	}
	t.Cleanup(func() { conn.Close(); grpcServer.Stop() })
	return runtimehost.NewClient(conn), nil
}

func adminRequest(t *testing.T, s *Server, method, path string, body any) *pluginv1.HandleHTTPResponse {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	response, err := s.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
		Method: method, Path: path, Body: raw,
		Headers: map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin"},
	})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return response
}

func newPersistenceServer(t *testing.T) (*Server, *memoryInstanceState) {
	t.Helper()
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/api/servers/machine-1/shared_servers":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<SharedServers><SharedServer accountID="4242" username="alice" accessToken="alice-token"/><SharedServer accountID="4343" username="bob" accessToken="bob-token"/></SharedServers>`))
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL

	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL, ServerName: "Home"}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1
	return s, state
}

func csrfFor(s *Server) string { return s.adminCSRFToken(1) }
func (m *memoryInstanceState) ListLibraryMedia(_ context.Context, req *pluginv1.ListLibraryMediaRequest) (*pluginv1.ListLibraryMediaResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.catalogCalls++
	return &pluginv1.ListLibraryMediaResponse{Items: []*pluginv1.CatalogMediaItem{
		{MediaId: "media-1", MediaType: "movie", Title: "Heat", ExternalProvider: "imdb", ExternalId: "tt0113277"},
	}}, nil
}

func newLiveServer(t *testing.T) (*Server, *memoryInstanceState, *[]string) {
	t.Helper()
	return newLiveServerWithSessions(t, nil)
}

func newLiveServerWithSessions(t *testing.T, activeRatingKeys []string) (*Server, *memoryInstanceState, *[]string) {
	t.Helper()
	sessions := ""
	for i, key := range activeRatingKeys {
		if i > 0 {
			sessions += ","
		}
		sessions += `{"ratingKey":"` + key + `"}`
	}
	var mu sync.Mutex
	calls := &[]string{}
	var plexURL string
	var srv *Server
	discoverScrobbles := 0
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie"}]}}`)
		case "/library/sections/1/all":
			writeJSON(w, `{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"10","type":"movie","duration":7200000,"guid":"imdb://tt0113277","Guid":[{"id":"imdb://tt0113277"}]}]}}`)
		case "/metadata/library/metadata/matches":
			writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[{"ratingKey":"discover-10","type":"movie","guid":%q,"Guid":[{"id":%q}]}]}}`, r.URL.Query().Get("guid"), r.URL.Query().Get("guid")))
		case "/discover/actions/scrobble":
			discoverScrobbles++
			w.WriteHeader(http.StatusOK)
		case "/community":
			payload, _ := io.ReadAll(r.Body)
			if strings.Contains(string(payload), "updateActivity") {
				writeJSON(w, `{"data":{"updateActivity":{"id":"activity-1"}}}`)
			} else if discoverScrobbles > 0 {
				writeJSON(w, fmt.Sprintf(`{"data":{"user":{"watchHistory":{"nodes":[{"id":"activity-1","date":%q,"metadataItem":{"id":"discover-10"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`, time.Now().UTC().Format(time.RFC3339Nano)))
			} else {
				writeJSON(w, `{"data":{"user":{"watchHistory":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
			}
		case "/status/sessions":
			if srv != nil && srv.testSessionsJSON != "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(srv.testSessionsJSON))
				return
			}
			writeJSON(w, fmt.Sprintf(`{"MediaContainer":{"Metadata":[%s]}}`, sessions))
		case "/:/timeline":
			*calls = append(*calls, "timeline:"+r.URL.Query().Get("state"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.sleep = func(context.Context, time.Duration) error { return nil }
	srv = s
	s.plexTVBase = plex.URL
	s.discoverBase = plex.URL + "/discover"
	s.communityBase = plex.URL + "/community"
	s.metadataBase = plex.URL + "/metadata"
	client, state := newTestHostClient(t)
	s.hostClient = client
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL,
		Mappings: []outboundMapping{{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}}}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1
	return s, state, calls
}

func sendLive(t *testing.T, s *Server, name string, seq int, position float64) error {
	t.Helper()
	return sendLiveAt(t, s, name, seq, position, "2026-11-26T20:00:00Z")
}

func sendLiveAt(t *testing.T, s *Server, name string, seq int, position float64, at string) error {
	t.Helper()
	payload, _ := structpb.NewStruct(map[string]any{
		"session_id": "s1", "seq": float64(seq), "at": at, "state": "playing",
		"session": map[string]any{"session_id": "s1", "user_id": "7", "username": "alice", "profile_id": "p1", "profile_name": "Alice",
			"content_id": "media-1", "media_title": "Heat", "media_type": "movie", "position_seconds": position},
	})
	_, err := s.HandleEvent(context.Background(), &pluginv1.HandleEventRequest{EventName: name, EventId: fmt.Sprintf("e%d", seq), Payload: payload})
	return err
}

func decodeResponse[T any](t *testing.T, response *pluginv1.HandleHTTPResponse) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(response.GetBody(), &out); err != nil {
		t.Fatalf("decode %s: %v", response.GetBody(), err)
	}
	return out
}

func readState(t *testing.T, s *Server) adminSyncState {
	t.Helper()
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func sendPlexDelivery(t *testing.T, s *Server, key, payload string) int32 {
	t.Helper()
	query, err := structpb.NewStruct(map[string]any{"key": key})
	if err != nil {
		t.Fatal(err)
	}
	response, err := s.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
		Method: http.MethodPost, Path: plexInboundPath, Query: query,
		Body:    []byte("--b\r\nContent-Disposition: form-data; name=\"payload\"\r\n\r\n" + payload + "\r\n--b--\r\n"),
		Headers: map[string]string{"Content-Type": "multipart/form-data; boundary=b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetStatusCode()
}

// inboundFixture serves the Plex and Silo endpoints a direct incoming write
// uses; write decides how Silo answers the write itself.
func inboundFixture(t *testing.T, catalogMatch bool, write func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()
	return inboundFixtureRequest(t, catalogMatch, func(w http.ResponseWriter, _ *http.Request) { write(w) })
}

// inboundFixtureRequest is inboundFixture with the request available to the
// write handler, so a test can inspect the request body sent to Silo.
func inboundFixtureRequest(t *testing.T, catalogMatch bool, write func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	var origin string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"plex-token","connections":[{"uri":%q}]}]`, origin))
		case "/library/metadata/123":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"type":"movie","ratingKey":"123","Guid":[{"id":"tmdb://321"}]}]}}`)
		case "/api/v2/admin/sessions":
			writeJSON(w, `{"items":[]}`)
		case "/api/v2/catalog/items/movie-tmdb-321":
			writeJSON(w, `{"user_state":{"played":false}}`)
		case "/api/v2/admin/catalog/items":
			if catalogMatch {
				writeJSON(w, `{"items":[{"type":"movie","content_id":"movie-tmdb-321"}]}`)
			} else {
				writeJSON(w, `{"items":[]}`)
			}
		case "/api/v2/watched/movie-tmdb-321", "/api/v2/sync/progress":
			write(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	origin = api.URL
	return api
}

func seedWatchSyncKey(t *testing.T, s *Server, raw string) {
	t.Helper()
	// Fixture events are dated 2023-11-14. Real keys are created "now", so the
	// helper seeds a baseline before those events to exercise the normal path.
	seedWatchSyncKeyAt(t, s, raw, time.Unix(1600000000, 0).UTC())
}

func seedWatchSyncKeyAt(t *testing.T, s *Server, raw string, createdAt time.Time) {
	t.Helper()
	state, err := s.readAdminSyncState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mapping := state.Mappings[0]
	if err := s.updateAdminSyncState(context.Background(), func(current *adminSyncState) error {
		if current.WatchSyncKeys == nil {
			current.WatchSyncKeys = make(map[string]watchSyncKey)
		}
		current.WatchSyncKeys[watchSyncKeyHash(raw)] = watchSyncKey{
			UserID: mapping.UserID, ProfileID: mapping.ProfileID,
			PlexAccountType: mapping.PlexAccountType, PlexAccountID: mapping.PlexAccountID,
			CreatedAt: createdAt.UTC(),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func watchSyncTestEvent(id string, operation pluginv1.WatchSyncOperation, at time.Time) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId: id, Operation: operation, OccurredAt: timestamppb.New(at),
		Media: &pluginv1.WatchSyncMedia{
			MediaItemId: "movie-heat", MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			Title: "Heat", ExternalIds: map[string]string{"imdb": "tt0113277"},
		},
	}
}

func watchSyncMovieEvent(id, imdbID string, at time.Time) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId: id, Operation: pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, OccurredAt: timestamppb.New(at),
		Media: &pluginv1.WatchSyncMedia{
			MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			ExternalIds: map[string]string{"imdb": imdbID},
		},
	}
}

func watchSyncApplyResult(status pluginv1.WatchSyncApplyStatus, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{Status: status, Fault: fault}
}

func callWatchSyncApplyEvents(t *testing.T, s *Server, raw string, events ...*pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyEventsResponse {
	t.Helper()
	response, err := s.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{
		Context: &pluginv1.WatchSyncAuthenticatedContext{
			Credentials: &pluginv1.WatchSyncCredentials{AccessToken: raw},
		},
		Events: events,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

type historyFixtureTransport func(*http.Request) (*http.Response, error)

func (f historyFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func plexFixtureResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
