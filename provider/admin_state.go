package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

const adminSyncStateKey = "plex_admin_sync_v1"

// Silo's instance-state store rejects values larger than 256 KiB. Keep the
// encoded envelope at that boundary and trim live-session bookkeeping and
// replay bookkeeping when it is exceeded.
const adminSyncStateLimit = 256 << 10

var errAdminStateTooLarge = errors.New("plugin state exceeds the 256 KiB host limit after trimming live-session bookkeeping")

// syncConfiguration is the durable administrator configuration. Its fields
// stay anonymous in adminSyncState so existing installations keep decoding the
// same flat JSON object.
type syncConfiguration struct {
	OwnerUUID         string              `json:"owner_uuid,omitempty"`
	OwnerToken        string              `json:"owner_token,omitempty"`
	SiloAPIKey        string              `json:"silo_api_key,omitempty"`
	ServerURL         string              `json:"server_url,omitempty"`
	ServerName        string              `json:"server_name,omitempty"`
	ServerID          string              `json:"server_id,omitempty"`
	MappingReview     bool                `json:"mapping_review,omitempty"`
	SettingsRevision  int                 `json:"settings_revision,omitempty"`
	Mappings          []outboundMapping   `json:"mappings,omitempty"`
	Profiles          []siloProfile       `json:"profiles,omitempty"`
	Inbound           plexInboundSettings `json:"plex_inbound"`
	ExportEnabled     *bool               `json:"export_enabled,omitempty"`
	DryRun            bool                `json:"dry_run,omitempty"`
	UseFirstPlexMatch bool                `json:"use_first_plex_match,omitempty"`
	// WatchSyncKeys holds the hashed API keys Silo's native watch-sync
	// connection uses to reach one mapped Plex account. The raw key is shown
	// once and never persisted.
	WatchSyncKeys map[string]watchSyncKey `json:"watch_sync_keys,omitempty"`
}

// syncRuntime holds deduplication, retry and live-sync bookkeeping. It is
// persisted with the configuration but is never administrator-editable.
type syncRuntime struct {
	InboundKeyRevocationOrigins  map[string]string `json:"inbound_key_revocation_origins,omitempty"`
	PendingInboundKeyRevocations []string          `json:"pending_inbound_key_revocations,omitempty"`
	InboundRevocationError       string            `json:"inbound_revocation_error,omitempty"`
	LastSeq                      map[string]int64  `json:"last_seq,omitempty"`
	// Positions remembers the last playback position seen for a session, so a
	// stop event that carries no live session still gets a resume write.
	Positions               map[string]float64              `json:"positions,omitempty"`
	Pending                 map[string]pendingPlayback      `json:"pending,omitempty"`
	InboundCycles           map[string]inboundPlaybackCycle `json:"inbound_cycles,omitempty"`
	InboundTerminalReceipts []inboundWebhookReceipt         `json:"inbound_terminal_receipts,omitempty"`
	InboundReceipts         []inboundWebhookReceipt         `json:"inbound_receipts,omitempty"`
	// InboundObservedAt remembers when an exact Plex payload was first seen.
	// A retry after a failed forward reuses it as Silo's event time, so an
	// old resume position cannot overwrite newer progress.
	InboundObservedAt  map[string]time.Time              `json:"inbound_observed_at,omitempty"`
	RemoteStateImports map[string]watchSyncImportSummary `json:"remote_state_imports,omitempty"`
}

// syncStatus contains derived counters and the last observed connection state.
// It is not configuration and must not drive synchronization decisions.
type syncStatus struct {
	Status         string          `json:"status,omitempty"`
	LastWriteAt    *time.Time      `json:"last_write_at,omitempty"`
	Activity       []activityEntry `json:"activity,omitempty"`
	EventsReceived int64           `json:"events_received,omitempty"`
	EventsApplied  int64           `json:"events_applied,omitempty"`
	EventsSkipped  int64           `json:"events_skipped,omitempty"`
	LastEventAt    *time.Time      `json:"last_event_at,omitempty"`
	LastSkipReason string          `json:"last_skip_reason,omitempty"`
	// ConnectionCheckedAt is the last time the saved Plex authorization was
	// proven to reach the selected server. Older installations have none.
	ConnectionCheckedAt *time.Time `json:"connection_checked_at,omitempty"`
	ConnectionError     string     `json:"connection_error,omitempty"`
}

// adminSyncState is the plugin's persisted state envelope. The embedded groups
// keep configuration, runtime bookkeeping and derived status distinct while
// preserving the flat JSON contract used by existing installations.
type adminSyncState struct {
	syncConfiguration
	syncRuntime
	syncStatus
}

type inboundPlaybackCycle struct {
	StartTimestamp int64     `json:"start"`
	LastTimestamp  int64     `json:"last"`
	ObservedAt     time.Time `json:"observed_at"`
}

type inboundWebhookReceipt struct {
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

const (
	inboundReceiptWindow = 24 * time.Hour
	maxInboundReceipts   = 512
)

// claimInboundDelivery claims a Plex payload and returns the first time this
// exact delivery was observed. A retry after a failed forward reuses that
// time as Silo's event_at, so an old resume position cannot overwrite newer
// progress written while the retry was pending.
func (s *Server) claimInboundDelivery(ctx context.Context, payload []byte) (bool, time.Time, error) {
	return s.claimInboundReceipt(ctx, payload, false)
}

func (s *Server) claimInboundReceipt(ctx context.Context, payload []byte, terminal bool) (bool, time.Time, error) {
	digest := inboundPayloadDigest(payload)
	claimed := false
	now := s.now().UTC()
	observedAt := now
	err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		claimed = false
		if !terminal {
			if state.InboundObservedAt == nil {
				state.InboundObservedAt = map[string]time.Time{}
			}
			if at, ok := state.InboundObservedAt[digest]; ok && !now.Before(at) && now.Sub(at) <= inboundReceiptWindow {
				observedAt = at
			} else {
				state.InboundObservedAt[digest] = now
			}
		}
		receipts := &state.InboundReceipts
		if terminal {
			receipts = &state.InboundTerminalReceipts
			for _, receipt := range state.InboundReceipts {
				if receipt.Digest == digest && !now.Before(receipt.At) && now.Sub(receipt.At) <= inboundReceiptWindow {
					return nil
				}
			}
		}
		active := (*receipts)[:0]
		for _, receipt := range *receipts {
			if now.Sub(receipt.At) <= inboundReceiptWindow && !now.Before(receipt.At) {
				active = append(active, receipt)
			}
		}
		*receipts = active
		for _, receipt := range active {
			if receipt.Digest == digest {
				return nil
			}
		}
		*receipts = append(*receipts, inboundWebhookReceipt{Digest: digest, At: now})
		if len(*receipts) > maxInboundReceipts {
			*receipts = append([]inboundWebhookReceipt(nil), (*receipts)[len(*receipts)-maxInboundReceipts:]...)
		}
		claimed = true
		for key, at := range state.InboundObservedAt {
			if now.Sub(at) > inboundReceiptWindow || now.Before(at) {
				delete(state.InboundObservedAt, key)
			}
		}
		for len(state.InboundObservedAt) > maxInboundReceipts {
			oldestKey := ""
			var oldest time.Time
			for key, at := range state.InboundObservedAt {
				if oldestKey == "" || at.Before(oldest) {
					oldestKey, oldest = key, at
				}
			}
			delete(state.InboundObservedAt, oldestKey)
		}
		return nil
	})
	return claimed, observedAt, err
}

func (s *Server) releaseInboundPayload(ctx context.Context, payload []byte) {
	digest := inboundPayloadDigest(payload)
	_ = s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		for _, receipts := range []*[]inboundWebhookReceipt{&state.InboundReceipts, &state.InboundTerminalReceipts} {
			remaining := (*receipts)[:0]
			for _, receipt := range *receipts {
				if receipt.Digest != digest {
					remaining = append(remaining, receipt)
				}
			}
			*receipts = remaining
		}
		return nil
	})
}

func (s *Server) hasInboundPayload(ctx context.Context, payloads ...[]byte) (bool, error) {
	digests := make(map[string]bool, len(payloads))
	for _, payload := range payloads {
		if payload != nil {
			digests[inboundPayloadDigest(payload)] = true
		}
	}
	if len(digests) == 0 {
		return false, nil
	}
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	for _, receipts := range [][]inboundWebhookReceipt{state.InboundReceipts, state.InboundTerminalReceipts} {
		for _, receipt := range receipts {
			if digests[receipt.Digest] && !now.Before(receipt.At) && now.Sub(receipt.At) <= inboundReceiptWindow {
				return true, nil
			}
		}
	}
	return false, nil
}

func inboundPayloadDigest(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

type pendingPlayback struct {
	EventID string `json:"event_id"`
	Since   int64  `json:"since"`
}

func (s *Server) readAdminSyncState(ctx context.Context) (adminSyncState, error) {
	started := time.Now()
	host := s.host()
	if host == nil {
		err := errors.New("host state service unavailable")
		s.logger.ErrorContext(ctx, "Plugin state service is unavailable", "component", "persistence", "operation", "read_instance_state", "reason", "host_state_unavailable", "error", err.Error())
		return adminSyncState{}, err
	}
	data, found, err := host.ReadInstanceState(ctx, adminSyncStateKey)
	if err != nil {
		s.logger.ErrorContext(ctx, "Plugin state read failed", "component", "persistence", "operation", "read_instance_state", "state_key", adminSyncStateKey, "duration_ms", time.Since(started).Milliseconds(), "error", safeDiagnosticCause(err.Error()))
		return adminSyncState{}, err
	}
	state, err := s.decodeAdminSyncState(data, found)
	if err != nil {
		s.logger.ErrorContext(ctx, "Plugin state could not be decoded", "component", "persistence", "operation", "decode_instance_state", "state_key", adminSyncStateKey, "state_bytes", len(data), "error", err.Error())
		return adminSyncState{}, err
	}
	if s.logger.Enabled(ctx, slog.LevelDebug) {
		s.logger.DebugContext(ctx, "Plugin state read completed", "component", "persistence", "operation", "read_instance_state", "state_key", adminSyncStateKey, "state_found", found, "state_bytes", len(data), "duration_ms", time.Since(started).Milliseconds())
	}
	return state, nil
}

func (s *Server) decodeAdminSyncState(data []byte, found bool) (adminSyncState, error) {
	var state adminSyncState
	if found {
		if err := json.Unmarshal(data, &state); err != nil {
			return adminSyncState{}, errors.New("stored plugin state is invalid")
		}
	} else {
		// A fresh installation must not start writing to Plex before the
		// administrator explicitly enables the Silo → Plex direction. Older
		// installations have a stored state without this field and keep their
		// previous default-on behavior.
		disabled := false
		state.ExportEnabled = &disabled
	}
	if state.LastSeq == nil {
		state.LastSeq = map[string]int64{}
	}
	if state.Positions == nil {
		state.Positions = map[string]float64{}
	}
	if state.Pending == nil {
		state.Pending = map[string]pendingPlayback{}
	}
	if state.ServerURL == "" {
		s.globalMu.RLock()
		state.ServerURL = s.serverURL
		s.globalMu.RUnlock()
	}
	return state, nil
}

func (s *Server) updateAdminSyncState(ctx context.Context, update func(*adminSyncState) error) error {
	started := time.Now()
	host := s.host()
	if host == nil {
		err := errors.New("host state service unavailable")
		s.logger.ErrorContext(ctx, "Plugin state service is unavailable", "component", "persistence", "operation", "update_instance_state", "reason", "host_state_unavailable", "error", err.Error())
		return err
	}
	stateBytes := 0
	trimmedEntries := 0
	err := host.UpdateInstanceState(ctx, adminSyncStateKey, func(current []byte, found bool) ([]byte, error) {
		state, err := s.decodeAdminSyncState(current, found)
		if err != nil {
			return nil, err
		}
		if err := update(&state); err != nil {
			return nil, err
		}
		encoded, dropped, err := trimAdminState(&state)
		stateBytes = len(encoded)
		trimmedEntries = dropped
		if errors.Is(err, errAdminStateTooLarge) {
			return nil, fmt.Errorf("%w (%d bytes encoded)", err, len(encoded))
		}
		return encoded, err
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "Plugin state update failed", "component", "persistence", "operation", "update_instance_state", "state_key", adminSyncStateKey, "state_bytes", stateBytes, "duration_ms", time.Since(started).Milliseconds(), "error", safeDiagnosticCause(err.Error()))
		return err
	}
	if trimmedEntries > 0 {
		s.logger.WarnContext(ctx, "Plugin state trimmed to fit host storage", "component", "persistence", "operation", "update_instance_state", "state_key", adminSyncStateKey, "state_bytes", stateBytes, "limit_bytes", adminSyncStateLimit, "trimmed_entries", trimmedEntries)
	}
	if s.logger.Enabled(ctx, slog.LevelDebug) {
		s.logger.DebugContext(ctx, "Plugin state update completed", "component", "persistence", "operation", "update_instance_state", "state_key", adminSyncStateKey, "state_bytes", stateBytes, "duration_ms", time.Since(started).Milliseconds())
	}
	return nil
}

// trimAdminState drops the oldest live-session bookkeeping until the encoded state fits Silo's 256 KiB
// instance-state value limit. Configuration, mappings and inbound delivery
// receipts are never dropped: they are required for correct ownership and
// deduplication.
func trimAdminState(state *adminSyncState) (encoded []byte, dropped int, err error) {
	encoded, err = json.Marshal(state)
	if err != nil {
		return nil, 0, err
	}
	if len(encoded) <= adminSyncStateLimit {
		return encoded, 0, nil
	}
	type keyedSeq struct {
		key string
		seq int64
	}
	tracked := make([]keyedSeq, 0, len(state.LastSeq))
	for key, seq := range state.LastSeq {
		tracked = append(tracked, keyedSeq{key: key, seq: seq})
	}
	sort.Slice(tracked, func(i, j int) bool {
		if tracked[i].seq != tracked[j].seq {
			return tracked[i].seq < tracked[j].seq
		}
		return tracked[i].key < tracked[j].key
	})
	untracked := make([]string, 0, len(state.Positions))
	for key := range state.Positions {
		if _, ok := state.LastSeq[key]; !ok {
			untracked = append(untracked, key)
		}
	}
	sort.Strings(untracked)
	keys := make([]string, 0, len(tracked)+len(untracked))
	for _, entry := range tracked {
		keys = append(keys, entry.key)
	}
	keys = append(keys, untracked...)
	positionDropped := 0
	for len(encoded) > adminSyncStateLimit && positionDropped < len(keys) {
		excess := len(encoded) - adminSyncStateLimit
		// Tracked entries are roughly 40-90 bytes of JSON; a conservative
		// estimate frees more than the current excess in one pass.
		batch := excess/64 + 8
		if remaining := len(keys) - positionDropped; batch > remaining {
			batch = remaining
		}
		for _, key := range keys[positionDropped : positionDropped+batch] {
			delete(state.LastSeq, key)
			delete(state.Positions, key)
		}
		positionDropped += batch
		dropped += batch
		encoded, err = json.Marshal(state)
		if err != nil {
			return nil, dropped, err
		}
	}
	if len(encoded) > adminSyncStateLimit {
		return encoded, dropped, errAdminStateTooLarge
	}
	return encoded, dropped, nil
}
