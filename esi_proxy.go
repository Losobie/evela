package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultESIProxyURL = "http://localhost:8088/esi-proxy"
const esiCompatibilityDate = "2026-10-16"
const proxyActivityWindow = 15 * time.Minute
const proxyIdleStatus = "Paused · no recent game logs"

var (
	errProxyRevoked = errors.New("ESI Proxy registration revoked. Connect again in Configure ESI")
	errProxyPending = errors.New("waiting for ESI Proxy approval")
	errProxySlow    = errors.New("ESI Proxy requested slower polling")
)

func parseESIProxyURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultESIProxyURL, nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") {
		return "", errors.New("use an HTTP address on localhost or 127.0.0.1 with a port and no query or fragment")
	}
	if _, err := parseCallbackPort(u.Port()); err != nil {
		return "", errors.New("ESI Proxy needs a port from 1 to 65535")
	}
	if u.Path != "" && u.Path != "/" && path.Clean(u.Path) != strings.TrimRight(u.Path, "/") {
		return "", errors.New("invalid ESI Proxy path")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

type proxyPilot struct {
	ID     int64  `json:"character_id"`
	Name   string `json:"character_name"`
	Status string
	Scopes []string
}

type esiProxy struct {
	base, token  string
	http         *http.Client
	ready        bool
	accounts     map[int64]*esiAccount
	recentPilots map[string]bool
	backoffUntil map[proxyOperation]time.Time
}

// Game timestamps keep copied archives from activating a pilot. EntrySeconds
// includes noncombat messages, and a new session may still have only a header.
func recentProxyPilots(snapshot *logSnapshot, now time.Time) map[string]bool {
	recent := make(map[string]bool)
	cutoff := now.Add(-proxyActivityWindow).Unix()
	for _, log := range snapshot.Logs {
		start := log.SessionStarted.Unix()
		if start >= cutoff && start <= now.Unix() {
			recent[characterKey(log.Character)] = true
			continue
		}
		// EntrySeconds is sorted. Ignore future timestamps from a skewed clock.
		i, _ := slices.BinarySearch(log.EntrySeconds, cutoff)
		if i < len(log.EntrySeconds) && log.EntrySeconds[i] <= now.Unix() {
			recent[characterKey(log.Character)] = true
		}
	}
	return recent
}

type proxyOperation struct {
	route     string
	character int64
}

// Save the grant and mode together, preserving the direct sign-ins even for
// characters that appear in both rosters.
func (service *esiService) useProxy(p *esiProxy) error {
	previous := service.config
	tokens := maps.Clone(previous.ProxyTokens)
	if tokens == nil {
		tokens = make(map[string]string)
	}
	tokens[p.base] = p.token
	service.config.UseProxy = true
	service.config.ProxyURL = p.base
	service.config.ProxyTokens = tokens
	if err := service.save(); err != nil {
		service.config = previous
		return fmt.Errorf("save ESI Proxy registration: %w", err)
	}
	if service.proxy != nil {
		service.proxy.http.CloseIdleConnections()
	}
	service.proxy = p
	service.structureNames = nil
	return nil
}

func newESIProxy(base, token string) (*esiProxy, error) {
	base, err := parseESIProxyURL(base)
	if err != nil {
		return nil, err
	}
	return &esiProxy{base: base, token: token, http: &http.Client{
		Timeout: 15 * time.Second, Transport: &http.Transport{IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// The proxy owns EVE credentials. Only its own bearer can enter this client.
func (p *esiProxy) call(ctx context.Context, method, route string, body any, character int64, result any) (time.Time, error) {
	var at time.Time
	var data bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&data).Encode(body); err != nil {
			return at, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+route, &data)
	if err != nil {
		return at, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", esiUserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if route != "/v1/status" && p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if character > 0 {
		req.Header.Set("X-ESI-Character-ID", strconv.FormatInt(character, 10))
	}
	op := proxyOperation{route, character}
	forwarded := strings.HasPrefix(route, "/esi/")
	if forwarded {
		if until, ok := p.backoffUntil[op]; ok {
			if time.Now().Before(until) {
				return at, fmt.Errorf("ESI Proxy busy until %s UTC", until.UTC().Format("15:04:05"))
			}
			delete(p.backoffUntil, op)
		}
		req.Header.Set("X-Compatibility-Date", esiCompatibilityDate)
	}
	res, err := p.http.Do(req)
	if err != nil {
		return at, err
	}
	defer res.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(res.Body, 2<<20))
	// One pilot's renewal or throttled ship lookup must not pause the whole roster.
	if forwarded && (res.StatusCode == 503 || res.Header.Get("X-ESI-Proxy-Cache") == "STALE" || res.Header.Get("X-ESI-Proxy-Throttle") != "" || esiRateLimited(res)) {
		if p.backoffUntil == nil {
			p.backoffUntil = make(map[proxyOperation]time.Time)
		}
		p.backoffUntil[op] = esiRetryTime(res.Header)
	}
	if res.StatusCode/100 != 2 {
		source := res.Header.Get("X-ESI-Proxy-Error-Source")
		if source == "esi" && res.StatusCode == http.StatusUnauthorized {
			return at, errors.New("check character sign-in in ESI Proxy")
		}
		if source == "proxy" {
			var problem struct{ Error string }
			if decoder.Decode(&problem) == nil {
				switch problem.Error {
				case "invalid_token":
					if res.StatusCode == 401 {
						p.token = ""
						return at, errProxyRevoked
					}
				case "authorization_pending":
					return at, errProxyPending
				case "slow_down":
					return at, errProxySlow
				case "access_denied":
					return at, errors.New("ESI Proxy registration declined")
				case "expired_token":
					return at, errors.New("ESI Proxy registration expired")
				case "insufficient_scope":
					return at, errors.New("reconnect in Configure ESI to request missing proxy permissions")
				case "character_unavailable", "character_missing_scope":
					return at, errors.New("check character permissions and sign-in in ESI Proxy")
				}
			}
		}
		return at, &httpStatusError{res.StatusCode}
	}
	if res.Header.Get("X-ESI-Proxy-Cache") == "STALE" {
		return at, errors.New("ESI Proxy returned stale data")
	}
	if cached := res.Header.Get("X-ESI-Proxy-Cached-At"); cached != "" {
		at, err = time.Parse(time.RFC3339Nano, cached)
		if err != nil {
			return time.Time{}, errors.New("invalid ESI Proxy cache timestamp")
		}
	}
	if result != nil {
		err = decoder.Decode(result)
	}
	return at, err
}

func (p *esiProxy) check(ctx context.Context) ([]string, error) {
	var status struct {
		Name     string
		Version  int    `json:"api_version"`
		Enabled  bool   `json:"esi_enabled"`
		Date     string `json:"max_compatibility_date"`
		Register bool   `json:"registration_enabled"`
		Upgrade  bool   `json:"scope_upgrades_enabled"`
	}
	if _, err := p.call(ctx, "GET", "/v1/status", nil, 0, &status); err != nil {
		return nil, err
	}
	if status.Name != "EVE ESI Proxy" || status.Version != 1 || !status.Enabled || status.Date < esiCompatibilityDate {
		return nil, errors.New("incompatible ESI Proxy or ESI forwarding disabled")
	}
	var grant struct{ Scopes []string }
	if p.token != "" {
		if _, err := p.call(ctx, "GET", "/v1/application", nil, 0, &grant); err != nil && !errors.Is(err, errProxyRevoked) {
			return nil, err
		}
	}
	var missing []string
	for _, scope := range esiScopes {
		if !slices.Contains(grant.Scopes, scope) {
			missing = append(missing, scope)
		}
	}
	if len(missing) > 0 && ((p.token == "" && !status.Register) || (p.token != "" && !status.Upgrade)) {
		return nil, errors.New("ESI Proxy permission requests are disabled")
	}
	return missing, nil
}

func (p *esiProxy) connect(ctx context.Context, showCode func(string)) error {
	missing, err := p.check(ctx)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		p.ready = true
		return p.syncRoster(ctx)
	}
	route := "/v1/application/scopes"
	body := map[string]any{"scopes": missing}
	if p.token == "" {
		route = "/v1/register"
		body["application_name"] = "Evela"
		body["application_version"] = "1.0"
	}
	var pending struct {
		Code     string `json:"registration_code"`
		UserCode string `json:"user_code"`
		Expires  int    `json:"expires_in"`
		Interval int
	}
	if _, err = p.call(ctx, "POST", route, body, 0, &pending); err != nil {
		return err
	}
	if pending.Code == "" || pending.UserCode == "" || pending.Expires < 1 || pending.Interval < 1 {
		return errors.New("invalid ESI Proxy registration response")
	}
	wait, cancel := context.WithTimeout(ctx, time.Duration(pending.Expires)*time.Second)
	defer cancel()
	showCode(pending.UserCode)
	interval := time.Duration(pending.Interval) * time.Second
	poll := map[string]string{"grant_type": "registration_code", "registration_code": pending.Code}
	for {
		select {
		case <-wait.Done():
			cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			p.call(cleanup, "POST", "/v1/register/cancel", map[string]string{"registration_code": pending.Code}, 0, nil)
			return wait.Err()
		case <-time.After(interval):
		}
		var grant struct {
			Token      string `json:"access_token"`
			Characters []proxyPilot
		}
		_, err = p.call(wait, "POST", "/v1/token", poll, 0, &grant)
		if err != nil && wait.Err() != nil {
			continue
		}
		switch err {
		case errProxyPending:
			continue
		case errProxySlow:
			interval += 5 * time.Second
			continue
		case nil:
			if p.token == "" {
				p.token = grant.Token
			}
			if p.token == "" {
				return errors.New("ESI Proxy returned no application token")
			}
			p.ready = true
			p.replaceRoster(grant.Characters)
			return nil
		default:
			return err
		}
	}
}

func (p *esiProxy) syncRoster(ctx context.Context) error {
	if p.token == "" {
		return errProxyRevoked
	}
	if !p.ready {
		missing, err := p.check(ctx)
		if err != nil {
			return err
		}
		if p.token == "" {
			return errProxyRevoked
		}
		if len(missing) > 0 {
			return errors.New("reconnect in Configure ESI to request missing proxy permissions")
		}
		p.ready = true
	}
	var pilots []proxyPilot
	if _, err := p.call(ctx, "GET", "/v1/characters", nil, 0, &pilots); err != nil {
		p.ready = false
		return err
	}
	p.replaceRoster(pilots)
	return nil
}

func (p *esiProxy) replaceRoster(pilots []proxyPilot) {
	next := make(map[int64]*esiAccount, len(pilots))
	for _, pilot := range pilots {
		if pilot.ID <= 0 || strings.TrimSpace(pilot.Name) == "" {
			continue
		}
		account := p.accounts[pilot.ID]
		if account == nil {
			account = &esiAccount{}
		}
		if pilot.Status != "active" || !slices.Contains(pilot.Scopes, shipScope) {
			account.Ship = shipRecord{}
		}
		if pilot.Status != "active" || !slices.Contains(pilot.Scopes, locationScope) {
			account.Location = locationRecord{}
		} else if !slices.Contains(pilot.Scopes, structureScope) {
			account.Location.StructureName = ""
		}
		account.Ship.CharacterID, account.Ship.CharacterName = pilot.ID, pilot.Name
		account.Token.Scopes = append([]string{}, pilot.Scopes...)
		account.proxyStatus = pilot.Status
		next[pilot.ID] = account
	}
	p.accounts = next
}
