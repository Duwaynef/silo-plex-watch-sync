package provider

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type plexAccount struct {
	token, pmsToken, url, uuid, username, machineID, connectionScope string
	ownerUUID                                                        string
	ownerSessionToken                                                string
	plexAccountID, homeUserID, sharedUserID                          int64
	// localAccountID is the Plex Media Server account ID, which differs from
	// the plex.tv account ID for the server owner only. PMS routes such as
	// /status/sessions and /status/sessions/history/all filter on it.
	localAccountID        int64
	dryRun, useFirstMatch bool
}

// serverAccountID returns the PMS account ID used by session and history
// endpoints. The owner is always account 1 in the server database, while the
// plex.tv identity endpoint reports the owner's cloud account ID instead.
func (a plexAccount) serverAccountID() int64 {
	if a.localAccountID > 0 {
		return a.localAccountID
	}
	if a.sharedUserID > 0 {
		return a.sharedUserID
	}
	return a.plexAccountID
}

// sessionAccountIDs lists every server-side ID Plex may report for this
// connection. Home profiles expose both the ID used to switch to them and the
// ID returned by their token, and Plex versions have not been consistent about
// which one appears on /status/sessions.
func (a plexAccount) sessionAccountIDs() []int64 {
	if a.sharedUserID > 0 {
		return []int64{a.sharedUserID}
	}
	ids := make([]int64, 0, 3)
	for _, candidate := range []int64{a.localAccountID, a.homeUserID, a.plexAccountID} {
		if candidate > 0 && !slices.Contains(ids, candidate) {
			ids = append(ids, candidate)
		}
	}
	return ids
}

// alternateHistoryAccountIDs lists other server-side IDs that may identify the
// same profile in Plex history. The owner and Home profiles can appear under
// two ID spaces; a shared user has exactly one.
func (a plexAccount) alternateHistoryAccountIDs() []int64 {
	if a.sharedUserID > 0 {
		return nil
	}
	primary := a.serverAccountID()
	ids := make([]int64, 0, 2)
	for _, candidate := range []int64{a.homeUserID, a.plexAccountID} {
		if candidate > 0 && candidate != primary && !slices.Contains(ids, candidate) {
			ids = append(ids, candidate)
		}
	}
	return ids
}

// historyAccountIDs lists the server account IDs a history query may use,
// primary first. Plex has changed which of these ID spaces appears on
// /status/sessions/history/all, so callers probe them in order.
func (a plexAccount) historyAccountIDs() []int64 {
	primary := a.serverAccountID()
	ids := make([]int64, 0, 3)
	if primary > 0 {
		ids = append(ids, primary)
	}
	for _, candidate := range a.alternateHistoryAccountIDs() {
		if candidate > 0 && !slices.Contains(ids, candidate) {
			ids = append(ids, candidate)
		}
	}
	return ids
}

var (
	errSharedAccountUnavailable = errors.New("could not access the Plex shared account")
	errSharedAccountAmbiguous   = errors.New("ambiguous Plex shared account")
)

type plexUser struct {
	ID         int64  `json:"id"`
	UUID       string `json:"uuid"`
	Username   string `json:"username"`
	Title      string `json:"title"`
	Restricted bool   `json:"restricted"`
}

type plexHomeUser struct {
	ID        int64  `json:"id" xml:"id,attr"`
	UUID      string `json:"uuid" xml:"uuid,attr"`
	Username  string `json:"username" xml:"username,attr"`
	Title     string `json:"title" xml:"title,attr"`
	Admin     bool   `json:"admin" xml:"admin,attr"`
	Protected bool   `json:"protected" xml:"protected,attr"`
}

type plexHomeUsers struct {
	Users []plexHomeUser
}

func (u *plexHomeUsers) UnmarshalJSON(data []byte) error {
	var users []plexHomeUser
	if err := json.Unmarshal(data, &users); err == nil {
		u.Users = users
		return nil
	}
	var wrapped struct {
		Users          []plexHomeUser `json:"users"`
		HomeUsers      []plexHomeUser `json:"homeUsers"`
		HomeUsersSnake []plexHomeUser `json:"home_users"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return err
	}
	u.Users = wrapped.Users
	if len(u.Users) == 0 {
		u.Users = wrapped.HomeUsers
	}
	if len(u.Users) == 0 {
		u.Users = wrapped.HomeUsersSnake
	}
	return nil
}

func (u *plexHomeUsers) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	type homeUsersXML struct {
		Users []plexHomeUser `xml:"User"`
	}
	var wrapped homeUsersXML
	if err := decoder.DecodeElement(&wrapped, &start); err != nil {
		return err
	}
	u.Users = wrapped.Users
	return nil
}

type plexHomeSwitch struct {
	AuthenticationToken string `xml:"authenticationToken,attr" json:"authenticationToken"`
}

type plexSharedToken struct {
	ID          int64
	UserID      int64
	AccountID   int64
	Username    string
	Title       string
	Email       string
	AccessToken string
}

type plexSharedTokens struct{ Users []plexSharedToken }

func (s *plexSharedTokens) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	depth := 1
	for depth > 0 {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.StartElement:
			depth++
			entry := plexSharedToken{}
			for _, attr := range value.Attr {
				switch strings.ToLower(attr.Name.Local) {
				case "id":
					entry.ID, _ = strconv.ParseInt(attr.Value, 10, 64)
				case "userid", "user_id":
					entry.UserID, _ = strconv.ParseInt(attr.Value, 10, 64)
				case "accountid", "account_id":
					entry.AccountID, _ = strconv.ParseInt(attr.Value, 10, 64)
				case "username":
					entry.Username = attr.Value
				case "title", "name":
					entry.Title = attr.Value
				case "email":
					entry.Email = attr.Value
				case "accesstoken", "access_token":
					entry.AccessToken = attr.Value
				}
			}
			if entry.AccessToken != "" {
				s.Users = append(s.Users, entry)
			}
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

func (s *Server) sharedServerToken(ctx context.Context, ownerToken, machineID string, accountID int64) (string, string, error) {
	endpoint := s.plexTVBase + "/api/servers/" + url.PathEscape(machineID) + "/shared_servers"
	var shared plexSharedTokens
	if err := s.requestXML(ctx, endpoint, ownerToken, &shared); err != nil {
		return "", "", err
	}
	var selected *plexSharedToken
	for i := range shared.Users {
		entry := &shared.Users[i]
		if entry.AccountID == accountID || entry.UserID == accountID || entry.ID == accountID {
			if selected != nil {
				return "", "", errSharedAccountAmbiguous
			}
			selected = entry
		}
	}
	if selected == nil || strings.TrimSpace(selected.AccessToken) == "" {
		return "", "", errSharedAccountUnavailable
	}
	name := strings.TrimSpace(selected.Username)
	if name == "" {
		name = strings.TrimSpace(selected.Title)
	}
	if name == "" {
		name = strings.TrimSpace(selected.Email)
	}
	return strings.TrimSpace(selected.AccessToken), name, nil
}

func (s *Server) identity(ctx context.Context, a *plexAccount) error {
	return s.identityAt(ctx, a, s.plexTVBase)
}

func (s *Server) identityAt(ctx context.Context, a *plexAccount, apiBase string) error {
	return s.identityAtWith(ctx, a, apiBase, false)
}

// identityHomeProfile resolves the identity behind a token obtained by
// switching to a managed Home profile. Those profiles report restricted=true,
// which is exactly what makes them valid here, and their plex.tv account ID is
// a different number from the Home user ID used to switch.
func (s *Server) identityHomeProfile(ctx context.Context, a *plexAccount, apiBase string) error {
	return s.identityAtWith(ctx, a, apiBase, true)
}

func (s *Server) identityAtWith(ctx context.Context, a *plexAccount, apiBase string, homeProfile bool) error {
	var u plexUser
	if e := s.request(ctx, http.MethodGet, apiBase+"/api/v2/user", a.token, nil, nil, &u); e != nil {
		return e
	}
	if !homeProfile && (u.UUID == "" || u.Restricted) {
		return errors.New("unsupported Plex user identity")
	}
	if !homeProfile && a.homeUserID > 0 && u.ID != a.homeUserID {
		return errors.New("switched Plex token does not match the selected Home profile")
	}
	a.uuid = u.UUID
	a.plexAccountID = u.ID
	a.username = u.Username
	if a.username == "" {
		a.username = u.Title
	}
	var resources []plexResource
	if e := s.request(ctx, http.MethodGet, apiBase+"/api/v2/resources?includeHttps=1", a.token, nil, nil, &resources); e != nil {
		return e
	}
	for _, r := range resources {
		if !strings.Contains(r.Provides, "server") || r.ClientIdentifier == "" || strings.TrimSpace(r.AccessToken) == "" {
			continue
		}
		connections := r.Connections
		if len(connections) == 0 {
			connections = r.LegacyConnections
		}
		for _, con := range connections {
			if con.Relay {
				continue
			}
			candidate, e := validatePlexURL(con.URI)
			if e != nil {
				continue
			}
			if a.url != "" && candidate != a.url {
				continue
			}
			parsed, _ := url.Parse(candidate)
			// Do not forward an account token to a public cleartext host.
			if parsed.Scheme != "https" && !isLocalPlexURL(candidate) {
				continue
			}
			if a.url != "" && a.url != candidate {
				continue
			}
			if a.pmsToken != "" && (a.pmsToken != r.AccessToken || a.machineID != r.ClientIdentifier) {
				return errors.New("multiple Plex server resources match the requested address")
			}
			a.url, a.pmsToken, a.machineID = candidate, r.AccessToken, r.ClientIdentifier
		}
	}
	if a.pmsToken == "" {
		return errors.New("no reachable authorized server connection for the Plex account")
	}
	return nil
}
