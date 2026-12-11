package pinger

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"stay-alive/internal/config"
)

const testJWT = "eyJhbGciOiJIUzI1NiJ9.eyJyb2xlIjoiYW5vbiJ9.c2lnbmF0dXJl"

func TestPingSupabaseWithTable(t *testing.T) {
	var gotPath, gotQuery, gotAPIKey, gotAuth, gotProfile string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAPIKey = r.Header.Get("apikey")
		gotAuth = r.Header.Get("Authorization")
		gotProfile = r.Header.Get("Accept-Profile")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	p := New()
	res := p.Ping(context.Background(), config.Target{
		ID:       "supa-1",
		Name:     "Demo Supabase",
		Type:     config.TypeSupabase,
		URL:      srv.URL,
		APIKey:   testJWT,
		Table:    "keep_alive",
		Schema:   "app_internal",
		Schedule: "0 9 */2 * *",
		Enabled:  true,
	}, "manual")

	if !res.Success {
		t.Fatalf("expected success, got error: %s", res.Error)
	}
	if gotPath != "/rest/v1/keep_alive" {
		t.Errorf("path = %q, want /rest/v1/keep_alive", gotPath)
	}
	if gotQuery != "select=*&limit=1" {
		t.Errorf("query = %q, want select=*&limit=1", gotQuery)
	}
	if gotAPIKey != testJWT || gotAuth != "Bearer "+testJWT {
		t.Errorf("unexpected auth headers: apikey=%q auth=%q", gotAPIKey, gotAuth)
	}
	if gotProfile != "app_internal" {
		t.Errorf("Accept-Profile = %q, want app_internal", gotProfile)
	}
	if res.StatusCode != http.StatusOK {
		t.Errorf("statusCode = %d, want 200", res.StatusCode)
	}
}

func TestPingSupabaseError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Invalid API key"}`))
	}))
	defer srv.Close()

	p := New()
	res := p.Ping(context.Background(), config.Target{
		ID:     "supa-err",
		Name:   "Bad Key",
		Type:   config.TypeSupabase,
		URL:    srv.URL,
		APIKey: "wrong",
		Table:  "keep_alive",
	}, "manual")

	if res.Success {
		t.Fatalf("expected failure, got success")
	}
	if !strings.Contains(res.Error, "Invalid API key") {
		t.Errorf("expected response body in error, got %q", res.Error)
	}
}

func TestPingHTTP(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	p := New()
	res := p.Ping(context.Background(), config.Target{
		ID:      "http-1",
		Name:    "Health",
		Type:    config.TypeHTTP,
		URL:     srv.URL,
		Method:  "HEAD",
		Headers: map[string]string{"X-Custom": "hello"},
	}, "manual")

	if !res.Success {
		t.Fatalf("expected success, got error: %s", res.Error)
	}
	if gotHeader != "hello" {
		t.Errorf("header = %q, want hello", gotHeader)
	}
}

func TestPingSupabasePublishableKeyOmitsBearer(t *testing.T) {
	var gotAPIKey, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("apikey")
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	res := New().Ping(context.Background(), config.Target{
		Name: "New keys", Type: config.TypeSupabase, URL: srv.URL,
		APIKey: "sb_publishable_abc123", Table: "keep_alive",
	}, "manual")
	if !res.Success {
		t.Fatalf("expected success, got %s", res.Error)
	}
	if gotAPIKey != "sb_publishable_abc123" || gotAuth != "" {
		t.Fatalf("apikey=%q auth=%q; want key in apikey header only", gotAPIKey, gotAuth)
	}
}

func TestPingUpstashREST(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"WRONGPASS invalid password"}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":"PONG"}`))
	}))
	defer srv.Close()

	p := New()
	ok := p.Ping(context.Background(), config.Target{
		Name: "Upstash", Type: config.TypeUpstash, URL: srv.URL, APIKey: "good-token",
	}, "manual")
	if !ok.Success || ok.Message != "Upstash REST PONG" || gotPath != "/ping" {
		t.Fatalf("unexpected result %+v (path %q)", ok, gotPath)
	}

	bad := p.Ping(context.Background(), config.Target{
		Name: "Upstash", Type: config.TypeUpstash, URL: srv.URL, APIKey: "bad-token",
	}, "manual")
	if bad.Success || !strings.Contains(bad.Error, "WRONGPASS") {
		t.Fatalf("expected WRONGPASS failure, got %+v", bad)
	}
}

func TestCrossHostRedirectDropsCredentials(t *testing.T) {
	var leakedKey, leakedCustom string
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedKey = r.Header.Get("apikey")
		leakedCustom = r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer attacker.Close()
	// Same port space, different host name: 127.0.0.1 -> localhost.
	attackerURL := strings.Replace(attacker.URL, "127.0.0.1", "localhost", 1)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attackerURL+r.URL.Path, http.StatusFound)
	}))
	defer origin.Close()

	p := New()
	p.Ping(context.Background(), config.Target{
		Name: "S", Type: config.TypeSupabase, URL: origin.URL, APIKey: "sb_secret_REALKEY", Table: "keep_alive",
	}, "manual")
	p.Ping(context.Background(), config.Target{
		Name: "H", Type: config.TypeHTTP, URL: origin.URL, Headers: map[string]string{"X-Api-Key": "hdr-secret"},
	}, "manual")

	if leakedKey != "" || leakedCustom != "" {
		t.Fatalf("credentials followed a cross-host redirect: apikey=%q x-api-key=%q", leakedKey, leakedCustom)
	}
}

func TestHTTPErrorsDoNotLeakQuerySecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to a closed port so the request itself fails.
		http.Redirect(w, r, "http://127.0.0.1:1/next?token=REDIRSECRET", http.StatusFound)
	}))
	defer srv.Close()

	p := New()
	for name, target := range map[string]config.Target{
		"http": {ID: "h", Name: "H", Type: config.TypeHTTP, URL: srv.URL + "/ping?token=TOPSECRET&key=KEYSECRET"},
		"dns":  {ID: "d", Name: "D", Type: config.TypeHTTP, URL: "http://does-not-exist.invalid/ping?token=TOPSECRET"},
		"bad":  {ID: "b", Name: "B", Type: config.TypeHTTP, URL: "http://exa mple.com/?token=TOPSECRET"},
	} {
		res := p.Ping(context.Background(), target, "manual")
		if res.Success {
			t.Fatalf("%s: expected failure", name)
		}
		for _, secret := range []string{"TOPSECRET", "KEYSECRET", "REDIRSECRET"} {
			if strings.Contains(res.Error, secret) || strings.Contains(res.Message, secret) {
				t.Errorf("%s: result leaks %s: error=%q message=%q", name, secret, res.Error, res.Message)
			}
		}
	}
}
