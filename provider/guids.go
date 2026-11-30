package provider

import (
	"net/url"
	"strconv"
	"strings"
)

// extIDs holds the external IDs Silo matches on. Values carry no namespace
// prefix: IMDb "tt0133093", TMDB "603", TVDB "121361".
type extIDs struct {
	IMDb string
	TMDB string
	TVDB string
}

func (ids extIDs) empty() bool { return ids.IMDb == "" && ids.TMDB == "" && ids.TVDB == "" }

// asMap returns the IDs in the watch-sync external_ids shape.
func (ids extIDs) asMap() map[string]string {
	out := map[string]string{}
	if ids.IMDb != "" {
		out["imdb"] = ids.IMDb
	}
	if ids.TMDB != "" {
		out["tmdb"] = ids.TMDB
	}
	if ids.TVDB != "" {
		out["tvdb"] = ids.TVDB
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// keys returns the index keys for these IDs, "imdb://tt..." style, in
// matching priority order.
func (ids extIDs) keys() []string {
	var out []string
	if ids.IMDb != "" {
		out = append(out, "imdb://"+ids.IMDb)
	}
	if ids.TMDB != "" {
		out = append(out, "tmdb://"+ids.TMDB)
	}
	if ids.TVDB != "" {
		out = append(out, "tvdb://"+ids.TVDB)
	}
	return out
}

// idsFromMap reads a watch-sync external_ids map. Only the three
// namespaces Silo matches on are kept, and each value is normalized.
func idsFromMap(values map[string]string) extIDs {
	var ids extIDs
	for namespace, value := range values {
		switch strings.ToLower(strings.TrimSpace(namespace)) {
		case "imdb":
			ids.IMDb = normalizeIMDb(value)
		case "tmdb":
			ids.TMDB = normalizeNumeric(value)
		case "tvdb":
			ids.TVDB = normalizeNumeric(value)
		}
	}
	return ids
}

// legacyEpisode is what an old-agent episode GUID such as
// "com.plexapp.agents.thetvdb://121361/1/2?lang=en" says: the show's TVDB
// ID and the season and episode numbers.
type legacyEpisode struct {
	ShowTVDB string
	Season   int
	Episode  int
}

// parseGUIDs reads a Plex item's single "guid" attribute and its "Guid"
// array. Modern agents list "imdb://", "tmdb://" and "tvdb://" entries;
// pre-2020 agents put one ID in the guid string. Plex's own
// "plex://movie/..." GUIDs carry no external ID and are ignored.
func parseGUIDs(primary string, entries []plexGUID) (extIDs, *legacyEpisode) {
	var ids extIDs
	var legacy *legacyEpisode
	apply := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		scheme, rest, ok := strings.Cut(raw, "://")
		if !ok {
			return
		}
		if q := strings.IndexAny(rest, "?#"); q >= 0 {
			rest = rest[:q]
		}
		rest, _ = url.PathUnescape(rest)
		switch strings.ToLower(scheme) {
		case "imdb", "com.plexapp.agents.imdb":
			setOnce(&ids.IMDb, normalizeIMDb(rest))
		case "tmdb", "com.plexapp.agents.themoviedb":
			// Old TMDB TV agent paths look like SHOW/SEASON/EPISODE: only
			// the first segment is an ID, and it is the show's.
			if strings.Contains(rest, "/") {
				return
			}
			setOnce(&ids.TMDB, normalizeNumeric(rest))
		case "tvdb":
			setOnce(&ids.TVDB, normalizeNumeric(rest))
		case "com.plexapp.agents.thetvdb":
			parts := strings.Split(rest, "/")
			if len(parts) == 3 {
				season, errS := strconv.Atoi(parts[1])
				episode, errE := strconv.Atoi(parts[2])
				show := normalizeNumeric(parts[0])
				if errS == nil && errE == nil && show != "" && legacy == nil {
					legacy = &legacyEpisode{ShowTVDB: show, Season: season, Episode: episode}
				}
				return
			}
			if len(parts) == 1 {
				setOnce(&ids.TVDB, normalizeNumeric(parts[0]))
			}
		}
	}
	for _, entry := range entries {
		apply(entry.ID)
	}
	apply(primary)
	return ids, legacy
}

func setOnce(target *string, value string) {
	if *target == "" && value != "" {
		*target = value
	}
}

func normalizeIMDb(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if !strings.HasPrefix(value, "tt") || len(value) < 3 {
		return ""
	}
	if _, err := strconv.ParseUint(value[2:], 10, 64); err != nil {
		return ""
	}
	return value
}

func normalizeNumeric(value string) string {
	value = strings.TrimSpace(value)
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || n == 0 {
		return ""
	}
	return strconv.FormatUint(n, 10)
}
