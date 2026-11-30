package provider

import (
	"context"
	"net/http"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestAdminRouteIsAdminOnly(t *testing.T) {
	server := NewServer(nil)
	for _, tc := range []struct {
		name    string
		headers map[string]string
		status  int32
	}{
		{name: "anonymous", status: 403},
		{name: "regular user", headers: map[string]string{"X-Silo-User-Id": "7", "X-Silo-User-Role": "user"}, status: 403},
		{name: "admin", headers: map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin"}, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
				Method: "GET", Path: "/admin/plex-sync", Headers: tc.headers,
			})
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if response.GetStatusCode() != tc.status {
				t.Fatalf("status = %d, want %d", response.GetStatusCode(), tc.status)
			}
			if tc.status == http.StatusOK && len(response.GetBody()) == 0 {
				t.Fatal("admin page body is empty")
			}
		})
	}
}
