package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadLegacyServersConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacyJSON := `{
  "servers": [
    {
      "name": "Upstash Prod",
      "url": "rediss://default:secret123@example.upstash.io:6379",
      "schedule": "0 0 * * *"
    }
  ]
}`
	if err := os.WriteFile(path, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	targets := mgr.List()
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	got := targets[0]
	if got.Type != TypeUpstash {
		t.Errorf("expected upstash.io URL to infer type upstash, got %q", got.Type)
	}
	if !got.Enabled {
		t.Errorf("expected legacy target to be enabled")
	}
	if got.ID != "upstash-prod" {
		t.Errorf("expected stable id upstash-prod, got %q", got.ID)
	}

	pub := got.ToPublic()
	if strings.Contains(pub.URL, "secret123") {
		t.Errorf("public URL leaked password: %q", pub.URL)
	}
	if !strings.Contains(pub.URL, MaskedSecretPlaceholder) {
		t.Errorf("expected masked placeholder in %q", pub.URL)
	}
}

func TestAddUpdatePreservesSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	mgr, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	supa, err := mgr.Add(context.Background(), Target{
		Name:     "My Supabase",
		Type:     TypeSupabase,
		URL:      "https://abcxyz.supabase.co/",
		APIKey:   "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.supersecret",
		Table:    "keep_alive",
		Schedule: "0 9 */2 * *",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if supa.URL != "https://abcxyz.supabase.co" {
		t.Errorf("expected trailing slash trimmed, got %q", supa.URL)
	}

	// Update schedule without re-sending APIKey
	updated, err := mgr.Update(context.Background(), supa.ID, Target{
		Name:     "My Supabase Renamed",
		Type:     TypeSupabase,
		URL:      "https://abcxyz.supabase.co",
		APIKey:   "",
		Table:    "keep_alive",
		Schedule: "0 0 * * *",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if updated.APIKey != supa.APIKey {
		t.Errorf("expected API key to be preserved on blank update")
	}

	// Reload from disk to verify persistence
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload Load() error = %v", err)
	}
	got, ok := reloaded.Get(supa.ID)
	if !ok {
		t.Fatalf("expected target %q after reload", supa.ID)
	}
	if got.Name != "My Supabase Renamed" || got.Schedule != "0 0 * * *" || got.APIKey != supa.APIKey {
		t.Errorf("unexpected reloaded target: %+v", got)
	}
}

func TestValidateTargetErrors(t *testing.T) {
	cases := []struct {
		name   string
		target Target
	}{
		{
			name:   "missing supabase key",
			target: Target{Name: "S", Type: TypeSupabase, URL: "https://x.supabase.co", Schedule: "0 0 * * *"},
		},
		{
			name:   "bad cron",
			target: Target{Name: "R", Type: TypeRedis, URL: "redis://localhost:6379", Schedule: "not-a-cron"},
		},
		{
			name:   "wrong redis scheme",
			target: Target{Name: "R", Type: TypeRedis, URL: "https://localhost:6379", Schedule: "0 0 * * *"},
		},
		{
			name:   "wrong postgres scheme",
			target: Target{Name: "P", Type: TypePostgres, URL: "redis://localhost:5432", Schedule: "0 0 * * *"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateTarget(tc.target); err == nil {
				t.Errorf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestUpstashValidationAndSecretHydration(t *testing.T) {
	rest := Target{Name: "U", Type: TypeUpstash, URL: "https://eu1-x.upstash.io", Schedule: "0 0 * * *"}
	if err := ValidateTarget(rest); err == nil {
		t.Fatal("expected REST URL without token to fail validation")
	}
	rest.APIKey = "AXXXtoken"
	if err := ValidateTarget(rest); err != nil {
		t.Fatalf("REST URL with token should validate: %v", err)
	}
	tcp := Target{Name: "U", Type: TypeUpstash, URL: "rediss://default:pw@eu1-x.upstash.io:6379", Schedule: "0 0 * * *"}
	if err := ValidateTarget(tcp); err != nil {
		t.Fatalf("rediss URL should validate without token: %v", err)
	}

	mgr, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	created, err := mgr.Add(ctx, tcp)
	if err != nil {
		t.Fatal(err)
	}
	pub := created.ToPublic()
	if strings.Contains(pub.URL, ":pw@") {
		t.Fatalf("password leaked in public URL %q", pub.URL)
	}
	// Re-submitting the masked URL from the UI must keep the stored password.
	edit := tcp
	edit.URL = pub.URL
	edit.Schedule = "*/30 * * * *"
	updated, err := mgr.Update(ctx, created.ID, edit)
	if err != nil {
		t.Fatal(err)
	}
	if updated.URL != tcp.URL {
		t.Fatalf("masked URL was not hydrated: got %q", updated.URL)
	}

	createdREST, err := mgr.Add(ctx, rest)
	if err != nil {
		t.Fatal(err)
	}
	editREST := rest
	editREST.APIKey = ""
	updatedREST, err := mgr.Update(ctx, createdREST.ID, editREST)
	if err != nil {
		t.Fatal(err)
	}
	if updatedREST.APIKey != "AXXXtoken" {
		t.Fatalf("blank REST token should keep stored token, got %q", updatedREST.APIKey)
	}

	if err := mgr.Delete(ctx, "does-not-exist"); err != ErrNotFound {
		t.Fatalf("Delete unknown id: got %v, want ErrNotFound", err)
	}
}

func TestHydrateSplicesPasswordIntoEditedURL(t *testing.T) {
	existing := Target{Type: TypePostgres, URL: "postgresql://u:secret@db.example.com:6543/postgres?sslmode=require"}

	// Editing the database name while the password is still masked keeps the
	// edit and restores the password.
	in := Target{Type: TypePostgres, URL: "postgresql://u:********@db.example.com:6543/other?sslmode=require"}
	if err := HydrateSecrets(&in, existing); err != nil {
		t.Fatal(err)
	}
	if in.URL != "postgresql://u:secret@db.example.com:6543/other?sslmode=require" {
		t.Fatalf("edit lost or password not restored: %q", in.URL)
	}

	// Changing host or port with a masked password must not reuse it.
	for _, u := range []string{
		"postgresql://u:********@new-host.example.com:6543/postgres",
		"postgresql://u:********@db.example.com:5432/postgres",
		"postgresql://other:********@db.example.com:6543/postgres",
	} {
		in := Target{Type: TypePostgres, URL: u}
		if err := HydrateSecrets(&in, existing); err == nil {
			t.Errorf("%s: expected error, got %q", u, in.URL)
		}
	}
}

func TestMaskURLQueryParams(t *testing.T) {
	raw := "postgresql://u@db.example.com/db?sslmode=require&password=hunter2"
	masked := MaskURL(raw)
	if strings.Contains(masked, "hunter2") || !strings.Contains(masked, "sslmode=require") {
		t.Fatalf("MaskURL(%q) = %q", raw, masked)
	}
	in := Target{Type: TypePostgres, URL: masked}
	if err := HydrateSecrets(&in, Target{URL: raw}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in.URL, "password=hunter2") {
		t.Fatalf("query secret not restored: %q", in.URL)
	}
}

func TestDuplicateNamesGetStableIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"servers":[
  {"name":"Upstash","url":"rediss://default:a@one.upstash.io:6379","schedule":"0 0 * * *"},
  {"name":"Upstash","url":"rediss://default:b@two.upstash.io:6379","schedule":"0 0 * * *"},
  {"name":"Upstash","url":"rediss://default:c@three.upstash.io:6379","schedule":"0 0 * * *"}
]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	first, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i := range first {
		if first[i].ID != second[i].ID {
			t.Errorf("target %d: ID changed between loads: %q then %q", i, first[i].ID, second[i].ID)
		}
		if seen[first[i].ID] {
			t.Errorf("duplicate ID %q", first[i].ID)
		}
		seen[first[i].ID] = true
	}
	if got := []string{first[0].ID, first[1].ID, first[2].ID}; got[0] != "upstash" || got[1] != "upstash-2" || got[2] != "upstash-3" {
		t.Errorf("IDs = %v, want [upstash upstash-2 upstash-3]", got)
	}
}
