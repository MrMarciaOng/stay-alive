package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// FileHistory persists ping history to a local JSON file (newest first).
type FileHistory struct {
	mu      sync.Mutex
	path    string
	entries []PingResult
}

func NewFileHistory(path string) *FileHistory {
	return &FileHistory{path: path}
}

func (f *FileHistory) LoadRecent(_ context.Context, perTarget int) ([]PingResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.entries = nil
	if f.path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(f.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read history %s: %w", f.path, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	var loaded []PingResult
	if err := json.Unmarshal(data, &loaded); err != nil {
		// A corrupted history file should not block startup, but keep the
		// bad copy so the next write doesn't silently destroy it.
		backup := f.path + ".corrupt"
		if renameErr := os.Rename(f.path, backup); renameErr != nil {
			return nil, fmt.Errorf("history %s is unreadable (%v) and could not be moved aside: %w", f.path, err, renameErr)
		}
		log.Printf("[history] %s is unreadable (%v); moved it to %s and starting fresh", f.path, err, backup)
		return nil, nil
	}
	sort.SliceStable(loaded, func(i, j int) bool { return loaded[i].Timestamp.After(loaded[j].Timestamp) })
	f.entries = trimPerTarget(loaded, perTarget)

	out := make([]PingResult, len(f.entries))
	copy(out, f.entries)
	return out, nil
}

func (f *FileHistory) Append(_ context.Context, r PingResult, keep int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = trimPerTarget(append([]PingResult{r}, f.entries...), keep)
	return f.write()
}

func (f *FileHistory) DeleteTarget(_ context.Context, targetID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	filtered := f.entries[:0:0]
	for _, e := range f.entries {
		if e.TargetID != targetID {
			filtered = append(filtered, e)
		}
	}
	f.entries = filtered
	return f.write()
}

func (f *FileHistory) write() error {
	if f.path == "" {
		return nil
	}
	if dir := filepath.Dir(f.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	entries := f.entries
	if entries == nil {
		entries = []PingResult{}
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	tmpPath := f.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, f.path)
}

// trimPerTarget keeps at most keep entries per target, preserving order.
func trimPerTarget(entries []PingResult, keep int) []PingResult {
	if keep <= 0 {
		return entries
	}
	counts := make(map[string]int)
	out := entries[:0:0]
	for _, e := range entries {
		if counts[e.TargetID] >= keep {
			continue
		}
		counts[e.TargetID]++
		out = append(out, e)
	}
	return out
}
