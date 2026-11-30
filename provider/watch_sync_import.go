package provider

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type watchSyncRemoteTraversal struct {
	createdAt     time.Time
	items         []*pluginv1.WatchSyncRemoteState
	nextIndex     int
	watchedItems  int
	progressItems int
	kind          pluginv1.WatchSyncRemoteStateKind
	cursor        string
	scope         string
	next          string
	complete      bool
	warnings      []string
	parentToken   string
	childToken    string
	pageResponse  *pluginv1.WatchSyncListRemoteStateResponse
}

const (
	watchSyncRemotePageDefault = 20
	watchSyncRemotePageMax     = 100
	watchSyncRemoteCacheTTL    = 5 * time.Minute
	watchSyncRemoteCacheMax    = 256
	watchSyncRemoteCacheItems  = 100000
)

func (s *Server) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	if req == nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: invalidRequest("A remote-state request is required.")}, nil
	}
	kind, ok := requestedRemoteStateKind(req.GetStateKinds())
	if !ok {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: invalidRequest("Request supported remote-state families: WATCHED and PROGRESS.")}, nil
	}
	rawKey := req.GetContext().GetCredentials().GetAccessToken()
	state, key, mapping, err := s.lookupWatchSyncKey(ctx, rawKey)
	if err != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: invalidCredential("Unknown or revoked Plex watch-sync key.")}, nil
	}
	forceSnapshotNonce := key.ForceSnapshot
	if forceSnapshotNonce != "" && remoteStateCursorNonceForKind(req.GetCursor(), kind) == forceSnapshotNonce {
		// The host persisted the cursor produced by the forced snapshot, so
		// the import completed and the marker can be cleared.
		if err := s.clearWatchSyncForceSnapshot(ctx, rawKey); err != nil {
			s.logger.WarnContext(ctx, "Plex full-resync marker could not be cleared", "component", "watch_sync_import", "operation", "clear_resync", "plex_account_id", key.PlexAccountID, "error", safeDiagnosticCause(err.Error()))
		}
		forceSnapshotNonce = ""
	}
	recordFault := func(fault *pluginv1.WatchSyncFault) {
		if fault == nil {
			return
		}
		if err := s.recordWatchSyncImportSummary(ctx, key, kind, watchSyncImportSummary{
			LastReadAt: s.now().UTC(), LastError: safeDiagnosticCause(fault.GetSafeMessage()),
		}); err != nil {
			s.logger.WarnContext(ctx, "Plex remote-state import error could not be recorded", "component", "watch_sync_import", "operation", "record_summary", "plex_account_id", key.PlexAccountID, "error", safeDiagnosticCause(err.Error()))
		}
	}
	if state.MappingReview {
		fault := permanentFault("Review Plex profile mappings before importing remote state.")
		recordFault(fault)
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	if err := validateWatchSyncImportMapping(state, key); err != nil {
		fault := permanentFault("Enable Plex → Silo and save the matching profile mapping before importing remote state.")
		recordFault(fault)
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	target, fault := s.watchSyncPlexAccount(ctx, state, key, mapping)
	if fault != nil {
		recordFault(fault)
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = watchSyncRemotePageDefault
	}
	if pageSize > watchSyncRemotePageMax {
		pageSize = watchSyncRemotePageMax
	}
	var traversal watchSyncRemoteTraversal
	pageToken := strings.TrimSpace(req.GetPageToken())
	if pageToken != "" {
		var found bool
		traversal, found = s.takeWatchSyncRemotePage(pageToken, kind, req.GetCursor(), watchSyncTraversalScope(key))
		if !found {
			fault := permanentFault("The remote-state page token is invalid or expired; restart the traversal.")
			recordFault(fault)
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
		}
		if traversal.pageResponse != nil {
			return proto.Clone(traversal.pageResponse).(*pluginv1.WatchSyncListRemoteStateResponse), nil
		}
		if traversal.parentToken != "" {
			s.deleteWatchSyncRemotePage(traversal.parentToken)
		}
	} else {
		items, nextCursor, complete, warnings, buildErr := s.buildWatchSyncRemoteStateForced(ctx, target, kind, req.GetCursor(), forceSnapshotNonce)
		if buildErr != nil {
			fault := faultFor(buildErr)
			recordFault(fault)
			return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
		}
		watchedItems, progressItems := countWatchSyncRemoteState(items)
		traversal = watchSyncRemoteTraversal{createdAt: s.now(), items: items, watchedItems: watchedItems, progressItems: progressItems, kind: kind, cursor: req.GetCursor(), scope: watchSyncTraversalScope(key), next: nextCursor, complete: complete, warnings: warnings}
	}
	start := traversal.nextIndex
	end := min(start+pageSize, len(traversal.items))
	response := &pluginv1.WatchSyncListRemoteStateResponse{
		Items: traversal.items[start:end], CompleteSnapshot: traversal.complete,
	}
	if start == 0 {
		response.Warnings = append(response.Warnings, traversal.warnings...)
	}
	traversal.nextIndex = end
	if end < len(traversal.items) {
		if traversal.childToken == "" {
			nextTraversal := traversal
			nextTraversal.parentToken = pageToken
			nextTraversal.childToken = ""
			nextTraversal.pageResponse = nil
			token, saveErr := s.storeWatchSyncRemotePage(nextTraversal)
			if saveErr != nil {
				fault := temporary("The remote-state traversal could not be retained for pagination.")
				recordFault(fault)
				return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
			}
			traversal.childToken = token
		}
		response.NextPageToken = traversal.childToken
	} else {
		response.NextCursor = traversal.next
	}
	if end == len(traversal.items) {
		summary := watchSyncImportSummary{
			LastReadAt: s.now().UTC(), WatchedItems: traversal.watchedItems,
			ProgressItems: traversal.progressItems, Cursor: traversal.next,
			SnapshotComplete: traversal.complete,
		}
		if err := s.recordWatchSyncImportSummary(ctx, key, kind, summary); err != nil {
			s.logger.WarnContext(ctx, "Plex remote-state import summary could not be saved", "component", "watch_sync_import", "operation", "record_summary", "plex_account_id", key.PlexAccountID, "error", safeDiagnosticCause(err.Error()))
		}
		s.recordWatchSyncImportActivity(ctx, state, key, target, kind, traversal)
	}
	if pageToken != "" {
		traversal.pageResponse = proto.Clone(response).(*pluginv1.WatchSyncListRemoteStateResponse)
		s.updateWatchSyncRemotePage(pageToken, traversal)
	}
	s.logger.InfoContext(ctx, "Plex remote watch state page served",
		"component", "watch_sync_import", "operation", "list_remote_state",
		"state_kind", watchSyncRemoteKindName(kind), "plex_account_id", key.PlexAccountID,
		"silo_user_id", key.UserID, "silo_profile_id", key.ProfileID,
		"cursor_present", req.GetCursor() != "", "page", start/pageSize+1,
		"items", end-start, "warnings", len(response.GetWarnings()),
		"item_samples", watchSyncItemSamples(response.GetItems(), 3),
		"series_samples", watchSyncSeriesSamples(response.GetItems(), 20),
		"warning_samples", stringSamples(response.GetWarnings(), 3),
		"complete_snapshot", response.GetCompleteSnapshot())
	return response, nil
}

func watchSyncItemSamples(items []*pluginv1.WatchSyncRemoteState, limit int) []string {
	samples := make([]string, 0, limit)
	for _, item := range items {
		if len(samples) >= limit {
			break
		}
		samples = append(samples, describeWatchSyncState(item))
	}
	return samples
}

func describeWatchSyncState(item *pluginv1.WatchSyncRemoteState) string {
	if item == nil {
		return ""
	}
	media := item.GetMedia()
	if media == nil {
		return item.GetProviderItemKey()
	}
	switch media.GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
		return fmt.Sprintf("%s S%02dE%02d (%s)", media.GetSeriesTitle(), media.GetSeasonNumber(), media.GetEpisodeNumber(), item.GetProviderItemKey())
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
		return fmt.Sprintf("%s (%s)", media.GetTitle(), item.GetProviderItemKey())
	default:
		return item.GetProviderItemKey()
	}
}

func stringSamples(values []string, limit int) []string {
	if len(values) <= limit {
		return values
	}
	return values[:limit]
}

func watchSyncSeriesSamples(items []*pluginv1.WatchSyncRemoteState, limit int) []string {
	counts := make(map[string]int)
	for _, item := range items {
		media := item.GetMedia()
		if media == nil || media.GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE {
			continue
		}
		title := strings.TrimSpace(media.GetSeriesTitle())
		if title != "" {
			counts[title]++
		}
	}
	series := make([]string, 0, len(counts))
	for title := range counts {
		series = append(series, title)
	}
	sort.Slice(series, func(i, j int) bool {
		if counts[series[i]] != counts[series[j]] {
			return counts[series[i]] > counts[series[j]]
		}
		return series[i] < series[j]
	})
	if len(series) > limit {
		series = series[:limit]
	}
	samples := make([]string, 0, len(series))
	for _, title := range series {
		samples = append(samples, fmt.Sprintf("%s (%d)", title, counts[title]))
	}
	return samples
}

func requestedRemoteStateKind(kinds []pluginv1.WatchSyncRemoteStateKind) (pluginv1.WatchSyncRemoteStateKind, bool) {
	if len(kinds) == 0 {
		return pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED, true
	}
	selected := make(map[pluginv1.WatchSyncRemoteStateKind]struct{}, len(kinds))
	for _, kind := range kinds {
		if kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED && kind != pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS {
			return pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED, false
		}
		selected[kind] = struct{}{}
	}
	if len(selected) > 1 {
		return pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED, true
	}
	for kind := range selected {
		return kind, true
	}
	return pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED, false
}

func watchSyncRemoteKindName(kind pluginv1.WatchSyncRemoteStateKind) string {
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		return "all"
	}
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED {
		return "watched"
	}
	return "progress"
}

func (s *Server) recordWatchSyncImportActivity(ctx context.Context, state adminSyncState, key watchSyncKey, target plexAccount, kind pluginv1.WatchSyncRemoteStateKind, traversal watchSyncRemoteTraversal) {
	if traversal.watchedItems <= 0 {
		return
	}
	userName, profileName := "", ""
	for _, profile := range state.Profiles {
		if profile.UserID == key.UserID && profile.ProfileID == key.ProfileID {
			userName, profileName = profile.Username, profile.ProfileName
			break
		}
	}
	count := traversal.watchedItems
	entry := activityEntry{
		At: s.now().UTC(), Direction: "Plex → Silo", EventType: "Watch sync import",
		User: userName, Profile: profileName, UserID: key.UserID, ProfileID: key.ProfileID,
		PlexAccount: target.username, PlexAccountID: key.PlexAccountID,
		Code: activityCodeCompleted, Stage: "Watch Provider", Result: "Completed",
		Endpoint: "Watch Provider ListRemoteState",
		Outcome:  fmt.Sprintf("Delivered %d Plex watched item(s) to Silo's Watch Provider import.", count),
	}
	entry.DeduplicationKey = fmt.Sprintf("watch-sync-import|%s|%s|%s|%s|%d", key.UserID, key.ProfileID, watchSyncRemoteKindName(kind), traversal.next, count)
	if err := s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
		appendAdminActivity(current, entry)
		return nil
	}); err != nil {
		s.logger.WarnContext(ctx, "Plex import activity could not be saved",
			"component", "watch_sync_import", "operation", "record_import_activity",
			"plex_account_id", key.PlexAccountID, "error", safeDiagnosticCause(err.Error()))
	}
}

func countWatchSyncRemoteState(items []*pluginv1.WatchSyncRemoteState) (watched, progress int) {
	for _, item := range items {
		if item.GetWatched() != nil {
			watched++
		}
		if item.GetProgress() != nil {
			progress++
		}
	}
	return watched, progress
}

func validateWatchSyncImportMapping(state adminSyncState, key watchSyncKey) error {
	if !state.Inbound.Enabled {
		return errors.New("plex to silo is disabled")
	}
	for _, row := range state.Inbound.Rows {
		if row.SiloID == key.UserID && row.ProfileID == key.ProfileID && (row.PlexID == key.PlexAccountID || slices.Contains(row.Aliases, key.PlexAccountID)) {
			return nil
		}
	}
	return errors.New("watch-sync key has no matching inbound mapping")
}

func watchSyncTraversalScope(key watchSyncKey) string {
	kind := strings.TrimSpace(key.PlexAccountType)
	if kind == "" {
		kind = "shared"
	}
	return strings.Join([]string{key.UserID, key.ProfileID, kind, key.PlexAccountID, key.ServerID}, "\x00")
}

func (s *Server) takeWatchSyncRemotePage(token string, kind pluginv1.WatchSyncRemoteStateKind, cursor, scope string) (watchSyncRemoteTraversal, bool) {
	s.remoteStateMu.Lock()
	defer s.remoteStateMu.Unlock()
	now := s.now()
	for key, traversal := range s.remoteStatePages {
		if now.Sub(traversal.createdAt) > watchSyncRemoteCacheTTL {
			delete(s.remoteStatePages, key)
		}
	}
	traversal, ok := s.remoteStatePages[token]
	if ok {
		ok = traversal.kind == kind && traversal.cursor == cursor && traversal.scope == scope && now.Sub(traversal.createdAt) <= watchSyncRemoteCacheTTL
	}
	return traversal, ok
}

func (s *Server) updateWatchSyncRemotePage(token string, traversal watchSyncRemoteTraversal) {
	s.remoteStateMu.Lock()
	defer s.remoteStateMu.Unlock()
	if s.remoteStatePages != nil {
		if _, exists := s.remoteStatePages[token]; exists {
			s.remoteStatePages[token] = traversal
		}
	}
}

func (s *Server) deleteWatchSyncRemotePage(token string) {
	s.remoteStateMu.Lock()
	defer s.remoteStateMu.Unlock()
	delete(s.remoteStatePages, token)
}

func (s *Server) storeWatchSyncRemotePage(traversal watchSyncRemoteTraversal) (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	s.remoteStateMu.Lock()
	defer s.remoteStateMu.Unlock()
	if s.remoteStatePages == nil {
		s.remoteStatePages = make(map[string]watchSyncRemoteTraversal)
	}
	for key, entry := range s.remoteStatePages {
		if s.now().Sub(entry.createdAt) > watchSyncRemoteCacheTTL {
			delete(s.remoteStatePages, key)
		}
	}
	if len(s.remoteStatePages) >= watchSyncRemoteCacheMax {
		return "", errors.New("remote-state page cache is full")
	}
	cachedItems := 0
	// Multiple page tokens retain the same immutable traversal slice. Count its
	// backing storage once, even when a retryable response keeps older tokens.
	cachedTraversals := make(map[**pluginv1.WatchSyncRemoteState]struct{}, len(s.remoteStatePages)+1)
	countTraversal := func(items []*pluginv1.WatchSyncRemoteState) {
		if len(items) == 0 {
			return
		}
		firstItem := &items[0]
		if _, counted := cachedTraversals[firstItem]; counted {
			return
		}
		cachedTraversals[firstItem] = struct{}{}
		cachedItems += len(items)
	}
	countTraversal(traversal.items)
	for _, entry := range s.remoteStatePages {
		countTraversal(entry.items)
	}
	if cachedItems > watchSyncRemoteCacheItems {
		return "", errors.New("remote-state page cache item limit reached")
	}
	s.remoteStatePages[token] = traversal
	return token, nil
}

func (s *Server) buildWatchSyncRemoteState(ctx context.Context, target plexAccount, kind pluginv1.WatchSyncRemoteStateKind, cursor string) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	return s.buildWatchSyncRemoteStateForced(ctx, target, kind, cursor, "")
}

func (s *Server) buildWatchSyncRemoteStateForced(ctx context.Context, target plexAccount, kind pluginv1.WatchSyncRemoteStateKind, cursor, forceNonce string) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	forceSnapshot := forceNonce != "" || remoteStateCursorNeedsSnapshot(cursor)
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED && !forceSnapshot {
		return s.buildWatchedDelta(ctx, target, cursor)
	}
	library, err := s.cachedPlexLibrary(ctx, target)
	if err != nil {
		return nil, "", false, nil, err
	}
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		return combinedWatchSyncRemoteStateForced(ctx, s, target, library, cursor, forceNonce)
	}
	byRatingKey := make(map[string]plexItem, len(library))
	for _, item := range library {
		if item.RatingKey != "" {
			byRatingKey[item.RatingKey] = item
		}
	}
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS {
		items, warnings, nextCursor := progressRemoteStates(target, library, s.now())
		return items, nextCursor, true, warnings, nil
	}
	items, warnings, watermark := s.watchedSnapshot(ctx, target, library)
	return items, encodeRemoteStateCursorFor(watermark, forceNonce), true, warnings, nil
}

// buildWatchedDelta reads only Plex items whose lastViewedAt is at or after
// the stored cursor. This avoids a full library traversal on every scheduled
// sync while keeping a complete snapshot for first-time imports.
func (s *Server) buildWatchedDelta(ctx context.Context, target plexAccount, cursor string) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	watermark, err := decodeRemoteStateCursor(cursor)
	if err != nil {
		return nil, "", false, nil, errors.New("invalid WATCHED cursor")
	}
	rows, err := s.readPlexHistoryDelta(ctx, target)
	if err != nil {
		// History is a supplementary source; the filtered library listing
		// still carries every watched item. Do not fail the import because one
		// history endpoint is unavailable for this profile.
		s.logger.WarnContext(ctx, "Plex history delta could not be read; continuing with library state", "component", "watch_sync_import", "operation", "read_history", "plex_account_id", target.plexAccountID, "error", safeDiagnosticCause(err.Error()))
		rows = nil
	}
	library, err := s.readPlexWatchedSince(ctx, target, watermark)
	if err != nil {
		if !errors.Is(err, errPlexWatchedFilterUnsupported) {
			return nil, "", false, nil, err
		}
		full, fullErr := s.cachedPlexLibrary(ctx, target)
		if fullErr != nil {
			return nil, "", false, nil, fullErr
		}
		return watchedDeltaFromLibrary(target, full, watermark, rows)
	}
	return watchedDeltaFromFilteredLibrary(ctx, s, target, library, watermark, rows)
}

func watchedDeltaFromLibrary(target plexAccount, library []plexItem, watermark int64, rows []plexHistoryDeltaRow) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	byRatingKey := make(map[string]plexItem, len(library))
	for _, item := range library {
		if item.RatingKey != "" {
			byRatingKey[item.RatingKey] = item
		}
	}
	items, warnings, newest := aggregatePlexHistoryDelta(rows, byRatingKey, watermark, target.machineID)
	libraryItems, libraryWarnings, libraryNewest := watchedLibraryDelta(target, library, watermark)
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.GetProviderItemKey()] = true
	}
	for _, item := range libraryItems {
		if !seen[item.GetProviderItemKey()] {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].GetProviderItemKey() < items[j].GetProviderItemKey() })
	warnings = append(warnings, libraryWarnings...)
	if libraryNewest > newest {
		newest = libraryNewest
	}
	if newest < watermark {
		newest = watermark
	}
	return items, encodeRemoteStateCursor(newest), false, warnings, nil
}

func watchedDeltaFromFilteredLibrary(ctx context.Context, s *Server, target plexAccount, library []plexItem, watermark int64, rows []plexHistoryDeltaRow) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	byRatingKey := make(map[string]plexItem, len(library))
	for _, item := range library {
		if item.RatingKey != "" {
			byRatingKey[item.RatingKey] = item
		}
	}
	// A rewatch can add a history row for an item whose filtered library row
	// was read under a different page boundary. Resolve the small remainder
	// directly so its series identity and play count are complete.
	missing := make([]string, 0, 20)
	for _, row := range rows {
		if row.RatingKey == "" {
			continue
		}
		if _, ok := byRatingKey[row.RatingKey]; ok {
			continue
		}
		if len(missing) >= 20 {
			break
		}
		missing = append(missing, row.RatingKey)
	}
	fetched := make([]plexItem, 0, len(missing))
	for _, ratingKey := range missing {
		item, err := s.readPlexMetadataItemForAccount(ctx, target, ratingKey)
		if err != nil {
			continue
		}
		fetched = append(fetched, item)
	}
	for _, warning := range s.hydrateEpisodeSeriesIDs(ctx, target, fetched) {
		s.logger.DebugContext(ctx, "Plex episode series hydration incomplete", "component", "watch_sync_import", "operation", "hydrate_series", "plex_account_id", target.plexAccountID, "reason", warning)
	}
	for _, item := range fetched {
		if item.RatingKey != "" {
			byRatingKey[item.RatingKey] = item
		}
	}
	items, warnings, newest := aggregatePlexHistoryDelta(rows, byRatingKey, watermark, target.machineID)
	libraryItems, libraryWarnings, libraryNewest := watchedLibraryDelta(target, library, watermark)
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.GetProviderItemKey()] = true
	}
	for _, item := range libraryItems {
		if !seen[item.GetProviderItemKey()] {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].GetProviderItemKey() < items[j].GetProviderItemKey() })
	warnings = append(warnings, libraryWarnings...)
	if libraryNewest > newest {
		newest = libraryNewest
	}
	if newest < watermark {
		newest = watermark
	}
	return items, encodeRemoteStateCursor(newest), false, warnings, nil
}

type combinedRemoteCursor struct {
	Watched string `json:"watched"`
}

func encodeCombinedRemoteCursor(watched string) string {
	data, _ := json.Marshal(combinedRemoteCursor{Watched: watched})
	return "all:" + base64.RawURLEncoding.EncodeToString(data)
}

func decodeCombinedRemoteCursor(cursor string) (string, error) {
	if !strings.HasPrefix(cursor, "all:") {
		return "", errors.New("invalid combined remote-state cursor")
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(cursor, "all:"))
	if err != nil {
		return "", errors.New("invalid combined remote-state cursor")
	}
	var decoded combinedRemoteCursor
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Watched == "" {
		return "", errors.New("invalid combined remote-state cursor")
	}
	if _, err := decodeRemoteStateCursor(decoded.Watched); err != nil {
		return "", errors.New("invalid combined remote-state cursor")
	}
	return decoded.Watched, nil
}

func combinedWatchSyncRemoteState(ctx context.Context, s *Server, target plexAccount, library []plexItem, cursor string) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	return combinedWatchSyncRemoteStateForced(ctx, s, target, library, cursor, "")
}

func combinedWatchSyncRemoteStateForced(ctx context.Context, s *Server, target plexAccount, library []plexItem, cursor, forceNonce string) ([]*pluginv1.WatchSyncRemoteState, string, bool, []string, error) {
	byRatingKey := make(map[string]plexItem, len(library))
	for _, item := range library {
		if item.RatingKey != "" {
			byRatingKey[item.RatingKey] = item
		}
	}
	var watched []*pluginv1.WatchSyncRemoteState
	var watchedWarnings []string
	var nextWatched string
	complete := cursor == "" || forceNonce != ""
	var watchedCursor string
	if !complete {
		decodedCursor, err := decodeCombinedRemoteCursor(cursor)
		if err != nil {
			return nil, "", false, nil, err
		}
		watchedCursor = decodedCursor
		if remoteStateCursorNeedsSnapshot(watchedCursor) {
			complete = true
		}
	}
	if complete {
		var watermark int64
		watched, watchedWarnings, watermark = s.watchedSnapshot(ctx, target, library)
		nextWatched = encodeRemoteStateCursorFor(watermark, forceNonce)
	} else {
		watermark, err := decodeRemoteStateCursor(watchedCursor)
		if err != nil {
			return nil, "", false, nil, errors.New("invalid WATCHED cursor")
		}
		rows, err := s.readPlexHistoryDelta(ctx, target)
		if err != nil {
			return nil, "", false, nil, err
		}
		var newest int64
		watched, watchedWarnings, newest = aggregatePlexHistoryDelta(rows, byRatingKey, watermark, target.machineID)
		if newest < watermark {
			newest = watermark
		}
		nextWatched = encodeRemoteStateCursor(newest)
		complete = false
	}
	progress, progressWarnings, _ := progressRemoteStates(target, library, s.now())
	combined := make(map[string]*pluginv1.WatchSyncRemoteState, len(watched)+len(progress))
	for _, item := range watched {
		combined[item.GetProviderItemKey()] = item
	}
	for _, item := range progress {
		if existing := combined[item.GetProviderItemKey()]; existing != nil {
			existing.Progress = item.GetProgress()
		} else {
			combined[item.GetProviderItemKey()] = item
		}
	}
	result := make([]*pluginv1.WatchSyncRemoteState, 0, len(combined))
	for _, item := range combined {
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].GetProviderItemKey() < result[j].GetProviderItemKey() })
	warnings := append(watchedWarnings, progressWarnings...)
	return result, encodeCombinedRemoteCursor(nextWatched), complete, warnings, nil
}

// remoteStateCursorSchema is bumped when an installed plugin must re-read the
// full Plex state instead of resuming an incremental cursor. A cursor is only
// persisted by Silo after a successful import, so bumping it is crash-safe.
// v3 re-reads the library after series-year and show-GUID hydration were
// added, so episodes skipped by earlier builds get another chance.
const remoteStateCursorSchema = 3

func encodeRemoteStateCursorVersion(version int, value int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("v%d:%d", version, value)))
}

func encodeRemoteStateCursor(value int64) string {
	return encodeRemoteStateCursorVersion(remoteStateCursorSchema, value)
}

func encodeRemoteStateCursorWithNonce(value int64, nonce string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("v%df:%s:%d", remoteStateCursorSchema, nonce, value)))
}

func encodeRemoteStateCursorFor(value int64, nonce string) string {
	if nonce == "" {
		return encodeRemoteStateCursor(value)
	}
	return encodeRemoteStateCursorWithNonce(value, nonce)
}

func decodeRemoteStateCursorVersion(cursor string) (int64, int, string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, 0, "", errors.New("invalid remote-state cursor")
	}
	text := string(decoded)
	var value int64
	var version int
	if strings.HasPrefix(text, fmt.Sprintf("v%df:", remoteStateCursorSchema)) {
		parts := strings.Split(text, ":")
		if len(parts) != 3 || parts[1] == "" {
			return 0, 0, "", errors.New("invalid remote-state cursor")
		}
		if _, err := fmt.Sscanf(parts[2], "%d", &value); err != nil || value <= 0 || encodeRemoteStateCursorWithNonce(value, parts[1]) != cursor {
			return 0, 0, "", errors.New("invalid remote-state cursor")
		}
		return value, remoteStateCursorSchema, parts[1], nil
	}
	if _, err := fmt.Sscanf(text, "v%d:%d", &version, &value); err != nil || value <= 0 || version < 1 || version > remoteStateCursorSchema || encodeRemoteStateCursorVersion(version, value) != cursor {
		return 0, 0, "", errors.New("invalid remote-state cursor")
	}
	return value, version, "", nil
}

func decodeRemoteStateCursor(cursor string) (int64, error) {
	value, _, _, err := decodeRemoteStateCursorVersion(cursor)
	return value, err
}

func remoteStateCursorNeedsSnapshot(cursor string) bool {
	if cursor == "" {
		return true
	}
	_, version, _, err := decodeRemoteStateCursorVersion(cursor)
	return err == nil && version < remoteStateCursorSchema
}

func remoteStateCursorNonce(cursor string) string {
	_, _, nonce, err := decodeRemoteStateCursorVersion(cursor)
	if err != nil {
		return ""
	}
	return nonce
}

func remoteStateCursorNonceForKind(cursor string, kind pluginv1.WatchSyncRemoteStateKind) string {
	if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED {
		if watched, err := decodeCombinedRemoteCursor(cursor); err == nil {
			return remoteStateCursorNonce(watched)
		}
	}
	return remoteStateCursorNonce(cursor)
}

type plexHistoryDeltaRow struct {
	RatingKey string `json:"ratingKey" xml:"ratingKey,attr"`
	ViewedAt  int64  `json:"viewedAt" xml:"viewedAt,attr"`
	AccountID int64  `json:"accountID" xml:"accountID,attr"`
}

func (s *Server) readPlexHistoryDelta(ctx context.Context, target plexAccount) ([]plexHistoryDeltaRow, error) {
	// Plex filters history on the server account ID, which differs from the
	// plex.tv and Plex Home IDs. Probe the profile's other server-side IDs when
	// the primary one has no history at all; otherwise a Home profile imports
	// no incremental watched state.
	accountIDs := target.historyAccountIDs()
	if len(accountIDs) == 0 {
		return s.readPlexHistoryDeltaForAccount(ctx, target, 0, nil)
	}
	for _, accountID := range accountIDs {
		rows, err := s.readPlexHistoryDeltaForAccount(ctx, target, accountID, accountIDs)
		if err != nil {
			// A profile can expose several server-side IDs, and Plex rejects
			// some of them for history on certain versions. Treat an HTTP
			// rejection as a failed probe and try the next ID; a transport
			// failure still aborts the read.
			var status *statusError
			if !errors.As(err, &status) {
				return nil, err
			}
			s.logger.WarnContext(ctx, "Plex history rejected an account ID", "component", "watch_sync_import", "operation", "read_history", "plex_account_id", target.plexAccountID, "history_account_id", accountID, "status", status.status)
			continue
		}
		if len(rows) == 0 {
			continue
		}
		if accountID != target.serverAccountID() {
			s.logger.DebugContext(ctx, "Plex history resolved through an alternate account ID", "component", "watch_sync_import", "operation", "read_history", "plex_account_id", target.plexAccountID, "history_account_id", accountID, "rows", len(rows))
		}
		return rows, nil
	}
	return nil, nil
}

func (s *Server) readPlexHistoryDeltaForAccount(ctx context.Context, target plexAccount, accountID int64, allowedAccountIDs []int64) ([]plexHistoryDeltaRow, error) {
	const historyPageSize = 200
	var rows []plexHistoryDeltaRow
	var expectedTotal *int
	for offset, page := 0, 0; page < maxPages; page++ {
		query := url.Values{"sort": {"viewedAt:asc"}, "X-Plex-Container-Start": {fmt.Sprint(offset)}, "X-Plex-Container-Size": {fmt.Sprint(historyPageSize)}}
		if accountID > 0 {
			query.Set("accountID", fmt.Sprint(accountID))
		}
		var result struct {
			MediaContainer struct {
				Total    *int                  `json:"totalSize" xml:"totalSize,attr"`
				Offset   *int                  `json:"offset" xml:"offset,attr"`
				Metadata []plexHistoryDeltaRow `json:"Metadata" xml:"Metadata"`
			} `json:"MediaContainer" xml:"MediaContainer"`
		}
		if err := s.request(ctx, http.MethodGet, target.url+"/status/sessions/history/all", target.pmsToken, query, nil, &result); err != nil {
			return nil, err
		}
		container := result.MediaContainer
		if container.Total == nil || container.Offset == nil || *container.Offset != offset || len(container.Metadata) > historyPageSize || offset+len(container.Metadata) > *container.Total {
			return nil, errors.New("plex returned an invalid history page")
		}
		if expectedTotal != nil && *expectedTotal != *container.Total {
			return nil, errors.New("plex history changed during pagination")
		}
		expectedTotal = container.Total
		for _, row := range container.Metadata {
			if row.RatingKey == "" || !validPlexTimestamp(row.ViewedAt) || (row.AccountID > 0 && len(allowedAccountIDs) > 0 && !slices.Contains(allowedAccountIDs, row.AccountID)) {
				return nil, errors.New("plex returned an invalid history row")
			}
			rows = append(rows, row)
			if len(rows) > maxItems {
				return nil, errors.New("plex history exceeds the host item limit")
			}
		}
		nextOffset := offset + len(container.Metadata)
		if nextOffset == *container.Total {
			return rows, nil
		}
		if len(container.Metadata) == 0 {
			return nil, errors.New("plex returned an incomplete history page")
		}
		offset = nextOffset
	}
	return nil, errors.New("exceeded the plex history page limit")
}

func watchedSnapshotRemoteStates(target plexAccount, library []plexItem, fallbackWatermark int64) ([]*pluginv1.WatchSyncRemoteState, []string, int64) {
	items, warnings, watermark, _ := watchedSnapshotRemoteStatesAt(target, library, nil, fallbackWatermark, 0)
	return items, warnings, watermark
}

// watchedSnapshotRemoteStatesAt resolves watched timestamps. Silo skips a
// watched row that has no last-watched time, and some Plex Home tokens return
// view counts without lastViewedAt. History supplies the real dates when it
// has them; fallbackWatchedAt is the last resort so the watch still imports.
func watchedSnapshotRemoteStatesAt(target plexAccount, library []plexItem, history map[string]int64, fallbackWatermark, fallbackWatchedAt int64) ([]*pluginv1.WatchSyncRemoteState, []string, int64, int) {
	var result []*pluginv1.WatchSyncRemoteState
	warnings := []string{}
	var watermark int64
	missingTimestamps := 0
	for _, item := range library {
		if item.ViewCount <= 0 || item.Type != "movie" && item.Type != "episode" {
			continue
		}
		lastViewedAt := item.LastViewedAt
		if lastViewedAt > 0 && !validPlexTimestamp(lastViewedAt) {
			warnings = append(warnings, "Imported Plex watched state without its invalid last-viewed timestamp.")
			lastViewedAt = 0
		}
		if lastViewedAt <= 0 {
			lastViewedAt = history[item.RatingKey]
		}
		if lastViewedAt <= 0 || !validPlexTimestamp(lastViewedAt) {
			if fallbackWatchedAt > 0 {
				lastViewedAt = fallbackWatchedAt
				missingTimestamps++
			}
		}
		if lastViewedAt > watermark {
			watermark = lastViewedAt
		}
		state, warning := remoteWatchedState(target, item, int32(min(item.ViewCount, math.MaxInt32)), lastViewedAt)
		if warning != "" {
			warnings = append(warnings, warning)
			continue
		}
		result = append(result, state)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].GetProviderItemKey() < result[j].GetProviderItemKey() })
	if watermark <= 0 {
		watermark = fallbackWatermark
	}
	return result, warnings, watermark, missingTimestamps
}

func (s *Server) watchedSnapshot(ctx context.Context, target plexAccount, library []plexItem) ([]*pluginv1.WatchSyncRemoteState, []string, int64) {
	now := s.now().Unix()
	timestamps := make(map[string]int64)
	candidates := make(map[string]bool)
	for _, item := range library {
		if item.ViewCount > 0 && (item.Type == "movie" || item.Type == "episode") && (item.LastViewedAt <= 0 || !validPlexTimestamp(item.LastViewedAt)) {
			if item.RatingKey != "" {
				candidates[item.RatingKey] = true
			}
		}
	}
	var warnings []string
	if len(candidates) > 0 {
		if rows, err := s.readPlexHistoryDelta(ctx, target); err != nil {
			s.logger.WarnContext(ctx, "Plex watched timestamps could not be read from history", "component", "watch_sync_import", "operation", "watched_snapshot", "plex_account_id", target.plexAccountID, "error", safeDiagnosticCause(err.Error()))
		} else {
			for _, row := range rows {
				if candidates[row.RatingKey] && validPlexTimestamp(row.ViewedAt) && row.ViewedAt > timestamps[row.RatingKey] {
					timestamps[row.RatingKey] = row.ViewedAt
				}
			}
		}
		missing := make([]string, 0, len(candidates))
		for ratingKey := range candidates {
			if timestamps[ratingKey] <= 0 {
				missing = append(missing, ratingKey)
			}
		}
		sort.Strings(missing)
		if len(missing) > maxWatchedTimestampLookups {
			warnings = append(warnings, fmt.Sprintf("Only %d of %d Plex watched items could be checked for a metadata timestamp.", maxWatchedTimestampLookups, len(missing)))
			missing = missing[:maxWatchedTimestampLookups]
		}
		for ratingKey, viewedAt := range s.readPlexWatchedTimestamps(ctx, target, missing) {
			timestamps[ratingKey] = viewedAt
		}
	}
	items, stateWarnings, watermark, missing := watchedSnapshotRemoteStatesAt(target, library, timestamps, now, now)
	warnings = append(warnings, stateWarnings...)
	if missing > 0 {
		warnings = append(warnings, fmt.Sprintf("Imported %d Plex watched item(s) without a timestamp after Plex history and metadata; using the import time.", missing))
		s.logger.WarnContext(ctx, "Plex watched state imported without timestamps", "component", "watch_sync_import", "operation", "watched_snapshot", "plex_account_id", target.plexAccountID, "missing_timestamps", missing)
	}
	s.logger.DebugContext(ctx, "Plex watched timestamp resolution completed", "component", "watch_sync_import", "operation", "watched_snapshot", "plex_account_id", target.plexAccountID, "candidates", len(candidates), "history_or_metadata", len(timestamps), "fallback", missing)
	return items, warnings, watermark
}

const (
	maxWatchedTimestampLookups   = 200
	watchedTimestampLookupWorker = 4
)

// readPlexWatchedTimestamps hydrates missing lastViewedAt values from the
// item metadata endpoint. The section listing can omit the per-user date for
// Home tokens while the metadata response still has it.
func (s *Server) readPlexWatchedTimestamps(ctx context.Context, target plexAccount, ratingKeys []string) map[string]int64 {
	if len(ratingKeys) == 0 {
		return nil
	}
	result := make(map[string]int64)
	var mu sync.Mutex
	jobs := make(chan string)
	var workers sync.WaitGroup
	workerCount := min(watchedTimestampLookupWorker, len(ratingKeys))
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for ratingKey := range jobs {
				if ctx.Err() != nil {
					return
				}
				item, err := s.readPlexMetadataItemForAccount(ctx, target, ratingKey)
				if err != nil || item.LastViewedAt <= 0 || !validPlexTimestamp(item.LastViewedAt) {
					continue
				}
				mu.Lock()
				result[ratingKey] = item.LastViewedAt
				mu.Unlock()
			}
		}()
	}
	for _, ratingKey := range ratingKeys {
		select {
		case jobs <- ratingKey:
		case <-ctx.Done():
			close(jobs)
			workers.Wait()
			return result
		}
	}
	close(jobs)
	workers.Wait()
	return result
}

func progressRemoteStates(target plexAccount, library []plexItem, observedAt time.Time) ([]*pluginv1.WatchSyncRemoteState, []string, string) {
	var result []*pluginv1.WatchSyncRemoteState
	warnings := []string{}
	var watermark int64
	for _, item := range library {
		if item.ViewOffset <= 0 || item.Duration <= 0 || item.ViewOffset >= item.Duration || item.LastViewedAt <= 0 || item.Type != "movie" && item.Type != "episode" {
			continue
		}
		pausedAt, validTimestamp := plexTimestamp(item.LastViewedAt)
		if !validTimestamp {
			warnings = append(warnings, "Skipped Plex progress with an invalid last-viewed timestamp.")
			continue
		}
		media, warning := watchSyncMediaFromPlexItem(item)
		if warning != "" {
			warnings = append(warnings, warning)
			continue
		}
		percent := float64(item.ViewOffset) / float64(item.Duration) * 100
		if math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || percent >= 100 {
			continue
		}
		result = append(result, &pluginv1.WatchSyncRemoteState{
			ProviderItemKey: target.machineID + ":" + item.RatingKey,
			Media:           media,
			// Plex exposes no resume-update timestamp. lastViewedAt is an
			// imperfect proxy, but it is stable and lets Silo's newer-state
			// conflict guard protect a more recent local position.
			Progress: &pluginv1.WatchSyncRemoteProgressState{ProgressPercent: percent, PausedAt: pausedAt},
		})
		if item.LastViewedAt > watermark {
			watermark = item.LastViewedAt
		}
	}
	if watermark <= 0 {
		watermark = observedAt.Unix()
	}
	sort.Slice(result, func(i, j int) bool { return result[i].GetProviderItemKey() < result[j].GetProviderItemKey() })
	return result, warnings, encodeRemoteStateCursor(watermark)
}

func remoteWatchedState(target plexAccount, item plexItem, playCount int32, lastViewedAt int64) (*pluginv1.WatchSyncRemoteState, string) {
	var lastWatchedAt *timestamppb.Timestamp
	if lastViewedAt > 0 {
		var validTimestamp bool
		lastWatchedAt, validTimestamp = plexTimestamp(lastViewedAt)
		if !validTimestamp {
			return nil, "Skipped Plex media with an invalid last-viewed timestamp."
		}
	}
	if playCount < 1 {
		return nil, "Skipped Plex media with an invalid play count."
	}
	media, warning := watchSyncMediaFromPlexItem(item)
	if warning != "" {
		return nil, warning
	}
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: target.machineID + ":" + item.RatingKey,
		Media:           media,
		Watched:         &pluginv1.WatchSyncRemoteWatchedState{PlayCount: playCount, LastWatchedAt: lastWatchedAt},
	}, ""
}

func plexTimestamp(seconds int64) (*timestamppb.Timestamp, bool) {
	if seconds <= 0 {
		return nil, false
	}
	timestamp := timestamppb.New(time.Unix(seconds, 0).UTC())
	if timestamp.CheckValid() != nil {
		return nil, false
	}
	return timestamp, true
}

func validPlexTimestamp(seconds int64) bool {
	_, valid := plexTimestamp(seconds)
	return valid
}

func watchSyncMediaFromPlexItem(item plexItem) (*pluginv1.WatchSyncMedia, string) {
	var mediaType pluginv1.WatchSyncMediaType
	switch item.Type {
	case "movie":
		mediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE
	case "episode":
		mediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE
	default:
		return nil, "Skipped unsupported Plex media type."
	}
	ids, conflict := strictPlexExternalIDs(item.GUID, item.GUIDs)
	if conflict {
		return nil, "Skipped Plex media with contradictory external IDs."
	}
	media := &pluginv1.WatchSyncMedia{MediaType: mediaType, Title: item.Title, ExternalIds: ids.asMap()}
	if mediaType == pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE {
		media.Year = int32(max(item.Year, 0))
		if ids.empty() {
			return nil, "Skipped Plex media without a supported external ID."
		}
		return media, ""
	}
	seriesIDs, seriesConflict := strictPlexExternalIDs(item.GrandparentGUID, item.GrandparentGUIDs)
	if seriesConflict || seriesIDs.empty() || item.ParentIndex < 0 || item.Index <= 0 {
		return nil, "Skipped Plex episode without an unambiguous series identity and episode number."
	}
	media.SeriesExternalIds = seriesIDs.asMap()
	media.SeriesTitle = item.GrandparentTitle
	media.SeriesYear = int32(max(item.GrandparentYear, 0))
	media.SeasonNumber = int32(max(item.ParentIndex, 0))
	media.EpisodeNumber = int32(item.Index)
	return media, ""
}

func strictPlexExternalIDs(primary string, entries []plexGUID) (extIDs, bool) {
	var result extIDs
	conflict := false
	apply := func(raw string) {
		ids, _ := parseGUIDs(raw, nil)
		for namespace, value := range ids.asMap() {
			existing := result.asMap()[namespace]
			if existing != "" && existing != value {
				conflict = true
			}
			switch namespace {
			case "imdb":
				result.IMDb = value
			case "tmdb":
				result.TMDB = value
			case "tvdb":
				result.TVDB = value
			}
		}
	}
	for _, entry := range entries {
		apply(entry.ID)
	}
	apply(primary)
	return result, conflict
}

func aggregatePlexHistoryDelta(rows []plexHistoryDeltaRow, library map[string]plexItem, cursor int64, machineID string) ([]*pluginv1.WatchSyncRemoteState, []string, int64) {
	type aggregate struct {
		latest int64
	}
	aggregates := make(map[string]aggregate)
	unavailable := make(map[string]struct{})
	warnings := []string{}
	newest := cursor
	for _, row := range rows {
		if row.ViewedAt < cursor {
			continue
		}
		if row.RatingKey == "" || !validPlexTimestamp(row.ViewedAt) {
			continue
		}
		if row.ViewedAt > newest {
			newest = row.ViewedAt
		}
		item, ok := library[row.RatingKey]
		if !ok || item.Type != "movie" && item.Type != "episode" {
			if _, warned := unavailable[row.RatingKey]; !warned {
				warnings = append(warnings, "Skipped Plex history that could not be matched to an accessible movie or episode.")
				unavailable[row.RatingKey] = struct{}{}
			}
			continue
		}
		current := aggregates[row.RatingKey]
		if row.ViewedAt > current.latest {
			current.latest = row.ViewedAt
		}
		aggregates[row.RatingKey] = current
	}
	keys := make([]string, 0, len(aggregates))
	for key := range aggregates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]*pluginv1.WatchSyncRemoteState, 0, len(keys))
	for _, ratingKey := range keys {
		entry := aggregates[ratingKey]
		item := library[ratingKey]
		playCount := int32(min(max(item.ViewCount, 1), math.MaxInt32))
		lastViewedAt := entry.latest
		if validPlexTimestamp(item.LastViewedAt) && item.LastViewedAt > lastViewedAt {
			lastViewedAt = item.LastViewedAt
		}
		state, warning := remoteWatchedState(plexAccount{machineID: machineID}, item, playCount, lastViewedAt)
		if warning != "" {
			warnings = append(warnings, warning)
			continue
		}
		result = append(result, state)
	}
	return result, warnings, newest
}

// watchedLibraryDelta catches watched-state changes that Plex records in the
// library without creating a /status/sessions/history/all row, such as a
// manual "mark as watched" from Plex Web.
func watchedLibraryDelta(target plexAccount, library []plexItem, cursor int64) ([]*pluginv1.WatchSyncRemoteState, []string, int64) {
	var result []*pluginv1.WatchSyncRemoteState
	var warnings []string
	newest := cursor
	for _, item := range library {
		if item.ViewCount <= 0 || item.Type != "movie" && item.Type != "episode" {
			continue
		}
		lastViewedAt := item.LastViewedAt
		if lastViewedAt <= 0 || lastViewedAt < cursor {
			continue
		}
		if !validPlexTimestamp(lastViewedAt) {
			warnings = append(warnings, "Imported Plex watched state without its invalid last-viewed timestamp.")
			continue
		}
		if lastViewedAt > newest {
			newest = lastViewedAt
		}
		state, warning := remoteWatchedState(target, item, int32(min(item.ViewCount, math.MaxInt32)), lastViewedAt)
		if warning != "" {
			warnings = append(warnings, warning)
			continue
		}
		result = append(result, state)
	}
	return result, warnings, newest
}

// ApplyEvents exports Silo watched/unwatched marks to Plex. The per-mapping key
// identifies the Plex account; no Silo profile identifier is needed in the
// event itself.
