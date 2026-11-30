package provider

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	pageSize = 200
	maxPages = 5000
	maxItems = 100000
)

func plexLibraryItemType(sectionType string) string {
	switch strings.ToLower(sectionType) {
	case "movie":
		return "1"
	case "show":
		return "4"
	default:
		return ""
	}
}

func (s *Server) readPlexMetadataItemForAccount(ctx context.Context, account plexAccount, ratingKey string) (plexItem, error) {
	if _, err := strconv.ParseUint(ratingKey, 10, 64); err != nil {
		return plexItem{}, errors.New("plex history row has no usable rating key")
	}
	var container plexContainer
	endpoint := account.url + "/library/metadata/" + url.PathEscape(ratingKey)
	if err := s.request(ctx, http.MethodGet, endpoint, account.pmsToken, url.Values{"includeGuids": {"1"}}, nil, &container); err != nil {
		return plexItem{}, err
	}
	if len(container.MediaContainer.Metadata) != 1 {
		return plexItem{}, errors.New("plex returned no unique metadata for the history item")
	}
	return container.MediaContainer.Metadata[0], nil
}

func (s *Server) readPlexLibrary(ctx context.Context, a plexAccount) (items []plexItem, resultErr error) {
	started := time.Now()
	sectionCount, pageCount := 0, 0
	defer func() {
		if resultErr == nil && !s.logger.Enabled(ctx, slog.LevelDebug) {
			return
		}
		attrs := []any{"component", "plex_library", "operation", "read_library", "plex_account_id", a.plexAccountID, "plex_server_id", a.machineID, "sections", sectionCount, "pages", pageCount, "media_items", len(items), "duration_ms", time.Since(started).Milliseconds()}
		if resultErr != nil {
			attrs = append(attrs, "error", safeDiagnosticCause(resultErr.Error()))
			s.logger.WarnContext(ctx, "Plex library traversal failed", attrs...)
			return
		}
		s.logger.DebugContext(ctx, "Plex library traversal completed", attrs...)
	}()
	var c plexContainer
	if e := s.request(ctx, http.MethodGet, a.url+"/library/sections", a.pmsToken, nil, nil, &c); e != nil {
		return nil, e
	}
	sectionCount = len(c.MediaContainer.Directory)
	for _, sec := range c.MediaContainer.Directory {
		plexType := plexLibraryItemType(sec.Type)
		if sec.Key == "" || plexType == "" {
			continue
		}
		sectionItems, e := s.readPlexSection(ctx, a, sec.Key, plexType, &pageCount)
		if e != nil {
			return nil, e
		}
		if plexType == "4" {
			shows, showErr := s.readPlexSection(ctx, a, sec.Key, "2", &pageCount)
			if showErr != nil {
				return nil, showErr
			}
			showsByRatingKey := make(map[string]plexItem, len(shows))
			for _, show := range shows {
				showsByRatingKey[show.RatingKey] = show
			}
			for index := range sectionItems {
				attachSeriesExternalIDs(&sectionItems[index], showsByRatingKey)
			}
		}
		for _, item := range sectionItems {
			items = append(items, item)
			if len(items) > maxItems {
				return nil, errors.New("the Plex state exceeds the host item limit")
			}
		}
	}
	for _, warning := range s.hydrateEpisodeSeriesIDs(ctx, a, items) {
		s.logger.DebugContext(ctx, "Plex episode series hydration incomplete", "component", "plex_library", "operation", "hydrate_series", "plex_account_id", a.plexAccountID, "reason", warning)
	}
	return items, nil
}

// readPlexSection lists every item of one Plex media type in a library
// section. Show sections are read twice: once for episodes and once for the
// shows themselves, whose GUID arrays episodes need for series identity.
func (s *Server) readPlexSection(ctx context.Context, a plexAccount, sectionKey, plexType string, pageCount *int) ([]plexItem, error) {
	offset := 0
	seenPages := map[string]bool{}
	seenRatingKeys := map[string]bool{}
	var expectedTotal int
	var items []plexItem
	for page := 0; page < maxPages; page++ {
		q := url.Values{"type": {plexType}, "includeGuids": {"1"}, "X-Plex-Container-Start": {strconv.Itoa(offset)}, "X-Plex-Container-Size": {strconv.Itoa(pageSize)}}
		var pageData plexContainer
		if e := s.request(ctx, http.MethodGet, a.url+"/library/sections/"+url.PathEscape(sectionKey)+"/all", a.pmsToken, q, nil, &pageData); e != nil {
			return nil, e
		}
		(*pageCount)++
		rows := pageData.MediaContainer.Metadata
		total := pageData.MediaContainer.TotalSize
		if total < 0 {
			return nil, errors.New("plex returned an invalid library total")
		}
		if total > 0 {
			if expectedTotal > 0 && total != expectedTotal {
				return nil, errors.New("plex library changed during pagination")
			}
			expectedTotal = total
		}
		if len(rows) == 0 {
			if total > 0 && offset < total {
				return nil, errors.New("partial empty listing returned by Plex")
			}
			break
		}
		if len(rows) > pageSize {
			return nil, errors.New("the Plex response exceeded the requested page size")
		}
		sig := strings.Join(ratingKeys(rows), ",")
		if sig == "" || seenPages[sig] {
			return nil, errors.New("repeated or empty listing page returned by Plex")
		}
		seenPages[sig] = true
		for _, item := range rows {
			if item.RatingKey == "" {
				return nil, errors.New("missing stable key for a Plex item")
			}
			if seenRatingKeys[item.RatingKey] {
				return nil, errors.New("plex returned a duplicate item across library pages")
			}
			seenRatingKeys[item.RatingKey] = true
			items = append(items, item)
			if len(items) > maxItems {
				return nil, errors.New("the Plex state exceeds the host item limit")
			}
		}
		offset += len(rows)
		if total > 0 && offset >= total {
			break
		}
		if total <= 0 && len(rows) < pageSize {
			// Plex omitted totalSize. A short page is the end of the
			// listing; stopping here would silently truncate the library.
			break
		}
		if page == maxPages-1 {
			return nil, errors.New("exceeded the Plex listing page limit")
		}
	}
	return items, nil
}

var errPlexWatchedFilterUnsupported = errors.New("plex watched filter is unavailable")

// readPlexWatchedSince asks Plex for the items whose lastViewedAt is at or
// after the cursor instead of traversing the whole library. Older servers that
// reject the filter return errPlexWatchedFilterUnsupported so the caller can
// fall back to a full traversal.
func (s *Server) readPlexWatchedSince(ctx context.Context, target plexAccount, since int64) ([]plexItem, error) {
	if since <= 0 {
		return nil, errors.New("invalid watched cursor")
	}
	var items []plexItem
	seenPages := make(map[string]bool)
	offset := 0
	var expectedTotal int
	for page := 0; page < maxPages; page++ {
		q := url.Values{
			"includeGuids":           {"1"},
			"lastViewedAt>>":         {strconv.FormatInt(since-1, 10)},
			"sort":                   {"lastViewedAt:asc"},
			"X-Plex-Container-Start": {strconv.Itoa(offset)},
			"X-Plex-Container-Size":  {strconv.Itoa(pageSize)},
		}
		var pageData plexContainer
		if err := s.request(ctx, http.MethodGet, target.url+"/library/all", target.pmsToken, q, nil, &pageData); err != nil {
			var status *statusError
			if errors.As(err, &status) && (status.status == http.StatusBadRequest || status.status == http.StatusNotFound || status.status == http.StatusUnprocessableEntity) {
				return nil, errPlexWatchedFilterUnsupported
			}
			return nil, err
		}
		rows := pageData.MediaContainer.Metadata
		total := pageData.MediaContainer.TotalSize
		if total < 0 {
			return nil, errors.New("plex returned an invalid watched total")
		}
		if total > 0 {
			if expectedTotal > 0 && total != expectedTotal {
				return nil, errors.New("plex watched listing changed during pagination")
			}
			expectedTotal = total
		}
		if len(rows) == 0 {
			if total > 0 && offset < total {
				return nil, errors.New("partial empty watched listing returned by Plex")
			}
			break
		}
		if len(rows) > pageSize {
			return nil, errors.New("the Plex watched response exceeded the requested page size")
		}
		sig := strings.Join(ratingKeys(rows), ",")
		if sig == "" || seenPages[sig] {
			return nil, errors.New("repeated or empty watched listing page returned by Plex")
		}
		seenPages[sig] = true
		for _, item := range rows {
			if item.RatingKey == "" {
				return nil, errors.New("missing stable key for a Plex watched item")
			}
			if item.ViewCount <= 0 || item.Type != "movie" && item.Type != "episode" {
				continue
			}
			items = append(items, item)
			if len(items) > maxItems {
				return nil, errors.New("the Plex watched state exceeds the host item limit")
			}
		}
		offset += len(rows)
		if total > 0 && offset >= total {
			break
		}
		if total <= 0 && len(rows) < pageSize {
			break
		}
		if page == maxPages-1 {
			return nil, errors.New("exceeded the Plex watched listing page limit")
		}
	}
	for _, warning := range s.hydrateEpisodeSeriesIDs(ctx, target, items) {
		s.logger.DebugContext(ctx, "Plex episode series hydration incomplete", "component", "plex_library", "operation", "hydrate_watched", "plex_account_id", target.plexAccountID, "reason", warning)
	}
	return items, nil
}

// attachSeriesExternalIDs fills an episode's series GUIDs from its show.
// Plex's library listing returns only the episode's own GUID array; the
// grandparent GUID is a Plex agent URI such as "plex://show/..." that carries
// no IMDb, TMDB or TVDB identifier. Without the show's GUIDs every episode is
// skipped during import.
func attachSeriesExternalIDs(episode *plexItem, shows map[string]plexItem) {
	if episode.Type != "episode" {
		return
	}
	show, ok := shows[plexSeriesRatingKey(*episode)]
	if !ok {
		return
	}
	attachShowExternalIDs(episode, show)
}

// plexSeriesRatingKey returns the show's rating key. Plex normally supplies
// grandparentRatingKey; older payloads only carry the equivalent
// grandparentKey path such as "/library/metadata/1234".
func plexSeriesRatingKey(episode plexItem) string {
	if key := strings.TrimSpace(episode.GrandparentRatingKey); key != "" {
		return key
	}
	key := strings.TrimRight(strings.TrimSpace(episode.GrandparentKey), "/")
	if index := strings.LastIndexByte(key, '/'); index >= 0 {
		return key[index+1:]
	}
	return key
}

func attachShowExternalIDs(episode *plexItem, show plexItem) {
	if episode.GrandparentTitle == "" {
		episode.GrandparentTitle = show.Title
	}
	if episode.GrandparentYear <= 0 {
		episode.GrandparentYear = show.Year
	}
	ids, conflict := strictPlexExternalIDs(episode.GrandparentGUID, episode.GrandparentGUIDs)
	if conflict || !ids.empty() {
		return
	}
	if episode.GrandparentGUID == "" {
		episode.GrandparentGUID = show.GUID
	}
	merged := make([]plexGUID, 0, len(episode.GrandparentGUIDs)+len(show.GUIDs)+1)
	merged = append(merged, episode.GrandparentGUIDs...)
	merged = append(merged, show.GUIDs...)
	// A pre-2020 agent can expose the show's external ID only in its single
	// guid attribute rather than a Guid array.
	if show.GUID != "" && show.GUID != episode.GrandparentGUID {
		merged = append(merged, plexGUID{ID: show.GUID})
	}
	if len(merged) == 0 {
		return
	}
	episode.GrandparentGUIDs = merged
}
func ratingKeys(items []plexItem) []string {
	out := make([]string, 0, len(items))
	for _, x := range items {
		out = append(out, x.RatingKey)
	}
	return out
}
