package provider

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestParseGUIDs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		primary    string
		entries    []plexGUID
		wantIMDB   string
		wantTMDB   string
		wantTVDB   string
		wantLegacy *legacyEpisode
	}{
		{
			name:     "modern IDs",
			primary:  "plex://movie/abc",
			entries:  []plexGUID{{"imdb://tt0133093"}, {"tmdb://603"}, {"tvdb://121361"}},
			wantIMDB: "tt0133093", wantTMDB: "603", wantTVDB: "121361",
		},
		{
			name:     "legacy IMDb",
			primary:  "com.plexapp.agents.imdb://tt0133093?lang=en",
			wantIMDB: "tt0133093",
		},
		{
			name:       "legacy TV episode",
			primary:    "com.plexapp.agents.thetvdb://121361/2/3?lang=en",
			wantLegacy: &legacyEpisode{ShowTVDB: "121361", Season: 2, Episode: 3},
		},
		{
			name:    "ignore malformed IDs",
			primary: "plex://movie/abc",
			entries: []plexGUID{{"imdb://nope"}, {"tmdb://x"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, episode := parseGUIDs(tc.primary, tc.entries)
			if got.IMDb != tc.wantIMDB || got.TMDB != tc.wantTMDB || got.TVDB != tc.wantTVDB {
				t.Fatalf("IDs %#v", got)
			}
			if tc.wantLegacy == nil {
				if episode != nil {
					t.Fatalf("unexpected legacy episode %#v", episode)
				}
				return
			}
			if episode == nil || *episode != *tc.wantLegacy {
				t.Fatalf("legacy episode = %#v, want %#v", episode, tc.wantLegacy)
			}
		})
	}
}

func TestValidatePlexURL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "empty", raw: "", wantErr: true},
		{name: "wrong scheme", raw: "ftp://plex", wantErr: true},
		{name: "credentials", raw: "http://user:pass@plex:32400", wantErr: true},
		{name: "path and query", raw: "http://plex:32400/path?token=x", wantErr: true},
		{name: "scheme relative", raw: "//plex", wantErr: true},
		{name: "trailing slash", raw: "http://plex:32400/", want: "http://plex:32400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validatePlexURL(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted %q", tc.raw)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCheckRedirectDropsPlexTokenAcrossOrigins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
	}{
		{name: "different host", target: "http://evil.example/path"},
		{name: "different scheme", target: "https://other.example/path"},
		{name: "different port", target: "https://plex.example:32401/path"},
		{name: "same host other scheme", target: "http://plex.example/path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", tc.target, nil)
			req.Header.Set("X-Plex-Token", "secret")
			origin, _ := http.NewRequest("GET", "https://plex.example/path", nil)
			if err := checkRedirect(req, []*http.Request{origin}); err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("X-Plex-Token") != "" {
				t.Errorf("token leaked to %s", tc.target)
			}
		})
	}
}

// FuzzParseGUIDs checks the identity parser's output contract: every returned
// value is a canonical identifier in its own namespace, whatever the input.
func FuzzParseGUIDs(f *testing.F) {
	f.Add("plex://movie/abc", "imdb://tt0133093", "tmdb://603", "tvdb://121361")
	f.Add("com.plexapp.agents.imdb://tt0133093?lang=en", "", "", "")
	f.Add("com.plexapp.agents.thetvdb://121361/2/3?lang=en", "tvdb://0", "tmdb://007", "")
	f.Add("", "", "", "")
	f.Fuzz(func(t *testing.T, primary, first, second, third string) {
		ids, legacy := parseGUIDs(primary, []plexGUID{{ID: first}, {ID: second}, {ID: third}})
		if ids.IMDb != "" && (!strings.HasPrefix(ids.IMDb, "tt") || len(ids.IMDb) < 3) {
			t.Fatalf("invalid IMDb ID %q", ids.IMDb)
		}
		for name, value := range map[string]string{"tmdb": ids.TMDB, "tvdb": ids.TVDB} {
			if value == "" {
				continue
			}
			number, err := strconv.ParseUint(value, 10, 64)
			if err != nil || number == 0 || strconv.FormatUint(number, 10) != value {
				t.Fatalf("non-canonical %s ID %q", name, value)
			}
		}
		if legacy != nil && legacy.ShowTVDB != "" {
			number, err := strconv.ParseUint(legacy.ShowTVDB, 10, 64)
			if err != nil || number == 0 || strconv.FormatUint(number, 10) != legacy.ShowTVDB {
				t.Fatalf("non-canonical legacy show ID %q", legacy.ShowTVDB)
			}
		}
	})
}
