package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// fileConfig supports both the v2 "targets" schema and legacy v1 "servers" schema.
type fileConfig struct {
	Targets []rawTarget    `json:"targets,omitempty"`
	Servers []legacyServer `json:"servers,omitempty"`
}

type rawTarget struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           TargetType        `json:"type"`
	URL            string            `json:"url"`
	Schedule       string            `json:"schedule"`
	Enabled        *bool             `json:"enabled,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	APIKey         string            `json:"apiKey,omitempty"`
	Table          string            `json:"table,omitempty"`
	Schema         string            `json:"schema,omitempty"`
	Query          string            `json:"query,omitempty"`
	Method         string            `json:"method,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
}

type legacyServer struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Schedule string `json:"schedule"`
}

// ParseFile reads targets from a JSON config file (v2 "targets" or legacy v1
// "servers"). A missing or empty file yields no targets.
func ParseFile(path string) ([]Target, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}

	var fc fileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	var out []Target
	seenIDs := make(map[string]bool)
	add := func(t Target, index int) {
		normalizeTarget(&t)
		if t.ID == "" || seenIDs[t.ID] {
			t.ID = makeStableID(t.Name, index)
		}
		// Targets with the same name get a numeric suffix. It depends only
		// on the order in the file, so IDs (and the history keyed on them)
		// stay the same across restarts.
		if seenIDs[t.ID] {
			base := t.ID
			for n := 2; seenIDs[t.ID]; n++ {
				t.ID = fmt.Sprintf("%s-%d", base, n)
			}
		}
		seenIDs[t.ID] = true
		out = append(out, t)
	}

	for i, rt := range fc.Targets {
		enabled := true
		if rt.Enabled != nil {
			enabled = *rt.Enabled
		}
		add(Target{
			ID:             rt.ID,
			Name:           rt.Name,
			Type:           rt.Type,
			URL:            rt.URL,
			Schedule:       rt.Schedule,
			Enabled:        enabled,
			TimeoutSeconds: rt.TimeoutSeconds,
			APIKey:         rt.APIKey,
			Table:          rt.Table,
			Schema:         rt.Schema,
			Query:          rt.Query,
			Method:         rt.Method,
			Headers:        cloneHeaders(rt.Headers),
		}, i)
	}
	for i, s := range fc.Servers {
		add(Target{
			Name:     s.Name,
			URL:      s.URL,
			Schedule: s.Schedule,
			Enabled:  true,
		}, len(fc.Targets)+i)
	}
	return out, nil
}

// FilePersister stores targets in a local JSON file (written atomically, 0600).
type FilePersister struct {
	mu      sync.Mutex
	path    string
	targets []Target
}

func NewFilePersister(path string) *FilePersister {
	return &FilePersister{path: path}
}

func (f *FilePersister) LoadTargets(_ context.Context) ([]Target, error) {
	targets, err := ParseFile(f.path)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets = make([]Target, len(targets))
	for i, t := range targets {
		f.targets[i] = cloneTarget(t)
	}
	return targets, nil
}

func (f *FilePersister) SaveTarget(_ context.Context, t Target) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	next := make([]Target, 0, len(f.targets)+1)
	replaced := false
	for _, existing := range f.targets {
		if existing.ID == t.ID {
			next = append(next, cloneTarget(t))
			replaced = true
		} else {
			next = append(next, existing)
		}
	}
	if !replaced {
		next = append(next, cloneTarget(t))
	}
	if err := f.write(next); err != nil {
		return err
	}
	f.targets = next
	return nil
}

func (f *FilePersister) DeleteTarget(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	next := make([]Target, 0, len(f.targets))
	for _, existing := range f.targets {
		if existing.ID != id {
			next = append(next, existing)
		}
	}
	if err := f.write(next); err != nil {
		return err
	}
	f.targets = next
	return nil
}

func (f *FilePersister) write(targets []Target) error {
	if f.path == "" {
		return nil
	}
	if dir := filepath.Dir(f.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create config directory: %w", err)
		}
	}

	payload := struct {
		Targets []Target `json:"targets"`
	}{Targets: targets}
	if payload.Targets == nil {
		payload.Targets = []Target{}
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmpPath := f.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmpPath, f.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}
