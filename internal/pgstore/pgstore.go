// Package pgstore persists targets and ping history in Postgres. It is tuned
// for Neon's serverless Postgres: idle connections are closed quickly so the
// Neon compute can scale to zero between pings, and no named prepared
// statements are used so Neon's pooled (PgBouncer) endpoint works.
package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stay-alive/internal/config"
	"stay-alive/internal/secrets"
	"stay-alive/internal/store"
)

var migrations = []string{
	`CREATE TABLE IF NOT EXISTS stay_alive_targets (
		id              text PRIMARY KEY,
		name            text NOT NULL,
		target_type     text NOT NULL,
		url             text NOT NULL,
		schedule        text NOT NULL,
		enabled         boolean NOT NULL DEFAULT true,
		timeout_seconds integer NOT NULL DEFAULT 0,
		api_key         text NOT NULL DEFAULT '',
		table_name      text NOT NULL DEFAULT '',
		schema_name     text NOT NULL DEFAULT '',
		query           text NOT NULL DEFAULT '',
		method          text NOT NULL DEFAULT '',
		headers         text NOT NULL DEFAULT '',
		created_at      timestamptz NOT NULL DEFAULT now(),
		updated_at      timestamptz NOT NULL DEFAULT now()
	)`,
	`CREATE TABLE IF NOT EXISTS stay_alive_pings (
		id             text PRIMARY KEY,
		target_id      text NOT NULL,
		target_name    text NOT NULL,
		target_type    text NOT NULL,
		success        boolean NOT NULL,
		status_code    integer NOT NULL DEFAULT 0,
		message        text NOT NULL DEFAULT '',
		error          text NOT NULL DEFAULT '',
		latency_ms     bigint NOT NULL DEFAULT 0,
		trigger_source text NOT NULL DEFAULT '',
		pinged_at      timestamptz NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS stay_alive_pings_target_time_idx
		ON stay_alive_pings (target_id, pinged_at DESC)`,
}

type Store struct {
	pool  *pgxpool.Pool
	box   *secrets.Box
	label string
	// allowPlaintext lets rows written before an encryption key was set load
	// (used only by the -encrypt-existing migration).
	allowPlaintext bool
}

// Options tune how a Store reads stored credentials.
type Options struct {
	// AllowPlaintext accepts unencrypted credentials even when a key is set.
	AllowPlaintext bool
}

// Open connects, runs idempotent migrations, and returns a Store.
func Open(ctx context.Context, dsn string, box *secrets.Box, opts Options) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}

	// Let Neon scale to zero: hold no idle connections for long.
	cfg.MinConns = 0
	cfg.MaxConns = 4
	cfg.MaxConnIdleTime = 45 * time.Second
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.HealthCheckPeriod = 15 * time.Second
	// Unnamed statements only: safe behind PgBouncer transaction pooling.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	if cfg.ConnConfig.ConnectTimeout == 0 {
		// Generous: a suspended Neon compute can take a few seconds to wake.
		cfg.ConnConfig.ConnectTimeout = 20 * time.Second
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["application_name"]; !ok {
		cfg.ConnConfig.RuntimeParams["application_name"] = "stay-alive"
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}

	s := &Store{
		pool:           pool,
		box:            box,
		label:          describe(cfg.ConnConfig.Host, cfg.ConnConfig.Database),
		allowPlaintext: opts.AllowPlaintext,
	}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func describe(host, database string) string {
	kind := "Postgres"
	if strings.Contains(host, "neon.tech") {
		kind = "Neon"
	}
	return fmt.Sprintf("%s (%s/%s)", kind, host, database)
}

func (s *Store) migrate(ctx context.Context) error {
	for _, stmt := range migrations {
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

// Label is a human-readable description of the database (no credentials).
func (s *Store) Label() string { return s.label }

func (s *Store) Close() { s.pool.Close() }

// Targets returns the config.Persister view of the store.
func (s *Store) Targets() config.Persister { return targetStore{s} }

// History returns the store.Persister view of the store.
func (s *Store) History() store.Persister { return historyStore{s} }

// ---------------------------------------------------------------- targets

type targetStore struct{ s *Store }

// sealContext binds an encrypted column to its row and to the plaintext
// fields that decide what is done with the secret. Editing target_type,
// query, table, schema or method directly in the database (without the key)
// makes the credentials undecryptable instead of, say, running new SQL with
// the stored Postgres password.
func sealContext(t config.Target, column string) string {
	return strings.Join([]string{"stay-alive/v1", t.ID, column, string(t.Type), t.Query, t.Table, t.Schema, t.Method}, "\x1f")
}

func (ts targetStore) open(t config.Target, column, value string) (string, error) {
	return ts.s.box.Open(value, sealContext(t, column), ts.s.allowPlaintext)
}

func (ts targetStore) seal(t config.Target, column, value string) (string, error) {
	return ts.s.box.Seal(value, sealContext(t, column))
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (ts targetStore) LoadTargets(ctx context.Context) ([]config.Target, error) {
	return ts.loadWith(ctx, ts.s.pool)
}

func (ts targetStore) loadWith(ctx context.Context, q querier) ([]config.Target, error) {
	rows, err := q.Query(ctx, `
		SELECT id, name, target_type, url, schedule, enabled, timeout_seconds,
		       api_key, table_name, schema_name, query, method, headers
		FROM stay_alive_targets
		ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("load targets: %w", err)
	}
	defer rows.Close()

	var out []config.Target
	for rows.Next() {
		var (
			t                config.Target
			typ, url, apiKey string
			headersRaw       string
		)
		if err := rows.Scan(&t.ID, &t.Name, &typ, &url, &t.Schedule, &t.Enabled, &t.TimeoutSeconds,
			&apiKey, &t.Table, &t.Schema, &t.Query, &t.Method, &headersRaw); err != nil {
			return nil, fmt.Errorf("scan target: %w", err)
		}
		t.Type = config.TargetType(typ)
		if t.URL, err = ts.open(t, "url", url); err != nil {
			return nil, fmt.Errorf("target %q url: %w", t.ID, err)
		}
		if t.APIKey, err = ts.open(t, "api_key", apiKey); err != nil {
			return nil, fmt.Errorf("target %q api key: %w", t.ID, err)
		}
		headersJSON, err := ts.open(t, "headers", headersRaw)
		if err != nil {
			return nil, fmt.Errorf("target %q headers: %w", t.ID, err)
		}
		if headersJSON != "" {
			if err := json.Unmarshal([]byte(headersJSON), &t.Headers); err != nil {
				return nil, fmt.Errorf("target %q headers: %w", t.ID, err)
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (ts targetStore) SaveTarget(ctx context.Context, t config.Target) error {
	url, err := ts.seal(t, "url", t.URL)
	if err != nil {
		return err
	}
	apiKey, err := ts.seal(t, "api_key", t.APIKey)
	if err != nil {
		return err
	}
	headers := ""
	if len(t.Headers) > 0 {
		raw, err := json.Marshal(t.Headers)
		if err != nil {
			return err
		}
		if headers, err = ts.seal(t, "headers", string(raw)); err != nil {
			return err
		}
	}

	_, err = ts.s.pool.Exec(ctx, `
		INSERT INTO stay_alive_targets
			(id, name, target_type, url, schedule, enabled, timeout_seconds,
			 api_key, table_name, schema_name, query, method, headers)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			target_type = EXCLUDED.target_type,
			url = EXCLUDED.url,
			schedule = EXCLUDED.schedule,
			enabled = EXCLUDED.enabled,
			timeout_seconds = EXCLUDED.timeout_seconds,
			api_key = EXCLUDED.api_key,
			table_name = EXCLUDED.table_name,
			schema_name = EXCLUDED.schema_name,
			query = EXCLUDED.query,
			method = EXCLUDED.method,
			headers = EXCLUDED.headers,
			updated_at = now()`,
		t.ID, t.Name, string(t.Type), url, t.Schedule, t.Enabled, t.TimeoutSeconds,
		apiKey, t.Table, t.Schema, t.Query, t.Method, headers)
	if err != nil {
		return fmt.Errorf("upsert target: %w", err)
	}
	return nil
}

func (ts targetStore) DeleteTarget(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, ts.s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM stay_alive_pings WHERE target_id = $1`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM stay_alive_targets WHERE id = $1`, id)
		return err
	})
}

// ---------------------------------------------------------------- history

type historyStore struct{ s *Store }

func (hs historyStore) LoadRecent(ctx context.Context, perTarget int) ([]store.PingResult, error) {
	rows, err := hs.s.pool.Query(ctx, `
		SELECT id, target_id, target_name, target_type, success, status_code,
		       message, error, latency_ms, trigger_source, pinged_at
		FROM (
			SELECT p.*, row_number() OVER (PARTITION BY target_id ORDER BY pinged_at DESC) AS rn
			FROM stay_alive_pings p
		) ranked
		WHERE rn <= $1
		ORDER BY pinged_at DESC`, perTarget)
	if err != nil {
		return nil, fmt.Errorf("load history: %w", err)
	}
	defer rows.Close()

	var out []store.PingResult
	for rows.Next() {
		var r store.PingResult
		if err := rows.Scan(&r.ID, &r.TargetID, &r.TargetName, &r.TargetType, &r.Success, &r.StatusCode,
			&r.Message, &r.Error, &r.LatencyMs, &r.Trigger, &r.Timestamp); err != nil {
			return nil, fmt.Errorf("scan ping: %w", err)
		}
		r.Timestamp = r.Timestamp.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func (hs historyStore) Append(ctx context.Context, r store.PingResult, keep int) error {
	batch := &pgx.Batch{}
	batch.Queue(`
		INSERT INTO stay_alive_pings
			(id, target_id, target_name, target_type, success, status_code,
			 message, error, latency_ms, trigger_source, pinged_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING`,
		r.ID, r.TargetID, r.TargetName, r.TargetType, r.Success, r.StatusCode,
		cleanText(r.Message, 2000), cleanText(r.Error, 2000), r.LatencyMs, r.Trigger, r.Timestamp)
	if keep > 0 {
		batch.Queue(`
			DELETE FROM stay_alive_pings
			WHERE target_id = $1 AND id IN (
				SELECT id FROM stay_alive_pings
				WHERE target_id = $1
				ORDER BY pinged_at DESC
				OFFSET $2
			)`, r.TargetID, keep)
	}
	if err := hs.s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("append ping: %w", err)
	}
	return nil
}

func (hs historyStore) DeleteTarget(ctx context.Context, targetID string) error {
	_, err := hs.s.pool.Exec(ctx, `DELETE FROM stay_alive_pings WHERE target_id = $1`, targetID)
	return err
}

// cleanText makes arbitrary error text safe for a Postgres text column
// (valid UTF-8, no NUL bytes) and caps its length.
func cleanText(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}
