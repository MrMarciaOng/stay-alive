package pinger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"stay-alive/internal/config"
	"stay-alive/internal/store"
)

const (
	defaultTimeout = 10 * time.Second
	userAgent      = "stay-alive/2"
)

type Pinger struct {
	httpClient *http.Client
}

func New() *Pinger {
	return &Pinger{
		httpClient: &http.Client{
			// Each ping's context carries its own timeout (timeoutSeconds, up
			// to 120s); this is only a backstop.
			Timeout:       150 * time.Second,
			CheckRedirect: safeRedirect,
		},
	}
}

// safeRedirect follows at most 5 redirects and, when a redirect leaves the
// original host, drops every header except a small safe set. Go already strips
// Authorization/Cookie on cross-host redirects, but not Supabase's apikey
// header or custom headers such as X-Api-Key.
func safeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	if !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		for name := range req.Header {
			switch http.CanonicalHeaderKey(name) {
			case "User-Agent", "Accept", "Accept-Encoding":
			default:
				req.Header.Del(name)
			}
		}
	}
	return nil
}

func (p *Pinger) Ping(ctx context.Context, t config.Target, trigger string) store.PingResult {
	timeout := defaultTimeout
	if t.TimeoutSeconds > 0 {
		timeout = time.Duration(t.TimeoutSeconds) * time.Second
	}

	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	result := store.PingResult{
		TargetID:   t.ID,
		TargetName: t.Name,
		TargetType: string(t.Type),
		Timestamp:  start.UTC(),
		Trigger:    trigger,
	}

	var (
		msg        string
		statusCode int
		err        error
	)

	switch t.Type {
	case config.TypeRedis:
		msg, err = p.pingRedis(pingCtx, t)
	case config.TypeUpstash:
		if config.IsHTTPURL(t.URL) {
			msg, statusCode, err = p.pingUpstashREST(pingCtx, t)
		} else {
			msg, err = p.pingRedis(pingCtx, t)
		}
	case config.TypeSupabase:
		msg, statusCode, err = p.pingSupabase(pingCtx, t)
	case config.TypePostgres:
		msg, err = p.pingPostgres(pingCtx, t)
	case config.TypeHTTP:
		msg, statusCode, err = p.pingHTTP(pingCtx, t)
	default:
		err = fmt.Errorf("unsupported target type %q", t.Type)
	}

	result.LatencyMs = time.Since(start).Milliseconds()
	result.StatusCode = statusCode

	if err != nil {
		result.Success = false
		result.Error = err.Error()
		result.Message = "Ping failed"
		return result
	}

	result.Success = true
	result.Message = msg
	return result
}

func (p *Pinger) pingRedis(ctx context.Context, t config.Target) (string, error) {
	opt, err := redis.ParseURL(t.URL)
	if err != nil {
		return "", fmt.Errorf("parse redis URL: %w", err)
	}
	client := redis.NewClient(opt)
	defer client.Close()

	resp, err := client.Ping(ctx).Result()
	if err != nil {
		return "", fmt.Errorf("redis PING: %w", err)
	}
	return fmt.Sprintf("Redis %s", resp), nil
}

func (p *Pinger) pingSupabase(ctx context.Context, t config.Target) (string, int, error) {
	base := strings.TrimRight(t.URL, "/")
	var endpoint string
	hasTable := strings.TrimSpace(t.Table) != ""
	if hasTable {
		endpoint = fmt.Sprintf("%s/rest/v1/%s?select=*&limit=1", base, url.PathEscape(strings.TrimSpace(t.Table)))
	} else {
		endpoint = fmt.Sprintf("%s/rest/v1/", base)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build supabase request: %w", redactURLError(err))
	}
	req.Header.Set("apikey", t.APIKey)
	// Legacy anon/service_role keys are JWTs and go in Authorization too. The
	// newer sb_publishable_/sb_secret_ keys are not JWTs and must only be sent
	// in the apikey header.
	if looksLikeJWT(t.APIKey) {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if schema := strings.TrimSpace(t.Schema); schema != "" && schema != "public" {
		req.Header.Set("Accept-Profile", schema)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("supabase request: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(bodyBytes))
		if detail != "" {
			return "", resp.StatusCode, fmt.Errorf("supabase HTTP %d: %s", resp.StatusCode, detail)
		}
		return "", resp.StatusCode, fmt.Errorf("supabase HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	if hasTable {
		return fmt.Sprintf("HTTP %d — queried table %q", resp.StatusCode, t.Table), resp.StatusCode, nil
	}
	return fmt.Sprintf("HTTP %d — REST reachable (tip: set a table name to guarantee Postgres DB activity)", resp.StatusCode), resp.StatusCode, nil
}

// pingUpstashREST sends PING through Upstash's REST API
// (https://<db>.upstash.io + REST token), the URL/token pair shown in the
// Upstash console.
func (p *Pinger) pingUpstashREST(ctx context.Context, t config.Target) (string, int, error) {
	endpoint := strings.TrimRight(t.URL, "/") + "/ping"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build upstash request: %w", redactURLError(err))
	}
	req.Header.Set("Authorization", "Bearer "+t.APIKey)
	req.Header.Set("User-Agent", userAgent)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("upstash request: %w", redactURLError(err))
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	var parsed struct {
		Result any    `json:"result"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Error != "" {
		detail := parsed.Error
		if detail == "" {
			detail = strings.TrimSpace(string(body))
		}
		if detail == "" {
			detail = http.StatusText(resp.StatusCode)
		}
		return "", resp.StatusCode, fmt.Errorf("upstash HTTP %d: %s", resp.StatusCode, detail)
	}
	return fmt.Sprintf("Upstash REST %v", parsed.Result), resp.StatusCode, nil
}

func looksLikeJWT(key string) bool {
	return strings.HasPrefix(key, "eyJ") && strings.Count(key, ".") == 2
}

func (p *Pinger) pingPostgres(ctx context.Context, t config.Target) (string, error) {
	cfg, err := pgx.ParseConfig(t.URL)
	if err != nil {
		return "", fmt.Errorf("parse postgres URL: %w", err)
	}
	// Simple protocol ensures compatibility with Supabase Supavisor transaction pooler (port 6543).
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("connect postgres: %w", err)
	}
	defer conn.Close(context.Background())

	query := strings.TrimSpace(t.Query)
	if query == "" {
		query = "SELECT 1"
	}

	rows, err := conn.Query(ctx, query)
	if err != nil {
		return "", fmt.Errorf("execute query: %w", err)
	}
	for rows.Next() {
		// Drain rows cleanly.
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("read rows: %w", err)
	}
	rows.Close()

	return fmt.Sprintf("Postgres OK (%s)", query), nil
}

func (p *Pinger) pingHTTP(ctx context.Context, t config.Target) (string, int, error) {
	method := strings.ToUpper(strings.TrimSpace(t.Method))
	if method == "" {
		method = http.MethodGet
	}

	req, err := http.NewRequestWithContext(ctx, method, t.URL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build HTTP request: %w", redactURLError(err))
	}
	req.Header.Set("User-Agent", userAgent)
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("HTTP request: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", resp.StatusCode, fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)), resp.StatusCode, nil
}

// redactURLError drops the request URL from net/http and net/url errors.
// Their messages include the full URL, query string and all, and a target's
// query can carry tokens. Those errors end up in logs, the UI and stored
// ping history, so keep only the operation and the underlying cause.
func redactURLError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("%s: %w", uerr.Op, uerr.Err)
	}
	return err
}
