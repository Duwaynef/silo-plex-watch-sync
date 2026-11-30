package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const (
	watchSyncKeyPrefix = "plexws_"
	watchSyncKeyMax    = 200
)

var errWatchSyncKeyUnknown = errors.New("the Plex watch-sync key is unknown or was revoked")

// watchSyncKey records which mapped Plex account a Silo watch-sync connection
// targets. The map key is the SHA-256 of the raw connection key.
type watchSyncKey struct {
	UserID          string    `json:"user_id"`
	ProfileID       string    `json:"profile_id"`
	PlexAccountType string    `json:"plex_account_type,omitempty"`
	PlexAccountID   string    `json:"plex_account_id"`
	ServerID        string    `json:"server_id,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	LastExchangedAt time.Time `json:"last_exchanged_at,omitempty"`
	// ForceSnapshot is a one-shot nonce. ListRemoteState ignores the stored
	// cursor and returns a cursor carrying the nonce; it is cleared only once
	// the host sends that cursor back, i.e. after a successful import.
	ForceSnapshot string `json:"force_snapshot,omitempty"`
}

type watchSyncImportSummary struct {
	LastReadAt       time.Time `json:"last_read_at,omitempty"`
	WatchedItems     int       `json:"watched_items,omitempty"`
	ProgressItems    int       `json:"progress_items,omitempty"`
	Cursor           string    `json:"cursor,omitempty"`
	WatchedCursor    string    `json:"watched_cursor,omitempty"`
	ProgressCursor   string    `json:"progress_cursor,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
	SnapshotComplete bool      `json:"snapshot_complete,omitempty"`
}

func watchSyncKeyHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func sameWatchSyncMapping(key watchSyncKey, mapping outboundMapping) bool {
	kind := strings.TrimSpace(mapping.PlexAccountType)
	if kind == "" {
		kind = "shared"
	}
	keyKind := strings.TrimSpace(key.PlexAccountType)
	if keyKind == "" {
		keyKind = "shared"
	}
	return key.UserID == mapping.UserID &&
		key.ProfileID == mapping.ProfileID &&
		key.PlexAccountID == mapping.PlexAccountID &&
		keyKind == kind
}

func watchSyncKeyForMapping(state adminSyncState, mapping outboundMapping) (string, bool) {
	for hash, key := range state.WatchSyncKeys {
		if sameWatchSyncMapping(key, mapping) && watchSyncKeyServerMatches(state, key) {
			return hash, true
		}
	}
	return "", false
}

func watchSyncKeyServerMatches(state adminSyncState, key watchSyncKey) bool {
	return key.ServerID == "" || state.ServerID == "" || key.ServerID == state.ServerID
}

func watchSyncSummaryKey(key watchSyncKey) string {
	return watchSyncKeyHash("summary:" + watchSyncTraversalScope(key))
}

func (s *Server) markWatchSyncKeyExchanged(ctx context.Context, apiKey string, at time.Time) error {
	hash := watchSyncKeyHash(strings.TrimSpace(apiKey))
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		key, found := state.WatchSyncKeys[hash]
		if !found {
			return errWatchSyncKeyUnknown
		}
		key.LastExchangedAt = at.UTC()
		state.WatchSyncKeys[hash] = key
		return nil
	})
}

func (s *Server) recordWatchSyncImportSummary(ctx context.Context, key watchSyncKey, kind pluginv1.WatchSyncRemoteStateKind, summary watchSyncImportSummary) error {
	summaryKey := watchSyncSummaryKey(key)
	scope := watchSyncTraversalScope(key)
	return s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		active := false
		for _, current := range state.WatchSyncKeys {
			if watchSyncTraversalScope(current) == scope && watchSyncKeyServerMatches(*state, current) {
				active = true
				break
			}
		}
		if !active {
			return errWatchSyncKeyUnknown
		}
		if state.RemoteStateImports == nil {
			state.RemoteStateImports = make(map[string]watchSyncImportSummary)
		}
		previous := state.RemoteStateImports[summaryKey]
		cursor := summary.Cursor
		if summary.LastError != "" {
			summary.WatchedItems = previous.WatchedItems
			summary.ProgressItems = previous.ProgressItems
			summary.Cursor = previous.Cursor
			summary.WatchedCursor = previous.WatchedCursor
			summary.ProgressCursor = previous.ProgressCursor
			summary.SnapshotComplete = previous.SnapshotComplete
		} else {
			summary.Cursor = previous.Cursor
			if cursor != "" {
				summary.Cursor = cursor
			}
			summary.WatchedCursor = previous.WatchedCursor
			summary.ProgressCursor = previous.ProgressCursor
			if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED || kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED {
				summary.WatchedCursor = cursor
			} else {
				summary.WatchedItems = previous.WatchedItems
			}
			if kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_UNSPECIFIED || kind == pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS {
				summary.ProgressCursor = cursor
			} else {
				summary.ProgressItems = previous.ProgressItems
			}
		}
		state.RemoteStateImports[summaryKey] = summary
		return nil
	})
}

// pruneWatchSyncKeys removes credentials for profiles that no longer have an
// outgoing Plex mapping. A stale key must not keep writing after a mapping is
// removed.
func pruneWatchSyncKeys(state *adminSyncState) {
	for hash, key := range state.WatchSyncKeys {
		valid := watchSyncKeyServerMatches(*state, key)
		if valid {
			valid = false
			for _, mapping := range state.Mappings {
				if sameWatchSyncMapping(key, mapping) {
					valid = true
					break
				}
			}
		}
		if !valid {
			delete(state.WatchSyncKeys, hash)
		}
	}
	activeSummaries := make(map[string]struct{}, len(state.WatchSyncKeys))
	for _, key := range state.WatchSyncKeys {
		activeSummaries[watchSyncSummaryKey(key)] = struct{}{}
	}
	for summaryKey := range state.RemoteStateImports {
		if _, active := activeSummaries[summaryKey]; !active {
			delete(state.RemoteStateImports, summaryKey)
		}
	}
}

func (s *Server) issueWatchSyncKey(ctx context.Context, mapping outboundMapping, expectedRevision int) (string, int, error) {
	raw, err := randomConnectionScope()
	if err != nil {
		return "", 0, err
	}
	raw = watchSyncKeyPrefix + raw
	hash := watchSyncKeyHash(raw)
	kind := strings.TrimSpace(mapping.PlexAccountType)
	if kind == "" {
		kind = "shared"
	}
	revision := 0
	err = s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		if expectedRevision != 0 && state.SettingsRevision != expectedRevision {
			return errSettingsConflict
		}
		if state.WatchSyncKeys == nil {
			state.WatchSyncKeys = make(map[string]watchSyncKey)
		}
		for existing, key := range state.WatchSyncKeys {
			if sameWatchSyncMapping(key, mapping) {
				delete(state.WatchSyncKeys, existing)
			}
		}
		if len(state.WatchSyncKeys) >= watchSyncKeyMax {
			return errors.New("the watch-sync key limit has been reached")
		}
		state.WatchSyncKeys[hash] = watchSyncKey{
			UserID:          mapping.UserID,
			ProfileID:       mapping.ProfileID,
			PlexAccountType: kind,
			PlexAccountID:   mapping.PlexAccountID,
			ServerID:        state.ServerID,
			CreatedAt:       s.now().UTC(),
		}
		pruneWatchSyncKeys(state)
		state.SettingsRevision++
		revision = state.SettingsRevision
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	return raw, revision, nil
}

func (s *Server) revokeWatchSyncKey(ctx context.Context, mapping outboundMapping, expectedRevision int) (int, error) {
	revision := 0
	err := s.updateAdminSyncState(ctx, func(state *adminSyncState) error {
		if expectedRevision != 0 && state.SettingsRevision != expectedRevision {
			return errSettingsConflict
		}
		removed := false
		for hash, key := range state.WatchSyncKeys {
			if sameWatchSyncMapping(key, mapping) {
				delete(state.WatchSyncKeys, hash)
				removed = true
			}
		}
		pruneWatchSyncKeys(state)
		if removed {
			state.SettingsRevision++
		}
		revision = state.SettingsRevision
		return nil
	})
	return revision, err
}

// lookupWatchSyncKey resolves a raw key from a host RPC to the current mapping.
// It re-reads state on every call so a revoked key or removed mapping stops
// writes immediately.
func (s *Server) lookupWatchSyncKey(ctx context.Context, raw string) (adminSyncState, watchSyncKey, outboundMapping, error) {
	state, err := s.readAdminSyncState(ctx)
	if err != nil {
		return adminSyncState{}, watchSyncKey{}, outboundMapping{}, err
	}
	key, ok := state.WatchSyncKeys[watchSyncKeyHash(strings.TrimSpace(raw))]
	if !ok {
		return adminSyncState{}, watchSyncKey{}, outboundMapping{}, errWatchSyncKeyUnknown
	}
	for _, mapping := range state.Mappings {
		if sameWatchSyncMapping(key, mapping) && watchSyncKeyServerMatches(state, key) {
			return state, key, mapping, nil
		}
	}
	return adminSyncState{}, watchSyncKey{}, outboundMapping{}, errWatchSyncKeyUnknown
}
