package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPlexHomeAliasCollisionIsRejected(t *testing.T) {
	choices := []plexAccountChoice{
		{AccountID: "55", AccountIDs: []string{"55", "5151"}, Home: true},
		{AccountID: "5151", AccountIDs: []string{"5151"}, Home: true},
	}
	server, home, ambiguousServer, ambiguousHome := indexPlexAccountChoices(choices)
	if !ambiguousHome["5151"] {
		t.Fatal("PMS alias colliding with another Home profile's canonical ID was not marked ambiguous")
	}
	mapping := outboundMapping{PlexAccountID: "5151", PlexAccountType: "home"}
	if err := normalizeMappingChoice(&mapping, server, home, ambiguousServer, ambiguousHome); err == nil {
		t.Fatalf("ambiguous Home account ID was normalized to %+v", mapping)
	}
}

// TestOwnerUsesServerAccountIDForSessionsAndHistory covers Plex's split
// identity spaces: /api/v2/user reports the owner's plex.tv ID, while session
// and history routes filter on the server account ID (1 for the owner).
func TestOwnerUsesServerAccountIDForSessionsAndHistory(t *testing.T) {
	var plexURL string
	var historyAccountIDs []string
	timelineWrites := 0
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":987654321,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":4242,"name":"alice"}]}}`)
		case "/status/sessions":
			writeJSON(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"10","type":"movie","User":{"id":1},"Player":{"machineIdentifier":"player","state":"playing"}}]}}`)
		case "/status/sessions/history/all":
			historyAccountIDs = append(historyAccountIDs, r.URL.Query().Get("accountID"))
			writeJSON(w, `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":1700000000}]}}`)
		case "/:/timeline":
			timelineWrites++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL

	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	mapping := outboundMapping{UserID: "7", ProfileID: "p1", PlexAccountType: "owner", PlexAccountID: "1"}
	target, err := s.resolveMappedAccount(context.Background(), "owner-token", mapping, plex.URL)
	if err != nil {
		t.Fatal(err)
	}
	if target.serverAccountID() != 1 {
		t.Fatalf("server account ID = %d, want 1", target.serverAccountID())
	}

	submission, err := s.submitStoppedTimeline(context.Background(), target, &plexItem{RatingKey: "10"}, 30, 90, nil)
	if err != nil || submission.attempted || timelineWrites != 0 {
		t.Fatalf("owner session guard: attempted=%t writes=%d err=%v; a live owner session must block the write", submission.attempted, timelineWrites, err)
	}

	recorded, _, err := s.readPlexHistoryEvidence(context.Background(), target, &plexItem{RatingKey: "10"}, time.Unix(1700000000, 0))
	if err != nil || !recorded {
		t.Fatalf("history evidence: recorded=%t err=%v", recorded, err)
	}
	if len(historyAccountIDs) != 1 || historyAccountIDs[0] != "1" {
		t.Fatalf("history accountID = %v, want the server account ID 1", historyAccountIDs)
	}
}

func TestOwnerAliasesExcludeHomonyms(t *testing.T) {
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":987654321,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":4242,"name":"owner"}]}}`)
		case "/api/v2/home/users":
			writeJSON(w, `{"users":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	choices, err := s.listAdminPlexAccounts(context.Background(), "owner-token", plex.URL)
	if err != nil {
		t.Fatal(err)
	}
	var owner *plexAccountChoice
	var homonym *plexAccountChoice
	for index := range choices {
		if choices[index].Owner {
			owner = &choices[index]
		}
		if choices[index].AccountID == "4242" {
			homonym = &choices[index]
		}
	}
	if owner == nil || len(owner.AccountIDs) != 1 || owner.AccountIDs[0] != "1" {
		t.Fatalf("owner choice = %+v, want only account ID 1", owner)
	}
	if homonym == nil || homonym.Owner || homonym.Home || len(homonym.AccountIDs) != 1 || homonym.AccountIDs[0] != "4242" {
		t.Fatalf("homonym account = %+v, want a separate shared choice without owner aliases", homonym)
	}
}

func TestListAdminPlexAccountsReturnsHomeLookupError(t *testing.T) {
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":987654321,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"}]}}`)
		case "/api/v2/home/users", "/api/home/users":
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	if _, err := s.listAdminPlexAccounts(context.Background(), "owner-token", plex.URL); err == nil {
		t.Fatal("expected an error when both Plex Home endpoints fail")
	}
}

func newAccountListServer(t *testing.T, ownerName, accountsJSON, homeUsersJSON string) (*Server, string) {
	t.Helper()
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, fmt.Sprintf(`{"id":987654321,"uuid":"owner-uuid","username":%q}`, ownerName))
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/accounts":
			writeJSON(w, accountsJSON)
		case "/api/v2/home/users":
			writeJSON(w, homeUsersJSON)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	plexURL = plex.URL
	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	return s, plex.URL
}

func findPlexChoice(choices []plexAccountChoice, accountID string) *plexAccountChoice {
	for index := range choices {
		if choices[index].AccountID == accountID {
			return &choices[index]
		}
	}
	return nil
}

// TestHomeAliasRejectsAmbiguousNames keeps a Home profile from claiming a PMS
// account row when another account shares its display name. The Home choice
// must stay on its Home ID, and both PMS rows must remain separately
// selectable so the administrator can resolve the ambiguity explicitly.
func TestHomeAliasRejectsAmbiguousNames(t *testing.T) {
	s, plexURL := newAccountListServer(t, "owner",
		`{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":4242,"name":"alice"},{"id":5151,"name":"alice"}]}}`,
		`{"users":[{"id":55,"username":"alice","admin":false}]}`)
	choices, err := s.listAdminPlexAccounts(context.Background(), "owner-token", plexURL)
	if err != nil {
		t.Fatal(err)
	}
	home := findPlexChoice(choices, "55")
	if home == nil || !home.Home || len(home.AccountIDs) != 1 || home.AccountIDs[0] != "55" {
		t.Fatalf("home choice = %+v, want only Home ID 55", home)
	}
	for _, id := range []string{"4242", "5151"} {
		choice := findPlexChoice(choices, id)
		if choice == nil || choice.Owner || choice.Home || len(choice.AccountIDs) != 1 || choice.AccountIDs[0] != id {
			t.Fatalf("PMS row %s = %+v, want a separate shared choice", id, choice)
		}
		if slices.Contains(home.AccountIDs, id) {
			t.Fatalf("Home choice %+v claimed ambiguous PMS row %s", home, id)
		}
	}
}

// TestHomeAliasUsesUniqueName preserves the intended convenience: a name that
// identifies exactly one Home profile and one PMS row is linked once, and the
// PMS row is not duplicated as a shared choice.
func TestHomeAliasUsesUniqueName(t *testing.T) {
	s, plexURL := newAccountListServer(t, "owner",
		`{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":5151,"name":"bob"}]}}`,
		`{"users":[{"id":55,"username":"bob","admin":false}]}`)
	choices, err := s.listAdminPlexAccounts(context.Background(), "owner-token", plexURL)
	if err != nil {
		t.Fatal(err)
	}
	home := findPlexChoice(choices, "55")
	if home == nil || !home.Home || fmt.Sprint(home.AccountIDs) != "[55 5151]" {
		t.Fatalf("home choice = %+v, want Home ID 55 and PMS alias 5151", home)
	}
	if choice := findPlexChoice(choices, "5151"); choice != nil {
		t.Fatalf("PMS row 5151 was duplicated as a shared choice: %+v", choice)
	}
}

// TestOwnerChoiceExistsWhenAccountsOmitsOwnerRow keeps the owner selectable
// even when /accounts only lists a shared user.
func TestOwnerChoiceExistsWhenAccountsOmitsOwnerRow(t *testing.T) {
	s, plexURL := newAccountListServer(t, "owner",
		`{"MediaContainer":{"Account":[{"id":4242,"name":"alice"}]}}`,
		`{"users":[]}`)
	choices, err := s.listAdminPlexAccounts(context.Background(), "owner-token", plexURL)
	if err != nil {
		t.Fatal(err)
	}
	owner := findPlexChoice(choices, "1")
	if owner == nil || !owner.Owner || fmt.Sprint(owner.AccountIDs) != "[1]" || owner.Username != "owner" {
		t.Fatalf("owner choice = %+v, want a synthetic account 1 choice", owner)
	}
	if shared := findPlexChoice(choices, "4242"); shared == nil || shared.Owner {
		t.Fatalf("shared choice = %+v, want the listed shared user", shared)
	}
}

// TestHomeHistoryProbesAlternateAccountID covers Plex's split Home ID
// spaces: when the token ID returns an empty history for a watched item, the
// switch ID is probed before the import is blocked.
func TestHomeHistoryProbesAlternateAccountID(t *testing.T) {
	queries := []string{}
	transport := historyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/status/sessions/history/all" {
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
		accountID := req.URL.Query().Get("accountID")
		queries = append(queries, accountID)
		body := `{"MediaContainer":{"offset":0,"totalSize":0,"Metadata":[]}}`
		if accountID == "55" {
			body = `{"MediaContainer":{"offset":0,"totalSize":1,"Metadata":[{"ratingKey":"10","viewedAt":1700000000}]}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	s := NewServer(&http.Client{Transport: transport})
	target := plexAccount{url: "https://plex.test", pmsToken: "token", plexAccountID: 126131536, homeUserID: 55}
	recorded, _, err := s.readPlexHistoryEvidence(context.Background(), target, &plexItem{RatingKey: "10", ViewCount: 1}, time.Unix(1700000000, 0))
	if err != nil || !recorded {
		t.Fatalf("recorded=%t err=%v", recorded, err)
	}
	if len(queries) != 2 || queries[0] != "126131536" || queries[1] != "55" {
		t.Fatalf("account queries = %v, want token ID then Home ID", queries)
	}
}

func TestAccountListFlagsPINProtectedProfiles(t *testing.T) {
	s, _ := newHomePINServer(t, "1234")
	response := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/plex-accounts", nil)
	var choices []plexAccountChoice
	if err := json.Unmarshal(response.GetBody(), &choices); err != nil {
		t.Fatalf("%v: %s", err, response.GetBody())
	}
	byID := map[string]plexAccountChoice{}
	for _, c := range choices {
		kind := "shared"
		if c.Owner {
			kind = "owner"
		} else if c.Home {
			kind = "home"
		}
		byID[c.AccountID+":"+kind] = c
	}
	if !byID["1:owner"].Owner || byID["1:owner"].Home {
		t.Fatalf("account 1 should be the owner, not a Home profile: %+v", byID["1:owner"])
	}
	if !byID["55:home"].Home || byID["55:home"].Owner {
		t.Fatalf("account 55 should be a Home profile even if PMS did not flag it: %+v", byID["55:home"])
	}
}

func TestAccountListUsesOwnerIdentityForSplitIDs(t *testing.T) {
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user":
			writeJSON(w, `{"id":12619069,"uuid":"owner-uuid","username":"buzzromain"}`)
		case "/api/v2/resources":
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":"owner-pms-token","connections":[{"uri":%q,"relay":false}]}]`, plexURL))
		case "/api/v2/home/users":
			writeJSON(w, `[{"id":55,"username":"buzzromain","admin":true},{"id":56,"username":"Manu","admin":false}]`)
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"buzzromain"},{"id":12619069,"name":"buzzromain"},{"id":700,"name":"Manu"},{"id":701,"name":"Manu"},{"id":900,"name":"alice"}]}}`)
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
	seed, _ := json.Marshal(adminSyncState{syncConfiguration: syncConfiguration{OwnerToken: "owner-token", ServerURL: plex.URL}})
	state.values[adminSyncStateKey], state.vers[adminSyncStateKey] = seed, 1

	response := adminRequest(t, s, http.MethodGet, "/admin/plex-sync/plex-accounts", nil)
	var choices []plexAccountChoice
	if err := json.Unmarshal(response.GetBody(), &choices); err != nil {
		t.Fatalf("decode choices: %v: %s", err, response.GetBody())
	}
	byID := make(map[string]plexAccountChoice, len(choices))
	for _, choice := range choices {
		kind := "shared"
		if choice.Owner {
			kind = "owner"
		} else if choice.Home {
			kind = "home"
		}
		byID[choice.AccountID+":"+kind] = choice
	}
	// Two PMS rows share the Home profile's display name. They must stay
	// separate shared choices instead of being guessed as the Home profile's
	// aliases, otherwise a webhook from either row could write to the wrong
	// profile.
	if len(choices) != 6 || !byID["12619069:owner"].Owner || byID["12619069:owner"].Home {
		t.Fatalf("server owner and Home identities should remain separate choices: %+v", choices)
	}
	if len(byID["12619069:owner"].AccountIDs) != 2 || byID["12619069:owner"].AccountIDs[0] != "1" || byID["12619069:owner"].AccountIDs[1] != "12619069" {
		t.Fatalf("server account IDs should remain available as owner aliases: %+v", byID["12619069:owner"])
	}
	if !byID["55:home"].Home || byID["55:home"].Owner || byID["55:home"].Username != "buzzromain" {
		t.Fatalf("owner's Home identity should appear separately from the server owner: %+v", byID["55:home"])
	}
	if !byID["56:home"].Home || byID["56:home"].Owner || len(byID["56:home"].AccountIDs) != 1 || byID["56:home"].AccountIDs[0] != "56" {
		t.Fatalf("ambiguous Home name must not claim PMS aliases: %+v", byID["56:home"])
	}
	for _, id := range []string{"700", "701"} {
		choice, ok := byID[id+":shared"]
		if !ok || choice.Home || choice.Owner || len(choice.AccountIDs) != 1 || choice.AccountIDs[0] != id {
			t.Fatalf("ambiguous PMS row %s must stay selectable without Home aliases: %+v", id, choice)
		}
	}
	if byID["900:shared"].Home || byID["900:shared"].Owner {
		t.Fatalf("ordinary invited user was misclassified: %+v", byID["900:shared"])
	}
	save := adminRequest(t, s, http.MethodPost, "/admin/plex-sync/config", map[string]any{
		"csrf_token": csrfFor(s),
		"mappings":   []map[string]string{{"user_id": "7", "profile_id": "home", "plex_account_type": "home", "plex_account_id": "55"}},
	})
	if save.GetStatusCode() != http.StatusOK {
		t.Fatalf("Home owner profile should be independently mappable: %s", save.GetBody())
	}
}

// TestHomeAccountResolvesServerAccountRow covers the third Home ID space:
// Plex Home switching uses one ID, plex.tv identity another, and history
// filtering the server's own account row. The mapping must resolve that row
// so watched history is not queried under the wrong account.
func TestHomeAccountResolvesServerAccountRow(t *testing.T) {
	var plexURL string
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Plex-Token")
		switch r.URL.Path {
		case "/api/v2/user":
			if token == "profile-token" {
				writeJSON(w, `{"id":60,"uuid":"profile-uuid","username":"Manu","restricted":true}`)
				return
			}
			writeJSON(w, `{"id":987654321,"uuid":"owner-uuid","username":"owner"}`)
		case "/api/v2/resources":
			access := "owner-pms-token"
			if token == "profile-token" {
				access = "profile-pms-token"
			}
			writeJSON(w, fmt.Sprintf(`[{"clientIdentifier":"machine-1","provides":"server","accessToken":%q,"connections":[{"uri":%q,"relay":false}]}]`, access, plexURL))
		case "/api/v2/home/users":
			writeJSON(w, `{"users":[{"id":1,"uuid":"owner-uuid","username":"owner","admin":true},{"id":55,"uuid":"profile-uuid","username":"Manu"}]}`)
		case "/api/home/users/55/switch":
			writeJSON(w, `{"authenticationToken":"profile-token"}`)
		case "/accounts":
			writeJSON(w, `{"MediaContainer":{"Account":[{"id":1,"name":"owner"},{"id":5151,"name":"Manu"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	plexURL = plex.URL

	s := NewServer(plex.Client())
	s.plexTVBase = plex.URL
	target, err := s.adminHomeAccount(context.Background(), "owner-token", "55", "", plex.URL)
	if err != nil {
		t.Fatal(err)
	}
	if target.localAccountID != 5151 || target.serverAccountID() != 5151 {
		t.Fatalf("local account ID = %d, server account ID = %d; want the PMS row 5151", target.localAccountID, target.serverAccountID())
	}
	if ids := target.historyAccountIDs(); fmt.Sprint(ids) != "[5151 55 60]" {
		t.Fatalf("history account IDs = %v, want PMS row, Home ID and plex.tv ID", ids)
	}
}
