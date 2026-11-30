package provider

import (
	"context"
	"log/slog"
	"slices"
	"strconv"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func (s *Server) matchOne(ctx context.Context, a plexAccount, m *pluginv1.WatchSyncMedia) (*plexItem, error) {
	item, _, err := s.matchOneWithCount(ctx, a, m)
	return item, err
}

func (s *Server) matchOneWithCount(ctx context.Context, a plexAccount, m *pluginv1.WatchSyncMedia) (*plexItem, int, error) {
	library, err := s.readPlexLibrary(ctx, a)
	if err != nil {
		s.logger.WarnContext(ctx, "Plex media matching could not read the library", "component", "media_match", "operation", "match_media", "reason", "plex_library_read_failed", "media_item_id", m.GetMediaItemId(), "media_title", m.GetTitle(), "media_type", m.GetMediaType().String(), "error", safeDiagnosticCause(err.Error()))
		return nil, 0, err
	}
	return s.matchOneInLibrary(ctx, a, library, m)
}

// matchOneInLibrary matches one watch-sync media against an already-read Plex
// library. Batch callers use it to avoid one full library traversal per event.
func (s *Server) matchOneInLibrary(ctx context.Context, a plexAccount, library []plexItem, m *pluginv1.WatchSyncMedia) (*plexItem, int, error) {
	includeCandidates := s.logger.Enabled(ctx, slog.LevelDebug)
	item, count, method, candidates := matchPlexLibraryWithCandidates(library, a.useFirstMatch, m, includeCandidates)
	decision := "unique_match"
	if count == 0 {
		decision = "no_match"
	} else if item == nil {
		decision = "ambiguous_match_rejected"
	} else if count > 1 {
		decision = "first_match_selected"
	}
	if len(candidates) > 20 {
		candidates = candidates[:20]
	}
	if s.logger.Enabled(ctx, slog.LevelDebug) {
		s.logger.DebugContext(ctx, "Plex media match evaluated", "component", "media_match", "operation", "match_media", "plex_account_id", a.plexAccountID, "plex_server_id", a.machineID, "media_item_id", m.GetMediaItemId(), "media_title", m.GetTitle(), "media_type", m.GetMediaType().String(), "external_ids", m.GetExternalIds(), "series_external_ids", m.GetSeriesExternalIds(), "season_number", m.GetSeasonNumber(), "episode_number", m.GetEpisodeNumber(), "match_method", method, "candidate_count", count, "candidate_summaries", candidates, "selected_rating_key", selectedRatingKey(item), "use_first_match", a.useFirstMatch, "decision", decision, "reason", decision)
	}
	return item, count, nil
}

func selectedRatingKey(item *plexItem) string {
	if item == nil {
		return ""
	}
	return item.RatingKey
}

type plexMatchCandidate struct {
	RatingKey         string            `json:"rating_key"`
	Title             string            `json:"title"`
	Type              string            `json:"type"`
	ExternalIDs       map[string]string `json:"external_ids,omitempty"`
	SeriesExternalIDs map[string]string `json:"series_external_ids,omitempty"`
	Season            int               `json:"season_number,omitempty"`
	Episode           int               `json:"episode_number,omitempty"`
}

func matchPlexLibraryWithCandidates(library []plexItem, useFirstMatch bool, m *pluginv1.WatchSyncMedia, includeCandidates bool) (*plexItem, int, string, []plexMatchCandidate) {
	kind := "movie"
	if m.GetMediaType() == pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE {
		kind = "episode"
	}
	ids := idsFromMap(m.GetExternalIds())
	found := map[string]plexItem{}
	method := "media_external_id"
	for _, item := range library {
		if item.Type != kind {
			continue
		}
		candidate, conflict := strictPlexExternalIDs(item.GUID, item.GUIDs)
		if !conflict && compatibleExternalIDMatch(ids, candidate) {
			found[item.RatingKey] = item
		}
	}
	if len(found) == 0 && kind == "episode" {
		method = "series_external_id_and_episode_number"
		series := idsFromMap(m.GetSeriesExternalIds())
		for _, item := range library {
			if item.Type != "episode" || item.ParentIndex != int(m.GetSeasonNumber()) || item.Index != int(m.GetEpisodeNumber()) {
				continue
			}
			parent, conflict := strictPlexExternalIDs(item.GrandparentGUID, item.GrandparentGUIDs)
			if !conflict && compatibleExternalIDMatch(series, parent) {
				found[item.RatingKey] = item
			}
		}
	}
	var summaries []plexMatchCandidate
	if includeCandidates {
		candidates := make([]plexItem, 0, len(found))
		for _, item := range found {
			candidates = append(candidates, item)
		}
		slices.SortFunc(candidates, func(left, right plexItem) int {
			if left.RatingKey < right.RatingKey {
				return -1
			}
			if left.RatingKey > right.RatingKey {
				return 1
			}
			return 0
		})
		summaries = make([]plexMatchCandidate, 0, min(len(candidates), 20))
		for index, candidate := range candidates {
			if index == 20 {
				break
			}
			candidateIDs, _ := parseGUIDs(candidate.GUID, candidate.GUIDs)
			seriesIDs, _ := parseGUIDs(candidate.GrandparentGUID, candidate.GrandparentGUIDs)
			summaries = append(summaries, plexMatchCandidate{
				RatingKey: candidate.RatingKey, Title: candidate.Title, Type: candidate.Type,
				ExternalIDs: candidateIDs.asMap(), SeriesExternalIDs: seriesIDs.asMap(),
				Season: candidate.ParentIndex, Episode: candidate.Index,
			})
		}
	}
	if len(found) == 0 || (len(found) > 1 && !useFirstMatch) {
		return nil, len(found), method, summaries
	}
	// Plex library order can change between requests. Use the lowest numeric
	// rating key when explicitly permitted so a retry selects the same copy.
	var selected plexItem
	var lowestID uint64
	for _, item := range found {
		id, err := strconv.ParseUint(item.RatingKey, 10, 64)
		if len(found) > 1 && (err != nil || id == 0) {
			return nil, len(found), method, summaries
		}
		if selected.RatingKey == "" || id < lowestID || (id == lowestID && item.RatingKey < selected.RatingKey) {
			selected, lowestID = item, id
		}
	}
	return &selected, len(found), method, summaries
}

func compatibleExternalIDMatch(requested, candidate extIDs) bool {
	requestedValues, candidateValues := requested.asMap(), candidate.asMap()
	matched := false
	for namespace, requestedValue := range requestedValues {
		candidateValue := candidateValues[namespace]
		if candidateValue == "" {
			continue
		}
		if candidateValue != requestedValue {
			return false
		}
		matched = true
	}
	return matched
}
