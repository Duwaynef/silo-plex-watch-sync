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
		offset := 0
		seenPages := map[string]bool{}
		seenRatingKeys := map[string]bool{}
		var expectedTotal int
		for page := 0; page < maxPages; page++ {
			q := url.Values{"type": {plexType}, "includeGuids": {"1"}, "X-Plex-Container-Start": {strconv.Itoa(offset)}, "X-Plex-Container-Size": {strconv.Itoa(pageSize)}}
			var pageData plexContainer
			if e := s.request(ctx, http.MethodGet, a.url+"/library/sections/"+url.PathEscape(sec.Key)+"/all", a.pmsToken, q, nil, &pageData); e != nil {
				return nil, e
			}
			pageCount++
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
	}
	return items, nil
}
func ratingKeys(items []plexItem) []string {
	out := make([]string, 0, len(items))
	for _, x := range items {
		out = append(out, x.RatingKey)
	}
	return out
}
