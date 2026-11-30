package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

var errNewerPlexPlay = errors.New("a newer Plex play already exists")

const (
	watchSyncScrobbleVerifyAttempts = 3
	watchSyncScrobbleVerifyDelay    = 500 * time.Millisecond
	watchSyncScrobbleResendGrace    = time.Second
	watchSyncUndatedFallbackWindow  = 5 * time.Minute
)

type datedWriteUnconfirmedError struct {
	cause        error
	viewCount    int
	lastViewedAt int64
	want         time.Time
}

func (e datedWriteUnconfirmedError) Error() string {
	if e.cause != nil {
		return "plex metadata could not be read after the scrobble: " + safeDiagnosticCause(e.cause.Error())
	}
	if e.viewCount == 0 {
		return "plex still reports the item as unwatched after the scrobble"
	}
	observed := "an unknown date"
	if e.lastViewedAt > 0 {
		observed = time.Unix(e.lastViewedAt, 0).UTC().Format(time.RFC3339)
	}
	return "plex reports watched at " + observed + " instead of the requested " + e.want.UTC().Format(time.RFC3339)
}

type watchSyncDiscoverError struct {
	cause error
}

func (e watchSyncDiscoverError) Error() string {
	return "Plex.tv Watch History could not be confirmed: " + e.cause.Error()
}
func (e watchSyncDiscoverError) Unwrap() error { return e.cause }

// watchSyncBaselineGrace keeps a small new-play window around key creation so
// clock skew between Silo and the plugin cannot silently drop a legitimate
// watch made while the user is connecting the provider.
const watchSyncBaselineGrace = 10 * time.Minute

const watchSyncBaselineSkipNote = "Skipped: the play predates this watch-sync key baseline."

func (s *Server) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	events := req.GetEvents()
	if len(events) == 0 {
		return &pluginv1.WatchSyncApplyEventsResponse{}, nil
	}
	state, key, mapping, err := s.lookupWatchSyncKey(ctx, req.GetContext().GetCredentials().GetAccessToken())
	if err != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: invalidCredential("Unknown or revoked Plex watch-sync key.")}, nil
	}
	switch {
	case state.MappingReview:
		return &pluginv1.WatchSyncApplyEventsResponse{Results: rejectWatchSyncEvents(events, "Review the Plex profile mappings before exporting watch state.")}, nil
	case state.OwnerToken == "":
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: invalidCredential("Plex is not connected.")}, nil
	case !adminExportEnabled(state):
		return &pluginv1.WatchSyncApplyEventsResponse{Results: rejectWatchSyncEvents(events, "Silo → Plex export is disabled in Plex Watch Sync.")}, nil
	case state.DryRun:
		return &pluginv1.WatchSyncApplyEventsResponse{Results: rejectWatchSyncEvents(events, "Plex Watch Sync preview mode is enabled; no Plex write was attempted.")}, nil
	}
	// A first export can contain a large completed history. Resolve those
	// events locally so a backfill does not read the Plex library once per
	// batch (and risk a rate limit) only to skip every event.
	results := make([]*pluginv1.WatchSyncApplyResult, len(events))
	activities := make([]activityEntry, 0, len(events))
	pending := make([]int, 0, len(events))
	for index, event := range events {
		if watchSyncBaselineSkip(key, event) {
			result := &pluginv1.WatchSyncApplyResult{
				EventId: event.GetEventId(),
				Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE,
			}
			results[index] = result
			activities = append(activities, s.watchSyncActivity(key, event, result, nil, watchSyncBaselineSkipNote))
			continue
		}
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		s.recordWatchSyncActivities(ctx, activities)
		return &pluginv1.WatchSyncApplyEventsResponse{Results: results}, nil
	}
	target, fault := s.watchSyncPlexAccount(ctx, state, key, mapping)
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	target.useFirstMatch = state.UseFirstPlexMatch
	library, err := s.readPlexLibrary(ctx, target)
	if err != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: faultFor(err)}, nil
	}
	written := make(map[string]int64)
	for _, index := range pending {
		event := events[index]
		result, item, note := s.applyWatchSyncEvent(ctx, target, library, key, event, written)
		if result.GetFault().GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL ||
			result.GetFault().GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED {
			s.recordWatchSyncActivities(ctx, activities)
			return &pluginv1.WatchSyncApplyEventsResponse{Fault: result.GetFault()}, nil
		}
		results[index] = result
		activities = append(activities, s.watchSyncActivity(key, event, result, item, note))
	}
	s.recordWatchSyncActivities(ctx, activities)
	return &pluginv1.WatchSyncApplyEventsResponse{Results: results}, nil
}

func watchSyncBaselineSkip(key watchSyncKey, event *pluginv1.WatchSyncEvent) bool {
	if key.CreatedAt.IsZero() || event.GetMedia() == nil || strings.TrimSpace(event.GetEventId()) == "" {
		return false
	}
	switch event.GetMedia().GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
	default:
		return false
	}
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED:
	default:
		return false
	}
	occurredAt := event.GetOccurredAt()
	if occurredAt == nil || occurredAt.CheckValid() != nil || occurredAt.AsTime().Unix() <= 0 {
		return false
	}
	return occurredAt.AsTime().Before(key.CreatedAt.Add(-watchSyncBaselineGrace))
}

func (s *Server) applyWatchSyncEvent(ctx context.Context, target plexAccount, library []plexItem, key watchSyncKey, event *pluginv1.WatchSyncEvent, written map[string]int64) (*pluginv1.WatchSyncApplyResult, *plexItem, string) {
	factory := func(status pluginv1.WatchSyncApplyStatus, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
		return &pluginv1.WatchSyncApplyResult{EventId: event.GetEventId(), Status: status, Fault: fault}
	}
	if strings.TrimSpace(event.GetEventId()) == "" {
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watch-sync event has no event ID")), nil, ""
	}
	if event.GetMedia() == nil {
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watch-sync event has no media")), nil, ""
	}
	switch event.GetMedia().GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
	default:
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, permanentFault("Plex watch sync supports movies and episodes only.")), nil, ""
	}
	if event.GetOccurredAt() == nil || event.GetOccurredAt().CheckValid() != nil {
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watch-sync event has no valid timestamp")), nil, ""
	}
	if event.GetOccurredAt().AsTime().Unix() <= 0 {
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watch-sync event timestamp is not usable")), nil, ""
	}
	// A first export lists the profile's full Silo history. Replaying plays that
	// predate the connection would resurrect stale watch state in Plex (for
	// example an old in-progress position over an already completed episode).
	// The key creation time is the stable baseline for "new since connecting".
	if watchSyncBaselineSkip(key, event) {
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil), nil, watchSyncBaselineSkipNote
	}
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
		item, _, err := s.matchOneInLibrary(ctx, target, library, event.GetMedia())
		if err != nil {
			return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err)), nil, ""
		}
		if item == nil {
			return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("Plex media could not be matched uniquely by external ID")), nil, ""
		}
		want := event.GetOccurredAt().AsTime().Unix()
		if last, ok := written[item.RatingKey]; ok && last > want {
			return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil), item, ""
		}
		result := s.applyWatchSyncWatchedItem(ctx, target, item, event, factory)
		if result.GetStatus() == pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
			written[item.RatingKey] = want
		}
		return result, item, ""
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED:
		item, _, err := s.matchOneInLibrary(ctx, target, library, event.GetMedia())
		if err != nil {
			return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err)), nil, ""
		}
		if item == nil {
			return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("Plex media could not be matched uniquely by external ID")), nil, ""
		}
		return s.applyUnwatchedItem(ctx, target, item, event, factory), item, ""
	default:
		return factory(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, permanentFault("Unsupported watch-sync operation for Plex.")), nil, ""
	}
}

// applyWatchSyncWatchedItem uses a one-shot Plex metadata confirmation instead
// of the 18-second live-history verification. The host retries RETRY results,
// and the durable history receipt prevents a repeated play on those retries.
func (s *Server) applyWatchSyncWatchedItem(ctx context.Context, a plexAccount, item *plexItem, ev *pluginv1.WatchSyncEvent, res resultFactory) *pluginv1.WatchSyncApplyResult {
	return s.applyWatchedItemWithSubmit(ctx, a, item, ev, res, true, nil, true, func(ctx context.Context, a plexAccount, item *plexItem, want time.Time, _ bool, _ func(playbackStageDiagnostic)) error {
		return s.submitWatchSyncScrobble(ctx, a, item, want)
	})
}

func (s *Server) submitWatchSyncScrobble(ctx context.Context, a plexAccount, item *plexItem, want time.Time) error {
	query := datedScrobbleQuery(item, want)
	receipt := datedHistoryReceiptKey(a, item, want)
	undatedFallback := false
	status, err := s.readDatedHistoryReceipt(ctx, a, item, want)
	if err != nil {
		return err
	}
	attempted := status == "" || status == receiptPrepared
	if !attempted {
		// A previous 2xx may have been accepted without changing Plex. Give
		// Plex a short grace period, then retry only when the item is still
		// provably unwatched; a watched item must not be submitted twice.
		latest, readErr := s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey)
		if readErr == nil && latest.ViewCount == 0 && latest.ViewOffset == 0 {
			if err := s.sleep(ctx, watchSyncScrobbleResendGrace); err != nil {
				return err
			}
			latest, readErr = s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey)
			if readErr == nil && latest.ViewCount == 0 && latest.ViewOffset == 0 {
				if err := s.saveHistoryReceipt(ctx, receipt, "", false); err != nil {
					return err
				}
				_ = s.saveHistoryReceipt(ctx, legacyDatedHistoryReceiptKey(a, item, want), "", false)
				if abs64(s.now().Unix()-want.Unix()) <= int64(watchSyncUndatedFallbackWindow/time.Second) {
					query = undatedScrobbleQuery(item)
					undatedFallback = true
				}
				attempted = true
			}
		}
	}
	if attempted {
		if err := s.beginPlexWrite(ctx, receipt); err != nil {
			return err
		}
		// Best-effort guard against a concurrent newer play. A read failure
		// must not block the watched write: the library was already read with
		// this account's token at the start of the batch.
		if latest, readErr := s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey); readErr == nil &&
			latest.ViewCount > 0 && latest.LastViewedAt > want.Unix()+1 {
			return errNewerPlexPlay
		}
		if err := s.request(ctx, http.MethodPut, a.url+"/:/scrobble", a.pmsToken, query, nil, nil); err != nil {
			return err
		}
		_ = s.saveHistoryReceipt(ctx, receipt, receiptAccepted, false)
	}

	var observed plexItem
	var readErr error
	for attempt := 0; attempt < watchSyncScrobbleVerifyAttempts; attempt++ {
		observed, readErr = s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey)
		// A newer timestamp proves that Plex marked the item watched, not that
		// it preserved this event's historical date. Shared accounts cannot use
		// the plex.tv Discover date correction, so they must confirm the date.
		if readErr == nil && observed.ViewCount > 0 && observed.LastViewedAt >= want.Unix()-1 {
			if a.sharedUserID > 0 {
				if abs64(observed.LastViewedAt-want.Unix()) > 1 {
					return datedWriteUnconfirmedError{viewCount: observed.ViewCount, lastViewedAt: observed.LastViewedAt, want: want}
				}
				return nil
			}
			// Plex's PMS scrobble no longer creates a plex.tv Watch History
			// entry. Owner and Plex Home connections carry that user's plex.tv
			// token, so Discover can create the dated history entry.
			if historyErr := s.writeDiscover(ctx, a, *item, want); historyErr != nil {
				s.logger.WarnContext(ctx, "Plex.tv watch history entry was not created",
					"component", "watch_sync", "plex_account_id", a.plexAccountID,
					"plex_rating_key", item.RatingKey, "error", safeDiagnosticCause(historyErr.Error()))
				return watchSyncDiscoverError{cause: historyErr}
			}
			return nil
		}
		if attempt+1 < watchSyncScrobbleVerifyAttempts {
			if err := s.sleep(ctx, watchSyncScrobbleVerifyDelay); err != nil {
				return err
			}
		}
	}
	if undatedFallback && readErr == nil && observed.ViewCount == 0 {
		return datedWriteUnconfirmedError{cause: errors.New("plex ignored both the dated and undated scrobble"), viewCount: observed.ViewCount, want: want}
	}
	return datedWriteUnconfirmedError{cause: readErr, viewCount: observed.ViewCount, lastViewedAt: observed.LastViewedAt, want: want}
}

// applyUnwatchedItem clears Plex watch state and resume position. Plex's
// unscrobble endpoint is the only operation that does both.
func (s *Server) applyUnwatchedItem(ctx context.Context, a plexAccount, item *plexItem, ev *pluginv1.WatchSyncEvent, res resultFactory) *pluginv1.WatchSyncApplyResult {
	current, err := s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey)
	if err != nil {
		var status *statusError
		if errors.As(err, &status) {
			switch status.status {
			case http.StatusNotFound:
				return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("Plex item no longer exists"))
			case http.StatusForbidden:
				return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, permanentFault("Plex refused access to this item for the mapped account."))
			}
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err))
	}
	if current.ViewCount == 0 && current.ViewOffset == 0 {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	if want := ev.GetOccurredAt().AsTime().UTC(); current.LastViewedAt > want.Unix()+1 {
		// Plex has a play newer than the Silo unwatch. Do not erase it.
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
	}
	if wait := s.limiter(a.uuid).take(s.now()); wait > 0 {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, rateFault(wait))
	}
	if err := s.submitAndVerifyUnscrobble(ctx, a, &current); err != nil {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, temporary("Plex accepted the unwatch but it could not be confirmed; retry is pending"))
	}
	return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
}

func (s *Server) submitAndVerifyUnscrobble(ctx context.Context, a plexAccount, item *plexItem) error {
	query := url.Values{
		"identifier": {"com.plexapp.plugins.library"},
		"key":        {item.RatingKey},
	}
	if err := s.request(ctx, http.MethodPut, a.url+"/:/unscrobble", a.pmsToken, query, nil, nil); err != nil {
		return err
	}
	observed, err := s.readPlexMetadataItemForAccount(ctx, a, item.RatingKey)
	if err == nil && observed.ViewCount == 0 && observed.ViewOffset == 0 {
		return nil
	}
	return errors.New("plex did not confirm the unwatch")
}

func rejectWatchSyncEvents(events []*pluginv1.WatchSyncEvent, message string) []*pluginv1.WatchSyncApplyResult {
	results := make([]*pluginv1.WatchSyncApplyResult, 0, len(events))
	for _, event := range events {
		results = append(results, &pluginv1.WatchSyncApplyResult{
			EventId: event.GetEventId(),
			Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED,
			Fault:   permanentFault(message),
		})
	}
	return results
}

func (s *Server) watchSyncActivity(key watchSyncKey, event *pluginv1.WatchSyncEvent, result *pluginv1.WatchSyncApplyResult, item *plexItem, note string) activityEntry {
	media := event.GetMedia()
	code := activityCodeSkipped
	outcome := ""
	switch result.GetStatus() {
	case pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED:
		if event.GetOperation() == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED {
			code = activityCodeUnwatchedWritten
			outcome = "Marked as unwatched in Plex."
		} else {
			code = activityCodeWatchedWritten
			outcome = "Marked as watched in Plex."
		}
	case pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE:
		outcome = "Plex already matched the requested watch state."
	case pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED:
		code = activityCodeWriteRefused
		outcome = "Plex refused the watch-state change."
	case pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY:
		code = activityCodeFailed
		outcome = "Plex watch-state change is retry pending."
	}
	if fault := result.GetFault(); fault != nil && fault.GetSafeMessage() != "" {
		outcome += ": " + fault.GetSafeMessage()
	}
	if note != "" {
		outcome = note
	}
	ratingKey := ""
	if item != nil {
		ratingKey = item.RatingKey
	}
	entry := activityEntry{
		At: s.now().UTC(), Direction: "Silo → Plex", EventType: "Watch sync",
		UserID: key.UserID, ProfileID: key.ProfileID, PlexAccountID: key.PlexAccountID,
		Media: media.GetTitle(), MediaType: watchSyncMediaType(media.GetMediaType()),
		PlexRatingKey: ratingKey,
		SeriesTitle:   media.GetSeriesTitle(), Code: code, Outcome: outcome,
		DeduplicationKey: "watch-sync|" + watchSyncKeyHash(key.PlexAccountID+"\x00"+key.UserID+"\x00"+key.ProfileID) + "|" + event.GetEventId(),
	}
	if media.GetSeasonNumber() > 0 && media.GetEpisodeNumber() > 0 {
		season, episode := int(media.GetSeasonNumber()), int(media.GetEpisodeNumber())
		entry.SeasonNumber, entry.EpisodeNumber = &season, &episode
	}
	if event.GetOccurredAt() != nil && event.GetOccurredAt().CheckValid() == nil {
		viewedAt := event.GetOccurredAt().AsTime().Unix()
		entry.RequestedViewedAt = &viewedAt
	}
	return entry
}

func watchSyncMediaType(mediaType pluginv1.WatchSyncMediaType) string {
	switch mediaType {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
		return "movie"
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
		return "episode"
	default:
		return ""
	}
}

func (s *Server) recordWatchSyncActivities(ctx context.Context, activities []activityEntry) {
	if len(activities) == 0 {
		return
	}
	for _, activity := range activities {
		s.logSyncDecision(ctx, activity)
	}
	_ = s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		for _, activity := range activities {
			appendAdminActivity(state, activity)
		}
		return nil
	})
}
