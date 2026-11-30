package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type historyNode struct {
	ID           string `json:"id"`
	Date         string `json:"date"`
	MetadataItem struct {
		ID string `json:"id"`
	} `json:"metadataItem"`
}
type historyResult struct {
	Data struct {
		User struct {
			WatchHistory struct {
				Nodes    []historyNode `json:"nodes"`
				PageInfo struct {
					HasNext   bool   `json:"hasNextPage"`
					EndCursor string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"watchHistory"`
		} `json:"user"`
	} `json:"data"`
	Errors []json.RawMessage `json:"errors"`
}
type activityResult struct {
	Data struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateActivity"`
	} `json:"data"`
	Errors []json.RawMessage `json:"errors"`
}

func datedHistoryReceiptKey(a plexAccount, item *plexItem, at time.Time) string {
	if a.machineID == "" {
		return legacyDatedHistoryReceiptKey(a, item, at)
	}
	return strings.Join([]string{"dated-v2", a.machineID, a.uuid, item.RatingKey, strconv.FormatInt(at.Unix(), 10)}, "\x00")
}

func legacyDatedHistoryReceiptKey(a plexAccount, item *plexItem, at time.Time) string {
	return strings.Join([]string{"live", a.machineID, a.url, a.uuid, item.RatingKey, strconv.FormatInt(at.Unix(), 10)}, "\x00")
}

func (s *Server) readDatedHistoryReceipt(ctx context.Context, a plexAccount, item *plexItem, at time.Time) (historyReceiptStatus, error) {
	key := datedHistoryReceiptKey(a, item, at)
	status, err := s.readHistoryReceipt(ctx, key)
	legacy := legacyDatedHistoryReceiptKey(a, item, at)
	if err == nil && status == "" && legacy != key {
		return s.readHistoryReceipt(ctx, legacy)
	}
	return status, err
}

func datedScrobbleQuery(item *plexItem, endedAt time.Time) url.Values {
	return url.Values{"key": {item.RatingKey}, "identifier": {"com.plexapp.plugins.library"}, "viewedAt": {strconv.FormatInt(endedAt.Unix(), 10)}}
}

func undatedScrobbleQuery(item *plexItem) url.Values {
	return url.Values{"key": {item.RatingKey}, "identifier": {"com.plexapp.plugins.library"}}
}

func (s *Server) submitAndVerifyDatedScrobble(ctx context.Context, a plexAccount, item *plexItem, want time.Time, durable bool, observe func(playbackStageDiagnostic)) error {
	q := datedScrobbleQuery(item, want)
	var attemptedAt *time.Time
	if observe != nil {
		at := s.now().UTC()
		attemptedAt = &at
	}
	report := func(diagnostic playbackStageDiagnostic) {
		if observe != nil {
			if diagnostic.EndpointAttempted {
				diagnostic.AttemptedAt = attemptedAt
			}
			observe(diagnostic)
		}
	}
	if observe != nil {
		viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
		report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Not attempted", Cause: "Preparing the dated Plex history request; metadata values are from the pre-write lookup.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
	}
	// Live deliveries can be retried after the host deadline. A reserved
	// operation can be checked again without repeating the remote mutation.
	receipt := datedHistoryReceiptKey(a, item, want)
	attempted := true
	if durable {
		status, err := s.readDatedHistoryReceipt(ctx, a, item, want)
		if err == nil {
			if status == "" || status == receiptPrepared {
				err = s.beginPlexWrite(ctx, receipt)
			} else {
				err = errHistoryReserved
			}
		}
		if err != nil && !errors.Is(err, errHistoryReserved) {
			return err
		}
		attempted = err == nil
	}
	if attempted {
		if err := s.request(ctx, http.MethodPut, a.url+"/:/scrobble", a.pmsToken, q, nil, nil); err != nil {
			if observe != nil {
				result := "Retry pending"
				if isPermanentPlexError(err) {
					result = "Failed"
				}
				viewCount, lastViewedAt := item.ViewCount, item.LastViewedAt
				report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: result, Cause: safeDiagnosticCause(err.Error()) + "; post-write metadata was not checked.", ViewCount: &viewCount, LastViewedAt: &lastViewedAt})
			}
			if durable && isDefinitivePlexWriteRejection(err) {
				_ = s.saveHistoryReceipt(ctx, receipt, "", false)
			}
			return err
		}
		if durable {
			_ = s.saveHistoryReceipt(ctx, receipt, receiptAccepted, false)
		}
		if observe != nil {
			report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: "Retry pending", Cause: "Plex accepted the scrobble request; waiting for metadata confirmation."})
		}
	}
	end := s.now().Add(18 * time.Second)
	metadataChecks := 0
	preWriteViewCount, preWriteLastViewedAt := item.ViewCount, item.LastViewedAt
	lastViewCount := &preWriteViewCount
	lastViewedAt := &preWriteLastViewedAt
	lastCause := "Plex accepted the scrobble request; metadata has not confirmed the dated play yet."
	for s.now().Before(end) {
		var c plexContainer
		q := url.Values{"includeGuids": {"1"}}
		e := s.request(ctx, http.MethodGet, a.url+"/library/metadata/"+url.PathEscape(item.RatingKey), a.pmsToken, q, nil, &c)
		metadataChecks++
		if e != nil {
			if ctx.Err() == nil {
				lastCause = "Plex metadata request failed: " + safeDiagnosticCause(e.Error())
			}
		} else if len(c.MediaContainer.Metadata) != 1 {
			lastCause = "Plex returned no unique metadata row for this rating key."
		} else {
			observed := c.MediaContainer.Metadata[0]
			viewCount, viewedAt := observed.ViewCount, observed.LastViewedAt
			lastViewCount, lastViewedAt = &viewCount, &viewedAt
			lastCause = "Plex metadata does not yet match the requested viewedAt timestamp."
			if viewCount > 0 && abs64(viewedAt-want.Unix()) <= 1 {
				if durable && a.sharedUserID == 0 {
					if err := s.writeDiscover(ctx, a, *item, want); err != nil {
						return watchSyncDiscoverError{cause: err}
					}
				}
				if observe != nil {
					report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeWatchedWritten, Result: "Confirmed", Cause: "Plex metadata confirms the dated watch.", ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
				}
				return nil
			}
		}
		// The history row can be visible before the item's watch metadata updates.
		recorded, historyErr := s.plexHistoryContains(ctx, a, item, want)
		if recorded {
			if durable && a.sharedUserID == 0 {
				if err := s.writeDiscover(ctx, a, *item, want); err != nil {
					return watchSyncDiscoverError{cause: err}
				}
			}
			report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeWatchedWritten, Result: "Confirmed", Cause: "Plex history contains the requested dated play.", ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
			return nil
		}
		if historyErr == nil {
			lastCause = "Plex history did not return a play at the requested date."
			if *lastViewedAt > 0 {
				lastCause += " Plex last reported a play at " + time.Unix(*lastViewedAt, 0).UTC().Format(time.RFC3339) + "."
			}
		} else if ctx.Err() == nil {
			lastCause = "Plex history could not be checked: " + safeDiagnosticCause(historyErr.Error())
		}
		if observe != nil {
			report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: "Retry pending", Cause: lastCause, ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
		}
		if !attempted {
			break
		}
		if e := s.sleep(ctx, 2*time.Second); e != nil {
			if observe != nil {
				report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: "Retry pending", Cause: lastCause + " Verification deadline reached.", ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
			}
			return e
		}
	}
	if a.sharedUserID > 0 || durable {
		if observe != nil {
			report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: "Retry pending", Cause: lastCause, ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
		}
		return errors.New("could not confirm the dated write in Plex")
	}
	if err := s.writeDiscover(ctx, a, *item, want); err != nil {
		if observe != nil {
			report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeFailed, Result: "Retry pending", Cause: "PMS metadata did not confirm the dated play; Discover fallback: " + safeDiagnosticCause(err.Error()), ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
		}
		return err
	}
	if observe != nil {
		report(playbackStageDiagnostic{Stage: "Plex history", Endpoint: "/:/scrobble", EndpointAttempted: attempted, Code: activityCodeWatchedWritten, Result: "Confirmed", Cause: "Discover confirmed the dated play after PMS metadata did not confirm it.", ViewCount: lastViewCount, LastViewedAt: lastViewedAt, MetadataChecks: metadataChecks})
	}
	return nil
}

func isDefinitivePlexWriteRejection(err error) bool {
	var status *statusError
	return errors.As(err, &status) && (status.status == http.StatusBadRequest || status.status == http.StatusUnprocessableEntity)
}

func (s *Server) plexHistoryContains(ctx context.Context, a plexAccount, item *plexItem, want time.Time) (bool, error) {
	found, _, err := s.readPlexHistoryEvidence(ctx, a, item, want)
	return found, err
}

func (s *Server) readPlexHistoryEvidence(ctx context.Context, a plexAccount, item *plexItem, want time.Time) (bool, bool, error) {
	// Plex filters history on the server account ID. For the server owner that
	// is 1, not the plex.tv account ID returned by /api/v2/user.
	found, complete, err := s.readPlexHistoryEvidenceForAccount(ctx, a, item, want, a.serverAccountID())
	if err != nil || found || complete {
		return found, complete, err
	}
	// The primary ID space returned no complete answer, typically because Plex
	// reports zero history rows for an item it also reports as watched. Probe
	// the profile's other server-side ID before blocking the import.
	for _, accountID := range a.alternateHistoryAccountIDs() {
		alternateFound, _, alternateErr := s.readPlexHistoryEvidenceForAccount(ctx, a, item, want, accountID)
		if alternateErr != nil {
			return false, false, alternateErr
		}
		if alternateFound {
			return true, false, nil
		}
	}
	return false, complete, nil
}

func (s *Server) readPlexHistoryEvidenceForAccount(ctx context.Context, a plexAccount, item *plexItem, want time.Time, accountID int64) (bool, bool, error) {
	q := url.Values{"metadataItemID": {item.RatingKey}, "sort": {"viewedAt:desc"}, "X-Plex-Container-Start": {"0"}, "X-Plex-Container-Size": {"100"}}
	if accountID > 0 {
		q.Set("accountID", strconv.FormatInt(accountID, 10))
	}
	start := 0
	var expectedTotal *int
	seenDates := make(map[int64]struct{})
	complete := true
	for range 100 {
		q.Set("X-Plex-Container-Start", strconv.Itoa(start))
		var result struct {
			MediaContainer struct {
				Total    *int `json:"totalSize" xml:"totalSize,attr"`
				Offset   *int `json:"offset" xml:"offset,attr"`
				Metadata []struct {
					RatingKey string `json:"ratingKey" xml:"ratingKey,attr"`
					ViewedAt  int64  `json:"viewedAt" xml:"viewedAt,attr"`
					AccountID int64  `json:"accountID" xml:"accountID,attr"`
				} `json:"Metadata" xml:"Metadata"`
			} `json:"MediaContainer" xml:"MediaContainer"`
		}
		if err := s.request(ctx, http.MethodGet, a.url+"/status/sessions/history/all", a.pmsToken, q, nil, &result); err != nil {
			s.logger.WarnContext(ctx, "Plex history evidence request failed",
				"endpoint", "/status/sessions/history/all", "rating_key", item.RatingKey,
				"account_id", accountID, "offset", start, "cause", safeDiagnosticCause(err.Error()))
			return false, false, err
		}
		pageComplete := true
		for _, entry := range result.MediaContainer.Metadata {
			// The request is already scoped by accountID. PMS omits accountID on
			// some history rows, so only reject an explicit conflicting account.
			if entry.RatingKey != item.RatingKey || (entry.AccountID > 0 && entry.AccountID != accountID) || entry.ViewedAt <= 0 {
				complete = false
				pageComplete = false
				continue
			}
			if abs64(entry.ViewedAt-want.Unix()) <= 1 {
				return true, false, nil
			}
			seenDates[entry.ViewedAt] = struct{}{}
		}
		pageSize := len(result.MediaContainer.Metadata)
		offset := start + pageSize
		total := result.MediaContainer.Total
		if total == nil || result.MediaContainer.Offset == nil || *result.MediaContainer.Offset != start || offset > *total {
			s.logger.WarnContext(ctx, "Plex history evidence pagination is incomplete",
				"endpoint", "/status/sessions/history/all", "rating_key", item.RatingKey,
				"account_id", accountID, "requested_offset", start, "returned_offset", result.MediaContainer.Offset,
				"page_size", pageSize, "total_size", total)
			return false, false, nil
		}
		if expectedTotal != nil && *expectedTotal != *total {
			s.logger.WarnContext(ctx, "Plex history evidence total changed during pagination",
				"endpoint", "/status/sessions/history/all", "rating_key", item.RatingKey,
				"account_id", accountID, "previous_total", *expectedTotal, "total_size", *total)
			return false, false, nil
		}
		expectedTotal = total
		if offset == *total {
			complete = complete && pageComplete
			// A zero-row account history conflicts with a positive watched count
			// on the matched Plex item, so retain the duplicate-write safeguard.
			if *total == 0 && item.ViewCount > 0 {
				complete = false
			}
			s.logger.InfoContext(ctx, "Plex history evidence checked",
				"endpoint", "/status/sessions/history/all", "rating_key", item.RatingKey,
				"account_id", accountID, "total_size", *total, "unique_view_dates", len(seenDates),
				"complete", complete)
			return false, complete, nil
		}
		if pageSize == 0 {
			break
		}
		start = offset
	}
	return false, false, nil
}

func isPermanentPlexError(err error) bool {
	var status *statusError
	if !errors.As(err, &status) {
		return false
	}
	return status.status >= 400 && status.status < 500 && status.status != http.StatusTooManyRequests
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
