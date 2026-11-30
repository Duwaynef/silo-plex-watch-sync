package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type timelineSubmission struct {
	attempted bool
}

type plexSessionCheckError struct{ err error }

func (e *plexSessionCheckError) Error() string {
	return "could not check active Plex sessions: " + e.err.Error()
}
func (e *plexSessionCheckError) Unwrap() error { return e.err }

func timelineFailureMessage(err error) string {
	var sessionCheck *plexSessionCheckError
	if errors.As(err, &sessionCheck) {
		return "could not check active Plex sessions: " + faultFor(err).GetSafeMessage()
	}
	return "could not update the Plex Timeline: " + faultFor(err).GetSafeMessage()
}

// plexItemHasNewerWatch reports whether Plex already recorded a completed watch
// at or after the Silo event. Writing an older resume position would reopen the
// finished item as in progress, which is worse than leaving a rewatch
// unsynchronised until a newer live event arrives.
func plexItemHasNewerWatch(item *plexItem, at time.Time) bool {
	if item == nil || item.ViewCount <= 0 || at.IsZero() || item.LastViewedAt <= 0 {
		return false
	}
	return item.LastViewedAt >= at.Unix()
}

// The caller supplies the position and duration in seconds. The hook reserves an
// eligible stop immediately before submission so skipped events leave no receipt.
func (s *Server) submitStoppedTimeline(ctx context.Context, a plexAccount, item *plexItem, position, duration float64, beforeSubmit func() error) (timelineSubmission, error) {
	if position == 0 {
		// A zero offset would clear the saved resume position.
		return timelineSubmission{}, nil
	}
	key := item.RatingKey
	active, err := s.plexItemIsStreaming(ctx, a, key)
	if err != nil {
		return timelineSubmission{}, &plexSessionCheckError{err}
	}
	if active {
		return timelineSubmission{}, nil
	}
	if beforeSubmit != nil {
		if err := beforeSubmit(); err != nil {
			return timelineSubmission{}, err
		}
	}
	query := url.Values{
		"ratingKey": {key}, "key": {"/library/metadata/" + key}, "identifier": {"com.plexapp.plugins.library"},
		"state": {"stopped"}, "time": {strconv.FormatInt(int64(position*1000), 10)},
		"duration": {strconv.FormatInt(int64(duration*1000), 10)}, "X-Plex-Client-Identifier": {plexClientIdentifier},
	}
	// A stopped Timeline updates the offset without announcing a playing session.
	err = s.request(ctx, http.MethodPost, a.url+"/:/timeline", a.pmsToken, query, nil, nil)
	return timelineSubmission{attempted: true}, err
}

// plexItemIsStreaming reports whether Plex currently lists an active session
// for the item, so a resume-position write does not disturb a real playback.
func (s *Server) plexItemIsStreaming(ctx context.Context, a plexAccount, ratingKey string) (bool, error) {
	var sessions struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey string `json:"ratingKey"`
				User      struct {
					ID plexNumericID `json:"id"`
				} `json:"User"`
				Player struct {
					MachineIdentifier string `json:"machineIdentifier"`
					State             string `json:"state"`
				} `json:"Player"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	endpoint := a.url + "/status/sessions"
	err := s.request(ctx, http.MethodGet, endpoint, a.pmsToken, nil, nil, &sessions)
	usedOwner := false
	if err != nil {
		var status *statusError
		if a.ownerSessionToken == "" || a.ownerSessionToken == a.pmsToken ||
			!errors.As(err, &status) || (status.status != http.StatusUnauthorized && status.status != http.StatusForbidden) {
			return false, err
		}
		// Some profiles can write their Timeline but cannot list active sessions.
		if err := s.request(ctx, http.MethodGet, endpoint, a.ownerSessionToken, nil, nil, &sessions); err != nil {
			return false, err
		}
		usedOwner = true
	}
	// Compare against every server-side ID this profile may appear under: the
	// owner's plex.tv account ID is not the ID Plex reports for its sessions,
	// and Home profiles can surface either of their two IDs.
	targetIDs := a.sessionAccountIDs()
	for _, session := range sessions.MediaContainer.Metadata {
		// Home session IDs can belong to a different Plex ID space. When using
		// the owner view, protect any matching playback for those profiles.
		if !(usedOwner && a.homeUserID > 0) && len(targetIDs) > 0 && session.User.ID > 0 && !slices.Contains(targetIDs, int64(session.User.ID)) {
			continue
		}
		if session.RatingKey != ratingKey {
			continue
		}
		// Plex lists the client that reported the last Timeline write, including
		// this plugin's own stopped updates, as a session. Counting that as a
		// real playback would block every later write for the same title.
		if session.Player.MachineIdentifier == plexClientIdentifier {
			continue
		}
		if strings.EqualFold(session.Player.State, "stopped") {
			continue
		}
		return true, nil
	}
	return false, nil
}

func (s *Server) recoverInboundPlexPosition(ctx context.Context, state adminSyncState, accountID int64, playerID, event, sessionID string, item *plexItem) {
	if playerID == "" || item.RatingKey == "" {
		return
	}
	owner := plexAccount{token: state.OwnerToken, url: state.ServerURL}
	if s.identity(ctx, &owner) != nil || owner.machineID != state.ServerID || owner.pmsToken == "" {
		return
	}
	var sessions struct {
		MediaContainer struct {
			Metadata []struct {
				plexItem
				plexPlaybackSessionID
				User struct {
					ID plexNumericID `json:"id"`
				} `json:"User"`
				Player struct {
					MachineIdentifier string `json:"machineIdentifier"`
					State             string `json:"state"`
				} `json:"Player"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if s.request(ctx, http.MethodGet, owner.url+"/status/sessions", owner.pmsToken, nil, nil, &sessions) != nil {
		return
	}
	var match *plexItem
	for _, session := range sessions.MediaContainer.Metadata {
		if session.RatingKey != item.RatingKey || session.Type != item.Type || int64(session.User.ID) != accountID || session.Player.MachineIdentifier != playerID {
			continue
		}
		if sessionID != "" && session.plexPlaybackSessionID.value() != sessionID {
			continue
		}
		if match != nil {
			return
		}
		if (event == "media.pause" && session.Player.State != "paused") || (event == "media.stop" && session.Player.State != "stopped") {
			return
		}
		candidate := session.plexItem
		match = &candidate
	}
	if match != nil && match.ViewOffset > 0 && match.Duration > match.ViewOffset {
		item.ViewOffset, item.Duration = match.ViewOffset, match.Duration
	}
}
