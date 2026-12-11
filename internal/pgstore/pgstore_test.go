package pgstore

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stay-alive/internal/config"
	"stay-alive/internal/secrets"
	"stay-alive/internal/store"
)

// Run with a throwaway database, e.g.
//
//	STAY_ALIVE_TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable go test ./internal/pgstore/
//
// The test drops and recreates the stay_alive_* tables.
const testKey = "XlNpKhafwWna1evUwBAGRH6A7ITz7Veno3Rli4W3G1s="

func openTestStore(t *testing.T, box *secrets.Box) *Store {
	t.Helper()
	dsn := os.Getenv("STAY_ALIVE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("STAY_ALIVE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, dsn, box, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func resetTables(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS stay_alive_pings, stay_alive_targets`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTargetsRoundTripEncrypted(t *testing.T) {
	box, err := secrets.New(testKey)
	if err != nil {
		t.Fatal(err)
	}
	s := openTestStore(t, box)
	resetTables(t, s)
	ctx := context.Background()

	mgr, err := config.NewManager(ctx, s.Targets())
	if err != nil {
		t.Fatal(err)
	}
	created, err := mgr.Add(ctx, config.Target{
		Name: "Upstash prod", Type: config.TypeUpstash,
		URL:      "rediss://default:supersecret@eu1-x.upstash.io:6379",
		Schedule: "0 0 * * *", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Add(ctx, config.Target{
		Name: "Health", Type: config.TypeHTTP, URL: "https://example.com/health",
		Schedule: "*/5 * * * *", Enabled: true, Headers: map[string]string{"X-Token": "hdr-secret"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetEnabled(ctx, created.ID, false); err != nil {
		t.Fatal(err)
	}

	// Credentials must not be readable in the database.
	var rawURL, rawHeaders string
	if err := s.pool.QueryRow(ctx, `SELECT url, (SELECT headers FROM stay_alive_targets WHERE target_type='http') FROM stay_alive_targets WHERE id=$1`, created.ID).Scan(&rawURL, &rawHeaders); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawURL, "supersecret") || strings.Contains(rawHeaders, "hdr-secret") {
		t.Fatalf("secrets stored in plaintext: url=%q headers=%q", rawURL, rawHeaders)
	}

	reloaded, err := config.NewManager(ctx, s.Targets())
	if err != nil {
		t.Fatal(err)
	}
	list := reloaded.List()
	if len(list) != 2 || list[0].ID != created.ID {
		t.Fatalf("unexpected targets after reload (want insertion order): %+v", list)
	}
	if list[0].URL != created.URL || list[0].Enabled {
		t.Fatalf("target 0 not round-tripped: %+v", list[0])
	}
	if list[1].Headers["X-Token"] != "hdr-secret" {
		t.Fatalf("headers not round-tripped: %+v", list[1].Headers)
	}

	// Without the key, encrypted rows must fail loudly rather than silently.
	noKey := &Store{pool: s.pool}
	if _, err := noKey.Targets().LoadTargets(ctx); err == nil {
		t.Fatal("expected error loading encrypted targets without a key")
	}

	// Someone with database access but no key must not be able to repoint a
	// target: changing plaintext fields that control what is done with the
	// secret, or swapping in a plaintext URL, must break loading.
	tamper := func(sql string) {
		t.Helper()
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
		if _, err := (targetStore{&Store{pool: s.pool, box: box}}).loadWith(ctx, tx); err == nil {
			t.Fatalf("tampering not detected: %s", sql)
		}
	}
	tamper(`UPDATE stay_alive_targets SET target_type = 'postgres', query = 'DROP TABLE users'`)
	tamper(`UPDATE stay_alive_targets SET url = 'https://attacker.example' WHERE target_type = 'upstash'`)

	// The -encrypt-existing migration path accepts plaintext rows.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE stay_alive_targets SET url = 'rediss://default:legacy@old.upstash.io:6379' WHERE target_type = 'upstash'`); err != nil {
		t.Fatal(err)
	}
	migrated, err := (targetStore{&Store{pool: s.pool, box: box, allowPlaintext: true}}).loadWith(ctx, tx)
	_ = tx.Rollback(ctx)
	if err != nil || len(migrated) != 2 || migrated[0].URL != "rediss://default:legacy@old.upstash.io:6379" {
		t.Fatalf("migration load failed: %v %+v", err, migrated)
	}

	if err := reloaded.Delete(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	again, _ := config.NewManager(ctx, s.Targets())
	if len(again.List()) != 1 {
		t.Fatalf("delete not persisted: %+v", again.List())
	}
}

func TestHistoryAppendPruneLoad(t *testing.T) {
	s := openTestStore(t, nil)
	resetTables(t, s)
	ctx := context.Background()

	h, err := store.NewHistoryStore(ctx, s.History(), store.Options{PerTarget: 3})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for i := 0; i < 5; i++ {
		h.Record(store.PingResult{TargetID: "a", TargetName: "A", TargetType: "http", Success: i%2 == 0,
			Timestamp: base.Add(time.Duration(i) * time.Minute), Error: "bad\x00byte \xff", Trigger: "cron"})
	}
	h.Record(store.PingResult{TargetID: "b", TargetName: "B", TargetType: "redis", Success: true, Timestamp: base})
	h.Record(store.PingResult{TargetID: "c", TargetName: "C", TargetType: "redis", Success: true, Timestamp: base})
	h.DeleteTarget("c")
	h.Close(ctx) // flushes the background writer

	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM stay_alive_pings WHERE target_id='a'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("pruning failed: %d rows for target a, want 3", count)
	}

	reloaded, err := store.NewHistoryStore(ctx, s.History(), store.Options{PerTarget: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close(ctx)
	all := reloaded.List("", 50)
	if len(all) != 4 {
		t.Fatalf("want 4 rows (3 a + 1 b), got %d: %+v", len(all), all)
	}
	if !all[0].Timestamp.Equal(base.Add(4*time.Minute)) || all[0].Trigger != "cron" {
		t.Fatalf("newest row wrong: %+v", all[0])
	}
}

// Neon's dashboard hands out connection strings with channel_binding=require;
// make sure the driver accepts them (pgx < 5.9 rejected the parameter).
func TestParsesNeonConnectionString(t *testing.T) {
	dsn := "postgresql://neondb_owner:pw@ep-cool-name-a1b2c3-pooler.ap-southeast-1.aws.neon.tech/neondb?sslmode=require&channel_binding=require"
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse Neon DSN: %v", err)
	}
	if cfg.ConnConfig.ChannelBinding != "require" {
		t.Fatalf("channel binding = %q, want require", cfg.ConnConfig.ChannelBinding)
	}
	if got := describe(cfg.ConnConfig.Host, cfg.ConnConfig.Database); !strings.HasPrefix(got, "Neon (") || strings.Contains(got, "pw") {
		t.Fatalf("describe() = %q", got)
	}
}
