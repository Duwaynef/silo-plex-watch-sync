package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestConfirmedReceiptsAreCompacted keeps a full shard writable without
// discarding the markers that prevent duplicate submissions.
func TestConfirmedReceiptsAreCompacted(t *testing.T) {
	receipts := map[string]historyReceiptStatus{
		"prepared": receiptPrepared, "sending": receiptSending, "accepted": receiptAccepted,
		"marked": "marked_watched", "verify": "needs_verification",
		"imported": "imported", "present": "already_present",
	}
	compactConfirmedReceipts(receipts)
	for _, status := range []historyReceiptStatus{receiptPrepared, receiptSending, receiptAccepted, "marked_watched", "needs_verification"} {
		found := false
		for _, current := range receipts {
			if current == status {
				found = true
			}
		}
		if !found {
			t.Fatalf("compaction dropped a marker with status %q: %v", status, receipts)
		}
	}
	for _, id := range []string{"imported", "present"} {
		if _, found := receipts[id]; found {
			t.Fatalf("confirmed receipt %q survived compaction", id)
		}
	}
}

// TestReceiptShardFailsClosed proves the
// saturation path: when a shard is full of markers that cannot be re-proven
// from Plex history, the plugin refuses the new write instead of evicting one
// and risking a duplicate. The stored shard must remain unchanged.
func TestReceiptShardFailsClosed(t *testing.T) {
	s, host, _ := newLiveServer(t)
	key := "receipt-saturation"
	shard, _ := historyReceiptLocation(key)
	full := map[string]historyReceiptStatus{}
	for index := 0; index < 4000; index++ {
		full[fmt.Sprintf("%064x", index)] = receiptPrepared
	}
	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= receiptShardLimit {
		t.Fatalf("fixture is %d bytes, want more than %d", len(data), receiptShardLimit)
	}
	host.mu.Lock()
	host.values[shard] = data
	host.vers[shard] = 1
	host.mu.Unlock()

	err = s.saveHistoryReceipt(context.Background(), key, receiptPrepared, false)
	if err == nil || !strings.Contains(err.Error(), "storage is full") {
		t.Fatalf("save error = %v, want a fail-closed storage-full error", err)
	}
	stored, found, readErr := s.host().ReadInstanceState(context.Background(), shard)
	if readErr != nil || !found || string(stored) != string(data) {
		t.Fatalf("shard changed after a refused write: found=%v err=%v", found, readErr)
	}
}
