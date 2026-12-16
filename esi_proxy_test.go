package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"
)

const proxyTestStatus = `{"name":"EVE ESI Proxy","api_version":1,"esi_enabled":true,"registration_enabled":true,"scope_upgrades_enabled":true,"max_compatibility_date":"2026-11-19"}`
const proxyTestRequest = `{"registration_code":"private","user_code":"ABCD-1234","expires_in":30,"interval":1}`

func TestESIProxyRegistrationAndSwitch(t *testing.T) {
	var empty atomic.Bool
	var polls, shipCalls, locationCalls atomic.Int32
	pilots := []proxyPilot{
		{ID: 123, Name: "Proxy Pilot", Status: "active", Scopes: esiScopes},
		{ID: 456, Name: "Offline", Status: "reauthentication_required"},
		{ID: 789, Name: "No access", Status: "active"},
		{ID: 900, Name: "Idle Pilot", Status: "active", Scopes: esiScopes},
	}
	cachedAt := time.Now().UTC().Truncate(time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/custom")
		wantAuth := "Bearer esip_test"
		if path == "/v1/status" || path == "/v1/register" || path == "/v1/token" {
			wantAuth = ""
		}
		if r.Header.Get("Authorization") != wantAuth {
			t.Error("wrong credentials on", path)
		}
		if strings.HasPrefix(path, "/esi/") && r.Header.Get("X-Compatibility-Date") != "2026-10-16" {
			t.Error("missing compatibility date", path)
		}
		caller := ""
		if strings.HasPrefix(path, "/esi/characters/") || strings.HasPrefix(path, "/esi/universe/structures/") {
			caller = "123"
		}
		if r.Header.Get("X-ESI-Character-ID") != caller {
			t.Error("wrong caller on", path)
		}
		if r.Method == "POST" && r.Header.Get("Content-Type") != "application/json" {
			t.Error("registration needs JSON")
		}
		switch r.Method + " " + path {
		case "GET /v1/status":
			fmt.Fprint(w, proxyTestStatus)
		case "POST /v1/register":
			var req struct {
				Name   string `json:"application_name"`
				Scopes []string
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Name != "Evela" || !slices.Equal(req.Scopes, []string{shipScope, locationScope, structureScope}) {
				t.Error("incorrect registration request")
			}
			w.WriteHeader(202)
			fmt.Fprint(w, proxyTestRequest)
		case "POST /v1/token":
			var req map[string]string
			if json.NewDecoder(r.Body).Decode(&req) != nil || req["grant_type"] != "registration_code" || req["registration_code"] != "private" {
				t.Error("invalid pickup")
			}
			if polls.Add(1) == 1 {
				w.Header().Set("X-ESI-Proxy-Error-Source", "proxy")
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"authorization_pending"}`)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "esip_test", "scopes": esiScopes, "characters": pilots})
		case "GET /v1/application":
			json.NewEncoder(w).Encode(map[string]any{"scopes": esiScopes})
		case "GET /v1/characters":
			if empty.Load() {
				fmt.Fprint(w, "[]")
				return
			}
			json.NewEncoder(w).Encode(pilots)
		case "GET /esi/characters/123/ship/":
			shipCalls.Add(1)
			w.Header().Set("X-ESI-Proxy-Cache", "HIT")
			w.Header().Set("X-ESI-Proxy-Cached-At", cachedAt.Format(time.RFC3339))
			fmt.Fprint(w, `{"ship_type_id":42,"ship_item_id":100}`)
		case "GET /esi/characters/123/location/":
			locationCalls.Add(1)
			w.Header().Set("X-ESI-Proxy-Cached-At", cachedAt.Format(time.RFC3339))
			fmt.Fprint(w, `{"solar_system_id":5,"structure_id":6}`)
		case "GET /esi/universe/systems/5/":
			fmt.Fprint(w, `{"name":"System"}`)
		case "GET /esi/universe/structures/6/":
			fmt.Fprint(w, `{"name":"Dock"}`)
		case "GET /esi/universe/types/42/":
			fmt.Fprint(w, `{"name":"Loki","group_id":9}`)
		case "GET /esi/universe/groups/9/":
			fmt.Fprint(w, `{"name":"Cruiser"}`)
		default:
			t.Error("unexpected request", path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	base := server.URL + "/custom"
	p, err := newESIProxy(base+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	var code string
	if err = p.connect(ctx, func(value string) { code = value }); err != nil {
		t.Fatal(err)
	}
	if code != "ABCD-1234" || len(p.accounts) != 4 {
		t.Fatal("missing comparison code or initial roster")
	}
	service := newESIService(filepath.Join(t.TempDir(), "esi.dat"))
	service.config.Accounts[123] = &esiAccount{Ship: shipRecord{CharacterID: 123, CharacterName: "Direct Pilot"}, Token: esiToken{AccessToken: "direct-access", RefreshToken: "direct-refresh"}}
	if err = service.useProxy(p); err != nil {
		t.Fatal(err)
	}
	if err = service.refreshAccounts(ctx); err != nil || shipCalls.Load() != 0 || locationCalls.Load() != 0 {
		t.Fatal("proxy polled before any game logs were available", err)
	}
	logs := &logSnapshot{Logs: []*parsedLog{
		{Character: " PROXY PILOT ", EntrySeconds: []int64{cachedAt.Unix()}},
		{Character: "Idle Pilot", SessionStarted: cachedAt.Add(-time.Hour)},
		{Character: "Offline", SessionStarted: cachedAt},
		{Character: "No access", SessionStarted: cachedAt},
	}}
	p.recentPilots = recentProxyPilots(logs, cachedAt)
	if err = service.refreshAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if p.accounts[123].Ship.TypeName != "Loki" || p.accounts[123].Location.StructureName != "Dock" || p.accounts[456].Ship.Error == "" {
		t.Fatal("bad proxy observations or status")
	}
	if got := characterESIStatus(p.accounts[900].Ship); got != proxyIdleStatus {
		t.Fatalf("inactive pilot status = %q", got)
	}
	p.recentPilots = recentProxyPilots(logs, cachedAt.Add(proxyActivityWindow+time.Second))
	if err = service.refreshShips(ctx); err != nil || shipCalls.Load() != 1 || locationCalls.Load() != 1 {
		t.Fatal("expired activity did not pause polling", err)
	}
	data, err := os.ReadFile(service.file)
	if err != nil || strings.Contains(string(data), "esip_test") || strings.Contains(string(data), "direct-refresh") {
		t.Fatal("grant storage failed")
	}
	loaded := newESIService(service.file)
	if err = loaded.load(); err != nil {
		t.Fatal(err)
	}
	if loaded.proxy == nil || loaded.proxy.base != base {
		t.Fatal("proxy settings lost")
	}
	logs.Logs = append(logs.Logs, &parsedLog{Character: "Proxy Pilot", SessionStarted: cachedAt.Add(time.Hour)})
	loaded.proxy.recentPilots = recentProxyPilots(logs, cachedAt.Add(time.Hour))
	if err = loaded.refreshShips(ctx); err != nil {
		t.Fatal(err)
	}
	if shipCalls.Load() != 2 || locationCalls.Load() != 2 {
		t.Fatal("new session did not resume both lookups")
	}
	if len(loaded.config.ShipHistory[123]) != 1 || loaded.config.ShipHistory[123][0].Observations != 1 || !loaded.config.LocationHistory[123][0].LastSeen.Equal(cachedAt) {
		t.Fatal("duplicate cached observation")
	}
	empty.Store(true)
	if err = loaded.refreshShips(ctx); err != nil || len(loaded.records()) != 0 {
		t.Fatal("removed pilots still visible", err)
	}
	if err = loaded.configure(defaultESIClientID, defaultESICallbackPort); err != nil {
		t.Fatal(err)
	}
	direct := newESIService(service.file)
	if err = direct.load(); err != nil {
		t.Fatal(err)
	}
	account := direct.activeAccounts()[123]
	if direct.proxy != nil || account == nil || account.Ship.CharacterName != "Direct Pilot" || account.Token.AccessToken != "direct-access" || account.Token.RefreshToken != "direct-refresh" || direct.config.ProxyTokens[base] != "esip_test" {
		t.Fatal("switch lost sign-ins")
	}
}

func TestESIProxyUpgradeCancellation(t *testing.T) {
	var cancelled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" && r.Header.Get("Authorization") != "Bearer existing" {
			t.Error("missing original grant")
		}
		switch r.URL.Path {
		case "/v1/status":
			fmt.Fprint(w, proxyTestStatus)
		case "/v1/application":
			json.NewEncoder(w).Encode(map[string]any{"scopes": []string{shipScope, locationScope}})
		case "/v1/application/scopes":
			var req struct{ Scopes []string }
			if json.NewDecoder(r.Body).Decode(&req) != nil || !slices.Equal(req.Scopes, []string{structureScope}) {
				t.Error("upgrade must request only missing scopes")
			}
			w.WriteHeader(202)
			fmt.Fprint(w, proxyTestRequest)
		case "/v1/register/cancel":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["registration_code"] != "private" {
				t.Error("wrong cancellation body")
			}
			cancelled.Store(true)
			w.WriteHeader(204)
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}))
	defer server.Close()
	p, err := newESIProxy(server.URL, "existing")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = p.connect(ctx, func(string) { cancel() })
	if !errors.Is(err, context.Canceled) || !cancelled.Load() || p.token != "existing" {
		t.Fatal("upgrade cancellation failed", err)
	}
}

func TestESIProxyDialog(t *testing.T) {
	ui, _ := newDamageFilterTestUI(t)
	ui.openESISettings()
	defer ui.esiDialog.Close()
	ui.esiMode.SetSelected(esiProxyMode)
	if ui.proxyURL.Size().Width == 0 || ui.proxyURL.Text != "" || ui.proxyURL.PlaceHolder != "http://localhost:8088/esi-proxy" {
		t.Fatal("wrong proxy default")
	}
	for _, invalid := range []string{"http://example.com:80", "http://localhost:0", "http://127.0.0.1:9000/a?b", "http://user@localhost:8080", "https://localhost:8088"} {
		if _, err := parseESIProxyURL(invalid); err == nil {
			t.Error("accepted", invalid)
		}
	}
	ui.loginScopeChecks[2].SetChecked(false)
	captureWindowPreview(t, ui.esiDialog, os.Getenv("EVELA_PROXY_CAPTURE"))
	test.Tap(ui.saveESI)
	select {
	case a := <-ui.esiActions:
		if a.Kind != "proxy" || a.ProxyURL != defaultESIProxyURL || !ui.cancelProxy.Visible() {
			t.Fatal("wrong proxy action")
		}
		if path := os.Getenv("EVELA_PROXY_CAPTURE"); path != "" {
			ui.showProxyCode("ABCD-1234")
			captureWindowPreview(t, ui.esiDialog, path+".pending.png")
		}
		test.Tap(ui.cancelProxy)
		if a.ProxyContext.Err() == nil {
			t.Error("cancel did not stop request")
		}
		ui.finishProxyRequest("Cancelled")
	default:
		t.Fatal("missing proxy action")
	}
	ui.esiMode.SetSelected(esiAuthMode)
	test.Tap(ui.saveESI)
	if a := <-ui.esiActions; a.Kind != "configure" || a.ClientID != defaultESIClientID {
		t.Fatal("direct settings lost")
	}
}

func TestESIProxyStaleAndUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/esi/characters/123/ship/":
			w.Header().Set("X-ESI-Proxy-Cache", "STALE")
			fmt.Fprint(w, `{"ship_type_id":42}`)
		case "/esi/characters/123/location/":
			w.Header().Set("X-ESI-Proxy-Error-Source", "esi")
			w.WriteHeader(401)
		case "/v1/characters":
			w.Header().Set("X-ESI-Proxy-Error-Source", "proxy")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"invalid_token"}`)
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}))
	defer server.Close()
	p, err := newESIProxy(server.URL, "existing")
	if err != nil {
		t.Fatal(err)
	}
	p.ready = true
	p.recentPilots = map[string]bool{"pilot": true}
	p.replaceRoster([]proxyPilot{{ID: 123, Name: "Pilot", Scopes: esiScopes, Status: "active"}})
	service := newESIService(filepath.Join(t.TempDir(), "esi.dat"))
	if err = service.useProxy(p); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = service.refreshAccounts(ctx); err == nil || len(service.config.ShipHistory) != 0 || p.token != "existing" || !strings.Contains(p.accounts[123].Location.Error, "sign-in") {
		t.Fatal("stale or unauthorized ESI response mishandled", err)
	}
	if err = service.refreshShips(ctx); !errors.Is(err, errProxyRevoked) || len(service.config.ProxyTokens) != 0 || len(service.records()) != 0 || service.proxy == nil {
		t.Fatal("revoked proxy grant mishandled", err)
	}
}

func TestProxyBackgroundActivity(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	folder := t.TempDir()
	write := func(name, pilot string, at time.Time) {
		t.Helper()
		data := fmt.Sprintf("Listener: %s\n[ %s ] (notify) Noncombat activity\n", pilot, at.Format(logTimeLayout))
		if err := os.WriteFile(filepath.Join(folder, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("active.txt", "Active", now.Add(-proxyActivityWindow))
	write("archive.txt", "Archived", now.Add(-24*time.Hour))
	write("future.txt", "Future", now.Add(time.Hour))
	index := newProxyLogIndex()
	defer index.close()
	snapshot, err := index.refresh(context.Background(), []string{folder}, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	recent := recentProxyPilots(snapshot, now)
	if len(recent) != 1 || !recent["active"] {
		t.Fatalf("unexpected recent pilots: %v", recent)
	}
	if len(recentProxyPilots(snapshot, now.Add(time.Second))) != 0 {
		t.Fatal("activity never expired")
	}
}
