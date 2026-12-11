package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestHistoryPerTargetRetentionAndPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.json")

	h, err := NewHistoryStore(ctx, NewFileHistory(path), Options{PerTarget: 3})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		h.Record(PingResult{TargetID: "noisy", Success: true, Timestamp: base.Add(time.Duration(i) * time.Minute), Message: fmt.Sprint(i)})
	}
	h.Record(PingResult{TargetID: "quiet", Success: false, Timestamp: base, Error: "boom"})

	if got := h.List("noisy", 50); len(got) != 3 || got[0].Message != "4" {
		t.Fatalf("noisy target: want 3 newest entries starting with 4, got %+v", got)
	}
	// A chatty target must not push another target's history out.
	if got := h.List("quiet", 50); len(got) != 1 {
		t.Fatalf("quiet target history lost: %+v", got)
	}
	if all := h.List("", 50); len(all) != 4 || all[0].Message != "4" {
		t.Fatalf("combined list should be newest-first across targets: %+v", all)
	}
	st := h.Stats("quiet")
	if st.ConsecutiveFailures != 1 || st.UptimePercent == nil || *st.UptimePercent != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	h.DeleteTarget("quiet")
	h.Close(ctx)

	reloaded, err := NewHistoryStore(ctx, NewFileHistory(path), Options{PerTarget: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close(ctx)
	if got := reloaded.List("", 50); len(got) != 3 || got[0].TargetID != "noisy" {
		t.Fatalf("reloaded history: %+v", got)
	}

	// Recording after Close must not panic.
	h.Record(PingResult{TargetID: "late"})
}

type countingPersister struct {
	mu      sync.Mutex
	appends int
}

func (c *countingPersister) LoadRecent(context.Context, int) ([]PingResult, error) { return nil, nil }
func (c *countingPersister) Append(context.Context, PingResult, int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.appends++
	return nil
}
func (c *countingPersister) DeleteTarget(context.Context, string) error { return nil }
func (c *countingPersister) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.appends
}

func TestHistoryBatchesWritesUntilFlush(t *testing.T) {
	ctx := context.Background()
	p := &countingPersister{}
	h, err := NewHistoryStore(ctx, p, Options{FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		h.Record(PingResult{TargetID: "t"})
	}
	time.Sleep(50 * time.Millisecond)
	if got := p.count(); got != 0 {
		t.Fatalf("writes should wait for the flush interval, got %d", got)
	}
	if got := len(h.List("t", 10)); got != 3 {
		t.Fatalf("results must be visible in memory immediately, got %d", got)
	}
	h.Close(ctx)
	if got := p.count(); got != 3 {
		t.Fatalf("Close must flush pending writes, got %d", got)
	}
}

func TestCorruptHistoryFileIsKeptAside(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(`[{"id":"x","targetId":"t"`), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := NewHistoryStore(ctx, NewFileHistory(path), Options{PerTarget: 10})
	if err != nil {
		t.Fatalf("a corrupt history file must not block startup: %v", err)
	}
	defer h.Close(ctx)

	backup, err := os.ReadFile(path + ".corrupt")
	if err != nil {
		t.Fatalf("corrupt file was not kept: %v", err)
	}
	if string(backup) != `[{"id":"x","targetId":"t"` {
		t.Fatalf("backup content = %q", backup)
	}
}
