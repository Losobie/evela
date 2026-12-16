package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const shipScope = "esi-location.read_ship_type.v1"
const locationScope = "esi-location.read_location.v1"
const structureScope = "esi-universe.read_structures.v1"

var esiScopes = []string{shipScope, locationScope, structureScope}

const esiUserAgent = "Evela/1.0 (EVE Online desktop damage analyzer)"
const shipScopeMissing = "Ship tracking disabled: select " + shipScope + " and sign in again"
const locationScopeMissing = "Location tracking disabled: select " + locationScope + " and sign in again"
const structureScopeMissing = "Structure name unavailable: select " + structureScope + " when signing in"
const defaultESIClientID = "b680ade5175c4385a1e800b4bedb70bb"
const defaultESICallbackPort = 8080

func esiCallbackURL(port int) string { return fmt.Sprintf("http://localhost:%d/callback", port) }

func parseCallbackPort(text string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("callback port must be a number from 1 to 65535")
	}
	return port, nil
}

type shipRecord struct {
	CharacterID        int64
	CharacterName      string
	ShipID             int64
	TypeID             int64
	TypeName, ShipName string
	GroupID            int64
	ClassName          string
	ClassError         string `json:"-"`
	CheckedAt          time.Time
	Error              string
	TokenExpiresAt     time.Time      `json:"-"`
	CanRefresh         bool           `json:"-"`
	Location           locationRecord `json:"-"`
	Scopes             []string       `json:"-"`
}

func characterKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

func (ship shipRecord) current() bool {
	return ship.TypeID > 0 && ship.TypeName != "" && ship.Error == "" && time.Since(ship.CheckedAt) < 90*time.Second
}

func shipLabel(name string, ships map[string]shipRecord) string {
	ship, ok := ships[characterKey(name)]
	if !ok {
		return "Not connected"
	}
	if ship.current() {
		return ship.TypeName
	}
	if ship.TypeName != "" {
		return ship.TypeName + " (stale)"
	}
	return "Ship unavailable"
}

type esiToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	Scopes       []string  `json:"scopes"`
}
type esiAccount struct {
	proxyStatus string
	Ship        shipRecord
	Location    locationRecord
	Token       esiToken
}
type esiConfig struct {
	UseProxy        bool              `json:",omitempty"`
	ProxyURL        string            `json:",omitempty"`
	ProxyTokens     map[string]string `json:",omitempty"`
	ClientID        string
	CallbackPort    int
	Accounts        map[int64]*esiAccount
	ShipHistory     shipHistory        `json:",omitempty"`
	LocationHistory locationHistory    `json:",omitempty"`
	LogLocations    logLocationHistory `json:",omitempty"`
}

// The ESI worker owns this service. UI snapshots contain ship data only.
type esiService struct {
	proxy                 *esiProxy
	config                esiConfig
	file                  string
	http                  *http.Client
	baseURL, discoveryURL string
	metadata              *ssoMetadata
	metadataAt            time.Time
	shipTypes             map[int64]shipTypeInfo
	groupNames            map[int64]string
	systemNames           map[int64]string
	stationNames          map[int64]string
	structureNames        map[structureNameKey]cachedStructureName
	backoffUntil          time.Time
	now                   func() time.Time
}

func newESIService(file string) *esiService {
	return &esiService{file: file, config: esiConfig{ClientID: defaultESIClientID, CallbackPort: defaultESICallbackPort, Accounts: map[int64]*esiAccount{}}, http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}, baseURL: "https://esi.evetech.net/latest", discoveryURL: "https://login.eveonline.com/.well-known/oauth-authorization-server", shipTypes: map[int64]shipTypeInfo{}, groupNames: map[int64]string{}, now: time.Now}
}

type shipTypeInfo struct {
	Name    string `json:"name"`
	GroupID int64  `json:"group_id"`
}

func (service *esiService) load() error {
	data, err := os.ReadFile(service.file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err = unsealESI(data)
	if err != nil {
		return fmt.Errorf("unlock saved ESI connections: %w", err)
	}
	var config esiConfig
	if err = json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("read ESI settings: %w", err)
	}
	if config.CallbackPort == 0 {
		config.CallbackPort = defaultESICallbackPort
	}
	if strings.TrimSpace(config.ClientID) == "" {
		config.ClientID = defaultESIClientID
	}
	if _, err := parseCallbackPort(strconv.Itoa(config.CallbackPort)); err != nil {
		return fmt.Errorf("read ESI settings: %w", err)
	}
	if config.UseProxy {
		proxy, err := newESIProxy(config.ProxyURL, config.ProxyTokens[config.ProxyURL])
		if err != nil {
			return err
		}
		service.proxy = proxy
	}
	service.config = config
	if service.config.Accounts == nil {
		service.config.Accounts = map[int64]*esiAccount{}
	}
	for id, account := range service.config.Accounts {
		if account == nil || account.Ship.CharacterID != id || id <= 0 {
			delete(service.config.Accounts, id)
			continue
		}
		// Older settings contain one last successful sighting. Preserve its actual
		// timestamp as a single observation, never as a claim about earlier logs.
		if len(service.config.ShipHistory[id]) == 0 {
			ship := account.Ship
			ship.Error = ""
			service.rememberShip(ship, false)
		}
		account.Ship.Error = "Waiting for ship refresh"
		account.Location.Error = "Waiting for location refresh"
	}
	return nil
}

func (service *esiService) save() error {
	data, err := json.Marshal(service.config)
	if err != nil {
		return err
	}
	data, err = sealESI(data)
	if err != nil {
		return fmt.Errorf("encrypt ESI connections: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(service.file), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(service.file), ".esi-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err = temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), service.file)
}

func (service *esiService) activeAccounts() map[int64]*esiAccount {
	if service.proxy != nil {
		return service.proxy.accounts
	}
	return service.config.Accounts
}

func (service *esiService) records() []shipRecord {
	var records []shipRecord
	for _, account := range service.activeAccounts() {
		record := account.Ship
		record.Location = account.Location
		record.Scopes = slices.Clone(account.Token.Scopes)
		record.TokenExpiresAt, record.CanRefresh = account.Token.ExpiresAt, account.Token.RefreshToken != ""
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].CharacterName < records[j].CharacterName })
	return records
}

func (service *esiService) configure(clientID string, port int) error {
	clientID = strings.TrimSpace(clientID)
	if err := service.validateConfiguration(clientID, port); err != nil {
		return err
	}
	previous := service.config
	service.config.ClientID, service.config.CallbackPort = clientID, port
	service.config.UseProxy = false
	if err := service.save(); err != nil {
		service.config = previous
		return fmt.Errorf("save ESI settings: %w", err)
	}
	if service.proxy != nil {
		service.proxy.http.CloseIdleConnections()
		service.proxy = nil
		service.structureNames = nil
	}
	return nil
}

func (service *esiService) validateConfiguration(clientID string, port int) error {
	if clientID == "" {
		return fmt.Errorf("enter your EVE application's public Client ID")
	}
	if _, err := parseCallbackPort(strconv.Itoa(port)); err != nil {
		return err
	}
	if len(service.config.Accounts) > 0 && service.config.ClientID != clientID {
		return fmt.Errorf("disconnect existing characters before changing the Client ID")
	}
	return nil
}

func (service *esiService) importTokens(ctx context.Context, access, refresh string) (*esiAccount, error) {
	if service.config.ClientID == "" {
		return nil, fmt.Errorf("configure the EVE application Client ID first")
	}
	access, refresh = strings.TrimSpace(access), strings.TrimSpace(refresh)
	if access == "" && refresh == "" {
		return nil, fmt.Errorf("enter an access token or a refresh token")
	}
	var token esiToken
	var identity ssoIdentity
	var err error
	if access == "" {
		token, identity, err = service.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {service.config.ClientID}})
		if token.RefreshToken == "" {
			token.RefreshToken = refresh
		}
	} else {
		identity, err = service.validateToken(ctx, access)
		token = esiToken{AccessToken: access, RefreshToken: refresh, ExpiresAt: identity.Expiry, Scopes: identity.Scopes}
		if err == nil && refresh != "" {
			var renewedIdentity ssoIdentity
			token, renewedIdentity, err = service.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {service.config.ClientID}})
			if err == nil && renewedIdentity.ID != identity.ID {
				return nil, fmt.Errorf("access and refresh tokens belong to different characters")
			}
			if token.RefreshToken == "" {
				token.RefreshToken = refresh
			}
		}
	}
	if err != nil {
		return nil, err
	}
	account := &esiAccount{Ship: shipRecord{CharacterID: identity.ID, CharacterName: identity.Name}, Token: token}
	previous := service.config.Accounts[identity.ID]
	service.config.Accounts[identity.ID] = account
	if err = service.save(); err != nil {
		if previous == nil {
			delete(service.config.Accounts, identity.ID)
		} else {
			service.config.Accounts[identity.ID] = previous
		}
		return nil, fmt.Errorf("save imported ESI tokens: %w", err)
	}
	return account, nil
}

type httpStatusError struct{ Status int }

func (err *httpStatusError) Error() string { return fmt.Sprintf("ESI returned HTTP %d", err.Status) }

func (service *esiService) requestJSON(ctx context.Context, method, endpoint, bearer string, form url.Values, result any) error {
	if strings.HasPrefix(endpoint, service.baseURL+"/") && time.Now().Before(service.backoffUntil) {
		return fmt.Errorf("ESI rate limit: retry after %s", service.backoffUntil.UTC().Format("15:04:05"))
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", esiUserAgent)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Compatibility-Date", esiCompatibilityDate)
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := service.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if strings.HasPrefix(endpoint, service.baseURL+"/") && esiRateLimited(response) {
		service.backoffUntil = esiRetryTime(response.Header)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &httpStatusError{response.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(response.Body, 2*1024*1024)).Decode(result)
}

func esiRateLimited(response *http.Response) bool {
	return response.StatusCode == 420 || response.StatusCode == 429 || response.Header.Get("X-Esi-Error-Limit-Remain") == "0"
}

func esiRetryTime(header http.Header) time.Time {
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil && seconds > 0 {
		return time.Now().Add(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(header.Get("Retry-After")); err == nil && at.After(time.Now()) {
		return at
	}
	if seconds, err := strconv.Atoi(header.Get("X-Esi-Error-Limit-Reset")); err == nil && seconds > 0 {
		return time.Now().Add(time.Duration(seconds) * time.Second)
	}
	return time.Now().Add(time.Minute)
}

// A nil account selects a public operation. Only direct ESI can renew EVE tokens.
func (service *esiService) getESI(ctx context.Context, route string, account *esiAccount, result any) (time.Time, error) {
	if p := service.proxy; p != nil {
		if p.token == "" {
			return time.Time{}, errProxyRevoked
		}
		var id int64
		if account != nil {
			id = account.Ship.CharacterID
		}
		at, err := p.call(ctx, http.MethodGet, "/esi"+route, nil, id, result)
		if at.IsZero() {
			at = service.now()
		}
		return at.UTC(), err
	}
	endpoint := service.baseURL + route
	var token string
	if account != nil {
		token = account.Token.AccessToken
	}
	err := service.requestJSON(ctx, http.MethodGet, endpoint, token, nil, result)
	var status *httpStatusError
	if account != nil && errors.As(err, &status) && status.Status == http.StatusUnauthorized {
		if err = service.renew(ctx, account); err == nil {
			err = service.requestJSON(ctx, http.MethodGet, endpoint, account.Token.AccessToken, nil, result)
		}
	}
	return service.now().UTC(), err
}

func (service *esiService) refreshShips(ctx context.Context) error {
	if p := service.proxy; p != nil {
		if err := p.syncRoster(ctx); err != nil {
			for _, account := range p.accounts {
				account.Ship.Error = "ESI Proxy offline"
				account.Location.Error = account.Ship.Error
			}
			if errors.Is(err, errProxyRevoked) {
				delete(service.config.ProxyTokens, p.base)
				p.accounts = nil
				return errors.Join(err, service.save())
			}
			return fmt.Errorf("ESI Proxy: %w", err)
		}
	}
	return service.refreshAccounts(ctx)
}

func (service *esiService) refreshAccounts(ctx context.Context) error {
	var issues []string
	for _, account := range service.activeAccounts() {
		if p := service.proxy; p != nil {
			if account.proxyStatus != "active" {
				account.Ship.Error = "ESI Proxy: " + strings.ReplaceAll(account.proxyStatus, "_", " ")
				account.Location.Error = account.Ship.Error
				continue
			}
			if !p.recentPilots[characterKey(account.Ship.CharacterName)] {
				account.Ship.Error = proxyIdleStatus
				account.Location.Error = proxyIdleStatus
				continue
			}
		}
		if ctx.Err() != nil {
			issues = append(issues, ctx.Err().Error())
			break
		}
		err := service.refreshShip(ctx, account)
		if err != nil {
			account.Ship.Error = err.Error()
			issues = append(issues, account.Ship.CharacterName+": "+err.Error())
		} else {
			if account.Token.Scopes == nil || slices.Contains(account.Token.Scopes, shipScope) {
				account.Ship.Error = ""
			}
			if account.Ship.ClassError != "" {
				issues = append(issues, account.Ship.CharacterName+": "+account.Ship.ClassError)
			}
		}
		// Ship and location observations are independent: a failure in one must
		// not discard a successful observation from the other endpoint.
		if err := service.refreshLocation(ctx, account); err != nil {
			account.Location.Error = err.Error()
			issues = append(issues, account.Ship.CharacterName+": "+err.Error())
		} else {
			for _, issue := range []string{account.Location.NameError, account.Location.DockedNameError} {
				if issue != "" && issue != structureScopeMissing {
					issues = append(issues, account.Ship.CharacterName+": "+issue)
				}
			}
		}
	}
	if err := service.refreshShipHistoryMetadata(ctx); err != nil {
		issues = append(issues, err.Error())
	}
	if err := service.refreshLocationHistoryMetadata(ctx); err != nil {
		issues = append(issues, err.Error())
	}
	if p := service.proxy; p != nil && p.token == "" {
		delete(service.config.ProxyTokens, p.base)
		p.accounts = nil
		issues = append([]string{errProxyRevoked.Error()}, issues...)
	}
	// Save even after failures: a refresh token may have rotated successfully
	// before the subsequent ship request failed.
	if err := service.save(); err != nil {
		issues = append(issues, "Save ESI connections: "+err.Error())
	}
	if len(issues) > 0 {
		for _, issue := range issues {
			reportRuntimeError("ESI refresh", errors.New(issue))
		}
		return fmt.Errorf("%d ESI issue(s). %s", len(issues), issues[0])
	}
	return nil
}

func (service *esiService) refreshShip(ctx context.Context, account *esiAccount) error {
	now := time.Now()
	if service.proxy == nil && account.Token.ExpiresAt.Before(now.Add(time.Minute)) && (account.Token.RefreshToken != "" || !account.Token.ExpiresAt.After(now)) {
		if err := service.renew(ctx, account); err != nil {
			return err
		}
	}
	if account.Token.Scopes != nil && !slices.Contains(account.Token.Scopes, shipScope) {
		account.Ship.Error = shipScopeMissing
		account.Ship.ClassError = ""
		return nil
	}
	var response struct {
		TypeID int64  `json:"ship_type_id"`
		Name   string `json:"ship_name"`
		ShipID int64  `json:"ship_item_id"`
	}
	at, err := service.getESI(ctx, fmt.Sprintf("/characters/%d/ship/", account.Ship.CharacterID), account, &response)
	if err != nil {
		return err
	}
	if response.TypeID <= 0 {
		return fmt.Errorf("ESI did not return a ship type")
	}
	ship := shipRecord{CharacterID: account.Ship.CharacterID, CharacterName: account.Ship.CharacterName,
		ShipID: response.ShipID, TypeID: response.TypeID, ShipName: response.Name, CheckedAt: at}
	continuous := account.Ship.Error == "" && !account.Ship.CheckedAt.IsZero()
	// The private endpoint already supplied a valid observation. Keep it even
	// if the public hull-name lookup fails; the type ID still supports correlation.
	defer func() { service.rememberShip(ship, continuous) }()
	hull, err := service.lookupShipType(ctx, response.TypeID)
	if err != nil {
		return err
	}
	ship.TypeName, ship.GroupID = hull.Name, hull.GroupID
	// Class lookup failures leave the confirmed hull usable and retry next poll.
	ship.ClassName, err = service.lookupShipClass(ctx, hull.GroupID)
	if err != nil {
		ship.ClassError = err.Error()
	}
	account.Ship = ship
	return nil
}

func (service *esiService) lookupShipType(ctx context.Context, typeID int64) (shipTypeInfo, error) {
	hull := service.shipTypes[typeID]
	if hull.Name == "" {
		if _, err := service.getESI(ctx, fmt.Sprintf("/universe/types/%d/?language=en", typeID), nil, &hull); err != nil {
			return hull, err
		}
		if hull.Name == "" {
			return hull, fmt.Errorf("ESI did not return a ship type name")
		}
		service.shipTypes[typeID] = hull
	}
	return hull, nil
}

func (service *esiService) lookupShipClass(ctx context.Context, groupID int64) (string, error) {
	if name := service.groupNames[groupID]; name != "" {
		return name, nil
	}
	if groupID <= 0 {
		return "", fmt.Errorf("ESI did not return a ship class ID")
	}
	var group struct {
		Name string `json:"name"`
	}
	if _, err := service.getESI(ctx, fmt.Sprintf("/universe/groups/%d/?language=en", groupID), nil, &group); err != nil {
		return "", fmt.Errorf("Look up ship class: %w", err)
	}
	if strings.TrimSpace(group.Name) == "" {
		return "", fmt.Errorf("ESI did not return a ship class name")
	}
	service.groupNames[groupID] = group.Name
	return group.Name, nil
}

// Older history did not save class metadata. Resolve it by hull ID without
// altering the observed periods or assigning a character's current hull to them.
func (service *esiService) refreshShipHistoryMetadata(ctx context.Context) error {
	type metadata struct {
		hull  shipTypeInfo
		class string
	}
	resolved := map[int64]metadata{}
	attempted := map[int64]bool{}
	for _, account := range service.activeAccounts() {
		if account.Ship.ClassError != "" {
			attempted[account.Ship.TypeID] = true
		}
	}
	var firstError error
	for _, periods := range service.config.ShipHistory {
		for index := range periods {
			period := &periods[index]
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if period.TypeID <= 0 || (period.TypeName != "" && period.ClassName != "") {
				continue
			}
			info, ok := resolved[period.TypeID]
			if !ok && !attempted[period.TypeID] {
				attempted[period.TypeID] = true
				hull, err := service.lookupShipType(ctx, period.TypeID)
				if err == nil {
					info.hull = hull
					info.class, err = service.lookupShipClass(ctx, hull.GroupID)
					resolved[period.TypeID] = info
				}
				if err != nil && firstError == nil {
					firstError = fmt.Errorf("Ship history metadata: %w", err)
				}
			}
			if info.hull.Name != "" {
				period.TypeName, period.GroupID = info.hull.Name, info.hull.GroupID
			}
			if info.class != "" {
				period.ClassName = info.class
			}
		}
	}
	return firstError
}
