package provider

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const plexInboundPath = "/plex-sync/webhook"
const siloReceiverPath = "/api/v2/webhook-sync/webhooks/"
const maxPlexDeliveryBytes = 4 << 20

var receiverTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

func (s *Server) receivePlexInbound(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	s.adminWrites.Lock()
	defer s.adminWrites.Unlock()
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusServiceUnavailable}
	}
	token := req.GetQuery().GetFields()["key"].GetStringValue()
	if state.Inbound.Secret == "" || subtle.ConstantTimeCompare([]byte(token), []byte(state.Inbound.Secret)) != 1 {
		s.logger.WarnContext(ctx, "Plex webhook rejected", "component", "webhook", "operation", "authenticate_delivery", "reason", "invalid_receiver_secret")
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNotFound}
	}
	s.noteInboundDelivery(ctx)
	if !state.Inbound.Enabled || state.ServerID == "" || state.OwnerToken == "" {
		s.logger.DebugContext(ctx, "Plex webhook ignored", "component", "webhook", "operation", "validate_delivery", "reason", "incoming_sync_disabled_or_unconfigured")
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
	}
	if len(req.GetBody()) > maxPlexDeliveryBytes {
		s.logger.WarnContext(ctx, "Plex webhook payload rejected", "component", "webhook", "reason", "payload_too_large", "payload_bytes", len(req.GetBody()), "limit_bytes", maxPlexDeliveryBytes)
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusRequestEntityTooLarge}
	}
	var contentType string
	for name, value := range req.GetHeaders() {
		if strings.EqualFold(name, "Content-Type") {
			contentType = value
		}
	}
	kind, params, err := mime.ParseMediaType(contentType)
	if err != nil || kind != "multipart/form-data" || params["boundary"] == "" {
		s.logger.WarnContext(ctx, "Plex webhook payload rejected", "component", "webhook", "reason", "invalid_content_type")
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusBadRequest}
	}
	reader := multipart.NewReader(bytes.NewReader(req.GetBody()), params["boundary"])
	for {
		part, err := reader.NextPart()
		if err != nil {
			s.logger.WarnContext(ctx, "Plex webhook payload rejected", "component", "webhook", "reason", "invalid_multipart_body")
			return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusBadRequest}
		}
		if part.FormName() != "payload" {
			continue
		}
		payload, err := io.ReadAll(io.LimitReader(part, 512<<10))
		if err != nil {
			return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusBadRequest}
		}
		return s.routePlexInbound(ctx, state, payload)
	}
}

// noteInboundDelivery records that Plex reached the webhook URL. It is
// written at most once a minute so a busy server does not churn state.
func (s *Server) noteInboundDelivery(ctx context.Context) {
	now := s.now().UTC()
	_ = s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		if last := state.Inbound.LastDeliveryAt; last != nil && now.Sub(*last) < time.Minute && now.After(*last) {
			return nil
		}
		state.Inbound.LastDeliveryAt = &now
		return nil
	})
}

// inboundActivity describes one Plex delivery with the identifiers the admin
// page needs to name both sides and open the right screen.
func inboundActivity(at time.Time, plexID, plexName string, item plexItem) activityEntry {
	activity := activityEntry{
		At: at, Direction: "Plex → Silo", EventType: "plex_webhook",
		PlexAccount: plexName, PlexAccountID: plexID, Media: item.Title, MediaType: item.Type, PlexRatingKey: item.RatingKey,
	}
	if activity.PlexAccount == "" {
		activity.PlexAccount = "Plex account " + plexID
	}
	if item.Type == "episode" {
		activity.SeriesTitle = item.GrandparentTitle
		season, episode := item.ParentIndex, item.Index
		activity.SeasonNumber, activity.EpisodeNumber = &season, &episode
	}
	return activity
}

func (s *Server) routePlexInbound(ctx context.Context, state adminSyncState, payload []byte) *pluginv1.HandleHTTPResponse {
	started := time.Now()
	defer func() {
		s.logger.DebugContext(ctx, "Plex webhook processed", "component", "webhook", "operation", "route_delivery", "payload_bytes", len(payload), "duration_ms", time.Since(started).Milliseconds())
	}()
	var event struct {
		plexPlaybackSessionID
		Timestamp int64 `json:"timestamp"`
		Event     string
		Server    struct{ UUID string }
		Player    struct{ UUID, MachineIdentifier string }
		Account   struct {
			ID    int64
			Title string
		}
		Metadata struct {
			plexItem
			plexPlaybackSessionID
		}
	}
	if json.Unmarshal(payload, &event) != nil || event.Event == "" {
		s.logger.WarnContext(ctx, "Plex webhook payload could not be interpreted", "component", "webhook", "reason", "invalid_payload", "payload_bytes", len(payload))
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusBadRequest}
	}
	s.logger.DebugContext(ctx, "Plex webhook normalized", "component", "webhook", "operation", "normalize_delivery", "event_type", event.Event, "plex_account_id", event.Account.ID, "plex_rating_key", event.Metadata.RatingKey, "media_title", event.Metadata.Title, "media_type", event.Metadata.Type, "view_offset_ms", event.Metadata.ViewOffset, "duration_ms", event.Metadata.Duration, "event_timestamp", event.Timestamp, "session_id_present", event.plexPlaybackSessionID.value() != "")
	switch event.Event {
	case "media.play", "media.resume", "media.pause", "media.stop", "media.scrobble":
	default:
		s.logger.DebugContext(ctx, "Plex webhook ignored", "component", "webhook", "reason", "unsupported_event", "event_type", event.Event)
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
	}
	if event.Server.UUID != state.ServerID || (event.Metadata.Type != "movie" && event.Metadata.Type != "episode") {
		s.logger.DebugContext(ctx, "Plex webhook ignored", "component", "webhook", "reason", "server_or_media_type_mismatch", "event_server_id", event.Server.UUID, "configured_server_id", state.ServerID, "media_type", event.Metadata.Type)
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
	}
	if event.Account.ID <= 0 || event.Player.UUID == plexClientIdentifier || event.Player.MachineIdentifier == plexClientIdentifier {
		s.logger.DebugContext(ctx, "Plex webhook ignored", "component", "webhook", "reason", "invalid_account_or_plugin_player", "plex_account_id", event.Account.ID)
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
	}
	claimed, observedAt, err := s.claimInboundDelivery(ctx, payload)
	if err != nil {
		s.logger.ErrorContext(ctx, "Plex webhook delivery claim failed", "component", "webhook", "reason", "delivery_claim_failed", "error", safeDiagnosticCause(err.Error()))
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusServiceUnavailable}
	}
	if !claimed {
		s.logger.DebugContext(ctx, "Plex webhook duplicate ignored", "component", "webhook", "reason", "duplicate_delivery", "event_type", event.Event, "plex_account_id", event.Account.ID, "plex_rating_key", event.Metadata.RatingKey)
		return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
	}
	eventAt := observedAt
	if parsed, ok := plexWebhookTime(event.Timestamp); ok {
		eventAt = parsed
	}
	plexID := strconv.FormatInt(event.Account.ID, 10)
	activity := inboundActivity(s.now().UTC(), plexID, strings.TrimSpace(event.Account.Title), event.Metadata.plexItem)
	activity.Stage = event.Event
	var destination *inboundMapping
	for i := range state.Inbound.Rows {
		row := &state.Inbound.Rows[i]
		if row.PlexID != plexID && !slices.Contains(row.Aliases, plexID) {
			continue
		}
		if destination != nil {
			activity.Code = activityCodeSkipped
			activity.Outcome = "Skipped: this Plex webhook identity has multiple destinations."
			activity.DeduplicationKey = "inbound-ambiguous|" + plexID
			_ = s.recordAdminActivity(ctx, activity)
			return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
		}
		destination = row
	}
	if row := destination; row != nil {
		// Re-read state immediately before processing. Another API server may
		// have removed or re-keyed this mapping while the delivery was being
		// parsed, and the stale snapshot must not write to the old destination.
		fresh, stateErr := s.readAdminSyncState(ctx)
		if stateErr != nil {
			s.releaseInboundPayload(ctx, payload)
			return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusServiceUnavailable}
		}
		var currentRow *inboundMapping
		if fresh.Inbound.Enabled {
			for index := range fresh.Inbound.Rows {
				candidate := &fresh.Inbound.Rows[index]
				if candidate.PlexID != row.PlexID || candidate.SiloID != row.SiloID || candidate.ProfileID != row.ProfileID {
					continue
				}
				if candidate.PlexID != plexID && !slices.Contains(candidate.Aliases, plexID) {
					continue
				}
				if candidate.WriteKey == "" && candidate.Receiver == "" {
					continue
				}
				currentRow = candidate
				break
			}
		}
		if currentRow == nil {
			activity.Code = activityCodeSkipped
			activity.Outcome = "Skipped: the Plex account mapping changed or incoming sync was disabled during this delivery."
			activity.DeduplicationKey = "inbound-mapping-changed|" + plexID
			_ = s.recordAdminActivity(ctx, activity)
			return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
		}
		row = currentRow
		state = fresh
		activity.PlexAccountID = row.PlexID
		activity.UserID, activity.ProfileID = row.SiloID, row.ProfileID
		activity.User, activity.Profile = "Silo account "+row.SiloID, row.ProfileID
		var completionReceipt, stopReceipt []byte
		sessionID := event.plexPlaybackSessionID.value()
		if sessionID == "" {
			sessionID = event.Metadata.plexPlaybackSessionID.value()
		}
		if row.WriteKey != "" && sessionID != "" && event.Metadata.RatingKey != "" {
			playerID := event.Player.MachineIdentifier
			if playerID == "" {
				playerID = event.Player.UUID
			}
			sessionKey := []string{state.ServerID, row.PlexID, row.SiloID, row.ProfileID, event.Metadata.RatingKey, playerID, sessionID}
			cycleKey := inboundPayloadDigest([]byte(strings.Join(sessionKey, "\x00")))
			if event.Timestamp > 0 {
				cycle := state.InboundCycles[cycleKey]
				// Plex timestamps have one-second precision. Equal timestamps can
				// belong to distinct events in the same playback cycle (for example,
				// pause followed by scrobble); exact redeliveries are already handled
				// by the payload receipt above.
				if event.Timestamp < cycle.LastTimestamp {
					s.logger.DebugContext(ctx, "Plex webhook event ignored", "component", "webhook", "reason", "stale_event_timestamp", "event_type", event.Event, "event_timestamp", event.Timestamp, "last_timestamp", cycle.LastTimestamp, "plex_account_id", event.Account.ID, "plex_rating_key", event.Metadata.RatingKey)
					return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
				}
				if event.Event == "media.play" && cycle.StartTimestamp < event.Timestamp {
					cycle.StartTimestamp = event.Timestamp
				}
				sessionKey = append(sessionKey, strconv.FormatInt(cycle.StartTimestamp, 10))
				cycle.LastTimestamp = event.Timestamp
				defer func() {
					// Retryable deliveries release their payload claim.
					if claimed, _ := s.hasInboundPayload(ctx, payload); !claimed {
						return
					}
					_ = s.updateAdminSyncState(ctx, func(current *adminSyncState) error {
						if current.InboundCycles == nil {
							current.InboundCycles = make(map[string]inboundPlaybackCycle)
						}
						for key, stored := range current.InboundCycles {
							if s.now().Sub(stored.ObservedAt) > inboundReceiptWindow {
								delete(current.InboundCycles, key)
							}
						}
						if len(current.InboundCycles) < maxInboundReceipts || current.InboundCycles[cycleKey].LastTimestamp != 0 {
							cycle.ObservedAt = s.now().UTC()
							current.InboundCycles[cycleKey] = cycle
						}
						return nil
					})
				}()
			}
			completionReceipt, _ = json.Marshal(append([]string{"plex-session-completed"}, sessionKey...))
			stopReceipt, _ = json.Marshal(append([]string{"plex-session-stopped"}, sessionKey...))
		}
		if event.Event == "media.pause" || event.Event == "media.stop" {
			terminal, err := s.hasInboundPayload(ctx, completionReceipt, stopReceipt)
			if err != nil {
				s.releaseInboundPayload(ctx, payload)
				return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusServiceUnavailable}
			}
			if terminal {
				activity.Code = activityCodeSkipped
				activity.Outcome = "Skipped: this Plex session has already ended."
				_ = s.recordAdminActivity(ctx, activity)
				return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
			}
		}
		if event.Event == "media.scrobble" && completionReceipt != nil {
			first, _, err := s.claimInboundReceipt(ctx, completionReceipt, true)
			if err != nil {
				s.releaseInboundPayload(ctx, payload)
				return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusServiceUnavailable}
			}
			if !first {
				s.logger.DebugContext(ctx, "Plex webhook event ignored", "component", "webhook", "reason", "completion_receipt_already_claimed", "event_type", event.Event, "plex_account_id", event.Account.ID, "plex_rating_key", event.Metadata.RatingKey)
				return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
			}
		}
		status := http.StatusNoContent
		retryable := false
		if event.Event == "media.resume" {
			activity.Outcome, activity.Code = "Playback resumed in Plex.", activityCodeReceived
		} else if row.WriteKey != "" {
			if (event.Event == "media.pause" || event.Event == "media.stop") && (event.Metadata.ViewOffset <= 0 || event.Metadata.Duration <= event.Metadata.ViewOffset) {
				playerID := event.Player.UUID
				if event.Player.MachineIdentifier != "" {
					playerID = event.Player.MachineIdentifier
				}
				s.recoverInboundPlexPosition(ctx, state, event.Account.ID, playerID, event.Event, sessionID, &event.Metadata.plexItem)
			}
			result := s.writePlexPlaybackToSilo(ctx, state, *row, event.Event, event.Metadata.plexItem, completionReceipt != nil, eventAt)
			activity.Outcome, activity.Code, activity.Cause = result.Outcome, result.Code, result.Cause
			status = result.HTTPStatus
			retryable = result.Retryable
		} else if err := s.forwardPlexInbound(ctx, row.Receiver, payload); err != nil {
			activity.Outcome, activity.Code = "Failed to reach the Silo receiver. Check the destination webhook.", activityCodeFailed
			status = http.StatusBadGateway
			// The delivery did not reach Silo, so its deduplication claim must
			// be released. Otherwise Plex's retry would be treated as an
			// already-processed duplicate and the event would be lost.
			retryable = receiverTokenPattern.MatchString(row.Receiver)
		} else {
			activity.Outcome, activity.Code = "Forwarded to Silo", activityCodeReceived
		}
		if event.Event == "media.stop" && stopReceipt != nil && status == http.StatusNoContent && activity.Code == activityCodeProgressWritten {
			_, _, _ = s.claimInboundReceipt(ctx, stopReceipt, true)
		}
		if event.Event == "media.scrobble" && completionReceipt != nil && (retryable || activity.Code == activityCodeSkipped || activity.Code == activityCodeNoMatch) {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			s.releaseInboundPayload(cleanupCtx, completionReceipt)
			cancel()
		}
		if retryable {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			s.releaseInboundPayload(cleanupCtx, payload)
			cancel()
		}
		activity.Result = activity.Outcome
		_ = s.recordAdminActivity(ctx, activity)
		return &pluginv1.HandleHTTPResponse{StatusCode: int32(status)}
	}
	// One row per unmapped account and title, so repeated events update it.
	activity.Code = activityCodeUnmappedAccount
	activity.Outcome = "Skipped: this Plex account is not mapped to a Silo profile."
	activity.Result = activity.Outcome
	activity.DeduplicationKey = "inbound-unmapped|" + plexID + "|" + event.Metadata.RatingKey
	_ = s.recordAdminActivity(ctx, activity)
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusNoContent}
}

// plexWebhookTime accepts Plex's documented seconds timestamp and tolerates
// millisecond, microsecond or nanosecond values some servers send. A zero
// timestamp means Plex supplied no event time.
func plexWebhookTime(timestamp int64) (time.Time, bool) {
	if timestamp <= 0 {
		return time.Time{}, false
	}
	switch {
	case timestamp < 1_000_000_000_000:
		return time.Unix(timestamp, 0).UTC(), true
	case timestamp < 1_000_000_000_000_000:
		return time.UnixMilli(timestamp).UTC(), true
	case timestamp < 1_000_000_000_000_000_000:
		return time.UnixMicro(timestamp).UTC(), true
	default:
		return time.Unix(0, timestamp).UTC(), true
	}
}

type plexPlaybackSessionID struct {
	PlaySessionID json.RawMessage `json:"playSessionId"`
	SessionID     json.RawMessage `json:"sessionId"`
	SessionKey    json.RawMessage `json:"sessionKey"`
}

func (id plexPlaybackSessionID) value() string {
	for _, field := range []json.RawMessage{id.PlaySessionID, id.SessionID, id.SessionKey} {
		var value string
		if json.Unmarshal(field, &value) != nil {
			var number json.Number
			if json.Unmarshal(field, &number) != nil {
				continue
			}
			value = number.String()
		}
		value = strings.TrimSpace(value)
		if value != "" && len(value) <= 256 {
			return value
		}
	}
	return ""
}
