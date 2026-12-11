package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"sort"
	"sync"
	"time"
)

type PingResult struct {
	ID         string    `json:"id"`
	TargetID   string    `json:"targetId"`
	TargetName string    `json:"targetName"`
	TargetType string    `json:"targetType"`
	Success    bool      `json:"success"`
	StatusCode int       `json:"statusCode,omitempty"`
	Message    string    `json:"message"`
	Error      string    `json:"error,omitempty"`
	LatencyMs  int64     `json:"latencyMs"`
	Timestamp  time.Time `json:"timestamp"`
	Trigger    string    `json:"trigger"`
	// Skipped marks a result that was never attempted (a ping for the same
	// target was already running). It is never recorded or persisted.
	Skipped bool `json:"skipped,omitempty"`
}

type TargetStats struct {
	TotalPings          int          `json:"totalPings"`
	SuccessCount        int          `json:"successCount"`
	FailureCount        int          `json:"failureCount"`
	UptimePercent       *float64     `json:"uptimePercent"`
	ConsecutiveFailures int          `json:"consecutiveFailures"`
	LastResult          *PingResult  `json:"lastResult,omitempty"`
	Recent              []PingResult `json:"recent"`
}

// Persister is the durable storage behind HistoryStore.
// Implementations: FileHistory (local JSON) and pgstore (Neon / Postgres).
type Persister interface {
	// LoadRecent returns up to perTarget newest results for every target.
	LoadRecent(ctx context.Context, perTarget int) ([]PingResult, error)
	// Append stores r and prunes that target's history down to keep entries.
	Append(ctx context.Context, r PingResult, keep int) error
	// DeleteTarget removes all stored results for a target.
	DeleteTarget(ctx context.Context, targetID string) error
}

type writeOp struct {
	result   *PingResult
	deleteID string
}

// Options configure a HistoryStore.
type Options struct {
	// PerTarget is how many results to keep per target (default 200).
	PerTarget int
	// FlushInterval batches writes to the Persister. 0 writes each result
	// immediately. With Neon, batching lets the compute scale to zero even when
	// some targets are pinged every few minutes.
	FlushInterval time.Duration
}

// maxPending forces an early flush if a batch grows unusually large.
const maxPending = 2000

// HistoryStore keeps the most recent results per target in memory and writes
// them to its Persister on a background goroutine, so a slow or sleeping
// database (e.g. Neon waking from scale-to-zero) never delays a ping.
type HistoryStore struct {
	mu         sync.RWMutex
	perTarget  int
	flushEvery time.Duration
	byTarget   map[string][]PingResult // newest first

	persist Persister
	queue   chan writeOp
	done    chan struct{}
	qmu     sync.RWMutex // guards closed + sends on queue
	closed  bool
}

func NewHistoryStore(ctx context.Context, p Persister, opts Options) (*HistoryStore, error) {
	perTarget := opts.PerTarget
	if perTarget <= 0 {
		perTarget = 200
	}
	loaded, err := p.LoadRecent(ctx, perTarget)
	if err != nil {
		return nil, err
	}

	s := &HistoryStore{
		perTarget:  perTarget,
		flushEvery: opts.FlushInterval,
		byTarget:   make(map[string][]PingResult),
		persist:    p,
		queue:      make(chan writeOp, 512),
		done:       make(chan struct{}),
	}

	sort.SliceStable(loaded, func(i, j int) bool { return loaded[i].Timestamp.After(loaded[j].Timestamp) })
	for _, r := range loaded {
		if len(s.byTarget[r.TargetID]) < perTarget {
			s.byTarget[r.TargetID] = append(s.byTarget[r.TargetID], r)
		}
	}

	go s.writer()
	return s, nil
}

func (s *HistoryStore) Record(r PingResult) PingResult {
	if r.ID == "" {
		r.ID = newEventID()
	}
	if r.Timestamp.IsZero() {
		r.Timestamp = time.Now().UTC()
	}

	s.mu.Lock()
	entries := append([]PingResult{r}, s.byTarget[r.TargetID]...)
	if len(entries) > s.perTarget {
		entries = entries[:s.perTarget]
	}
	s.byTarget[r.TargetID] = entries
	s.mu.Unlock()

	cp := r
	s.enqueue(writeOp{result: &cp})
	return r
}

func (s *HistoryStore) DeleteTarget(targetID string) {
	s.mu.Lock()
	delete(s.byTarget, targetID)
	s.mu.Unlock()
	s.enqueue(writeOp{deleteID: targetID})
}

func (s *HistoryStore) enqueue(op writeOp) {
	s.qmu.RLock()
	defer s.qmu.RUnlock()
	if s.closed {
		return
	}
	select {
	case s.queue <- op:
	default:
		log.Printf("[history] write queue full; dropping persisted copy of event (kept in memory)")
	}
}

func (s *HistoryStore) writer() {
	defer close(s.done)

	var tick <-chan time.Time
	if s.flushEvery > 0 {
		t := time.NewTicker(s.flushEvery)
		defer t.Stop()
		tick = t.C
	}

	var pending []writeOp
	flush := func() {
		for _, op := range pending {
			s.apply(op)
		}
		pending = nil
	}
	for {
		select {
		case op, ok := <-s.queue:
			if !ok {
				flush()
				return
			}
			if s.flushEvery <= 0 {
				s.apply(op)
				continue
			}
			pending = append(pending, op)
			if len(pending) >= maxPending {
				flush()
			}
		case <-tick:
			flush()
		}
	}
}

func (s *HistoryStore) isClosed() bool {
	s.qmu.RLock()
	defer s.qmu.RUnlock()
	return s.closed
}

func (s *HistoryStore) apply(op writeOp) {
	attempts, timeout := 3, 20*time.Second
	if s.isClosed() {
		// Shutting down: one quick attempt so we fit in the stop grace period.
		attempts, timeout = 1, 8*time.Second
	}
	var err error
	for i := 0; i < attempts; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		if op.result != nil {
			err = s.persist.Append(ctx, *op.result, s.perTarget)
		} else {
			err = s.persist.DeleteTarget(ctx, op.deleteID)
		}
		cancel()
		if err == nil {
			return
		}
		if i < attempts-1 {
			time.Sleep(time.Duration(i+1) * 2 * time.Second)
		}
	}
	log.Printf("[history] failed to persist after %d attempts: %v", attempts, err)
}

// Close flushes pending writes (bounded by ctx) and stops the writer.
func (s *HistoryStore) Close(ctx context.Context) {
	s.qmu.Lock()
	if !s.closed {
		s.closed = true
		close(s.queue)
	}
	s.qmu.Unlock()
	select {
	case <-s.done:
	case <-ctx.Done():
		log.Printf("[history] shutdown before all writes were flushed")
	}
}

// List returns the newest results across all targets (or one target), newest first.
func (s *HistoryStore) List(targetID string, limit int) []PingResult {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	s.mu.RLock()
	var out []PingResult
	if targetID != "" {
		out = append(out, s.byTarget[targetID]...)
	} else {
		for _, entries := range s.byTarget {
			out = append(out, entries...)
		}
	}
	s.mu.RUnlock()

	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []PingResult{}
	}
	return out
}

func (s *HistoryStore) Stats(targetID string) TargetStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := TargetStats{Recent: []PingResult{}}
	countingFailures := true
	for _, e := range s.byTarget[targetID] {
		stats.TotalPings++
		if e.Success {
			stats.SuccessCount++
			countingFailures = false
		} else {
			stats.FailureCount++
			if countingFailures {
				stats.ConsecutiveFailures++
			}
		}
		if stats.LastResult == nil {
			cp := e
			stats.LastResult = &cp
		}
		if len(stats.Recent) < 20 {
			stats.Recent = append(stats.Recent, e)
		}
	}

	if stats.TotalPings > 0 {
		pct := float64(stats.SuccessCount) / float64(stats.TotalPings) * 100.0
		stats.UptimePercent = &pct
	}
	return stats
}

func newEventID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "evt_" + hex.EncodeToString(b)
}
