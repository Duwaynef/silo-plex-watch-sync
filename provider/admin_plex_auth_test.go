package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminPlexAuthKeepsTokensServerSide(t *testing.T) {
	const pinCode = "pin-code-secret"
	const ownerToken = "plex-owner-token-secret"
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/pins":
			writeJSON(w, `{"id":123,"code":"`+pinCode+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/pins/123":
			if r.URL.Query().Get("code") != pinCode {
				t.Errorf("PIN poll code = %q", r.URL.Query().Get("code"))
			}
			writeJSON(w, `{"id":123,"code":"`+pinCode+`","authToken":"`+ownerToken+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/user":
			if r.Header.Get("X-Plex-Token") != ownerToken {
				t.Errorf("user lookup token = %q", r.Header.Get("X-Plex-Token"))
			}
			writeJSON(w, `{"id":1,"uuid":"owner-uuid","username":"owner"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/resources":
			writeJSON(w, `[{"name":"Home Plex","clientIdentifier":"machine-1","provides":"server","owned":true,"connections":[{"uri":"http://127.0.0.1:32400","relay":false}]}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	server := NewServer(plex.Client())
	server.plexTVBase = plex.URL
	server.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	start := server.startAdminPlexAuth(context.Background(), 42)
	if start.GetStatusCode() != http.StatusOK {
		t.Fatalf("start status=%d body=%s", start.GetStatusCode(), start.GetBody())
	}
	var started struct {
		FlowID string `json:"flow_id"`
	}
	if err := json.Unmarshal(start.GetBody(), &started); err != nil || started.FlowID == "" {
		t.Fatalf("start response=%s err=%v", start.GetBody(), err)
	}

	wrongAdmin := server.pollAdminPlexAuth(context.Background(), 99, started.FlowID)
	if wrongAdmin.GetStatusCode() != http.StatusGone {
		t.Fatalf("wrong admin status=%d", wrongAdmin.GetStatusCode())
	}
	correctAdmin := server.pollAdminPlexAuth(context.Background(), 42, started.FlowID)
	if correctAdmin.GetStatusCode() != http.StatusOK || !strings.Contains(string(correctAdmin.GetBody()), "choose_server") {
		t.Fatalf("correct admin response=%d %s", correctAdmin.GetStatusCode(), correctAdmin.GetBody())
	}
	for _, secret := range []string{ownerToken, pinCode} {
		if strings.Contains(string(correctAdmin.GetBody()), secret) {
			t.Fatalf("authorization poll response leaked a secret: %s", correctAdmin.GetBody())
		}
	}
}

func TestAdminPlexAuthWithoutOwnedServerExpires(t *testing.T) {
	var resourceLookups int
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/pins":
			writeJSON(w, `{"id":321,"code":"empty-server-pin"}`)
		case "/api/v2/pins/321":
			writeJSON(w, `{"authToken":"owner-token"}`)
		case "/api/v2/user":
			writeJSON(w, `{"id":1,"uuid":"owner-uuid"}`)
		case "/api/v2/resources":
			resourceLookups++
			writeJSON(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()

	server := NewServer(plex.Client())
	server.plexTVBase = plex.URL
	started := server.startAdminPlexAuth(context.Background(), 5)
	var response struct {
		FlowID string `json:"flow_id"`
	}
	if err := json.Unmarshal(started.GetBody(), &response); err != nil {
		t.Fatal(err)
	}
	firstPoll := server.pollAdminPlexAuth(context.Background(), 5, response.FlowID)
	secondPoll := server.pollAdminPlexAuth(context.Background(), 5, response.FlowID)
	if !strings.Contains(string(firstPoll.GetBody()), "no_servers") || secondPoll.GetStatusCode() != http.StatusGone || resourceLookups != 1 {
		t.Fatalf("polls=%s then %d %s, resource lookups=%d", firstPoll.GetBody(), secondPoll.GetStatusCode(), secondPoll.GetBody(), resourceLookups)
	}
}
