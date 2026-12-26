package triggers

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Trigger struct {
	Name       string   `toml:"name"`
	Order      int      `toml:"order"`
	MatchPaths []string `toml:"match_paths"`
	Events     []string `toml:"events"`
	RootAware  bool     `toml:"root_aware"`
	TimeoutSec int      `toml:"timeout_sec"`
	Exec       string   `toml:"exec"`
}

func LoadAll(dir string) ([]Trigger, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Trigger
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var t Trigger
		t.Order = 50
		t.TimeoutSec = 60
		if _, err := toml.Decode(string(raw), &t); err != nil {
			return nil, fmt.Errorf("parse trigger %s: %w", e.Name(), err)
		}
		if t.Name == "" {
			t.Name = strings.TrimSuffix(e.Name(), ".toml")
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Match returns all triggers (in ascending order) whose match_paths match at least one touched path.
func Match(all []Trigger, touchedPaths []string, event string) []Trigger {
	var matched []Trigger
	for _, t := range all {
		if !matchesEvent(t.Events, event) {
			continue
		}
		if matchesAnyPath(t.MatchPaths, touchedPaths) {
			matched = append(matched, t)
		}
	}
	return matched
}

func Run(t Trigger, rootDir string, customRoot bool) (skipped bool, err error) {
	if customRoot && !t.RootAware {
		return true, nil
	}
	if strings.TrimSpace(t.Exec) == "" {
		return false, nil
	}
	timeout := time.Duration(t.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", t.Exec)
	cmd.Env = buildTriggerEnv(rootDir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("trigger %s failed: %w", t.Name, err)
	}
	return false, nil
}

func buildTriggerEnv(rootDir string) []string {
	requiredDirs := []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"}
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	foundPath := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			foundPath = true
			cur := strings.TrimPrefix(kv, "PATH=")
			parts := filepath.SplitList(cur)
			seen := make(map[string]bool, len(parts))
			for _, p := range parts {
				seen[p] = true
			}
			for _, req := range requiredDirs {
				if !seen[req] {
					parts = append(parts, req)
				}
			}
			out = append(out, "PATH="+strings.Join(parts, string(os.PathListSeparator)))
			continue
		}
		out = append(out, kv)
	}
	if !foundPath {
		out = append(out, "PATH="+strings.Join(requiredDirs, string(os.PathListSeparator)))
	}
	out = append(out, "FMPM_ROOT="+rootDir)
	return out
}

func matchesEvent(events []string, ev string) bool {
	if len(events) == 0 || ev == "" {
		return true
	}
	for _, e := range events {
		if e == ev {
			return true
		}
	}
	return false
}

func matchesAnyPath(patterns, paths []string) bool {
	for _, p := range paths {
		for _, pat := range patterns {
			if ok, _ := filepath.Match(pat, p); ok {
				return true
			}
			// Prefix fallback for directory globs like /usr/lib/sysusers.d/*
			if strings.HasSuffix(pat, "/*") {
				prefix := strings.TrimSuffix(pat, "*")
				if strings.HasPrefix(p, prefix) {
					return true
				}
			}
		}
	}
	return false
}
