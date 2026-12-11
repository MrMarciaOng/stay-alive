package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"stay-alive/internal/config"
	"stay-alive/internal/pinger"
	"stay-alive/internal/store"
)

// blockingServer answers only once release is closed, and reports each
// request it receives on started.
func blockingServer(t *testing.T) (srv *httptest.Server, started chan struct{}, release chan struct{}) {
	t.Helper()
	started = make(chan struct{}, 10)
	release = make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		srv.Close()
	})
	return srv, started, release
}

func setup(t *testing.T, url string) (*Scheduler, *config.Manager, *store.HistoryStore, config.Target) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	hist, err := store.NewHistoryStore(ctx, store.NewFileHistory(filepath.Join(dir, "history.json")), store.Options{PerTarget: 50})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hist.Close(ctx) })
	target, err := cfg.Add(ctx, config.Target{Name: "Slow", Type: config.TypeHTTP, URL: url, Schedule: "0 9 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, pinger.New(), hist), cfg, hist, target
}

func waitFor(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the ping to reach the server")
	}
}

func TestCancelledPingIsNotRecorded(t *testing.T) {
	srv, started, _ := blockingServer(t)
	s, _, hist, target := setup(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan store.PingResult, 1)
	go func() {
		res, _ := s.PingNow(ctx, target.ID)
		done <- res
	}()
	waitFor(t, started)
	cancel() // e.g. SIGTERM during a restart

	res := <-done
	if res.Success {
		t.Fatal("a cancelled ping cannot succeed")
	}
	if got := hist.List(target.ID, 10); len(got) != 0 {
		t.Fatalf("cancelled ping was recorded as %+v", got)
	}
}

func TestOverlappingPingIsSkippedNotFailed(t *testing.T) {
	srv, started, release := blockingServer(t)
	s, _, hist, target := setup(t, srv.URL)

	done := make(chan store.PingResult, 1)
	go func() {
		res, _ := s.PingNow(context.Background(), target.ID)
		done <- res
	}()
	waitFor(t, started)

	second, err := s.PingNow(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Skipped || second.Success {
		t.Fatalf("overlapping ping = %+v, want Skipped", second)
	}

	close(release)
	if first := <-done; !first.Success || first.Skipped {
		t.Fatalf("first ping = %+v, want success", first)
	}
	if got := hist.List(target.ID, 10); len(got) != 1 {
		t.Fatalf("history has %d entries, want only the real ping", len(got))
	}
}

func TestDeleteDuringPingLeavesNoHistory(t *testing.T) {
	srv, started, release := blockingServer(t)
	s, cfg, hist, target := setup(t, srv.URL)

	done := make(chan struct{})
	go func() {
		_, _ = s.PingNow(context.Background(), target.ID)
		close(done)
	}()
	waitFor(t, started)

	// Same order as the HTTP delete handler.
	if err := cfg.Delete(context.Background(), target.ID); err != nil {
		t.Fatal(err)
	}
	s.RemoveTarget(target.ID)
	hist.DeleteTarget(target.ID)

	close(release)
	<-done
	if got := hist.List("", 10); len(got) != 0 {
		t.Fatalf("deleted target's ping was recorded: %+v", got)
	}
}
