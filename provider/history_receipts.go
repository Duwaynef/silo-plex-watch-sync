package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

const receiptShardLimit = 240 << 10

type historyReceiptStatus string

const (
	receiptPrepared historyReceiptStatus = "prepared"
	receiptSending  historyReceiptStatus = "sending"
	receiptAccepted historyReceiptStatus = "accepted"
)

var errHistoryReserved = errors.New("a Plex history attempt already exists")

// Use 64 bounded keys to leave room for other installation state. Never evict
// a receipt automatically since delayed confirmation could then repeat a write.
func historyReceiptLocation(key string) (string, string) {
	sum := sha256.Sum256([]byte(key))
	return "plex.history.v1." + hex.EncodeToString([]byte{sum[0] & 63}), hex.EncodeToString(sum[:])
}

func (s *Server) readHistoryReceipt(ctx context.Context, key string) (historyReceiptStatus, error) {
	host := s.host()
	if host == nil {
		return "", errors.New("history receipt storage unavailable")
	}
	shard, id := historyReceiptLocation(key)
	data, found, err := host.ReadInstanceState(ctx, shard)
	if err != nil || !found {
		return "", err
	}
	var receipts map[string]historyReceiptStatus
	if err := json.Unmarshal(data, &receipts); err != nil {
		return "", errors.New("stored Plex history receipts are invalid")
	}
	return receipts[id], nil
}

func (s *Server) saveHistoryReceipt(ctx context.Context, key string, status historyReceiptStatus, reserve bool) error {
	host := s.host()
	if host == nil {
		return errors.New("history receipt storage unavailable")
	}
	shard, id := historyReceiptLocation(key)
	return host.UpdateInstanceState(ctx, shard, func(data []byte, found bool) ([]byte, error) {
		var receipts map[string]historyReceiptStatus
		if found {
			if err := json.Unmarshal(data, &receipts); err != nil {
				return nil, errors.New("stored Plex history receipts are invalid")
			}
		}
		if receipts == nil {
			receipts = make(map[string]historyReceiptStatus)
		}
		if reserve && receipts[id] != "" && receipts[id] != receiptPrepared {
			return nil, errHistoryReserved
		}
		if status == "" {
			delete(receipts, id)
		} else {
			receipts[id] = status
		}
		next, err := json.Marshal(receipts)
		if err != nil {
			return nil, err
		}
		if len(next) > receiptShardLimit {
			// A confirmed play is re-verifiable from Plex history, so its
			// marker is not needed to prevent a duplicate write. Keep the
			// prepared/sending/accepted/marked markers, which are.
			compactConfirmedReceipts(receipts)
			next, err = json.Marshal(receipts)
			if err != nil {
				return nil, err
			}
		}
		if len(next) > receiptShardLimit {
			// Every remaining marker prevents a duplicate write that Plex
			// history cannot re-prove. Refuse new work instead of evicting one.
			return nil, errors.New("the Plex history receipt storage is full")
		}
		return next, err
	})
}

// compactConfirmedReceipts drops only markers whose play Plex history can
// prove again. An unverified or undated marker is never discarded: losing it
// could resubmit a play that already reached Plex.
func compactConfirmedReceipts(receipts map[string]historyReceiptStatus) {
	for id, status := range receipts {
		if status == "imported" || status == "already_present" {
			delete(receipts, id)
		}
	}
}

// beginPlexWrite persists intent, then atomically claims the right to send.
func (s *Server) beginPlexWrite(ctx context.Context, key string) error {
	if err := s.saveHistoryReceipt(ctx, key, receiptPrepared, true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.saveHistoryReceipt(ctx, key, receiptSending, true)
}

func receiptNeedsVerification(status historyReceiptStatus) bool {
	return status == receiptSending || status == "needs_verification"
}
