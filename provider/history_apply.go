package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

type resultFactory func(pluginv1.WatchSyncApplyStatus, *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult

func (s *Server) applyWatched(ctx context.Context, a plexAccount, ev *pluginv1.WatchSyncEvent, res resultFactory, durable bool, observe func(playbackStageDiagnostic)) *pluginv1.WatchSyncApplyResult {
	if ev.GetOccurredAt() == nil || ev.GetOccurredAt().CheckValid() != nil {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watched event has no valid timestamp"))
	}
	item, e := s.matchOne(ctx, a, ev.GetMedia())
	if e != nil {
		fault := faultFor(e)
		if observe != nil {
			observe(playbackStageDiagnostic{Stage: "Plex media match", Endpoint: "Plex library lookup", EndpointAttempted: true, Code: activityCodeFailed, Result: "Retry pending", Cause: fault.GetSafeMessage()})
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, fault)
	}
	if item == nil {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("Plex media could not be matched uniquely by external ID"))
	}
	return s.applyWatchedItem(ctx, a, item, ev, res, durable, observe)
}

// applyWatchedItem applies a watched event to an item already matched against
// a Plex library. Batch callers match every event against one library read.
func (s *Server) applyWatchedItem(ctx context.Context, a plexAccount, item *plexItem, ev *pluginv1.WatchSyncEvent, res resultFactory, durable bool, observe func(playbackStageDiagnostic)) *pluginv1.WatchSyncApplyResult {
	return s.applyWatchedItemWithSubmit(ctx, a, item, ev, res, durable, observe, durable && a.sharedUserID == 0, s.submitAndVerifyDatedScrobble)
}

type datedScrobbleSubmitter func(context.Context, plexAccount, *plexItem, time.Time, bool, func(playbackStageDiagnostic)) error

func (s *Server) applyWatchedItemWithSubmit(ctx context.Context, a plexAccount, item *plexItem, ev *pluginv1.WatchSyncEvent, res resultFactory, durable bool, observe func(playbackStageDiagnostic), ensureDiscover bool, submit datedScrobbleSubmitter) *pluginv1.WatchSyncApplyResult {
	if ev.GetOccurredAt() == nil || ev.GetOccurredAt().CheckValid() != nil {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, invalidRequest("watched event has no valid timestamp"))
	}
	want := ev.GetOccurredAt().AsTime().UTC().Truncate(time.Second)
	if observe != nil {
		viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
		observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Not attempted", Cause: "Plex metadata read before deciding whether a history write is needed.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
	}
	if item.ViewCount > 0 && item.LastViewedAt >= want.Unix()-1 {
		if a.sharedUserID > 0 {
			needsDatedVerification := false
			if durable && item.LastViewedAt > want.Unix()+1 {
				status, err := s.readDatedHistoryReceipt(ctx, a, item, want)
				if err != nil {
					return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err))
				}
				needsDatedVerification = status == receiptAccepted || status == receiptSending
			}
			if !needsDatedVerification {
				if observe != nil {
					viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
					observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Already watched", Cause: "Plex already reports a watch at or after this Silo stop.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
				}
				return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
			}
		} else {
			if item.LastViewedAt <= want.Unix()+1 {
				if result, handled := s.retryWatchSyncDiscover(ctx, a, item, want, ensureDiscover, res); handled {
					return result
				}
				if observe != nil {
					viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
					observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Confirmed", Cause: "Plex metadata already shows a watch at this timestamp; no write was needed.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
				}
				return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
			}
			if result, handled := s.retryWatchSyncDiscover(ctx, a, item, want, ensureDiscover, res); handled {
				return result
			}
			if observe != nil {
				viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
				observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Not attempted", Cause: "Plex already has a newer play for this item; the older event was left out.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
			}
			return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
		}
	}
	if a.dryRun {
		if observe != nil {
			observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeFailed, Result: "Retry pending", Cause: "Dry run is enabled; the history endpoint was not called."})
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, temporary("dry run is enabled; Plex write was not attempted"))
	}
	if wait := s.limiter(a.uuid).take(s.now()); wait > 0 {
		if observe != nil {
			observe(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeFailed, Result: "Retry pending", Cause: "Plex account rate limit; history endpoint was not called."})
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, rateFault(wait))
	}
	if err := submit(ctx, a, item, want, durable, observe); err != nil {
		if errors.Is(err, errNewerPlexPlay) {
			return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE, nil)
		}
		var discoverError watchSyncDiscoverError
		if errors.As(err, &discoverError) {
			fault := faultFor(err)
			if fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST || fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT {
				return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, fault)
			}
			return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, fault)
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, temporary("Plex accepted the request but the dated play could not be confirmed; retry is pending: "+safeDiagnosticCause(err.Error())))
	}
	return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil)
}

func (s *Server) retryWatchSyncDiscover(ctx context.Context, account plexAccount, item *plexItem, want time.Time, enabled bool, res resultFactory) (*pluginv1.WatchSyncApplyResult, bool) {
	if !enabled || account.sharedUserID > 0 {
		return nil, false
	}
	status, err := s.readDatedHistoryReceipt(ctx, account, item, want)
	if err != nil {
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, faultFor(err)), true
	}
	shouldComplete := status == receiptAccepted || status == receiptSending
	if !shouldComplete {
		return nil, false
	}
	if err := s.writeDiscover(ctx, account, *item, want); err != nil {
		s.logger.WarnContext(ctx, "Plex.tv watch history retry failed", "component", "watch_sync", "operation", "discover_retry", "plex_account_id", account.plexAccountID, "plex_rating_key", item.RatingKey, "error", safeDiagnosticCause(err.Error()))
		fault := faultFor(err)
		if fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST || fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT {
			return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, fault), true
		}
		return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, fault), true
	}
	return res(pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED, nil), true
}

func invalidRequest(m string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, SafeMessage: m}
}
func invalidCredential(m string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL, SafeMessage: m}
}
func temporary(m string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY, SafeMessage: m}
}
func rateFault(d time.Duration) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED, SafeMessage: "Plex rate limit reached", RetryAfter: durationpb.New(d)}
}
func faultFor(e error) *pluginv1.WatchSyncFault {
	if errors.Is(e, errDiscoverManualReview) {
		return permanentFault("Plex.tv Watch History could not be dated; the activity needs manual review in Plex")
	}
	if errors.Is(e, errSharedAccountUnavailable) {
		return invalidCredential("Plex no longer provides access to the selected shared account")
	}
	if errors.Is(e, errSharedAccountAmbiguous) {
		return invalidCredential("Plex returned an ambiguous identity for the selected shared account")
	}
	var limited rateFaultError
	if errors.As(e, &limited) {
		return rateFault(limited.retry)
	}
	var st *statusError
	if errors.As(e, &st) {
		if st.status == 401 || st.status == 403 {
			return invalidCredential("Plex rejected the account or server token")
		}
		if st.status == 429 {
			return rateFault(st.retryAfter)
		}
		if st.status >= 500 || st.status == 408 {
			return temporary("Plex is temporarily unavailable")
		}
		return invalidRequest(fmt.Sprintf("Plex rejected the request with HTTP %d", st.status))
	}
	return temporary("Plex request or response was unavailable")
}
