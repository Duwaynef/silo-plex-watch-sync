//go:build ui_preview

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestUIPreviewServer runs the real admin UI and handlers against temporary,
// in-memory Plex/Silo fixtures. Nothing in this harness authenticates to real
// services or performs production writes. Start only when explicitly enabled.
func TestUIPreviewServer(t *testing.T) {
	if os.Getenv("PLEX_SYNC_UI_PREVIEW") != "1" {
		t.Skip("set PLEX_SYNC_UI_PREVIEW=1 to start the local UI preview")
	}
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"preview-owner","username":"StudioOwner"}`)
		case "/api/v2/pins":
			writeJSON(w, `{"id":123,"code":"preview-code","expiresIn":600}`)
		case "/api/v2/pins/123":
			writeJSON(w, `{"id":123,"code":"preview-code","authToken":"preview-owner-token","expiresIn":600}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"preview-server","name":"Cinema Room","provides":"server","owned":true,"accessToken":"preview-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"StudioOwner"},{"id":4242,"name":"Shared Friend"}]}}`)
		case "/api/v2/home/users":
			writeJSON(w, `[{"id":55,"username":"Guest Profile","title":"Guest Profile","admin":false,"protected":false}]`)
		case "/api/servers/preview-server/shared_servers":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<SharedServers><SharedServer id="4242" username="Shared Friend" accessToken="preview-shared-token"/></SharedServers>`)
		case "/api/home/users/55/switch":
			writeJSON(w, `{"authenticationToken":"preview-home-token"}`)
		case "/library/sections":
			writeJSON(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie","title":"Movies"}]}}`)
		case "/api/v2/user/webhooks":
			writeJSON(w, `[]`)
		case "/library/metadata/matches":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","guid":"imdb://tt0113277","title":"Arrival"}]}}`)
		case "/status/sessions/history/all":
			writeJSON(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/library/metadata/10":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","viewCount":0,"lastViewedAt":0,"guid":"imdb://tt0113277","title":"Arrival"}]}}`)
		case "/favicon.ico":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL
	silo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer preview-admin-key" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/api/v2/admin/users":
			writeJSON(w, `{"items":[{"id":"u1","username":"Alex"},{"id":"u2","username":"Jamie"}],"page":{"has_more":false}}`)
		case "/api/v2/admin/users/u1/profiles":
			writeJSON(w, `[{"id":"p1","name":"Family Room"},{"id":"p2","name":"Kids"}]`)
		case "/api/v2/admin/users/u2/profiles":
			writeJSON(w, `[{"id":"p1","name":"Main"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer silo.Close()

	s := NewServer(plex.Client())
	stateHost := &memoryInstanceState{values: map[string][]byte{}, vers: map[string]int64{}}
	client, err := newTestHostClientWithState(t, stateHost)
	if err != nil {
		t.Fatal(err)
	}
	state := stateHost
	s.hostClient = client
	s.plexTVBase = plex.URL
	cfg, err := structpb.NewStruct(map[string]any{"api_key": "preview-admin-key", "api_origin": silo.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Configure(context.Background(), &pluginv1.ConfigureRequest{Config: []*pluginv1.ConfigEntry{{Key: "silo_admin", Value: cfg}}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	enabled := true
	seed := adminSyncState{syncConfiguration: syncConfiguration{
		OwnerUUID: "preview-owner", OwnerToken: "preview-owner-token", ServerURL: plex.URL, ServerName: "Cinema Room", ServerID: "preview-server",
		SettingsRevision: 1, ExportEnabled: &enabled,
		Mappings: []outboundMapping{{UserID: "u1", ProfileID: "p1", PlexAccountID: "1", PlexAccountType: "owner"}, {UserID: "u2", ProfileID: "p1", PlexAccountID: "4242", PlexAccountType: "shared"}},
		Profiles: []siloProfile{{UserID: "u1", Username: "Alex", ProfileID: "p1", ProfileName: "Family Room"}, {UserID: "u1", Username: "Alex", ProfileID: "p2", ProfileName: "Kids"}, {UserID: "u2", Username: "Jamie", ProfileID: "p1", ProfileName: "Main"}},
		Inbound:  plexInboundSettings{Enabled: true, Secret: "preview-webhook-secret", Revision: 1, Rows: []inboundMapping{{PlexID: "4242", SiloID: "u2", ProfileID: "p1"}}, GeneratedAt: timePtr(now.Add(-24 * time.Hour)), LastDeliveryAt: timePtr(now.Add(-3 * time.Minute))},
	}, syncStatus: syncStatus{
		ConnectionCheckedAt: timePtr(now.Add(-time.Hour)), LastEventAt: timePtr(now.Add(-5 * time.Minute)), LastWriteAt: timePtr(now.Add(-6 * time.Minute)),
		Activity: []activityEntry{
			{EventType: "plex_webhook", Status: "skipped", At: now.Add(-3 * time.Minute), Direction: "Plex → Silo", User: "Jamie", Profile: "Main", UserID: "u2", ProfileID: "p1", PlexAccount: "Shared Friend", PlexAccountID: "4242", Media: "Arrival", Code: activityCodeNoMatch, Outcome: "Plex item could not be matched in Silo.", Cause: "No matching item in the Silo catalog."},
			{EventType: "Resume conflict", Status: "skipped", At: now.Add(-20 * time.Minute), Direction: "Silo ↔ Plex", User: "Alex", Profile: "Family Room", UserID: "u1", ProfileID: "p1", PlexAccount: "StudioOwner", PlexAccountID: "1", Media: "Severance", Code: activityCodeSkipped, Outcome: "Both services changed the resume position.", PreviousPositionMS: int64Ptr(1950000), RequestedPositionMS: int64Ptr(2700000)},
			{EventType: "Watch sync", Status: "needs_verification", At: now.Add(-45 * time.Minute), Direction: "Silo → Plex", User: "Alex", Profile: "Family Room", UserID: "u1", ProfileID: "p1", PlexAccount: "StudioOwner", PlexAccountID: "1", Media: "The Original", Code: activityCodeFailed, Outcome: "Plex marked the item watched but the requested date was not confirmed.", Cause: "Review the date in Plex."},
		},
	}}
	encoded, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.values[adminSyncStateKey] = encoded
	state.vers[adminSyncStateKey] = 1
	state.mu.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/admin/plex-sync", func(w http.ResponseWriter, r *http.Request) {
		resp, _ := s.Handle(r.Context(), &pluginv1.HandleHTTPRequest{Method: r.Method, Path: "/admin/plex-sync", Headers: previewHeaders(r)})
		writePreviewResponse(w, resp)
	})
	mux.HandleFunc("/admin/plex-sync/", func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		resp, _ := s.Handle(r.Context(), &pluginv1.HandleHTTPRequest{Method: r.Method, Path: r.URL.Path, Headers: previewHeaders(r), Body: body})
		writePreviewResponse(w, resp)
	})
	mux.HandleFunc("/admin/plugins/community.silo-plex-watch-sync", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/plex-sync?theme=midnight-cinema", http.StatusFound)
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8765"
	}
	preview := httptest.NewServer(mux)
	defer preview.Close()
	fmt.Printf("Plex Watch Sync UI preview — MOCK DATA ONLY: %s/admin/plex-sync?theme=midnight-cinema\n", preview.URL)
	select {}
}

func previewHeaders(r *http.Request) map[string]string {
	theme := r.URL.Query().Get("theme")
	if theme == "" {
		theme = "midnight-cinema"
	}
	return map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin", "X-Silo-Theme": theme}
}

func writePreviewResponse(w http.ResponseWriter, resp *pluginv1.HandleHTTPResponse) {
	for k, v := range resp.GetHeaders() {
		w.Header().Set(k, v)
	}
	w.WriteHeader(int(resp.GetStatusCode()))
	_, _ = w.Write(resp.GetBody())
}

func timePtr(t time.Time) *time.Time { return &t }
func int64Ptr(v int64) *int64        { return &v }
