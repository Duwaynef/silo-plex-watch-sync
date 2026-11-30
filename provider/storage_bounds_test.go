package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestAdminSyncStateHostLimit keeps the plugin's main state below
// Silo's 256 KiB instance-state value limit. Configuration and inbound
// delivery receipts are required for correctness and must survive trimming;
// only the oldest resume bookkeeping may be dropped.
func TestAdminSyncStateHostLimit(t *testing.T) {
	s := NewServer(nil)
	client, host := newTestHostClient(t)
	s.hostClient = client

	const entries = 4000
	now := time.Now().UTC()
	err := s.updateAdminSyncState(context.Background(), func(state *adminSyncState) error {
		state.OwnerToken = "owner-token"
		state.ServerURL = "https://plex.test"
		for i := 0; i < entries; i++ {
			key := fmt.Sprintf("user-%05d:profile-%05d:session-%08d", i, i, i)
			state.LastSeq[key] = int64(i)
			state.Positions[key] = float64(i)
		}
		state.InboundReceipts = []inboundWebhookReceipt{{Digest: strings.Repeat("a", 64), At: now}}
		return nil
	})
	if err != nil {
		t.Fatalf("update state: %v", err)
	}

	stored := host.values[adminSyncStateKey]
	if len(stored) > adminSyncStateLimit {
		t.Fatalf("stored state is %d bytes, want <= %d", len(stored), adminSyncStateLimit)
	}
	var got adminSyncState
	if err := json.Unmarshal(stored, &got); err != nil {
		t.Fatalf("decode stored state: %v", err)
	}
	if got.OwnerToken != "owner-token" || got.ServerURL != "https://plex.test" || len(got.InboundReceipts) != 1 {
		t.Fatalf("trimming dropped required state: owner=%q server=%q receipts=%d", got.OwnerToken, got.ServerURL, len(got.InboundReceipts))
	}
	if len(got.LastSeq) >= entries {
		t.Fatalf("resume bookkeeping was not trimmed: %d entries", len(got.LastSeq))
	}
	newest := fmt.Sprintf("user-%05d:profile-%05d:session-%08d", entries-1, entries-1, entries-1)
	if got.LastSeq[newest] != int64(entries-1) {
		t.Fatalf("newest session was trimmed instead of the oldest: %d", got.LastSeq[newest])
	}
	oldest := fmt.Sprintf("user-%05d:profile-%05d:session-%08d", 0, 0, 0)
	if _, ok := got.LastSeq[oldest]; ok {
		t.Fatal("oldest session was kept")
	}
}

func TestDiscoverJournalLimit(t *testing.T) {
	s := NewServer(nil)
	client, host := newTestHostClient(t)
	s.hostClient = client
	ctx := context.Background()

	key := "plex.discover.test"
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	state := discoverJournal{Pending: map[string]discoverOperation{}, Completed: map[string]int64{}}
	state.Pending["pending"] = discoverOperation{EventID: "pending", MediaKey: "media"}
	for i := 0; i < 5000; i++ {
		state.Completed[fmt.Sprintf("sig-%05d-%s", i, strings.Repeat("a", 40))] = base + int64(i)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= discoverJournalLimit {
		t.Fatalf("fixture is %d bytes, want more than %d", len(data), discoverJournalLimit)
	}

	if err := s.writeDiscoverJournal(ctx, key, state); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	stored := host.values[key]
	if len(stored) > discoverJournalLimit {
		t.Fatalf("stored journal is %d bytes, want <= %d", len(stored), discoverJournalLimit)
	}
	var got discoverJournal
	if err := json.Unmarshal(stored, &got); err != nil {
		t.Fatalf("decode journal: %v", err)
	}
	if _, ok := got.Pending["pending"]; !ok {
		t.Fatal("pending operation was dropped")
	}
	if len(got.Completed) >= 5000 {
		t.Fatalf("completed markers were not trimmed: %d", len(got.Completed))
	}
	newest := fmt.Sprintf("sig-%05d-%s", 4999, strings.Repeat("a", 40))
	if _, ok := got.Completed[newest]; !ok {
		t.Fatal("newest completed marker was trimmed")
	}
	oldest := fmt.Sprintf("sig-%05d-%s", 0, strings.Repeat("a", 40))
	if _, ok := got.Completed[oldest]; ok {
		t.Fatal("oldest completed marker was kept")
	}
}
