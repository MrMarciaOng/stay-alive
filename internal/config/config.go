package config

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

// persistTimeout bounds every storage write so a hung database cannot wedge
// the UI or scheduler.
const persistTimeout = 30 * time.Second

type TargetType string

const (
	TypeSupabase TargetType = "supabase"
	TypeUpstash  TargetType = "upstash"
	TypeRedis    TargetType = "redis"
	TypePostgres TargetType = "postgres"
	TypeHTTP     TargetType = "http"
)

const MaskedSecretPlaceholder = "********"

// ErrNotFound is returned when a target ID does not exist.
var ErrNotFound = errors.New("target not found")

type Target struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           TargetType        `json:"type"`
	URL            string            `json:"url"`
	Schedule       string            `json:"schedule"`
	Enabled        bool              `json:"enabled"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	APIKey         string            `json:"apiKey,omitempty"`
	Table          string            `json:"table,omitempty"`
	Schema         string            `json:"schema,omitempty"`
	Query          string            `json:"query,omitempty"`
	Method         string            `json:"method,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
}

// PublicTarget is a sanitized representation safe to return to the web UI.
type PublicTarget struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           TargetType        `json:"type"`
	URL            string            `json:"url"`
	Schedule       string            `json:"schedule"`
	Enabled        bool              `json:"enabled"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	HasAPIKey      bool              `json:"hasApiKey,omitempty"`
	APIKeyPreview  string            `json:"apiKeyPreview,omitempty"`
	Table          string            `json:"table,omitempty"`
	Schema         string            `json:"schema,omitempty"`
	Query          string            `json:"query,omitempty"`
	Method         string            `json:"method,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
}

// Persister is the durable storage behind the in-memory Manager.
// Implementations: FilePersister (local JSON) and pgstore (Neon / Postgres).
type Persister interface {
	LoadTargets(ctx context.Context) ([]Target, error)
	SaveTarget(ctx context.Context, t Target) error
	DeleteTarget(ctx context.Context, id string) error
}

// Manager keeps all targets in memory (so the UI and scheduler never wait on
// the database) and writes every change through to its Persister.
//
// writeMu serializes mutations, including the storage round trip; mu only
// guards the in-memory slice and is never held during I/O, so readers (the
// dashboard, cron jobs) are never blocked by a slow database.
type Manager struct {
	writeMu sync.Mutex
	mu      sync.RWMutex
	persist Persister
	targets []Target
}

func NewManager(ctx context.Context, p Persister) (*Manager, error) {
	loaded, err := p.LoadTargets(ctx)
	if err != nil {
		return nil, err
	}
	m := &Manager{persist: p, targets: make([]Target, 0, len(loaded))}
	for _, t := range loaded {
		m.targets = append(m.targets, cloneTarget(t))
	}
	return m, nil
}

// Load is a convenience constructor for a file-backed manager.
func Load(path string) (*Manager, error) {
	return NewManager(context.Background(), NewFilePersister(path))
}

func (m *Manager) List() []Target {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]Target, len(m.targets))
	for i, t := range m.targets {
		out[i] = cloneTarget(t)
	}
	return out
}

func (m *Manager) Get(id string) (Target, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, t := range m.targets {
		if t.ID == id {
			return cloneTarget(t), true
		}
	}
	return Target{}, false
}

func (m *Manager) Add(ctx context.Context, t Target) (Target, error) {
	normalizeTarget(&t)
	if err := ValidateTarget(t); err != nil {
		return Target{}, err
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	if _, exists := m.Get(t.ID); t.ID == "" || exists {
		t.ID = generateID()
	}
	if err := m.save(ctx, t); err != nil {
		return Target{}, err
	}

	m.mu.Lock()
	m.targets = append(m.targets, cloneTarget(t))
	m.mu.Unlock()
	return cloneTarget(t), nil
}

func (m *Manager) Update(ctx context.Context, id string, incoming Target) (Target, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	existing, ok := m.Get(id)
	if !ok {
		return Target{}, ErrNotFound
	}

	merged := incoming
	merged.ID = id
	normalizeTarget(&merged)
	if err := HydrateSecrets(&merged, existing); err != nil {
		return Target{}, err
	}
	if err := ValidateTarget(merged); err != nil {
		return Target{}, err
	}
	if err := m.save(ctx, merged); err != nil {
		return Target{}, err
	}
	m.replace(merged)
	return cloneTarget(merged), nil
}

// Toggle flips Enabled atomically (two quick clicks cannot cancel each other).
func (m *Manager) Toggle(ctx context.Context, id string) (Target, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	t, ok := m.Get(id)
	if !ok {
		return Target{}, ErrNotFound
	}
	t.Enabled = !t.Enabled
	if err := m.save(ctx, t); err != nil {
		return Target{}, err
	}
	m.replace(t)
	return cloneTarget(t), nil
}

func (m *Manager) SetEnabled(ctx context.Context, id string, enabled bool) (Target, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	t, ok := m.Get(id)
	if !ok {
		return Target{}, ErrNotFound
	}
	t.Enabled = enabled
	if err := m.save(ctx, t); err != nil {
		return Target{}, err
	}
	m.replace(t)
	return cloneTarget(t), nil
}

func (m *Manager) Delete(ctx context.Context, id string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	if _, ok := m.Get(id); !ok {
		return ErrNotFound
	}
	pctx, cancel := context.WithTimeout(ctx, persistTimeout)
	defer cancel()
	if err := m.persist.DeleteTarget(pctx, id); err != nil {
		return fmt.Errorf("delete target: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for i, t := range m.targets {
		if t.ID == id {
			m.targets = append(m.targets[:i], m.targets[i+1:]...)
			break
		}
	}
	return nil
}

func (m *Manager) save(ctx context.Context, t Target) error {
	pctx, cancel := context.WithTimeout(ctx, persistTimeout)
	defer cancel()
	if err := m.persist.SaveTarget(pctx, t); err != nil {
		return fmt.Errorf("save target: %w", err)
	}
	return nil
}

func (m *Manager) replace(t Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.targets {
		if m.targets[i].ID == t.ID {
			m.targets[i] = cloneTarget(t)
			return
		}
	}
}

// HydrateSecrets fills secrets the UI never sees back in from the stored
// version of the same target: a blank URL, masked passwords / query
// parameters, a blank API key, and masked header values.
//
// Stored secrets are only reused while the edited URL still points at the
// same scheme, host and port (and username). Otherwise the caller must
// re-enter them, so a secret can never be redirected to a different server.
func HydrateSecrets(incoming *Target, existing Target) error {
	if incoming.URL == "" {
		incoming.URL = existing.URL
	}

	sameServer := sameEndpoint(incoming.URL, existing.URL)

	if strings.Contains(incoming.URL, MaskedSecretPlaceholder) {
		if !sameServer {
			return errors.New("the host changed, so the stored password can't be reused: paste the full URL including its password")
		}
		restored, err := restoreMaskedURL(incoming.URL, existing.URL)
		if err != nil {
			return err
		}
		incoming.URL = restored
	}

	if incoming.APIKey == "" && sameServer && UsesAPIKey(incoming.Type, incoming.URL) {
		incoming.APIKey = existing.APIKey
	}

	for k, v := range incoming.Headers {
		if v != MaskedSecretPlaceholder {
			continue
		}
		prev, ok := existing.Headers[k]
		if !ok || !sameServer {
			return fmt.Errorf("header %q is masked; re-enter its value (stored values are only reused for the same host)", k)
		}
		incoming.Headers[k] = prev
	}
	return nil
}

// sameEndpoint reports whether two URLs share scheme, host:port and username.
func sameEndpoint(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		ua.User.Username() == ub.User.Username()
}

// restoreMaskedURL splices the stored password and masked query values into
// the edited URL, keeping every other edit (path, database, other params).
func restoreMaskedURL(edited, stored string) (string, error) {
	ue, err := url.Parse(edited)
	if err != nil {
		return "", fmt.Errorf("invalid url: %w", err)
	}
	us, err := url.Parse(stored)
	if err != nil {
		return "", fmt.Errorf("stored url is invalid: %w", err)
	}

	if ue.User != nil {
		if pw, ok := ue.User.Password(); ok && pw == MaskedSecretPlaceholder {
			storedPW, ok := us.User.Password()
			if !ok {
				return "", errors.New("no stored password to reuse: paste the full URL")
			}
			ue.User = url.UserPassword(ue.User.Username(), storedPW)
		}
	}

	q := ue.Query()
	changed := false
	for key, vals := range q {
		for i, v := range vals {
			if v != MaskedSecretPlaceholder {
				continue
			}
			storedVals := us.Query()[key]
			if i >= len(storedVals) {
				return "", fmt.Errorf("no stored value for %q: paste the full URL", key)
			}
			q[key][i] = storedVals[i]
			changed = true
		}
	}
	if changed {
		ue.RawQuery = q.Encode()
	}

	out := ue.String()
	if strings.Contains(out, MaskedSecretPlaceholder) || strings.Contains(out, url.QueryEscape(MaskedSecretPlaceholder)) {
		return "", errors.New("url still contains a masked value: paste the full URL")
	}
	return out, nil
}

// UsesAPIKey reports whether a target of this type/URL authenticates with APIKey.
func UsesAPIKey(t TargetType, rawURL string) bool {
	switch t {
	case TypeSupabase:
		return true
	case TypeUpstash:
		return IsHTTPURL(rawURL)
	default:
		return false
	}
}

func IsHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

func ValidateTarget(t Target) error {
	if strings.TrimSpace(t.Name) == "" {
		return errors.New("name is required")
	}
	if strings.TrimSpace(t.Schedule) == "" {
		return errors.New("schedule is required")
	}
	if _, err := cron.ParseStandard(t.Schedule); err != nil {
		return fmt.Errorf("invalid cron schedule %q: %w", t.Schedule, err)
	}
	if t.TimeoutSeconds < 0 || t.TimeoutSeconds > 120 {
		return errors.New("timeoutSeconds must be between 1 and 120")
	}
	if strings.TrimSpace(t.URL) == "" {
		return errors.New("url is required")
	}

	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid url %q", MaskURL(t.URL))
	}

	switch t.Type {
	case TypeSupabase:
		if u.Scheme != "http" && u.Scheme != "https" {
			return errors.New("supabase url must start with https://")
		}
		if strings.TrimSpace(t.APIKey) == "" {
			return errors.New("an API key is required for supabase targets")
		}
	case TypeUpstash:
		switch u.Scheme {
		case "redis", "rediss":
		case "http", "https":
			if strings.TrimSpace(t.APIKey) == "" {
				return errors.New("the REST token is required when using an Upstash REST URL")
			}
		default:
			return errors.New("upstash url must be a REST URL (https://…upstash.io) or a Redis URL (rediss://…)")
		}
	case TypeRedis:
		if u.Scheme != "redis" && u.Scheme != "rediss" {
			return errors.New("redis url must start with redis:// or rediss://")
		}
	case TypePostgres:
		if u.Scheme != "postgres" && u.Scheme != "postgresql" {
			return errors.New("postgres url must start with postgres:// or postgresql://")
		}
	case TypeHTTP:
		if u.Scheme != "http" && u.Scheme != "https" {
			return errors.New("http url must start with https:// or http://")
		}
		if t.Method != "" {
			switch strings.ToUpper(t.Method) {
			case "GET", "HEAD", "POST":
			default:
				return fmt.Errorf("unsupported http method %q (use GET, HEAD, or POST)", t.Method)
			}
		}
	default:
		return fmt.Errorf("unsupported target type %q (must be supabase, upstash, redis, postgres, or http)", t.Type)
	}

	return nil
}

func (t Target) ToPublic() PublicTarget {
	pt := PublicTarget{
		ID:             t.ID,
		Name:           t.Name,
		Type:           t.Type,
		URL:            MaskURL(t.URL),
		Schedule:       t.Schedule,
		Enabled:        t.Enabled,
		TimeoutSeconds: t.TimeoutSeconds,
		Table:          t.Table,
		Schema:         t.Schema,
		Query:          t.Query,
		Method:         t.Method,
	}

	if t.APIKey != "" {
		pt.HasAPIKey = true
		pt.APIKeyPreview = MaskSecret(t.APIKey)
	}

	if len(t.Headers) > 0 {
		pt.Headers = make(map[string]string, len(t.Headers))
		for k, v := range t.Headers {
			if isSensitiveHeader(k) {
				pt.Headers[k] = MaskedSecretPlaceholder
			} else {
				pt.Headers[k] = v
			}
		}
	}

	return pt
}

func isSensitiveHeader(name string) bool {
	lower := strings.ToLower(name)
	for _, s := range []string{"auth", "key", "token", "secret", "cookie", "password"} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// MaskURL hides the password in a URL's userinfo and the values of
// credential-looking query parameters (password, token, key, secret, …).
func MaskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	masked := false
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "MASKEDPLACEHOLDER")
			masked = true
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		for key, vals := range q {
			if !isSensitiveParam(key) {
				continue
			}
			for i := range vals {
				q[key][i] = "MASKEDPLACEHOLDER"
				masked = true
			}
		}
		if masked {
			u.RawQuery = q.Encode()
		}
	}
	if !masked {
		return raw
	}
	return strings.ReplaceAll(u.String(), "MASKEDPLACEHOLDER", MaskedSecretPlaceholder)
}

func isSensitiveParam(name string) bool {
	lower := strings.ToLower(name)
	for _, s := range []string{"pass", "pwd", "token", "key", "secret", "auth", "signature", "sig"} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

func MaskSecret(secret string) string {
	s := strings.TrimSpace(secret)
	if len(s) == 0 {
		return ""
	}
	if len(s) <= 12 {
		return MaskedSecretPlaceholder
	}
	return s[:4] + "••••" + s[len(s)-4:]
}

// Normalize applies the same clean-up Add and Update do (trimming, type
// inference, default method), so callers that only test a target see exactly
// what would be saved.
func Normalize(t *Target) { normalizeTarget(t) }

func normalizeTarget(t *Target) {
	t.ID = strings.TrimSpace(t.ID)
	t.Name = strings.TrimSpace(t.Name)
	t.Type = TargetType(strings.ToLower(strings.TrimSpace(string(t.Type))))
	t.URL = strings.TrimSpace(t.URL)
	t.Schedule = strings.TrimSpace(t.Schedule)
	t.APIKey = strings.TrimSpace(t.APIKey)
	t.Table = strings.TrimSpace(t.Table)
	t.Schema = strings.TrimSpace(t.Schema)
	t.Query = strings.TrimSpace(t.Query)
	t.Method = strings.ToUpper(strings.TrimSpace(t.Method))
	if t.Type == "" {
		t.Type = InferType(t.URL)
	}
	if t.Type == TypeHTTP && t.Method == "" {
		t.Method = "GET"
	}
	if t.Type == TypeSupabase || (t.Type == TypeUpstash && IsHTTPURL(t.URL)) {
		t.URL = strings.TrimRight(t.URL, "/")
	}
	if len(t.Headers) == 0 {
		t.Headers = nil
	}
}

// InferType guesses the target type from a URL (used for legacy configs).
func InferType(rawURL string) TargetType {
	lower := strings.ToLower(rawURL)
	isUpstash := strings.Contains(lower, ".upstash.io")
	switch {
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return TypePostgres
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		if strings.Contains(lower, ".supabase.co") {
			return TypeSupabase
		}
		if isUpstash {
			return TypeUpstash
		}
		return TypeHTTP
	default:
		if isUpstash {
			return TypeUpstash
		}
		return TypeRedis
	}
}

func makeStableID(name string, index int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return fmt.Sprintf("target-%d", index+1)
	}
	return slug
}

func generateID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "tgt_" + hex.EncodeToString(b)
}

func cloneTarget(t Target) Target {
	cp := t
	cp.Headers = cloneHeaders(t.Headers)
	return cp
}

func cloneHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	cp := make(map[string]string, len(h))
	for k, v := range h {
		cp[k] = v
	}
	return cp
}
