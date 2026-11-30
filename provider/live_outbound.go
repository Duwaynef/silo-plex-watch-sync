package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/events"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// HandleEvent decodes subscribed Silo session events and passes them to live sync.
func (s *Server) HandleEvent(ctx context.Context, req *pluginv1.HandleEventRequest) (response *pluginv1.HandleEventResponse, handlerErr error) {
	ctx, started := s.beginOperation(ctx, "silo_playback_event", "silo_event")
	defer func() {
		outcome := "handled"
		if handlerErr != nil {
			outcome = "failed"
		}
		s.finishOperation(ctx, "silo_playback_event", started, outcome, handlerErr)
	}()
	s.logger.DebugContext(ctx, "Silo playback event received", "component", "events", "operation", "decode_event", "event_name", req.GetEventName(), "event_id", req.GetEventId(), "payload_present", req.GetPayload() != nil)
	switch req.GetEventName() {
	case events.SessionStarted, events.SessionPaused, events.SessionResumed, events.SessionStopped:
	default:
		return &pluginv1.HandleEventResponse{}, nil
	}
	var event events.SessionEvent
	if err := events.Decode(req.GetPayload(), &event); err != nil {
		s.traceLiveEvent(ctx, siloProfile{}, "", "the event payload could not be decoded", activityCodeSkipped)
		return &pluginv1.HandleEventResponse{}, nil
	}
	if err := s.exportSiloPlaybackEvent(ctx, req.GetEventName(), req.GetEventId(), event); err != nil {
		return nil, err
	}
	return &pluginv1.HandleEventResponse{}, nil
}

func (s *Server) exportSiloPlaybackEvent(ctx context.Context, eventName, eventID string, event events.SessionEvent) error {
	profile, mediaID, title := profileFromSessionEvent(event)
	positionSeconds := float64(0)
	if event.Session != nil {
		positionSeconds = event.Session.PositionSeconds
	}
	historyCompleted := event.History != nil && event.History.Completed
	var historyEndedAt time.Time
	if event.History != nil {
		historyEndedAt = event.History.EndedAt
	}
	s.logger.DebugContext(ctx, "Silo playback event normalized", "component", "events", "operation", "normalize_event", "event_name", eventName, "event_id", eventID, "session_id", event.SessionID, "sequence", event.Seq, "user_id", profile.UserID, "profile_id", profile.ProfileID, "media_item_id", mediaID, "media_title", title, "position_seconds", positionSeconds, "history_completed", historyCompleted, "event_at", event.At, "history_ended_at", historyEndedAt)
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()

	if profile.UserID == "" || profile.ProfileID == "" || mediaID == "" {
		s.traceLiveEvent(ctx, profile, title, "the event has no Silo user, profile or media ID", activityCodeSkipped)
		return nil
	}
	if err := s.rememberSiloProfile(ctx, profile); err != nil {
		return err
	}
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return err
	}
	mapping, ok := findProfileMapping(state.Mappings, profile)
	if !ok {
		s.traceLiveEvent(ctx, profile, title, "no Plex account is mapped to Silo user "+profile.UserID+" / profile "+profile.ProfileID, activityCodeUnmappedProfile)
		return nil
	}
	if state.OwnerToken == "" {
		s.traceLiveEvent(ctx, profile, title, "the Plex server owner is not connected", activityCodeSkipped)
		return nil
	}
	if state.MappingReview {
		s.traceLiveEvent(ctx, profile, title, "Review the profile mappings for the connected Plex server.", activityCodeSkipped)
		return nil
	}
	if !adminExportEnabled(state) {
		s.traceLiveEvent(ctx, profile, title, "Silo → Plex export is disabled", activityCodeSkipped)
		return nil
	}
	media, err := s.lookupAdminMedia(ctx, mediaID, title)
	if err != nil {
		s.traceLiveEvent(ctx, profile, title, err.Error(), activityCodeSkipped)
		return err
	}
	sessionID, seq := event.SessionID, event.Seq
	if event.Session != nil && event.Session.SessionID != "" {
		sessionID = event.Session.SessionID
	}
	if sessionID == "" || seq <= 0 {
		s.traceLiveEvent(ctx, profile, title, "the event has no session ID or sequence number", activityCodeSkipped)
		return nil
	}
	seqKey := profile.UserID + ":" + profile.ProfileID + ":" + sessionID
	staleProgress := seq <= state.LastSeq[seqKey]
	completedStop := eventName == events.SessionStopped && event.History != nil && event.History.Completed
	if staleProgress && (!completedStop || state.DryRun) {
		activityKey := fmt.Sprintf("%s|%s|%s|%d|ignored", profile.UserID, profile.ProfileID, sessionID, seq)
		s.traceLiveEventKey(ctx, profile, title, "duplicate or out-of-order event ignored", activityCodeSkipped, activityKey)
		return nil
	}
	if event.Session == nil && eventName == events.SessionStopped && !completedStop {
		if position := state.Positions[seqKey]; position > 0 {
			// Silo omits the live session on some incomplete stop events; reuse
			// the last position it reported for this session so the resume
			// point lands. A completed stop must never reuse it: the cached
			// position is mid-playback and would reopen the finished item.
			event.Session = &events.PlaybackSession{SessionID: sessionID, PositionSeconds: position}
		}
	}
	if eventName == events.SessionPaused && event.Session != nil && event.Session.PositionSeconds == 0 && (s.configuredSiloAPIKey() != "" || state.SiloAPIKey != "") {
		if position, found, lookupErr := s.pausedSiloSessionPosition(ctx, profile, mediaID, sessionID); lookupErr != nil {
			s.logger.WarnContext(ctx, "Silo paused-session position fallback failed", "component", "events", "operation", "read_paused_session", "session_id", sessionID, "user_id", profile.UserID, "profile_id", profile.ProfileID, "error", safeDiagnosticCause(lookupErr.Error()))
		} else if found {
			event.Session.PositionSeconds = position
			s.logger.DebugContext(ctx, "Silo paused-session position recovered from the live session API", "component", "events", "operation", "read_paused_session", "session_id", sessionID, "user_id", profile.UserID, "profile_id", profile.ProfileID, "position_seconds", position)
		}
	}
	if eventID == "" {
		eventID = fmt.Sprintf("%s:%d", sessionID, seq)
	}
	claimKey := seqKey
	if completedStop {
		claimKey = fmt.Sprintf("%s:stop:%d", seqKey, seq)
	}
	claimed, err := s.claimAdminPlayback(ctx, claimKey, seq, eventID)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	completed := false
	defer func() {
		if !completed {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_ = s.releaseAdminPlaybackClaim(cleanupCtx, claimKey, eventID)
		}
	}()
	// Failures are recorded before the error is returned so the admin page
	// shows why a live event did not reach Plex. Silo still retries the event.
	stageActivityRecorded := false
	fail := func(err error) error {
		_ = s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
			current.EventsSkipped++
			current.LastSkipReason = safeActivityMessage(err)
			if !stageActivityRecorded {
				appendAdminActivity(current, activityEntry{At: s.now().UTC(), Direction: "Silo → Plex", User: profile.Username, Profile: profile.ProfileName, UserID: profile.UserID, ProfileID: profile.ProfileID, Media: title, Code: activityCodeFailed, Outcome: "Failed: " + safeActivityMessage(err)})
			}
			return nil
		})
		return err
	}
	plexAccount, err := s.resolveMappedAccount(ctx, state.OwnerToken, mapping, state.ServerURL)
	if err != nil {
		return fail(err)
	}
	if state.ServerID != "" && plexAccount.machineID != state.ServerID {
		return fail(errors.New("the Plex server identity differs from the saved connection"))
	}
	plexAccount.useFirstMatch = state.UseFirstPlexMatch
	stageRecorder := func(stage string, diagnostic playbackStageDiagnostic) error {
		if eventName != events.SessionStopped {
			return nil
		}
		stageActivityRecorded = true
		key := fmt.Sprintf("%s|%s|%s|%d|%s", profile.UserID, profile.ProfileID, sessionID, seq, stage)
		return s.recordPlaybackStage(ctx, key, profile, plexAccount.username, title, diagnostic)
	}
	outcome := "Plex write confirmed."
	activityCode := activityCodePreview
	if state.DryRun {
		outcome, err = s.previewAdminPlaybackEvent(ctx, plexAccount, event, media, eventName)
		if err != nil {
			return fail(err)
		}
		if eventName == events.SessionStopped {
			if recordErr := stageRecorder("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodePreview, Result: "Not attempted", Cause: "Dry run is enabled. Preview: " + outcome}); recordErr != nil {
				return fail(recordErr)
			}
			cause := "Dry run is enabled; no history write was attempted."
			code := activityCodePreview
			if event.History == nil || !event.History.Completed {
				code = activityCodeSkipped
				cause = "Silo did not consider this playback completed; no Plex history write was attempted."
			} else {
				cause += " Preview: " + outcome
			}
			if recordErr := stageRecorder("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: code, Result: "Not attempted", Cause: cause}); recordErr != nil {
				return fail(recordErr)
			}
		}
	} else {
		appliedOutcome, code, applyErr := s.applyAdminPlaybackEvent(ctx, plexAccount, event, media, eventName, stageRecorder, staleProgress)
		if applyErr != nil {
			return fail(applyErr)
		}
		outcome, activityCode = appliedOutcome, code
	}
	if err := s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
		if seq > current.LastSeq[seqKey] {
			if _, exists := current.LastSeq[seqKey]; !exists && len(current.LastSeq) >= 2000 {
				for staleKey := range current.LastSeq {
					delete(current.LastSeq, staleKey)
					break
				}
			}
			current.LastSeq[seqKey] = seq
		}
		delete(current.Pending, claimKey)
		if eventName == events.SessionStopped {
			if !staleProgress {
				delete(current.Positions, seqKey)
			}
		} else if event.Session != nil && event.Session.PositionSeconds >= 0 {
			if _, exists := current.Positions[seqKey]; !exists && len(current.Positions) >= 2000 {
				for staleKey := range current.Positions {
					delete(current.Positions, staleKey)
					break
				}
			}
			current.Positions[seqKey] = event.Session.PositionSeconds
		}
		now := s.now().UTC()
		current.EventsReceived++
		current.LastEventAt = &now
		current.EventsApplied++
		if activityCode == activityCodeProgressWritten {
			current.LastWriteAt = &now
		}
		current.Status = "Last Silo event processed for " + profile.Username + " / " + profile.ProfileName + "."
		if eventName != events.SessionStopped {
			appendAdminActivity(current, activityEntry{At: s.now().UTC(), Direction: "Silo → Plex", User: profile.Username, Profile: profile.ProfileName, UserID: profile.UserID, ProfileID: profile.ProfileID, PlexAccount: plexAccount.username, EventType: "resume_position", Media: title, Code: activityCode, Outcome: outcome})
		}
		return nil
	}); err != nil {
		return err
	}
	completed = true
	return nil
}

func (s *Server) pausedSiloSessionPosition(ctx context.Context, profile siloProfile, mediaID, sessionID string) (float64, bool, error) {
	query := map[string]string{"limit": "200", "user_id": profile.UserID}
	seenCursors := make(map[string]bool)
	for pageNumber := 0; pageNumber < 20; pageNumber++ {
		body, _, status, err := s.proxyAdminSiloAPI(ctx, "/admin/sessions", query)
		if err != nil {
			return 0, false, err
		}
		if status != http.StatusOK {
			return 0, false, fmt.Errorf("silo returned HTTP %d while listing playback sessions", status)
		}
		var page struct {
			Items []struct {
				SessionID string  `json:"session_id"`
				UserID    string  `json:"user_id"`
				ProfileID string  `json:"profile_id"`
				MediaID   string  `json:"media_item_id"`
				Position  float64 `json:"position_seconds"`
				IsPaused  bool    `json:"is_paused"`
			} `json:"items"`
			Page struct {
				Next string `json:"next_cursor"`
				More bool   `json:"has_more"`
			} `json:"page"`
		}
		if err := json.Unmarshal(body, &page); err != nil || page.Items == nil {
			return 0, false, errors.New("silo returned an invalid playback session list")
		}
		for _, session := range page.Items {
			if session.SessionID != sessionID || session.UserID != profile.UserID || session.ProfileID != profile.ProfileID || session.MediaID != mediaID || !session.IsPaused {
				continue
			}
			if session.Position <= 0 || math.IsNaN(session.Position) || math.IsInf(session.Position, 0) {
				return 0, false, nil
			}
			return session.Position, true, nil
		}
		if page.Page.Next == "" && !page.Page.More {
			return 0, false, nil
		}
		if page.Page.Next == "" || seenCursors[page.Page.Next] {
			return 0, false, errors.New("silo returned an incomplete playback session list")
		}
		seenCursors[page.Page.Next] = true
		query["cursor"] = page.Page.Next
	}
	return 0, false, errors.New("silo playback session pagination exceeded its safety limit")
}

func (s *Server) previewAdminPlaybackEvent(ctx context.Context, plexAccount plexAccount, event events.SessionEvent, identity mediaIdentity, eventName string) (outcome string, err error) {
	if eventName == events.SessionStopped && event.History != nil && !event.History.Completed && event.Session == nil {
		return "No write planned: this session is incomplete and its position is unknown.", nil
	}
	if identity.MediaType != "movie" && identity.MediaType != "episode" {
		return "No write planned: this media type is not supported.", nil
	}
	media := mediaForIdentity(identity)
	item, count, err := s.matchOneWithCount(ctx, plexAccount, media)
	if err != nil {
		return "", err
	}
	if item == nil {
		ids := idsFromMap(media.GetExternalIds()).keys()
		for _, id := range idsFromMap(media.GetSeriesExternalIds()).keys() {
			ids = append(ids, fmt.Sprintf("%s S%02dE%02d", id, media.GetSeasonNumber(), media.GetEpisodeNumber()))
		}
		if len(ids) == 0 {
			return "No unique Plex match was found. Silo supplied no usable external identifier.", nil
		}
		return fmt.Sprintf("No unique Plex match was found for: %s. Matching Plex items visible to this account: %d.", strings.Join(ids, ", "), count), nil
	}
	if count > 1 {
		defer func() {
			outcome += fmt.Sprintf(" Selected Plex item ID %s (lowest ID of %d matches).", item.RatingKey, count)
		}()
	}

	if event.History != nil && event.History.Completed {
		if event.History.EndedAt.IsZero() {
			return "No write planned: the completed event has no valid timestamp.", nil
		}
		if item.ViewCount > 0 && item.LastViewedAt >= event.History.EndedAt.Unix()-1 {
			return "No change planned: Plex already shows a watch at this time or later.", nil
		}
		return "Plex match verified; a dated watch would be sent (dry run, no write).", nil
	}
	if event.Session == nil {
		return "No write planned: session data is missing.", nil
	}
	if item.Duration <= 0 {
		return "No write planned: the Plex duration is invalid.", nil
	}
	position := event.Session.PositionSeconds
	if position <= 0 {
		return "No write planned: the playback position must be positive.", nil
	}
	if position >= float64(item.Duration)/1000 {
		return "No Timeline update planned: the playback position has reached the media duration.", nil
	}
	if eventName == events.SessionPaused || eventName == events.SessionStopped {
		return "Plex match and position verified; a Timeline update carrying the position would be sent (dry run, no write).", nil
	}
	return "Plex match and position verified; a Timeline update would be sent (dry run, no write).", nil
}

// The sequence watermark rejects replay after completion. A short-lived claim
// also guards in-flight writes and lets retries recover after a plugin restart.
func (s *Server) claimAdminPlayback(ctx context.Context, key string, seq int64, eventID string) (bool, error) {
	claimed := false
	err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		claimed = false
		if seq <= state.LastSeq[key] {
			return nil
		}
		if pending, ok := state.Pending[key]; ok && s.now().Unix()-pending.Since < 120 {
			return errors.New("a newer or duplicate playback event is being processed")
		}
		state.Pending[key] = pendingPlayback{EventID: eventID, Since: s.now().Unix()}
		claimed = true
		return nil
	})
	return claimed, err
}

func (s *Server) releaseAdminPlaybackClaim(ctx context.Context, key, eventID string) error {
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		if pending, ok := state.Pending[key]; ok && pending.EventID == eventID {
			delete(state.Pending, key)
		}
		return nil
	})
}

// applyAdminPlaybackEvent mirrors one live Silo event in CrossWatch style: it
// never announces a playing session. In-progress events write the resume
// position as a stopped Timeline; a completed stop writes dated history and
// deliberately leaves the resume position alone.
func (s *Server) applyAdminPlaybackEvent(ctx context.Context, plexAccount plexAccount, event events.SessionEvent, identity mediaIdentity, eventName string, recordStage func(string, playbackStageDiagnostic) error, staleProgress ...bool) (string, string, error) {
	if eventName == events.SessionStopped {
		outcome, err := s.applyAdminStoppedEvent(ctx, plexAccount, event, identity, recordStage, staleProgress...)
		return outcome, "", err
	}
	if identity.MediaType != "movie" && identity.MediaType != "episode" {
		return "No write: this media type is not supported.", activityCodeSkipped, nil
	}
	media := mediaForIdentity(identity)
	if event.Session == nil || event.Session.PositionSeconds < 0 {
		return "No write: Silo reported no playback position for this session.", activityCodeSkipped, nil
	}
	item, err := s.matchOne(ctx, plexAccount, media)
	if err != nil {
		return "", "", err
	}
	if item == nil || item.Duration <= 0 {
		return "", "", errors.New("could not match Plex media uniquely by external ID")
	}
	if plexItemHasNewerWatch(item, event.At) {
		return "No write: Plex already records a watch at or after this Silo event; the older resume position was left unchanged because it would reopen the finished item.", activityCodeSkipped, nil
	}
	position := event.Session.PositionSeconds
	if position == 0 {
		return "No write: the reported position is zero, so the Plex resume point was left unchanged.", activityCodeSkipped, nil
	}
	if position >= float64(item.Duration)/1000 {
		return "No write: playback is already at the end.", activityCodeSkipped, nil
	}
	submission, err := s.submitStoppedTimeline(ctx, plexAccount, item, position, float64(item.Duration)/1000, nil)
	if err != nil {
		return "", "", errors.New(timelineFailureMessage(err))
	}
	if !submission.attempted {
		return "Skipped: this item is being played in Plex right now, so its position was left alone.", activityCodeSkipped, nil
	}
	return "Plex accepted the resume position.", activityCodeProgressWritten, nil
}

func (s *Server) applyAdminStoppedEvent(ctx context.Context, plexAccount plexAccount, event events.SessionEvent, identity mediaIdentity, recordStage func(string, playbackStageDiagnostic) error, staleProgress ...bool) (string, error) {
	var failures []error
	media := mediaForIdentity(identity)
	if identity.MediaType != "movie" && identity.MediaType != "episode" {
		cause := "unsupported media type for Plex playback sync"
		_ = recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeFailed, Result: "Failed", Cause: cause})
		if event.History != nil && event.History.Completed {
			_ = recordStage("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: activityCodeFailed, Result: "Failed", Cause: cause})
		} else {
			_ = recordStage("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Not attempted", Cause: "Silo did not mark this playback as completed; no history write was attempted."})
		}
		return "Stopped playback could not be synchronized.", errors.New(cause)
	}

	// Stop events may contain both a final position and a completion record.
	// Record the stopped Timeline and the watched-history write independently.
	sessionID := event.SessionID
	if sessionID == "" && event.Session != nil {
		sessionID = event.Session.SessionID
	}
	timelineKey := fmt.Sprintf("timeline|%s|%s|%s|%s|%d|%d", plexAccount.machineID, plexAccount.url, plexAccount.uuid, sessionID, event.Seq, event.At.UnixNano())
	var timelineStatus historyReceiptStatus
	if sessionID != "" && s.host() != nil {
		status, err := s.readHistoryReceipt(ctx, timelineKey)
		if err != nil {
			return "", err
		}
		timelineStatus = status
	}
	if event.History != nil && event.History.Completed {
		cause := "Silo marked this playback complete; no resume position was written because that could reopen the finished item as in progress."
		if err := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); err != nil {
			failures = append(failures, err)
		}
	} else if len(staleProgress) > 0 && staleProgress[0] {
		// A newer progress event owns the resume position.
	} else if timelineStatus == "confirmed" || timelineStatus == receiptAccepted {
		// The previous delivery already applied the resume position.
	} else if receiptNeedsVerification(timelineStatus) {
		if err := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Needs verification", Cause: "The previous Timeline request may have reached Plex. Check the resume position in Plex."}); err != nil {
			failures = append(failures, err)
		}
	} else if event.Session == nil || event.Session.PositionSeconds < 0 {
		cause := "Silo did not provide a valid final playback position."
		if err := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); err != nil {
			failures = append(failures, err)
		}
	} else {
		item, err := s.matchOne(ctx, plexAccount, media)
		if err != nil {
			cause := safeDiagnosticCause(err.Error())
			if recordErr := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeFailed, Result: "Retry pending", Cause: cause}); recordErr != nil {
				failures = append(failures, recordErr)
			}
			failures = append(failures, err)
		} else if item == nil || item.Duration <= 0 {
			cause := "could not match Plex media uniquely by external ID or determine a valid duration"
			if recordErr := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeFailed, Result: "Failed", Cause: cause}); recordErr != nil {
				failures = append(failures, recordErr)
			}
			failures = append(failures, errors.New(cause))
		} else if plexItemHasNewerWatch(item, event.At) {
			cause := "Plex already records a watch at or after this Silo stop; the older resume position was not written because it would reopen the finished item."
			if recordErr := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); recordErr != nil {
				failures = append(failures, recordErr)
			}
		} else {
			position := event.Session.PositionSeconds
			if position == 0 {
				cause := "The final position is zero; the Timeline endpoint was not called because that could clear the Plex resume point."
				if recordErr := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); recordErr != nil {
					failures = append(failures, recordErr)
				}
			} else if position >= float64(item.Duration)/1000 {
				cause := "The final position reached the media duration; the Timeline endpoint was not called."
				if recordErr := recordStage("timeline", playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); recordErr != nil {
					failures = append(failures, recordErr)
				}
			} else {
				var reserve func() error
				if sessionID != "" && s.host() != nil {
					reserve = func() error {
						return s.beginPlexWrite(ctx, timelineKey)
					}
				}
				submission, err := s.submitStoppedTimeline(ctx, plexAccount, item, position, float64(item.Duration)/1000, reserve)
				diagnostic := playbackStageDiagnostic{Stage: "Timeline progress", Endpoint: "/:/timeline", EndpointAttempted: submission.attempted}
				switch {
				case err != nil:
					if submission.attempted && reserve != nil && isDefinitivePlexWriteRejection(err) {
						_ = s.saveHistoryReceipt(ctx, timelineKey, "", false)
					}
					diagnostic.Code = activityCodeFailed
					diagnostic.Result = "Retry pending"
					message := timelineFailureMessage(err)
					diagnostic.Cause = safeDiagnosticCause(message)
					failures = append(failures, errors.New(message))
				case !submission.attempted:
					diagnostic.Code = activityCodeSkipped
					diagnostic.Result = "Not attempted"
					diagnostic.Cause = "The item is currently playing in Plex, so its resume position was left unchanged."
				default:
					diagnostic.Code = activityCodeProgressWritten
					diagnostic.Result = "Accepted"
					diagnostic.Cause = "Plex accepted the stopped Timeline position; this does not add a watched-history entry."
					if reserve != nil {
						// Save the accepted stage independently of the event acknowledgement.
						saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
						err := s.saveHistoryReceipt(saveCtx, timelineKey, receiptAccepted, false)
						cancel()
						if err != nil {
							failures = append(failures, err)
						}
					}
				}
				if err := recordStage("timeline", diagnostic); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}

	if event.History == nil || !event.History.Completed {
		cause := "Silo did not consider this playback completed; no Plex history write was attempted."
		if err := recordStage("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: activityCodeSkipped, Result: "Not attempted", Cause: cause}); err != nil {
			failures = append(failures, err)
		}
	} else if event.History.EndedAt.IsZero() {
		cause := "no valid end time supplied for the completed Silo playback"
		if err := recordStage("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: activityCodeFailed, Result: "Failed", Cause: cause}); err != nil {
			failures = append(failures, err)
		}
		failures = append(failures, errors.New(cause))
	} else {
		watchEvent := &pluginv1.WatchSyncEvent{EventId: event.SessionID, Operation: pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED, OccurredAt: timestamppb.New(event.History.EndedAt), Media: media}
		observed := false
		result := s.applyWatched(ctx, plexAccount, watchEvent, func(status pluginv1.WatchSyncApplyStatus, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
			return &pluginv1.WatchSyncApplyResult{Status: status, Fault: fault}
		}, s.host() != nil, func(diagnostic playbackStageDiagnostic) {
			observed = true
			if diagnostic.Stage == "Plex history" {
				diagnostic.Stage = "Watched history"
			}
			if err := recordStage("history", diagnostic); err != nil {
				failures = append(failures, err)
			}
		})
		if result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED && result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
			if !observed {
				cause := "Plex history write was not confirmed (" + result.GetStatus().String() + ")."
				if fault := result.GetFault(); fault != nil && fault.GetSafeMessage() != "" {
					cause = safeDiagnosticCause(fault.GetSafeMessage())
				}
				resultLabel := "Failed"
				if result.GetStatus() == pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY {
					resultLabel = "Retry pending"
				}
				if err := recordStage("history", playbackStageDiagnostic{Stage: "Watched history", Endpoint: "/:/scrobble", Code: activityCodeFailed, Result: resultLabel, Cause: cause}); err != nil {
					failures = append(failures, err)
				}
			}
			detail := ""
			if fault := result.GetFault(); fault != nil && fault.GetSafeMessage() != "" {
				detail = ": " + safeDiagnosticCause(fault.GetSafeMessage())
			}
			failures = append(failures, fmt.Errorf("could not confirm the Plex watched-history write (%s)%s", result.GetStatus().String(), detail))
		}
	}
	if len(failures) > 0 {
		return "Stopped playback synchronization needs attention.", errors.Join(failures...)
	}
	return "Stopped playback Timeline and history status recorded separately.", nil
}
