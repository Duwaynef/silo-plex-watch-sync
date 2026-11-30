package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) forwardPlexInbound(ctx context.Context, token string, payload []byte) error {
	if !receiverTokenPattern.MatchString(token) {
		return errors.New("invalid Silo receiver")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("payload", string(payload)); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.configuredSiloAPIOrigin()+siloReceiverPath+token, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	client, err := s.siloAPIHTTPClient()
	if err != nil {
		return err
	}
	started := time.Now()
	response, err := client.Do(req)
	if err != nil {
		s.logHTTP(ctx, "silo", "webhook_forward", req, 0, 0, started, err)
		return err
	}
	defer response.Body.Close()
	s.logHTTP(ctx, "silo", "webhook_forward", req, response.StatusCode, 0, started, func() error {
		if response.StatusCode != http.StatusNoContent {
			return errors.New("silo rejected the webhook")
		}
		return nil
	}())
	if response.StatusCode != http.StatusNoContent {
		return errors.New("webhook rejected by Silo")
	}
	return nil
}

func (s *Server) verifyInboundProfile(ctx context.Context, userID, profileID string) error {
	body, _, status, err := s.proxyAdminSiloAPI(ctx, "/admin/users/"+userID+"/profiles", nil)
	if err != nil || status != http.StatusOK {
		return errors.New("could not verify the destination Silo account and profile; check the administrator API key")
	}
	var profiles []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &profiles) != nil {
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if json.Unmarshal(body, &page) == nil {
			profiles = page.Items
		}
	}
	for _, profile := range profiles {
		if profile.ID != "" && profile.ID == profileID {
			return nil
		}
	}
	return errors.New("choose a profile belonging to the destination Silo account")
}

func (s *Server) createInboundWriteKey(ctx context.Context, userID string) (string, string, error) {
	var created struct {
		ID     string
		Key    string
		UserID string `json:"user_id"`
	}
	// The key must be able to perform the reads this plugin makes before and
	// after its writes: destination user state (`catalog:read`) and profile
	// progress (`watch:read`). Writes use `watch:write`.
	status, err := s.inboundSiloRequest(ctx, http.MethodPost, "/admin/api-keys", s.configuredSiloAPIKey(), "", map[string]any{
		"user_id": userID, "label": "Plex Watch Sync", "scopes": []string{"watch:write", "watch:read", "catalog:read"},
	}, &created)
	if err != nil {
		return "", "", errors.New("could not create a Silo watch key: " + describeSiloTransportError(err))
	}
	if status != http.StatusCreated {
		return "", "", fmt.Errorf("silo refused key creation (HTTP %d); configure an administrator API key permitted to create watch keys for the destination", status)
	}
	if created.UserID != userID || created.Key == "" || created.ID == "" {
		return "", "", errors.New("silo returned an invalid watch-key response; check the administrator API key permissions")
	}
	return created.Key, created.ID, nil
}

func (s *Server) queueInboundKeyRevocations(state *adminSyncState, ids []string) {
	if len(ids) == 0 {
		return
	}
	state.PendingInboundKeyRevocations = uniqueStrings(append(state.PendingInboundKeyRevocations, ids...))
}

func (s *Server) revokeUnusedInboundKeys(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err := s.updateAdminSyncState(cleanupCtx, func(state *adminSyncState) error {
		var unused []string
		for _, id := range ids {
			active := false
			for _, row := range state.Inbound.Rows {
				active = active || row.WriteKeyID == id
			}
			if !active {
				unused = append(unused, s.configuredSiloAPIOrigin()+"\x00"+id)
			}
		}
		s.queueInboundKeyRevocations(state, unused)
		return nil
	})
	if err == nil {
		s.revokePendingInboundKeys(cleanupCtx)
	}
}

func (s *Server) inboundKeyReference(row inboundMapping) string {
	origin := row.WriteKeyOrigin
	if origin == "" {
		origin = s.configuredSiloAPIOrigin()
	}
	return origin + "\x00" + row.WriteKeyID
}

func (s *Server) unusedInboundKeys(previous, next []inboundMapping) []string {
	active := make(map[string]bool, len(next))
	for _, row := range next {
		if row.WriteKeyID != "" {
			active[s.inboundKeyReference(row)] = true
		}
	}
	var unused []string
	for _, row := range previous {
		if row.WriteKeyID != "" && !active[s.inboundKeyReference(row)] {
			unused = append(unused, s.inboundKeyReference(row))
		}
	}
	return uniqueStrings(unused)
}

// revokePendingInboundKeys retries deletion of plugin-created account keys
// after a mapping has been removed. IDs remain in plugin state until Silo
// confirms deletion (or reports that the key is already gone).
func (s *Server) revokePendingInboundKeys(ctx context.Context) {
	state, err := s.readAdminSyncState(ctx)
	if err != nil || len(state.PendingInboundKeyRevocations) == 0 {
		return
	}
	requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	lastError := ""
	client, err := s.siloAPIHTTPClient()
	if s.configuredSiloAPIKey() == "" {
		lastError = "Configure the Silo administrator API key to retry revocation."
	} else if err != nil {
		lastError = "The configured Silo API address could not be used."
	}
	deleted := make(map[string]bool)
	if lastError == "" {
		for _, reference := range uniqueStrings(state.PendingInboundKeyRevocations) {
			origin, id, compound := strings.Cut(reference, "\x00")
			if !compound {
				id, origin = reference, state.InboundKeyRevocationOrigins[reference]
			}
			if origin != s.configuredSiloAPIOrigin() {
				lastError = "A pending key belongs to a different or unknown Silo origin. Revoke it on its original instance."
				continue
			}
			n, parseErr := strconv.ParseInt(id, 10, 64)
			if parseErr != nil || n <= 0 {
				lastError = "A saved key ID is invalid. Check the account keys in Silo."
				continue
			}
			req, requestErr := http.NewRequestWithContext(requestCtx, http.MethodDelete, s.configuredSiloAPIOrigin()+"/api/v2/admin/api-keys/"+url.PathEscape(id), nil)
			if requestErr != nil {
				lastError = "Could not prepare the key revocation request."
				continue
			}
			req.Header.Set("Authorization", "Bearer "+s.configuredSiloAPIKey())
			// Silo requires a guarded delete. "*" deliberately revokes the
			// current key representation without first fetching its ETag.
			req.Header.Set("If-Match", "*")
			started := time.Now()
			response, requestErr := client.Do(req)
			if requestErr != nil {
				s.logHTTP(requestCtx, "silo", "revoke_api_key", req, 0, 0, started, requestErr)
				lastError = "Silo could not be reached to revoke a key."
				continue
			}
			response.Body.Close()
			var revokeErr error
			if response.StatusCode < 200 || response.StatusCode >= 300 && response.StatusCode != http.StatusNotFound {
				revokeErr = fmt.Errorf("silo refused key revocation with HTTP %d", response.StatusCode)
			}
			s.logHTTP(requestCtx, "silo", "revoke_api_key", req, response.StatusCode, 0, started, revokeErr)
			if response.StatusCode >= 200 && response.StatusCode < 300 || response.StatusCode == http.StatusNotFound {
				deleted[reference] = true
			} else {
				lastError = "Silo refused key revocation (HTTP " + strconv.Itoa(response.StatusCode) + ")."
			}
		}
	}
	saveCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer finish()
	_ = s.updateAdminSyncState(saveCtx, func(current *adminSyncState) error {
		remaining := current.PendingInboundKeyRevocations[:0]
		for _, id := range current.PendingInboundKeyRevocations {
			if !deleted[id] {
				remaining = append(remaining, id)
			} else {
				delete(current.InboundKeyRevocationOrigins, id)
			}
		}
		current.PendingInboundKeyRevocations = remaining
		current.InboundRevocationError = lastError
		return nil
	})
}

func (s *Server) inboundSiloRequest(ctx context.Context, method, path, key, profile string, data any, out any) (int, error) {
	operation := "watch_playback_write"
	if strings.HasPrefix(path, "/admin/api-keys") {
		operation = "create_watch_api_key"
	}
	var body []byte
	if data != nil {
		var err error
		body, err = json.Marshal(data)
		if err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, s.configuredSiloAPIOrigin()+"/api/v2"+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if profile != "" {
		req.Header.Set("X-Profile-Id", profile)
	}
	client, err := s.siloAPIHTTPClient()
	if err != nil {
		return 0, err
	}
	started := time.Now()
	response, err := client.Do(req)
	if err != nil {
		s.logHTTP(ctx, "silo", operation, req, 0, 0, started, err)
		return 0, err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err == nil && len(responseBody) > maxResponseBytes {
		err = errors.New("silo response exceeded the configured size limit")
	}
	if err == nil && out != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
		err = json.NewDecoder(bytes.NewReader(responseBody)).Decode(out)
	}
	logErr := err
	if logErr == nil && (response.StatusCode < 200 || response.StatusCode >= 300) {
		logErr = fmt.Errorf("silo returned HTTP %d", response.StatusCode)
	}
	s.logHTTP(ctx, "silo", operation, req, response.StatusCode, len(responseBody), started, logErr, diagnosticHTTPPayload(req, body, responseBody, response.Header.Get("Content-Type")))
	return response.StatusCode, err
}

type siloPlaybackResult struct {
	Outcome    string
	Code       string
	Cause      string
	HTTPStatus int
	Retryable  bool
}

// writePlexPlaybackToSilo writes one Plex event to the mapped Silo profile. It
// returns a readable outcome, an activity code, a technical cause, and the
// HTTP status for Plex. Only a destination answer proves a write.
func (s *Server) writePlexPlaybackToSilo(ctx context.Context, state adminSyncState, row inboundMapping, event string, item plexItem, deduplicated bool, observedAt ...time.Time) siloPlaybackResult {
	if event == "media.play" {
		return siloPlaybackResult{Outcome: "Playback started in Plex. Silo is updated on pause, stop or completion.", Code: activityCodeReceived, HTTPStatus: http.StatusNoContent}
	}
	if event != "media.scrobble" && (item.ViewOffset <= 0 || item.Duration <= item.ViewOffset) {
		return siloPlaybackResult{Outcome: "Skipped: Plex sent no usable resume position.", Code: activityCodeSkipped, HTTPStatus: http.StatusNoContent}
	}
	id, err := s.resolveInboundMedia(ctx, state, item)
	if err != nil {
		code := activityCodeFailed
		if errors.Is(err, errInboundNoMatch) || errors.Is(err, errInboundAmbiguous) {
			code = activityCodeNoMatch
		} else if strings.HasPrefix(err.Error(), "skipped: ") {
			code = activityCodeSkipped
		}
		if code == activityCodeFailed {
			return siloPlaybackResult{Outcome: "Could not resolve Plex media before writing. A repeat delivery can be processed.", Code: code, Cause: err.Error(), HTTPStatus: http.StatusServiceUnavailable, Retryable: true}
		}
		return siloPlaybackResult{Outcome: "Skipped: " + strings.TrimPrefix(err.Error(), "skipped: ") + ".", Code: code, HTTPStatus: http.StatusNoContent}
	}
	if outcome, err := s.checkInboundSiloDestination(ctx, state, row, id, event, deduplicated); err != nil {
		return siloPlaybackResult{Outcome: "Could not verify the Silo destination before writing.", Cause: err.Error(), Code: activityCodeFailed, HTTPStatus: http.StatusServiceUnavailable, Retryable: true}
	} else if outcome != "" {
		return siloPlaybackResult{Outcome: outcome, Code: activityCodeSkipped, HTTPStatus: http.StatusNoContent}
	}
	var status int
	if event == "media.scrobble" {
		status, err = s.inboundSiloRequest(ctx, http.MethodPost, "/watched/"+url.PathEscape(id), row.WriteKey, row.ProfileID, nil, nil)
		if err == nil && status == http.StatusNoContent {
			return siloPlaybackResult{Outcome: "Marked as watched in Silo.", Code: activityCodeWatchedWritten, HTTPStatus: http.StatusNoContent}
		}
	} else {
		updatedAt := s.now().UTC()
		if len(observedAt) > 0 && !observedAt[0].IsZero() {
			updatedAt = observedAt[0].UTC()
		}
		var result struct {
			Items []struct {
				Status  string
				MediaID string `json:"media_item_id"`
			}
		}
		status, err = s.inboundSiloRequest(ctx, http.MethodPost, "/sync/progress", row.WriteKey, row.ProfileID, map[string]any{
			"items": []map[string]any{{"media_item_id": id, "position_ms": item.ViewOffset, "duration_ms": item.Duration, "updated_at": updatedAt.Format(time.RFC3339Nano)}},
		}, &result)
		if err == nil && status == http.StatusOK && len(result.Items) == 1 && result.Items[0].Status == "success" && result.Items[0].MediaID == id {
			// Silo's "success" includes merge and threshold no-ops, so this is
			// an accepted write rather than proof that the stored position moved.
			return siloPlaybackResult{Outcome: "Silo accepted the resume position; its merge or threshold rules may keep a newer position.", Code: activityCodeProgressWritten, HTTPStatus: http.StatusNoContent}
		}
		if err == nil && status == http.StatusOK && len(result.Items) == 1 {
			return siloPlaybackResult{Outcome: "Silo refused the resume position for this item.", Code: activityCodeWriteRefused, Cause: "Silo did not report success for the requested media item.", HTTPStatus: http.StatusBadGateway}
		}
	}
	if err != nil {
		if event == "media.scrobble" {
			watched, known, verifyErr := s.verifyInboundSiloWatchState(ctx, row, id)
			if verifyErr == nil && known {
				if watched {
					return siloPlaybackResult{Outcome: "Silo shows the media as watched after the write attempt.", Code: activityCodeWatchedWritten, HTTPStatus: http.StatusNoContent}
				}
				return siloPlaybackResult{Outcome: "Silo did not confirm the write and still shows the media unwatched; a retry is safe.", Code: activityCodeFailed, Cause: describeSiloTransportError(err), HTTPStatus: http.StatusBadGateway, Retryable: true}
			}
			return siloPlaybackResult{Outcome: "Silo did not confirm the write. Check the destination before replaying this event.", Code: activityCodeFailed, Cause: describeSiloTransportError(err), HTTPStatus: http.StatusBadGateway}
		}
		// A progress retry carries the same first-seen event time, so Silo's
		// last-write-wins merge makes it a no-op when the first request applied.
		return siloPlaybackResult{Outcome: "Silo did not confirm the resume position; a retry is safe.", Code: activityCodeFailed, Cause: describeSiloTransportError(err), HTTPStatus: http.StatusBadGateway, Retryable: true}
	}
	cause := "Silo answered HTTP " + strconv.Itoa(status) + "."
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		cause += " The write key or profile access was refused."
		return siloPlaybackResult{Outcome: "Silo refused access to the mapped profile.", Code: activityCodeWriteRefused, Cause: cause, HTTPStatus: http.StatusBadGateway, Retryable: true}
	case http.StatusNotFound:
		cause += " The item or profile was not found."
	}
	return siloPlaybackResult{Outcome: "Silo refused the write. Check the destination profile's access to this item.", Code: activityCodeWriteRefused, Cause: cause, HTTPStatus: http.StatusBadGateway}
}

// verifyInboundSiloWatchState reads the destination's played flag after an
// uncertain scrobble. known is false when the state cannot be proven; callers
// must then keep the event non-retryable rather than risk a duplicate play.
func (s *Server) verifyInboundSiloWatchState(ctx context.Context, row inboundMapping, mediaID string) (watched, known bool, err error) {
	var details struct {
		UserState struct {
			Played bool `json:"played"`
		} `json:"user_state"`
	}
	status, err := s.inboundSiloRequest(ctx, http.MethodGet, "/catalog/items/"+url.PathEscape(mediaID), row.WriteKey, row.ProfileID, nil, &details)
	if err != nil || status != http.StatusOK {
		return false, false, errors.New("could not verify the destination watch state")
	}
	return details.UserState.Played, true, nil
}

// errInboundNoMatch marks a Plex item that has no exact Silo catalog match.
var errInboundNoMatch = errors.New("skipped: no exact matching item in the Silo catalog")

// errInboundAmbiguous marks a Plex item that matches several Silo items.
var errInboundAmbiguous = errors.New("skipped: more than one Silo item matches this Plex media")

func (s *Server) resolveInboundMedia(ctx context.Context, state adminSyncState, item plexItem) (string, error) {
	owner := plexAccount{token: state.OwnerToken, url: state.ServerURL}
	if s.identity(ctx, &owner) != nil || owner.machineID != state.ServerID || owner.pmsToken == "" {
		return "", errors.New("failed to verify the connected Plex server")
	}
	ratingKey := item.RatingKey
	if item.Type == "episode" {
		ratingKey = item.GrandparentRatingKey
	}
	if _, err := strconv.ParseUint(ratingKey, 10, 64); err != nil {
		return "", errors.New("skipped: Plex did not supply a usable media identifier")
	}
	var metadata plexContainer
	if err := s.request(ctx, http.MethodGet, owner.url+"/library/metadata/"+ratingKey, owner.pmsToken, url.Values{"includeGuids": {"1"}}, nil, &metadata); err != nil || len(metadata.MediaContainer.Metadata) != 1 {
		return "", errors.New("failed to read the media identifiers from Plex")
	}
	media := metadata.MediaContainer.Metadata[0]
	expectedType := item.Type
	if expectedType == "episode" {
		expectedType = "show"
	}
	if media.Type != expectedType || media.RatingKey != ratingKey {
		return "", errors.New("skipped: Plex returned a different media item")
	}
	ids, conflict := strictPlexExternalIDs(media.GUID, media.GUIDs)
	if conflict {
		return "", errors.New("skipped: Plex returned contradictory external media identifiers")
	}
	found := ""
	for provider, id := range ids.asMap() {
		candidate := item.Type + "-" + provider + "-" + id
		if item.Type == "episode" {
			if item.ParentIndex < 0 || item.Index < 1 {
				return "", errors.New("skipped: Plex did not supply an episode number")
			}
			candidate += "-" + strconv.Itoa(item.ParentIndex) + "-" + strconv.Itoa(item.Index)
		}
		matches, err := s.adminCatalogItems(ctx, candidate)
		if err != nil {
			return "", errors.New("failed to search the Silo catalog")
		}
		for _, match := range matches {
			if match.ContentID != candidate || match.Type != item.Type {
				continue
			}
			if found != "" && found != candidate {
				return "", errInboundAmbiguous
			}
			found = candidate
		}
	}
	if found == "" {
		return "", errInboundNoMatch
	}
	return found, nil
}

func (s *Server) checkInboundSiloDestination(ctx context.Context, state adminSyncState, row inboundMapping, mediaID, event string, deduplicated bool) (string, error) {
	if row.WriteKeyOrigin != "" && row.WriteKeyOrigin != s.configuredSiloAPIOrigin() {
		return "", errors.New("the mapped key belongs to a different Silo API origin; save the incoming mapping again")
	}
	if s.configuredSiloAPIKey() != "" || state.SiloAPIKey != "" {
		query := map[string]string{"user_id": row.SiloID, "limit": "200"}
		cursors := make(map[string]bool)
		for {
			body, _, status, err := s.proxyAdminSiloAPI(ctx, "/admin/sessions", query)
			if err != nil || status != http.StatusOK {
				return "", errors.New("could not list active Silo playback sessions")
			}
			var page struct {
				Items []struct {
					UserID    string `json:"user_id"`
					ProfileID string `json:"profile_id"`
					MediaID   string `json:"media_item_id"`
				} `json:"items"`
				Page struct {
					Next string `json:"next_cursor"`
					More bool   `json:"has_more"`
				} `json:"page"`
			}
			if json.Unmarshal(body, &page) != nil || page.Items == nil {
				return "", errors.New("invalid playback session list returned by Silo")
			}
			for _, session := range page.Items {
				if session.UserID == row.SiloID && session.ProfileID == row.ProfileID && session.MediaID == mediaID {
					return "Skipped: this media has an active session on the destination Silo profile.", nil
				}
			}
			if page.Page.Next == "" && !page.Page.More {
				break
			}
			if page.Page.Next == "" || cursors[page.Page.Next] || len(cursors) >= 20 {
				return "", errors.New("incomplete playback session list returned by Silo")
			}
			cursors[page.Page.Next] = true
			query["cursor"] = page.Page.Next
		}
	}
	var details struct {
		UserState struct {
			Played bool `json:"played"`
		} `json:"user_state"`
	}
	status, err := s.inboundSiloRequest(ctx, http.MethodGet, "/catalog/items/"+url.PathEscape(mediaID), row.WriteKey, row.ProfileID, nil, &details)
	if err != nil || status >= http.StatusInternalServerError || status == http.StatusTooManyRequests {
		return "", errors.New("could not read the destination media state in Silo")
	}
	if status != http.StatusOK {
		// A watch key that cannot read the catalog, or an item the profile
		// cannot see, must not block the write itself: the write endpoint is
		// the authority on permissions. Older keys were created with only
		// watch:write, so this keeps them working while new keys can verify.
		s.logger.WarnContext(ctx, "Silo destination state could not be verified; proceeding with the write",
			"component", "silo_api", "operation", "verify_destination", "http_status", status,
			"plex_rating_key", mediaID, "silo_profile_id", row.ProfileID)
		return "", nil
	}
	// A played item can be watched again. Progress must always be allowed to
	// move, and a scrobble covered by a per-session receipt is a new playback
	// rather than a retry of the previous one. The played flag alone only
	// protects undeduplicated scrobbles from creating duplicate history.
	if details.UserState.Played && event == "media.scrobble" && !deduplicated {
		return "Skipped: the destination Silo profile already marked this media as watched.", nil
	}
	return "", nil
}
