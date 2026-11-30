package provider

import (
	"context"
	"strings"
	"time"
)

type activityEntry struct {
	EventType         string    `json:"event_type,omitempty"`
	Status            string    `json:"status,omitempty"`
	At                time.Time `json:"at"`
	Direction         string    `json:"direction"`
	User              string    `json:"user,omitempty"`
	Profile           string    `json:"profile,omitempty"`
	PlexAccount       string    `json:"plex_account,omitempty"`
	Media             string    `json:"media,omitempty"`
	Stage             string    `json:"stage,omitempty"`
	Endpoint          string    `json:"endpoint,omitempty"`
	EndpointAttempted bool      `json:"endpoint_attempted,omitempty"`
	Result            string    `json:"result,omitempty"`
	Cause             string    `json:"cause,omitempty"`
	ViewCount         *int      `json:"view_count,omitempty"`
	LastViewedAt      *int64    `json:"last_viewed_at,omitempty"`
	RequestedViewedAt *int64    `json:"requested_viewed_at,omitempty"`
	MetadataChecks    int       `json:"metadata_checks,omitempty"`
	Outcome           string    `json:"outcome"`
	DeduplicationKey  string    `json:"deduplication_key,omitempty"`
	// Code is a stable result the admin page relies on instead of parsing
	// Outcome. It states what was established, never what was intended.
	Code                string `json:"code,omitempty"`
	UserID              string `json:"user_id,omitempty"`
	ProfileID           string `json:"profile_id,omitempty"`
	PlexAccountID       string `json:"plex_account_id,omitempty"`
	PreviousPositionMS  *int64 `json:"previous_position_ms,omitempty"`
	RequestedPositionMS *int64 `json:"requested_position_ms,omitempty"`
	PlexRatingKey       string `json:"plex_rating_key,omitempty"`
	MediaType           string `json:"media_type,omitempty"`
	SeriesTitle         string `json:"series_title,omitempty"`
	SeasonNumber        *int   `json:"season_number,omitempty"`
	EpisodeNumber       *int   `json:"episode_number,omitempty"`
}

// Activity result codes.
const (
	activityCodeReceived         = "received"          // delivery accepted, nothing to write for this event
	activityCodeCompleted        = "completed"         // scheduled task or reconciliation finished
	activityCodeProgressWritten  = "progress_written"  // destination accepted a resume position
	activityCodeWatchedWritten   = "watched_written"   // destination accepted a watched state
	activityCodeUnwatchedWritten = "unwatched_written" // destination cleared a watched state
	activityCodePreview          = "preview"           // preview mode: matched, no write attempted
	activityCodeUnmappedAccount  = "unmapped_account"  // Plex account has no Silo destination
	activityCodeUnmappedProfile  = "unmapped_profile"  // Silo profile has no Plex destination
	activityCodeNoMatch          = "no_match"          // no exact media match at the destination
	activityCodeWriteRefused     = "write_refused"     // destination answered and refused the write
	activityCodeSkipped          = "skipped"
	activityCodeFailed           = "failed"
)

const adminActivityLimit = 100

func (s *Server) recordAdminActivity(ctx context.Context, activity activityEntry) error {
	s.logSyncDecision(ctx, activity)
	if activity.At.IsZero() {
		activity.At = s.now().UTC()
	}
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		appendAdminActivity(state, activity)
		return nil
	})
}

type playbackStageDiagnostic struct {
	Code              string
	Stage             string
	Endpoint          string
	EndpointAttempted bool
	AttemptedAt       *time.Time
	Result            string
	Cause             string
	ViewCount         *int
	LastViewedAt      *int64
	MetadataChecks    int
}

func (s *Server) recordPlaybackStage(ctx context.Context, key string, profile siloProfile, plexAccount string, media string, diagnostic playbackStageDiagnostic) error {
	at := s.now().UTC()
	if diagnostic.AttemptedAt != nil {
		at = diagnostic.AttemptedAt.UTC()
	}
	activity := activityEntry{
		At:                at,
		Direction:         "Silo → Plex",
		User:              profile.Username,
		Profile:           profile.ProfileName,
		UserID:            profile.UserID,
		ProfileID:         profile.ProfileID,
		PlexAccount:       plexAccount,
		Media:             media,
		Stage:             diagnostic.Stage,
		Endpoint:          diagnostic.Endpoint,
		EndpointAttempted: diagnostic.EndpointAttempted,
		Result:            diagnostic.Result,
		Code:              diagnostic.Code,
		Cause:             safeDiagnosticCause(diagnostic.Cause),
		ViewCount:         diagnostic.ViewCount,
		LastViewedAt:      diagnostic.LastViewedAt,
		MetadataChecks:    diagnostic.MetadataChecks,
		Outcome:           diagnostic.Result,
		DeduplicationKey:  key,
	}
	if activity.Cause != "" {
		activity.Outcome += ": " + activity.Cause
	}
	if diagnostic.EndpointAttempted && (diagnostic.Code == activityCodeProgressWritten || diagnostic.Code == activityCodeWatchedWritten) {
		s.logSyncDecision(ctx, activity)
		return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
			state.LastWriteAt = &at
			appendAdminActivity(state, activity)
			return nil
		})
	}
	return s.recordAdminActivity(ctx, activity)
}

func safeDiagnosticCause(cause string) string {
	cause = strings.TrimSpace(cause)
	if len(cause) > 200 {
		cause = cause[:200] + "…"
	}
	// Diagnostics are composed from known Plex status/errors. Strip URL-like
	// fragments defensively so a future transport error cannot expose a query
	// parameter containing a credential or PIN.
	if index := strings.Index(cause, "http://"); index >= 0 {
		cause = strings.TrimSpace(strings.TrimRight(cause[:index], "\"' ")) + " request URL omitted"
	}
	if index := strings.Index(cause, "https://"); index >= 0 {
		cause = strings.TrimSpace(strings.TrimRight(cause[:index], "\"' ")) + " request URL omitted"
	}
	return cause
}

// traceLiveEvent records that a Silo playback event arrived, and why it was
// dropped when reason is not empty. Every early return in HandleEvent uses it,
// so an event that never reaches Plex leaves a visible trace.
func (s *Server) traceLiveEvent(ctx context.Context, profile siloProfile, title, reason, code string) {
	s.traceLiveEventKey(ctx, profile, title, reason, code, "")
}

func (s *Server) traceLiveEventKey(ctx context.Context, profile siloProfile, title, reason, code, activityKey string) {
	_ = s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		now := s.now().UTC()
		state.EventsReceived++
		state.LastEventAt = &now
		if reason == "" {
			return nil
		}
		state.EventsSkipped++
		state.LastSkipReason = reason
		appendAdminActivity(state, activityEntry{At: now, Direction: "Silo → Plex", User: profile.Username, Profile: profile.ProfileName, UserID: profile.UserID, ProfileID: profile.ProfileID, Media: title, Code: code, Outcome: "Skipped: " + reason, DeduplicationKey: activityKey})
		return nil
	})
}

// classifyLegacyActivity fills in codes for rows stored before writers supplied them.
func classifyLegacyActivity(activity *activityEntry) {
	// Versions before requested_viewed_at stored the requested Silo date in
	// last_viewed_at for Watch sync rows. Move it so old activity is not
	// mistaken for a Plex read-back confirmation.
	if activity.EventType == "Watch sync" && activity.RequestedViewedAt == nil && activity.LastViewedAt != nil {
		activity.RequestedViewedAt = activity.LastViewedAt
		activity.LastViewedAt = nil
	}
	if (activity.EventType == "History catch-up" || activity.EventType == "Plex reconcile") && activity.Code == activityCodeReceived {
		activity.Code = activityCodeCompleted
		return
	}
	if activity.Code != "" {
		return
	}
	outcome := strings.ToLower(activity.Outcome + " " + activity.Cause)
	switch {
	case activity.EventType == "history_import":
		activity.Code = historyActivityCode(activity.Status)
	case activity.Result == "Confirmed" && activity.EndpointAttempted && activity.Stage == "Watched history":
		activity.Code = activityCodeWatchedWritten
	case activity.Result == "Confirmed" && activity.Stage == "Watched history":
		activity.Code = activityCodeSkipped // already watched in Plex, no write needed
	case activity.Result == "Confirmed":
		activity.Code = activityCodeProgressWritten
	case activity.EventType == "resume_position" && strings.Contains(outcome, "resume position confirmed"):
		activity.Code = activityCodeProgressWritten
	case strings.Contains(outcome, "dry run") || strings.Contains(outcome, "preview"):
		activity.Code = activityCodePreview
	case strings.Contains(outcome, "no plex account is mapped"):
		activity.Code = activityCodeUnmappedProfile
	case strings.Contains(outcome, "could not be matched") || strings.Contains(outcome, "no unique plex match") || strings.Contains(outcome, "could not find a unique match"):
		activity.Code = activityCodeNoMatch
	case activity.Result == "Failed" && activity.EndpointAttempted:
		activity.Code = activityCodeWriteRefused
	case activity.Result == "Failed" || activity.Result == "Retry pending" || strings.HasPrefix(activity.Outcome, "Failed"):
		activity.Code = activityCodeFailed
	default:
		activity.Code = activityCodeSkipped
	}
}

func appendAdminActivity(state *adminSyncState, activity activityEntry) {
	if activity.DeduplicationKey != "" {
		for index := range state.Activity {
			if state.Activity[index].DeduplicationKey == activity.DeduplicationKey {
				copy(state.Activity[index:], state.Activity[index+1:])
				state.Activity[len(state.Activity)-1] = activity
				return
			}
		}
	}
	state.Activity = append(state.Activity, activity)
	if len(state.Activity) > adminActivityLimit {
		state.Activity = append([]activityEntry(nil), state.Activity[len(state.Activity)-adminActivityLimit:]...)
	}
}

// safeActivityMessage bounds an error for the admin activity log. Plugin errors
// never carry tokens or request URLs, but the length is capped anyway.
func safeActivityMessage(err error) string {
	if err == nil {
		return "unknown error"
	}
	message := strings.TrimSpace(err.Error())
	if len(message) > 200 {
		message = message[:200] + "…"
	}
	return message
}

func historyActivityCode(status string) string {
	switch status {
	case "imported":
		return activityCodeWatchedWritten
	case "accepted", "marked_watched":
		return activityCodeReceived
	case "ready":
		return activityCodePreview
	case "already_present", "skipped", "missing_in_plex":
		return activityCodeSkipped
	case "pending":
		return activityCodeReceived
	default:
		return activityCodeFailed
	}
}
