package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func buildTestChain(t *testing.T, ids ...int64) []sqlc.AuditLog {
	t.Helper()
	rows := make([]sqlc.AuditLog, 0, len(ids))
	prev := genesis
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range ids {
		e := Entry{
			Time:   base.Add(time.Duration(i) * time.Second),
			Actor:  "alice",
			IP:     "127.0.0.1",
			Action: fmt.Sprintf("test.entry.%d", id),
			Result: ResultOK,
		}
		details, err := json.Marshal(map[string]any{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		h := Hash(prev, e, details)
		rows = append(rows, sqlc.AuditLog{
			ID:          id,
			Ts:          e.Time,
			ActorUserID: e.ActorUserID,
			Actor:       e.Actor,
			Ip:          e.IP,
			Action:      e.Action,
			TargetKind:  e.TargetKind,
			TargetID:    e.TargetID,
			Details:     details,
			Result:      e.Result,
			Error:       e.Error,
			PrevHash:    append([]byte(nil), prev...),
			Hash:        append([]byte(nil), h...),
		})
		prev = h
	}
	return rows
}

func sequentialIDs(n int) []int64 {
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	return ids
}

type recordedCall struct {
	hasCursor bool
	afterID   int64
	limit     int
}

func sliceFetcher(rows []sqlc.AuditLog, calls *[]recordedCall, hook func(callNum int)) auditBatchFetcher {
	return func(ctx context.Context, hasCursor bool, afterID int64, limit int) ([]sqlc.AuditLog, error) {
		*calls = append(*calls, recordedCall{hasCursor: hasCursor, afterID: afterID, limit: limit})
		if hook != nil {
			hook(len(*calls))
		}
		var out []sqlc.AuditLog
		for _, r := range rows {
			if hasCursor && r.ID <= afterID {
				continue
			}
			out = append(out, r)
			if len(out) == limit {
				break
			}
		}
		return out, nil
	}
}

func TestVerifyChainPagination(t *testing.T) {
	tests := []struct {
		name      string
		ids       []int64
		batchSize int
		wantCalls []recordedCall
	}{
		{
			name:      "empty table",
			ids:       nil,
			batchSize: 3,
			wantCalls: []recordedCall{{false, 0, 3}},
		},
		{
			name:      "single partial batch",
			ids:       []int64{1, 2},
			batchSize: 3,
			wantCalls: []recordedCall{{false, 0, 3}},
		},
		{
			name:      "exact single batch multiple",
			ids:       []int64{1, 2, 3},
			batchSize: 3,
			wantCalls: []recordedCall{{false, 0, 3}, {true, 3, 3}},
		},
		{
			name:      "exact multi-batch multiple",
			ids:       []int64{1, 2, 3, 4, 5, 6},
			batchSize: 3,
			wantCalls: []recordedCall{{false, 0, 3}, {true, 3, 3}, {true, 6, 3}},
		},
		{
			name:      "multiple full batches plus partial tail",
			ids:       []int64{1, 2, 3, 4, 5, 6, 7, 8},
			batchSize: 3,
			wantCalls: []recordedCall{{false, 0, 3}, {true, 3, 3}, {true, 6, 3}},
		},
		{
			name:      "non-contiguous ids across batches",
			ids:       []int64{10, 20, 30, 40, 50},
			batchSize: 2,
			wantCalls: []recordedCall{{false, 0, 2}, {true, 20, 2}, {true, 40, 2}},
		},
		{
			name:      "default batch size when non-positive",
			ids:       sequentialIDs(verifyBatchSize + 5),
			batchSize: 0,
			wantCalls: []recordedCall{{false, 0, verifyBatchSize}, {true, verifyBatchSize, verifyBatchSize}},
		},
		{
			name:      "multiple verifyBatchSize batches",
			ids:       sequentialIDs(2*verifyBatchSize + 5),
			batchSize: verifyBatchSize,
			wantCalls: []recordedCall{
				{false, 0, verifyBatchSize},
				{true, verifyBatchSize, verifyBatchSize},
				{true, 2 * verifyBatchSize, verifyBatchSize},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := buildTestChain(t, tt.ids...)
			var calls []recordedCall
			broken, err := verifyChain(context.Background(), tt.batchSize, sliceFetcher(rows, &calls, nil))
			if err != nil {
				t.Fatalf("verifyChain error = %v", err)
			}
			if broken != 0 {
				t.Fatalf("verifyChain broken = %d, want 0", broken)
			}
			if !reflect.DeepEqual(calls, tt.wantCalls) {
				t.Fatalf("fetch calls = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

func TestVerifyChainDetectsTampering(t *testing.T) {
	tests := []struct {
		name      string
		ids       []int64
		batchSize int
		mutate    func(rows []sqlc.AuditLog) []sqlc.AuditLog
		wantID    int64
		wantCalls []recordedCall
	}{
		{
			name:      "broken genesis prev_hash",
			ids:       []int64{1, 2, 3, 4, 5},
			batchSize: 3,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				rows[0].PrevHash = []byte("not-genesis")
				return rows
			},
			wantID:    1,
			wantCalls: []recordedCall{{false, 0, 3}},
		},
		{
			name:      "tampered hash on last entry of batch 1",
			ids:       []int64{1, 2, 3, 4, 5, 6},
			batchSize: 3,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				rows[2].Hash[0] ^= 0xff
				return rows
			},
			wantID:    3,
			wantCalls: []recordedCall{{false, 0, 3}},
		},
		{
			name:      "broken prev_hash at batch boundary",
			ids:       []int64{1, 2, 3, 4, 5, 6, 7},
			batchSize: 3,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				badPrev := make([]byte, len(rows[3].PrevHash))
				copy(badPrev, rows[3].PrevHash)
				badPrev[0] ^= 0x01
				e := Entry{
					Time: rows[3].Ts, ActorUserID: rows[3].ActorUserID, Actor: rows[3].Actor,
					IP: rows[3].Ip, Action: rows[3].Action, TargetKind: rows[3].TargetKind,
					TargetID: rows[3].TargetID, Result: rows[3].Result, Error: rows[3].Error,
				}
				rows[3].PrevHash = badPrev
				rows[3].Hash = Hash(badPrev, e, rows[3].Details)
				return rows
			},
			wantID:    4,
			wantCalls: []recordedCall{{false, 0, 3}, {true, 3, 3}},
		},
		{
			name:      "broken entry inside batch 2 stops before batch 3",
			ids:       []int64{1, 2, 3, 4, 5, 6, 7, 8, 9},
			batchSize: 3,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				rows[4].Actor = "mallory"
				return rows
			},
			wantID:    5,
			wantCalls: []recordedCall{{false, 0, 3}, {true, 3, 3}},
		},
		{
			name:      "deleted row at batch boundary",
			ids:       []int64{1, 2, 3, 4, 5, 6},
			batchSize: 2,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				return append(rows[:2], rows[3:]...)
			},
			wantID:    4,
			wantCalls: []recordedCall{{false, 0, 2}, {true, 2, 2}},
		},
		{
			name:      "broken prev_hash at verifyBatchSize boundary",
			ids:       sequentialIDs(verifyBatchSize + 2),
			batchSize: verifyBatchSize,
			mutate: func(rows []sqlc.AuditLog) []sqlc.AuditLog {
				rows[verifyBatchSize].PrevHash[0] ^= 0x42
				return rows
			},
			wantID:    verifyBatchSize + 1,
			wantCalls: []recordedCall{{false, 0, verifyBatchSize}, {true, verifyBatchSize, verifyBatchSize}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := tt.mutate(buildTestChain(t, tt.ids...))
			var calls []recordedCall
			broken, err := verifyChain(context.Background(), tt.batchSize, sliceFetcher(rows, &calls, nil))
			if err != nil {
				t.Fatalf("verifyChain error = %v", err)
			}
			if broken != tt.wantID {
				t.Fatalf("verifyChain broken = %d, want %d", broken, tt.wantID)
			}
			if !reflect.DeepEqual(calls, tt.wantCalls) {
				t.Fatalf("fetch calls = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

func TestVerifyChainContextAndErrors(t *testing.T) {
	t.Run("canceled before first batch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var calls []recordedCall
		broken, err := verifyChain(ctx, 3, sliceFetcher(buildTestChain(t, 1, 2, 3), &calls, nil))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if broken != 0 {
			t.Fatalf("broken = %d, want 0", broken)
		}
		if len(calls) != 0 {
			t.Fatalf("expected 0 fetch calls, got %v", calls)
		}
	})

	t.Run("canceled between batch 1 and batch 2", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls []recordedCall
		fetch := sliceFetcher(buildTestChain(t, 1, 2, 3, 4, 5, 6), &calls, func(callNum int) {
			if callNum == 1 {
				cancel()
			}
		})
		broken, err := verifyChain(ctx, 3, fetch)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if broken != 0 {
			t.Fatalf("broken = %d, want 0", broken)
		}
		if want := []recordedCall{{false, 0, 3}}; !reflect.DeepEqual(calls, want) {
			t.Fatalf("fetch calls = %v, want %v", calls, want)
		}
	})

	t.Run("fetcher error on batch 2", func(t *testing.T) {
		wantErr := errors.New("boom")
		rows := buildTestChain(t, 1, 2, 3, 4)
		var calls []recordedCall
		fetch := func(ctx context.Context, hasCursor bool, afterID int64, limit int) ([]sqlc.AuditLog, error) {
			calls = append(calls, recordedCall{hasCursor: hasCursor, afterID: afterID, limit: limit})
			if len(calls) == 2 {
				return nil, wantErr
			}
			return rows[:3], nil
		}
		broken, err := verifyChain(context.Background(), 3, fetch)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if broken != 0 {
			t.Fatalf("broken = %d, want 0", broken)
		}
	})

	t.Run("Logger.Verify stops immediately on canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		l := New(nil, nil)
		broken, err := l.Verify(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if broken != 0 {
			t.Fatalf("broken = %d, want 0", broken)
		}
	})

	for _, badID := range []int64{0, -1} {
		t.Run(fmt.Sprintf("non-positive id %d rejected", badID), func(t *testing.T) {
			rows := buildTestChain(t, badID, 1)
			var calls []recordedCall
			broken, err := verifyChain(context.Background(), 3, sliceFetcher(rows, &calls, nil))
			if err == nil {
				t.Fatalf("expected error for id %d, got broken=%d", badID, broken)
			}
			if broken != 0 {
				t.Fatalf("broken = %d, want 0 on error", broken)
			}
			if want := []recordedCall{{false, 0, 3}}; !reflect.DeepEqual(calls, want) {
				t.Fatalf("fetch calls = %v, want %v", calls, want)
			}
		})
	}
}
