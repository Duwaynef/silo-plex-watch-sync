package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type plexAccountChoice struct {
	AccountID  string   `json:"account_id"`
	AccountIDs []string `json:"account_ids,omitempty"`
	Username   string   `json:"username"`
	Home       bool     `json:"home,omitempty"`
	Owner      bool     `json:"owner,omitempty"`
	Guest      bool     `json:"guest,omitempty"`
	Restricted bool     `json:"restricted,omitempty"`
}

// listAdminPlexAccounts retains server account aliases for webhook matching.
// A Plex Home user ID identifies the account used for a PIN switch, while
// PMS and plex.tv can report other IDs for the same person.
func (s *Server) listAdminPlexAccounts(ctx context.Context, ownerToken, serverURL string) ([]plexAccountChoice, error) {
	owner := plexAccount{token: ownerToken, url: serverURL}
	if err := s.identity(ctx, &owner); err != nil {
		return nil, err
	}
	var accounts struct {
		MediaContainer struct {
			Account []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				Home       bool   `json:"home"`
				Guest      bool   `json:"guest"`
				Restricted bool   `json:"restricted"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}
	if err := s.request(ctx, http.MethodGet, serverURL+"/accounts", owner.pmsToken, nil, nil, &accounts); err != nil {
		return nil, err
	}
	// PMS and Plex Home use different numeric ID spaces. Keep their identities
	// as separate choices: PMS account IDs verify server/shared access, while
	// Home IDs switch to a managed profile.
	accountIDsByName := map[string][]int64{}
	for _, user := range accounts.MediaContainer.Account {
		if name := normalizedPlexName(user.Name); name != "" {
			accountIDsByName[name] = append(accountIDsByName[name], user.ID)
		}
	}
	ownerAccountID := int64(0)
	for _, user := range accounts.MediaContainer.Account {
		if owner.plexAccountID > 0 && user.ID == owner.plexAccountID {
			ownerAccountID = user.ID
			break
		}
	}
	if ownerAccountID == 0 && owner.username != "" {
		if matches := accountIDsByName[normalizedPlexName(owner.username)]; len(matches) == 1 {
			ownerAccountID = matches[0]
		}
	}
	if ownerAccountID == 0 {
		for _, user := range accounts.MediaContainer.Account {
			if user.ID == 1 {
				ownerAccountID = user.ID
				break
			}
		}
	}
	// The server owner is always account 1, even if a version of /accounts
	// omits that row from the listing.
	ownerAccountIDs := []string{"1"}
	for _, user := range accounts.MediaContainer.Account {
		// The owner may appear twice: as server account 1 and as the plex.tv
		// account ID. Both are provable owner identities. Another account that
		// merely shares the owner's display name is not.
		if user.ID == ownerAccountID || user.ID == 1 || owner.plexAccountID > 0 && user.ID == owner.plexAccountID {
			ownerAccountIDs = append(ownerAccountIDs, strconv.FormatInt(user.ID, 10))
		}
	}
	ownerAccountIDs = uniqueStrings(ownerAccountIDs)
	ownerIDs := map[int64]bool{}
	for _, raw := range ownerAccountIDs {
		if id, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			ownerIDs[id] = true
		}
	}
	var homeUsers plexHomeUsers
	if err := s.request(ctx, http.MethodGet, s.plexTVBase+"/api/v2/home/users", ownerToken, nil, nil, &homeUsers); err != nil {
		if fallbackErr := s.request(ctx, http.MethodGet, s.plexTVBase+"/api/home/users", ownerToken, nil, nil, &homeUsers); fallbackErr != nil {
			return nil, fmt.Errorf("list Plex Home users: %w", fallbackErr)
		}
	}
	homeNameCounts := map[string]int{}
	for _, user := range homeUsers.Users {
		for _, name := range plexHomeNames(user) {
			homeNameCounts[name]++
		}
	}
	// Names are not unique identifiers. Link a Home profile to a PMS row only
	// when one name identifies exactly one row on each side; otherwise keep the
	// profiles separate so no webhook can be attributed to the wrong account.
	ownerName := normalizedPlexName(owner.username)
	homePMSIDs := map[int64][]int64{}
	for _, user := range homeUsers.Users {
		if user.ID <= 0 || user.Admin {
			continue
		}
		if ids := uniqueHomePMSAliases(user, ownerName, accountIDsByName, homeNameCounts, ownerIDs); len(ids) > 0 {
			homePMSIDs[user.ID] = ids
		}
	}
	homeIDsByPMSID := map[int64][]int64{}
	for homeID, ids := range homePMSIDs {
		for _, id := range ids {
			homeIDsByPMSID[id] = append(homeIDsByPMSID[id], homeID)
		}
	}
	choices := make([]plexAccountChoice, 0, len(accounts.MediaContainer.Account)+len(homeUsers.Users)+1)
	seen := map[int64]bool{}
	ownerSeen := false
	for _, user := range accounts.MediaContainer.Account {
		if user.ID <= 0 || seen[user.ID] {
			continue
		}
		seen[user.ID] = true
		isOwner := user.ID == ownerAccountID
		accountID := strconv.FormatInt(user.ID, 10)
		if !isOwner && slices.Contains(ownerAccountIDs, accountID) {
			// Alternate PMS identity for the server owner; the owner choice
			// already carries it as an alias.
			continue
		}
		if !isOwner && len(homeIDsByPMSID[user.ID]) == 1 {
			// Exactly one Home profile owns this PMS row. Keep the row as the
			// Home choice's alias instead of duplicating the same person.
			continue
		}
		choices = append(choices, plexAccountChoice{
			AccountID: accountID, AccountIDs: []string{accountID}, Username: strings.TrimSpace(user.Name),
			Owner: isOwner, Guest: user.Guest, Restricted: user.Restricted,
		})
		if isOwner {
			ownerSeen = true
			choices[len(choices)-1].AccountIDs = ownerAccountIDs
		}
	}
	if !ownerSeen {
		// Some /accounts responses omit the owner row. The owner is always
		// server account 1, so keep the choice selectable without guessing.
		name := strings.TrimSpace(owner.username)
		if name == "" {
			name = "Plex server owner"
		}
		choices = append(choices, plexAccountChoice{AccountID: "1", AccountIDs: ownerAccountIDs, Username: name, Owner: true})
	}
	for _, user := range homeUsers.Users {
		if user.ID <= 0 {
			continue
		}
		accountIDs := []string{strconv.FormatInt(user.ID, 10)}
		for _, id := range homePMSIDs[user.ID] {
			accountIDs = append(accountIDs, strconv.FormatInt(id, 10))
		}
		name := strings.TrimSpace(user.Username)
		if name == "" {
			name = strings.TrimSpace(user.Title)
		}
		choices = append(choices, plexAccountChoice{
			AccountID: strconv.FormatInt(user.ID, 10), AccountIDs: uniqueStrings(accountIDs),
			Username: name, Home: true,
		})
	}
	return choices, nil
}

// uniqueHomePMSAliases links a Home profile to a PMS account row only when a
// name identifies exactly one PMS row and exactly one Home profile. Plex does
// not expose a shared UUID on /accounts, so an ambiguous name must stay
// unlinked rather than risk attributing one account's writes to another.
func uniqueHomePMSAliases(user plexHomeUser, ownerName string, accountIDsByName map[string][]int64, homeNameCounts map[string]int, ownerIDs map[int64]bool) []int64 {
	var ids []int64
	for _, name := range plexHomeNames(user) {
		pmsIDs := accountIDsByName[name]
		if name == ownerName || len(pmsIDs) != 1 || homeNameCounts[name] != 1 || ownerIDs[pmsIDs[0]] {
			continue
		}
		ids = append(ids, pmsIDs[0])
	}
	ids = uniqueInt64s(ids)
	if len(ids) != 1 {
		// Two names resolving to different PMS rows is ambiguous; do not link.
		return nil
	}
	return ids
}

func uniqueInt64s(values []int64) []int64 {
	seen := make(map[int64]bool, len(values))
	result := make([]int64, 0, len(values))
	for _, value := range values {
		if value > 0 && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func plexHomeNames(user plexHomeUser) []string {
	names := make([]string, 0, 2)
	for _, name := range []string{user.Username, user.Title} {
		if key := normalizedPlexName(name); key != "" {
			names = append(names, key)
		}
	}
	return uniqueStrings(names)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

// resolveMappedAccount returns the Plex identity a saved mapping writes as.
func (s *Server) resolveMappedAccount(ctx context.Context, ownerToken string, mapping outboundMapping, serverURL string) (plexAccount, error) {
	switch mapping.PlexAccountType {
	case "home":
		return s.adminHomeAccount(ctx, ownerToken, mapping.PlexAccountID, mapping.PlexHomePIN, serverURL)
	case "owner":
		return s.adminOwnerAccount(ctx, ownerToken, serverURL)
	default:
		return s.adminPlexAccount(ctx, ownerToken, mapping.PlexAccountID, serverURL)
	}
}

// adminOwnerAccount is the server owner (PMS account 1). The owner's own token
// is used, so no Home PIN applies.
func (s *Server) adminOwnerAccount(ctx context.Context, ownerToken, serverURL string) (plexAccount, error) {
	owner := plexAccount{token: ownerToken, url: serverURL}
	if err := s.identity(ctx, &owner); err != nil {
		return plexAccount{}, err
	}
	if owner.pmsToken == "" {
		return plexAccount{}, errors.New("the Plex owner cannot access this server")
	}
	// Plex documents that the server owner's account ID is always 1. The
	// plex.tv identity endpoint reports the owner's cloud account ID instead,
	// which PMS session and history routes do not use.
	owner.localAccountID = 1
	return owner, nil
}

func (s *Server) adminPlexAccount(ctx context.Context, ownerToken, rawAccountID, serverURL string) (plexAccount, error) {
	id, err := strconv.ParseInt(rawAccountID, 10, 64)
	if err != nil || id < 1 {
		return plexAccount{}, errors.New("invalid mapped Plex account")
	}
	owner := plexAccount{token: ownerToken, url: serverURL}
	if err := s.identity(ctx, &owner); err != nil {
		return plexAccount{}, err
	}
	ownerUUID := owner.uuid
	targetToken, name, err := s.sharedServerToken(ctx, ownerToken, owner.machineID, id)
	if err != nil {
		return plexAccount{}, err
	}
	if targetToken == ownerToken {
		return plexAccount{}, errors.New("no distinct shared-user token issued by Plex")
	}
	var sections plexContainer
	if err := s.request(ctx, http.MethodGet, owner.url+"/library/sections", targetToken, nil, nil, &sections); err != nil {
		return plexAccount{}, err
	}
	owner.token = ownerToken
	owner.ownerSessionToken = owner.pmsToken
	owner.pmsToken = targetToken
	owner.uuid = fmt.Sprintf("plex-shared:%s:%d", owner.machineID, id)
	owner.ownerUUID = ownerUUID
	owner.sharedUserID = id
	owner.username = name
	return owner, nil
}

func (s *Server) adminHomeAccount(ctx context.Context, ownerToken, rawHomeUserID, pin, serverURL string) (plexAccount, error) {
	homeUserID, err := strconv.ParseInt(rawHomeUserID, 10, 64)
	if err != nil || homeUserID < 1 {
		return plexAccount{}, errors.New("invalid Plex Home profile ID")
	}
	owner := plexAccount{token: ownerToken, url: serverURL}
	if err := s.identity(ctx, &owner); err != nil {
		return plexAccount{}, err
	}
	var users plexHomeUsers
	endpoint := s.plexTVBase + "/api/v2/home/users"
	if err := s.request(ctx, http.MethodGet, endpoint, ownerToken, nil, nil, &users); err != nil {
		endpoint = s.plexTVBase + "/api/home/users"
		if fallbackErr := s.request(ctx, http.MethodGet, endpoint, ownerToken, nil, nil, &users); fallbackErr != nil {
			return plexAccount{}, fallbackErr
		}
	}
	var selected *plexHomeUser
	for index := range users.Users {
		candidate := &users.Users[index]
		if candidate.ID != homeUserID {
			continue
		}
		if selected != nil {
			return plexAccount{}, errors.New("ambiguous Plex Home profile ID")
		}
		selected = candidate
	}
	// The ID saved by the mapping page comes from the server's /accounts list
	// (Plex account IDs). The Home switch endpoint takes Home user IDs, a
	// different number space, so an unmatched ID is normally the same person.
	// Their server account name identifies them unambiguously within the
	// owner's Home.
	if selected == nil {
		name, err := s.plexAccountName(ctx, owner, homeUserID)
		if err != nil {
			return plexAccount{}, err
		}
		for index := range users.Users {
			candidate := &users.Users[index]
			if candidate.Admin || !samePlexName(candidate, name) {
				continue
			}
			if selected != nil {
				return plexAccount{}, fmt.Errorf("ambiguous Plex Home profile for account %s; rename one profile or enter its Home user ID", rawHomeUserID)
			}
			selected = candidate
		}
	}
	if selected == nil {
		return plexAccount{}, fmt.Errorf("account %s does not belong to this owner's Plex Home", rawHomeUserID)
	}
	if selected.Admin {
		// The Home owner is the same Plex identity authorized for the server.
		// Keep it selectable as a Home entry, but use its owner token directly.
		return s.adminOwnerAccount(ctx, ownerToken, serverURL)
	}
	homeUserID = selected.ID
	if selected.Protected && strings.TrimSpace(pin) == "" {
		label := strings.TrimSpace(selected.Username)
		if label == "" {
			label = strings.TrimSpace(selected.Title)
		}
		if label == "" {
			label = rawHomeUserID
		}
		return plexAccount{}, fmt.Errorf("the Plex Home profile %s has a PIN; enter it in the PIN field", label)
	}
	query := url.Values{}
	if pin = strings.TrimSpace(pin); pin != "" {
		query.Set("pin", pin)
	}
	var switched plexHomeSwitch
	switchURL := fmt.Sprintf("%s/api/home/users/%d/switch", s.plexTVBase, homeUserID)
	if err := s.request(ctx, http.MethodPost, switchURL, ownerToken, query, nil, &switched); err != nil {
		return plexAccount{}, err
	}
	profileToken := strings.TrimSpace(switched.AuthenticationToken)
	if profileToken == "" || profileToken == ownerToken {
		return plexAccount{}, errors.New("no managed-profile token issued by Plex")
	}
	target := plexAccount{token: profileToken, url: serverURL, homeUserID: homeUserID, ownerSessionToken: owner.pmsToken}
	if err := s.identityHomeProfile(ctx, &target, s.plexTVBase); err != nil {
		return plexAccount{}, err
	}
	if target.uuid == "" {
		target.uuid = selected.UUID
	}
	if target.machineID != owner.machineID || target.url != serverURL || target.pmsToken == "" {
		return plexAccount{}, errors.New("switched Plex identity does not match the selected Home profile")
	}
	if selected.UUID != "" && target.uuid != "" && selected.UUID != target.uuid {
		return plexAccount{}, errors.New("switched Plex identity does not match the selected Home profile")
	}
	// Home switching uses the Plex Home user ID, while session, history and
	// timeline routes filter on the server's own account row ID. Resolve it by
	// the unique display name so history queries do not silently return zero
	// rows for a Home profile.
	serverAccountID, err := s.plexHomeServerAccountID(ctx, owner, *selected)
	if err != nil {
		return plexAccount{}, err
	}
	target.localAccountID = serverAccountID
	return target, nil
}

// plexHomeServerAccountID maps a Plex Home profile to the matching
// /accounts row on the server. Names are matched only when exactly one
// non-owner row carries the profile's name; an ambiguous name stays
// unresolved rather than risking another account's history.
func (s *Server) plexHomeServerAccountID(ctx context.Context, owner plexAccount, profile plexHomeUser) (int64, error) {
	var accounts struct {
		MediaContainer struct {
			Account []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}
	if err := s.request(ctx, http.MethodGet, owner.url+"/accounts", owner.pmsToken, nil, nil, &accounts); err != nil {
		return 0, err
	}
	names := plexHomeNames(profile)
	var matches []int64
	for _, account := range accounts.MediaContainer.Account {
		// Account 1 is always the server owner, never a managed profile.
		if account.ID <= 1 {
			continue
		}
		if slices.Contains(names, normalizedPlexName(account.Name)) {
			matches = append(matches, account.ID)
		}
	}
	matches = uniqueInt64s(matches)
	if len(matches) != 1 {
		return 0, nil
	}
	return matches[0], nil
}

// mappingVerificationMessage explains why a mapped Plex account was refused, so
// the administrator knows whether a PIN is the thing to fix. It never includes
// the PIN or any token.
func mappingVerificationMessage(accountID, kind string, err error) string {
	switch {
	case kind == "home":
		message := fmt.Sprintf("Plex Home profile %s could not be verified: %s", accountID, safeActivityMessage(err))
		var denied *statusError
		if errors.As(err, &denied) && (denied.status == http.StatusUnauthorized || denied.status == http.StatusForbidden) {
			message += ". Plex refused the switch: if this profile has a PIN, enter it in the PIN field."
		}
		return message
	case kind == "owner":
		return "The Plex server owner account could not be verified for this server."
	case accountID == "1":
		return "Plex account 1 is the server owner, which has no shared-server token. Select the entry marked “Server owner” instead."
	default:
		return fmt.Sprintf("Plex account %s could not be verified as a shared user. If it is a Plex Home profile, select the entry marked “Plex Home profile” (it has a PIN field); if it is the server owner, select “Server owner”.", accountID)
	}
}

// plexAccountName returns the server-side name of a Plex account ID.
func (s *Server) plexAccountName(ctx context.Context, owner plexAccount, accountID int64) (string, error) {
	var accounts struct {
		MediaContainer struct {
			Account []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}
	if err := s.request(ctx, http.MethodGet, owner.url+"/accounts", owner.pmsToken, nil, nil, &accounts); err != nil {
		return "", err
	}
	for _, plexAccount := range accounts.MediaContainer.Account {
		if plexAccount.ID == accountID && strings.TrimSpace(plexAccount.Name) != "" {
			return strings.TrimSpace(plexAccount.Name), nil
		}
	}
	return "", fmt.Errorf("could not find Plex account %d on this server", accountID)
}

// samePlexName compares a Home profile with a server account name.
func samePlexName(user *plexHomeUser, name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && (strings.EqualFold(strings.TrimSpace(user.Username), name) || strings.EqualFold(strings.TrimSpace(user.Title), name))
}

func normalizedPlexName(name string) string {
	return strings.Map(func(character rune) rune {
		if unicode.IsLetter(character) || unicode.IsNumber(character) {
			return unicode.ToLower(character)
		}
		return -1
	}, strings.TrimSpace(name))
}
