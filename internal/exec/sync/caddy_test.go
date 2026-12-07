package sync

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/jeeftor/caddy-dns-sync/internal/api"
)

// TestSyncCaddyWithUnboundHonorsAdminHost verifies that CaddyAdminHost controls
// only the admin API connection while CaddyServerIP remains the DNS target.
func TestSyncCaddyWithUnboundHonorsAdminHost(t *testing.T) {
	caddyAdminHit := false
	caddyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/config/" {
			t.Fatalf("unexpected Caddy path %s", r.URL.Path)
		}
		caddyAdminHit = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"apps": {
				"http": {
					"servers": {
						"srv0": {
							"routes": [
								{
									"match": [{"host": ["app.example.com"]}],
									"handle": [
										{
											"handler": "reverse_proxy",
											"upstreams": [{"dial": "10.0.0.5:8080"}]
										}
									]
								}
							]
						}
					}
				}
			}
		}`)
	}))
	defer caddyServer.Close()

	caddyURL, err := url.Parse(caddyServer.URL)
	if err != nil {
		t.Fatalf("failed to parse Caddy server URL: %v", err)
	}
	_, caddyPortString, err := net.SplitHostPort(caddyURL.Host)
	if err != nil {
		t.Fatalf("failed to split Caddy host/port: %v", err)
	}
	caddyPort, err := strconv.Atoi(caddyPortString)
	if err != nil {
		t.Fatalf("failed to parse Caddy port: %v", err)
	}

	var addedServer string
	unboundServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/unbound/settings/searchHostOverride":
			fmt.Fprint(w, `{"rows":[],"rowCount":0}`)
		case "/api/unbound/settings/addHostOverride":
			var payload struct {
				Host api.DNSOverride `json:"host"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("failed to decode add payload: %v", err)
			}
			addedServer = payload.Host.Server
			fmt.Fprint(w, `{"result":"saved","uuid":"override-1"}`)
		case "/api/unbound/service/reconfigure":
			fmt.Fprint(w, `{"result":"saved"}`)
		case "/api/core/firmware/backup":
			fmt.Fprint(w, `{"result":"saved"}`)
		default:
			t.Fatalf("unexpected Unbound path %s", r.URL.Path)
		}
	}))
	defer unboundServer.Close()

	result, err := SyncCaddyWithUnbound(api.NewClient(api.Config{
		APIKey:    "key",
		APISecret: "secret",
		BaseURL:   unboundServer.URL,
		Insecure:  true,
	}), CaddySyncOptions{
		BaseSyncOptions: BaseSyncOptions{
			DryRun:           false,
			CaddyServerIP:    "192.0.2.10", // TEST-NET-1; must never be dialed
			CaddyServerPort:  caddyPort,
			CaddyAdminHost:   "127.0.0.1",
			EntryDescription: "managed by test",
		},
	})
	if err != nil {
		t.Fatalf("SyncCaddyWithUnbound failed: %v", err)
	}
	if !caddyAdminHit {
		t.Fatal("expected Caddy admin API to be contacted via AdminHost")
	}
	if len(result.ToAdd) != 1 || result.ToAdd[0] != "app.example.com" {
		t.Fatalf("expected app.example.com to be added, got %v", result.ToAdd)
	}
	if addedServer != "192.0.2.10" {
		t.Fatalf("expected DNS target to be CaddyServerIP 192.0.2.10, got %q", addedServer)
	}
}
