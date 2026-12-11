package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"stay-alive/internal/config"
	"stay-alive/internal/pgstore"
	"stay-alive/internal/pinger"
	"stay-alive/internal/scheduler"
	"stay-alive/internal/secrets"
	"stay-alive/internal/store"
	"stay-alive/internal/web"
)

var version = "2.1.0"

// historyPerTarget is how many ping results are kept per target (memory + DB).
const historyPerTarget = 200

func main() {
	defaultAddr := envOrDefault("STAY_ALIVE_ADDR", "")
	if defaultAddr == "" {
		if port := os.Getenv("PORT"); port != "" {
			defaultAddr = ":" + strings.TrimPrefix(port, ":")
		} else {
			defaultAddr = ":8080"
		}
	}

	// Secret-bearing flags default to "" and fall back to the environment after
	// parsing, so `-h` or a typo'd flag never prints DATABASE_URL or the password.
	addr := flag.String("addr", defaultAddr, "HTTP listen address (env: STAY_ALIVE_ADDR or PORT)")
	databaseURLFlag := flag.String("database-url", "", "Postgres/Neon connection string; when set, targets and history are stored there (env: DATABASE_URL)")
	configPath := flag.String("config", envOrDefault("STAY_ALIVE_CONFIG", "config.json"), "Targets JSON file, used when no database is configured (env: STAY_ALIVE_CONFIG)")
	historyPath := flag.String("history", envOrDefault("STAY_ALIVE_HISTORY", ""), "Ping history JSON file when no database is configured (default: history.json next to -config)")
	historyFlush := flag.Duration("history-flush", envDuration("STAY_ALIVE_HISTORY_FLUSH", -1), "Batch ping-history writes to storage at this interval; 0 writes immediately (default: 10m with a database, 0 with files) (env: STAY_ALIVE_HISTORY_FLUSH)")
	importPath := flag.String("import", "", "Import targets from a JSON config file (v1 \"servers\" or v2 \"targets\") into the active storage, then exit")
	encryptExisting := flag.Bool("encrypt-existing", false, "Re-save every target so credentials stored before STAY_ALIVE_ENCRYPTION_KEY was set get encrypted, then exit")
	authUser := flag.String("auth-user", envOrDefault("STAY_ALIVE_USER", "admin"), "Basic Auth username (env: STAY_ALIVE_USER)")
	authPassFlag := flag.String("auth-pass", "", "Basic Auth password protecting the UI and API (env: STAY_ALIVE_PASSWORD)")
	insecureNoAuth := flag.Bool("insecure-no-auth", envBool("STAY_ALIVE_INSECURE_NO_AUTH", false), "Allow running without a password (local development only; only requests from this machine to localhost are served)")
	pingOnStartup := flag.Bool("ping-on-startup", envBool("STAY_ALIVE_PING_ON_STARTUP", true), "Ping all enabled targets once at startup (env: STAY_ALIVE_PING_ON_STARTUP)")
	once := flag.Bool("once", false, "Ping all enabled targets once and exit (for an external crontab)")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	databaseURL := firstNonEmpty(*databaseURLFlag, os.Getenv("DATABASE_URL"))
	authPass := firstNonEmpty(*authPassFlag, os.Getenv("STAY_ALIVE_PASSWORD"))
	encryptionKey := os.Getenv("STAY_ALIVE_ENCRYPTION_KEY")
	serving := *importPath == "" && !*encryptExisting && !*once

	if serving && authPass == "" && !*insecureNoAuth {
		log.Fatal("STAY_ALIVE_PASSWORD is not set. Set it to protect the UI (required when exposed via NGINX), " +
			"or pass -insecure-no-auth for local development (then only requests from this machine to localhost are served).")
	}
	if *encryptExisting && (databaseURL == "" || encryptionKey == "") {
		log.Fatal("-encrypt-existing needs both DATABASE_URL and STAY_ALIVE_ENCRYPTION_KEY")
	}

	flushEvery := *historyFlush
	if flushEvery < 0 {
		flushEvery = 0
		if databaseURL != "" {
			flushEvery = 10 * time.Minute
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	backend, err := openBackend(ctx, databaseURL, encryptionKey, *configPath, *historyPath, *encryptExisting)
	if err != nil {
		log.Fatalf("Storage: %v", err)
	}
	defer backend.close()

	cfgMgr, err := config.NewManager(ctx, backend.targets)
	if err != nil {
		log.Fatalf("Failed to load targets: %v", err)
	}

	if *encryptExisting {
		for _, t := range cfgMgr.List() {
			if err := backend.targets.SaveTarget(ctx, t); err != nil {
				log.Fatalf("Re-encrypting %q: %v", t.Name, err)
			}
			log.Printf("encrypted %q", t.Name)
		}
		log.Printf("Done: %d target(s) re-saved with encryption.", len(cfgMgr.List()))
		return
	}

	if *importPath != "" {
		if err := importTargets(ctx, cfgMgr, *importPath); err != nil {
			log.Fatalf("Import failed: %v", err)
		}
		return
	}

	historyStore, err := store.NewHistoryStore(ctx, backend.history, store.Options{
		PerTarget:     historyPerTarget,
		FlushInterval: flushEvery,
	})
	if err != nil {
		log.Fatalf("Failed to load ping history: %v", err)
	}
	closeHistory := func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		historyStore.Close(flushCtx)
	}

	sched := scheduler.New(cfgMgr, pinger.New(), historyStore)

	if *once {
		results := sched.PingAll(ctx, "cli")
		ok, failed, skipped := 0, 0, 0
		for _, r := range results {
			switch {
			case r.Skipped:
				skipped++
			case r.Success:
				ok++
			default:
				failed++
			}
		}
		log.Printf("One-shot run: %d target(s), %d ok, %d failed, %d skipped", len(results), ok, failed, skipped)
		closeHistory()
		if failed > 0 {
			backend.close() // os.Exit skips deferred calls
			os.Exit(1)
		}
		return
	}
	defer closeHistory()

	// Bind the port before starting the scheduler: if the port is taken we exit
	// immediately instead of pinging every target on each systemd restart.
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("Listen on %s: %v", *addr, err)
	}

	sched.Start(ctx, *pingOnStartup)

	webServer := web.NewServer(cfgMgr, sched, historyStore, web.Options{
		AuthUser: *authUser,
		AuthPass: authPass,
		Version:  version,
		Storage:  backend.label,
	})

	httpServer := &http.Server{
		Handler:           webServer,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		authNote := "enabled"
		if authPass == "" {
			authNote = "DISABLED (-insecure-no-auth; only requests from this machine to localhost are served)"
		}
		log.Printf("Stay Alive v%s listening on %s (storage: %s, auth: %s)", version, listener.Addr(), backend.label, authNote)
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		log.Printf("HTTP server failed: %v", err)
	}
	log.Println("Shutting down Stay Alive…")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	sched.Stop()
	log.Println("Shutdown complete.")
}

type backend struct {
	label   string
	targets config.Persister
	history store.Persister
	close   func()
}

func openBackend(ctx context.Context, databaseURL, encryptionKey, configPath, historyPath string, allowPlaintext bool) (*backend, error) {
	if databaseURL == "" {
		if historyPath == "" {
			historyPath = filepath.Join(filepath.Dir(configPath), "history.json")
		}
		return &backend{
			label:   "Local file (" + configPath + ")",
			targets: config.NewFilePersister(configPath),
			history: store.NewFileHistory(historyPath),
			close:   func() {},
		}, nil
	}

	box, err := secrets.New(encryptionKey)
	if err != nil {
		return nil, err
	}
	if !box.Enabled() {
		log.Printf("WARNING: STAY_ALIVE_ENCRYPTION_KEY is not set; target credentials are stored in the database unencrypted.")
	}

	// A suspended Neon compute can take a moment to wake; retry briefly.
	var pg *pgstore.Store
	for attempt := 1; ; attempt++ {
		pg, err = pgstore.Open(ctx, databaseURL, box, pgstore.Options{AllowPlaintext: allowPlaintext})
		if err == nil {
			break
		}
		if attempt >= 5 || ctx.Err() != nil {
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		log.Printf("Database not ready (attempt %d/5): %v", attempt, err)
		select {
		case <-time.After(time.Duration(attempt) * 3 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	label := pg.Label()
	if box.Enabled() {
		label += ", credentials encrypted"
	}
	return &backend{
		label:   label,
		targets: pg.Targets(),
		history: pg.History(),
		close:   pg.Close,
	}, nil
}

func importTargets(ctx context.Context, mgr *config.Manager, path string) error {
	targets, err := config.ParseFile(path)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return fmt.Errorf("no targets found in %s", path)
	}

	existing := make(map[string]bool)
	for _, t := range mgr.List() {
		existing[t.ID] = true
		existing[strings.ToLower(t.Name)+"|"+t.URL] = true
	}

	added, skipped := 0, 0
	for _, t := range targets {
		if existing[t.ID] || existing[strings.ToLower(t.Name)+"|"+t.URL] {
			log.Printf("skip  %q (already exists)", t.Name)
			skipped++
			continue
		}
		created, err := mgr.Add(ctx, t)
		if err != nil {
			return fmt.Errorf("import %q: %w", t.Name, err)
		}
		log.Printf("added %q (%s, %s)", created.Name, created.Type, created.Schedule)
		added++
	}
	log.Printf("Import complete: %d added, %d skipped", added, skipped)
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Fatalf("%s: invalid duration %q (use e.g. 10m, 30s, 0)", key, v)
	}
	return d
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
