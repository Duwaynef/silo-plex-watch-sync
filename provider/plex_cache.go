package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"
)

const (
	plexLibraryCacheTTL = 30 * time.Second
	plexLibraryCacheMax = 2
	plexSeriesCacheTTL  = time.Hour
	plexSeriesCacheMax  = 1000
	maxSeriesHydrations = 200
)

type plexLibraryCacheEntry struct {
	items     []plexItem
	fetchedAt time.Time
}

type plexSeriesCacheEntry struct {
	show      plexItem
	fetchedAt time.Time
}

func (s *Server) plexLibraryCacheKey(target plexAccount) string {
	sum := sha256.Sum256([]byte(target.pmsToken))
	return fmt.Sprintf("%s|%s|%d|%s", target.machineID, target.url, target.serverAccountID(), hex.EncodeToString(sum[:8]))
}

// cachedPlexLibrary reuses one full library traversal across the watched and
// progress imports Silo requests back-to-back. The library is deliberately
// short-lived: a play that lands after the read is still caught by the next
// filtered watched query.
func (s *Server) cachedPlexLibrary(ctx context.Context, target plexAccount) ([]plexItem, error) {
	key := s.plexLibraryCacheKey(target)
	now := s.now()
	s.libraryCacheMu.Lock()
	if entry, ok := s.libraryCache[key]; ok && now.Sub(entry.fetchedAt) < plexLibraryCacheTTL {
		s.libraryCacheMu.Unlock()
		return entry.items, nil
	}
	// Keep the read under the lock so two state kinds cannot traverse the same
	// Plex library at the same time.
	items, err := s.readPlexLibrary(ctx, target)
	if err == nil {
		if s.libraryCache == nil {
			s.libraryCache = make(map[string]plexLibraryCacheEntry)
		}
		s.libraryCache[key] = plexLibraryCacheEntry{items: items, fetchedAt: now}
		for len(s.libraryCache) > plexLibraryCacheMax {
			var oldestKey string
			var oldest time.Time
			for candidate, entry := range s.libraryCache {
				if oldestKey == "" || entry.fetchedAt.Before(oldest) {
					oldestKey, oldest = candidate, entry.fetchedAt
				}
			}
			delete(s.libraryCache, oldestKey)
		}
	}
	s.libraryCacheMu.Unlock()
	return items, err
}

// cachedPlexSeries keeps show GUIDs for a bounded time. Episode rows do not
// carry their show's external IDs, so hydrating them is a per-show request.
func (s *Server) cachedPlexSeries(ctx context.Context, target plexAccount, ratingKey string) (plexItem, error) {
	key := target.machineID + ":" + ratingKey
	now := s.now()
	s.seriesMu.Lock()
	if entry, ok := s.seriesCache[key]; ok && now.Sub(entry.fetchedAt) < plexSeriesCacheTTL {
		s.seriesMu.Unlock()
		return entry.show, nil
	}
	s.seriesMu.Unlock()

	show, err := s.readPlexMetadataItemForAccount(ctx, target, ratingKey)
	if err != nil {
		return plexItem{}, err
	}
	if show.Type != "show" {
		return plexItem{}, errors.New("plex series lookup returned a non-show item")
	}
	s.seriesMu.Lock()
	if s.seriesCache == nil {
		s.seriesCache = make(map[string]plexSeriesCacheEntry)
	}
	s.seriesCache[key] = plexSeriesCacheEntry{show: show, fetchedAt: now}
	for len(s.seriesCache) > plexSeriesCacheMax {
		var oldestKey string
		var oldest time.Time
		for candidate, entry := range s.seriesCache {
			if oldestKey == "" || entry.fetchedAt.Before(oldest) {
				oldestKey, oldest = candidate, entry.fetchedAt
			}
		}
		delete(s.seriesCache, oldestKey)
	}
	s.seriesMu.Unlock()
	return show, nil
}

// hydrateEpisodeSeriesIDs fills series GUIDs for episodes the section listing
// could not resolve. Plex's show listing normally provides them; the metadata
// lookup is a fallback for server versions that omit the show GUID array from
// the listing.
func (s *Server) hydrateEpisodeSeriesIDs(ctx context.Context, target plexAccount, items []plexItem) []string {
	keys := make(map[string]bool)
	for index := range items {
		if items[index].Type != "episode" {
			continue
		}
		ids, conflict := strictPlexExternalIDs(items[index].GrandparentGUID, items[index].GrandparentGUIDs)
		if conflict || !ids.empty() {
			continue
		}
		if key := plexSeriesRatingKey(items[index]); key != "" {
			keys[key] = true
		}
	}
	if len(keys) == 0 {
		return nil
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	var warnings []string
	if len(ordered) > maxSeriesHydrations {
		warnings = append(warnings, fmt.Sprintf("Only %d of %d Plex shows could be read for episode series IDs.", maxSeriesHydrations, len(ordered)))
		ordered = ordered[:maxSeriesHydrations]
	}
	shows := make(map[string]plexItem, len(ordered))
	failed := 0
	for _, key := range ordered {
		show, err := s.cachedPlexSeries(ctx, target, key)
		if err != nil {
			failed++
			s.logger.DebugContext(ctx, "Plex show identity lookup failed", "component", "plex_library", "operation", "hydrate_series", "plex_show_id", key, "error", safeDiagnosticCause(err.Error()))
			continue
		}
		shows[key] = show
	}
	if failed > 0 {
		warnings = append(warnings, fmt.Sprintf("Could not read %d Plex show(s) for episode series IDs.", failed))
	}
	for index := range items {
		if items[index].Type != "episode" {
			continue
		}
		ids, conflict := strictPlexExternalIDs(items[index].GrandparentGUID, items[index].GrandparentGUIDs)
		if conflict || !ids.empty() {
			continue
		}
		if show, ok := shows[plexSeriesRatingKey(items[index])]; ok {
			attachShowExternalIDs(&items[index], show)
		}
	}
	return warnings
}
