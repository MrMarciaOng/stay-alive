package scheduler

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"stay-alive/internal/config"
	"stay-alive/internal/pinger"
	"stay-alive/internal/store"
)

type Scheduler struct {
	cfg     *config.Manager
	pinger  *pinger.Pinger
	history *store.HistoryStore

	mu       sync.Mutex
	cron     *cron.Cron
	entryIDs map[string]cron.EntryID
	inFlight map[string]bool
	rootCtx  context.Context
}

func New(cfg *config.Manager, p *pinger.Pinger, history *store.HistoryStore) *Scheduler {
	return &Scheduler{
		cfg:     cfg,
		pinger:  p,
		history: history,
		cron: cron.New(
			cron.WithLocation(time.Local),
			// A panic in one job must not take the whole process down.
			cron.WithChain(cron.Recover(cron.PrintfLogger(log.Default()))),
		),
		entryIDs: make(map[string]cron.EntryID),
		inFlight: make(map[string]bool),
		rootCtx:  context.Background(),
	}
}

func (s *Scheduler) Start(ctx context.Context, pingOnStartup bool) {
	s.mu.Lock()
	s.rootCtx = ctx
	s.mu.Unlock()

	targets := s.cfg.List()
	for _, t := range targets {
		if err := s.SyncTarget(t); err != nil {
			log.Printf("[scheduler] failed to schedule %q (%s): %v", t.Name, t.ID, err)
		}
	}

	s.cron.Start()
	log.Printf("[scheduler] started with %d target(s) (%d enabled)", len(targets), s.ActiveCount())

	if pingOnStartup && len(targets) > 0 {
		go func() {
			s.PingAll(ctx, "startup")
		}()
	}
}

func (s *Scheduler) Stop() {
	ctx := s.cron.Stop()
	<-ctx.Done()
}

func (s *Scheduler) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entryIDs)
}

// SyncTarget (re)schedules a target. It always applies the target's current
// state from the config manager rather than the snapshot passed in, so two
// concurrent edits can't leave the cron entry out of step with the config.
func (s *Scheduler) SyncTarget(snapshot config.Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if oldID, exists := s.entryIDs[snapshot.ID]; exists {
		s.cron.Remove(oldID)
		delete(s.entryIDs, snapshot.ID)
	}

	t, ok := s.cfg.Get(snapshot.ID)
	if !ok {
		return nil // deleted meanwhile
	}
	if !t.Enabled {
		log.Printf("[scheduler] target %q (%s) paused", t.Name, t.Type)
		return nil
	}

	targetID := t.ID
	entryID, err := s.cron.AddFunc(t.Schedule, func() {
		latest, ok := s.cfg.Get(targetID)
		if !ok || !latest.Enabled {
			return
		}
		s.executeAndRecord(s.rootCtx, latest, "cron")
	})
	if err != nil {
		return fmt.Errorf("schedule %q for %s: %w", t.Schedule, t.Name, err)
	}

	s.entryIDs[t.ID] = entryID
	log.Printf("[scheduler] scheduled %q (%s) with cron %q", t.Name, t.Type, t.Schedule)
	return nil
}

// RemoveTarget unschedules a target. Call it after the target has been
// removed from the config and before its history is deleted: holding s.mu
// here waits out any result being recorded for it (see executeAndRecord).
func (s *Scheduler) RemoveTarget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if oldID, exists := s.entryIDs[id]; exists {
		s.cron.Remove(oldID)
		delete(s.entryIDs, id)
	}
}

func (s *Scheduler) NextRun(id string) *time.Time {
	s.mu.Lock()
	entryID, exists := s.entryIDs[id]
	s.mu.Unlock()

	if !exists {
		return nil
	}
	entry := s.cron.Entry(entryID)
	if entry.ID == 0 || entry.Next.IsZero() {
		return nil
	}
	next := entry.Next
	return &next
}

func (s *Scheduler) PingNow(ctx context.Context, id string) (store.PingResult, error) {
	t, ok := s.cfg.Get(id)
	if !ok {
		return store.PingResult{}, fmt.Errorf("target %q not found", id)
	}
	res := s.executeAndRecord(ctx, t, "manual")
	return res, nil
}

func (s *Scheduler) PingAll(ctx context.Context, trigger string) []store.PingResult {
	targets := s.cfg.List()
	var enabled []config.Target
	for _, t := range targets {
		if t.Enabled {
			enabled = append(enabled, t)
		}
	}

	results := make([]store.PingResult, len(enabled))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)

	for i, t := range enabled {
		wg.Add(1)
		go func(idx int, target config.Target) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.executeAndRecord(ctx, target, trigger)
		}(i, t)
	}

	wg.Wait()
	return results
}

func (s *Scheduler) TestTarget(ctx context.Context, t config.Target) store.PingResult {
	return s.pinger.Ping(ctx, t, "test")
}

func (s *Scheduler) executeAndRecord(ctx context.Context, t config.Target, trigger string) store.PingResult {
	s.mu.Lock()
	if s.inFlight[t.ID] {
		s.mu.Unlock()
		return store.PingResult{
			TargetID:   t.ID,
			TargetName: t.Name,
			TargetType: string(t.Type),
			Success:    false,
			Message:    "Skipped overlapping ping",
			Error:      "a ping is already in progress for this target",
			Timestamp:  time.Now().UTC(),
			Trigger:    trigger,
			Skipped:    true,
		}
	}
	s.inFlight[t.ID] = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.inFlight, t.ID)
		s.mu.Unlock()
	}()

	res := s.pinger.Ping(ctx, t, trigger)

	// The caller's context was cancelled (shutdown, or the browser went away
	// during a manual ping). The result says nothing about the target, so
	// don't record it as a failure. Per-target timeouts use a child context
	// and are still recorded.
	if ctx.Err() != nil && !res.Success {
		log.Printf("[ping][%s] cancelled %s (%s) before it finished — not recorded",
			trigger, res.TargetName, res.TargetType)
		return res
	}

	// The existence check and Record run under s.mu, and RemoveTarget takes
	// s.mu too. The delete handler calls cfg.Delete, then RemoveTarget, then
	// history.DeleteTarget, so a result is either recorded before the history
	// delete is queued or skipped because the target is already gone.
	s.mu.Lock()
	_, stillExists := s.cfg.Get(t.ID)
	var recorded store.PingResult
	if stillExists {
		recorded = s.history.Record(res)
	}
	s.mu.Unlock()
	if !stillExists {
		return res
	}

	if recorded.Success {
		log.Printf("[ping][%s] OK   %s (%s) — %s (%dms)",
			trigger, recorded.TargetName, recorded.TargetType, recorded.Message, recorded.LatencyMs)
	} else {
		log.Printf("[ping][%s] FAIL %s (%s) — %s (%dms)",
			trigger, recorded.TargetName, recorded.TargetType, recorded.Error, recorded.LatencyMs)
	}

	return recorded
}
