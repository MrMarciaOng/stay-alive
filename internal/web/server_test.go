package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"stay-alive/internal/config"
	"stay-alive/internal/pinger"
	"stay-alive/internal/scheduler"
	"stay-alive/internal/store"
)

func setupTestServer(t *testing.T, authPass string) *Server {
	t.Helper()
	dir := t.TempDir()
	cfgMgr, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	hist, err := store.NewHistoryStore(context.Background(), store.NewFileHistory(filepath.Join(dir, "history.json")), store.Options{PerTarget: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hist.Close(context.Background()) })
	sched := scheduler.New(cfgMgr, pinger.New(), hist)
	t.Cleanup(func() { sched.Stop() })

	return NewServer(cfgMgr, sched, hist, Options{
		AuthUser: "admin",
		AuthPass: authPass,
		Version:  "test",
	})
}

func TestAPILifecycleAndAuth(t *testing.T) {
	// Mock Supabase endpoint
	mockSupa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "secret-key-123456" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer mockSupa.Close()

	srv := setupTestServer(t, "s3cr3t")

	// Health should bypass Basic Auth
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/health status = %d, want 200", rec.Code)
	}

	// Overview without auth -> 401
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/overview unauth status = %d, want 401", rec.Code)
	}

	// Static UI with auth -> 200
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Stay Alive") {
		t.Fatalf("GET / failed: code=%d", rec.Code)
	}

	// Create Supabase target
	body := map[string]any{
		"name":     "Mock Supabase",
		"type":     "supabase",
		"url":      mockSupa.URL,
		"apiKey":   "secret-key-123456",
		"table":    "keep_alive",
		"schedule": "0 9 */2 * *",
		"enabled":  true,
	}
	buf, _ := json.Marshal(body)
	req = httptest.NewRequest(http.MethodPost, "/api/targets", bytes.NewReader(buf))
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/targets status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var created TargetView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !created.HasAPIKey || strings.Contains(rec.Body.String(), "secret-key-123456") {
		t.Fatalf("API key must be masked in response: %s", rec.Body.String())
	}

	// Ping target
	req = httptest.NewRequest(http.MethodPost, "/api/targets/"+created.ID+"/ping", nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/targets/{id}/ping status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var pingRes store.PingResult
	if err := json.Unmarshal(rec.Body.Bytes(), &pingRes); err != nil {
		t.Fatal(err)
	}
	if !pingRes.Success {
		t.Fatalf("expected ping success, got %+v", pingRes)
	}

	// Toggle pause
	req = httptest.NewRequest(http.MethodPost, "/api/targets/"+created.ID+"/toggle", nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST toggle status = %d", rec.Code)
	}

	// Verify history recorded
	req = httptest.NewRequest(http.MethodGet, "/api/history?targetId="+created.ID, nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Mock Supabase") {
		t.Fatalf("GET /api/history unexpected: %d %s", rec.Code, rec.Body.String())
	}

	// Delete target
	req = httptest.NewRequest(http.MethodDelete, "/api/targets/"+created.ID, nil)
	req.SetBasicAuth("admin", "s3cr3t")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d", rec.Code)
	}
}

func TestCrossSiteWritesAreRejected(t *testing.T) {
	srv := setupTestServer(t, "")

	body := []byte(`{"name":"evil","type":"http","url":"https://example.com","schedule":"* * * * *"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/targets", bytes.NewReader(body))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST status = %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/ping-all", nil)
	req.Header.Set("Origin", "https://attacker.example")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign-Origin POST status = %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/ping-all", nil)
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin POST status = %d, want 200", rec.Code)
	}
}

func TestNoPasswordOnlyServesLocalClients(t *testing.T) {
	srv := setupTestServer(t, "")

	cases := []struct {
		remote, host string
		want         int
	}{
		{"127.0.0.1:50000", "127.0.0.1:8080", http.StatusOK},
		{"127.0.0.1:50000", "localhost:8080", http.StatusOK},
		{"[::1]:50000", "[::1]:8080", http.StatusOK},
		// DNS rebinding: local browser, foreign host name.
		{"127.0.0.1:50000", "rebind.attacker.test", http.StatusForbidden},
		// A local reverse proxy relaying a public domain.
		{"127.0.0.1:50000", "keepalive.example.com", http.StatusForbidden},
		// A remote client spoofing a loopback Host header.
		{"203.0.113.9:40000", "localhost", http.StatusForbidden},
		{"203.0.113.9:40000", "127.0.0.1:8080", http.StatusForbidden},
		// Docker port mapping: the peer is the bridge gateway.
		{"172.17.0.1:40000", "localhost:8080", http.StatusForbidden},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		req.RemoteAddr = c.remote
		req.Host = c.host
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("peer %s, Host %q: status %d, want %d", c.remote, c.host, rec.Code, c.want)
		}
	}
}

func TestTestConnectionNormalizesLikeSave(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer mock.Close()

	srv := setupTestServer(t, "pw")
	// Mixed-case type, padded URL and a trailing slash: Save accepts these
	// after normalizing, so Test Connection must too.
	body := `{"type":" Supabase ","url":"  ` + mock.URL + `/  ","apiKey":"sb_publishable_abc123456","table":"keep_alive"}`
	req := httptest.NewRequest(http.MethodPost, "/api/test-connection", strings.NewReader(body))
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("test-connection: %d %s", rec.Code, rec.Body.String())
	}
	var res store.PingResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if !res.Success || res.TargetType != "supabase" {
		t.Fatalf("result = %+v, want a successful supabase ping", res)
	}
}

func TestEditCannotRedirectStoredKey(t *testing.T) {
	srv := setupTestServer(t, "pw")
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodPost, "/api/targets", `{"name":"S","type":"supabase","url":"https://abc.supabase.co","apiKey":"sb_secret_REALKEY123","table":"keep_alive","schedule":"0 9 * * *","enabled":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created TargetView
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Same host, blank key: allowed (key kept).
	rec = do(http.MethodPut, "/api/targets/"+created.ID, `{"name":"S2","type":"supabase","url":"https://abc.supabase.co","apiKey":"","table":"keep_alive","schedule":"0 9 * * *","enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-host edit: %d %s", rec.Code, rec.Body.String())
	}
	// New host, blank key: must be rejected, for both save and test-connection.
	rec = do(http.MethodPut, "/api/targets/"+created.ID, `{"name":"S2","type":"supabase","url":"https://attacker.example","apiKey":"","table":"keep_alive","schedule":"0 9 * * *","enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("host-change edit should fail: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "/api/test-connection", `{"id":"`+created.ID+`","type":"supabase","url":"https://attacker.example","apiKey":"","table":"keep_alive"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("host-change test-connection should fail: %d %s", rec.Code, rec.Body.String())
	}
}
