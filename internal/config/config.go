package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

type Config struct {
	RootDir       string       `toml:"-"`
	CacheDir      string       `toml:"cache_dir"`
	OfflinePolicy string       `toml:"offline_policy"` // auto | always | never
	FetchCommands bool         `toml:"fetch_commands"`
	Arches        []string     `toml:"arches"`
	Cache         CacheConfig  `toml:"cache"`
	Download      DownloadConf `toml:"download"`
}

type CacheConfig struct {
	KeepVersions int `toml:"keep_versions"`
}

type DownloadConf struct {
	Concurrency int    `toml:"concurrency"`
	TimeoutSec  int    `toml:"timeout_sec"`
	Proxy       string `toml:"proxy"`
}

type RepoConfig struct {
	Name        string   `toml:"name"`
	Channel     string   `toml:"channel"`
	Priority    int      `toml:"priority"`
	Enabled     bool     `toml:"enabled"`
	Arches      []string `toml:"arches"`
	GPGKey      string   `toml:"gpg_key"`
	MirrorGroup string   `toml:"mirror_group"`
	Mirrors     []string `toml:"mirrors"`
}

type MirrorEntry struct {
	Name    string `toml:"name"`
	Region  string `toml:"region"`
	URL     string `toml:"url"`
	Enabled bool   `toml:"enabled"`
}

type MirrorGroup struct {
	Name    string        `toml:"name"`
	Mirrors []MirrorEntry `toml:"mirrors"`
}

func Default(rootDir string) *Config {
	if rootDir == "" {
		if env := os.Getenv("FMPM_ROOT"); env != "" {
			rootDir = env
		} else {
			rootDir = "/"
		}
	}
	return &Config{
		RootDir:       rootDir,
		CacheDir:      filepath.Join(rootDir, "var", "cache", "fmpm"),
		OfflinePolicy: "auto",
		FetchCommands: true,
		Arches:        []string{"x86_64", "i386"},
		Cache:         CacheConfig{KeepVersions: 2},
		Download:      DownloadConf{Concurrency: 4, TimeoutSec: 30},
	}
}

func Load(rootDir string) (*Config, error) {
	cfg := Default(rootDir)
	confPath := filepath.Join(cfg.RootDir, "etc", "fmpm", "fmpm.conf")
	data, err := os.ReadFile(confPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}
	if _, err := toml.Decode(string(data), cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", confPath, err)
	}
	cfg.RootDir = rootDir
	if cfg.CacheDir == "" {
		cfg.CacheDir = filepath.Join(cfg.RootDir, "var", "cache", "fmpm")
	}
	if cfg.OfflinePolicy == "" {
		cfg.OfflinePolicy = "auto"
	}
	if cfg.Download.Concurrency <= 0 {
		cfg.Download.Concurrency = 4
	}
	if cfg.Download.TimeoutSec <= 0 {
		cfg.Download.TimeoutSec = 30
	}
	return cfg, nil
}

func (c *Config) DBPath() string {
	return filepath.Join(c.RootDir, "var", "lib", "fmpm", "fmpm.db")
}

func (c *Config) LockPath() string {
	return filepath.Join(c.RootDir, "var", "lib", "fmpm", "fmpm.lock")
}

func (c *Config) JournalPath() string {
	return filepath.Join(c.RootDir, "var", "lib", "fmpm", "journal.json")
}

func (c *Config) OfflinePlanPath() string {
	return filepath.Join(c.RootDir, "var", "lib", "fmpm", "offline-plan.json")
}

func (c *Config) TriggersDir() string {
	return filepath.Join(c.RootDir, "usr", "lib", "fmpm", "triggers")
}

func (c *Config) ReposDir() string {
	return filepath.Join(c.RootDir, "etc", "fmpm", "repos.d")
}

func (c *Config) MirrorsDir() string {
	return filepath.Join(c.RootDir, "etc", "fmpm", "mirrors")
}

func (c *Config) KeysDir() string {
	return filepath.Join(c.RootDir, "etc", "fmpm", "keys")
}

// IsCustomRoot reports whether fmpm is targeting a chroot / empty-root directory instead of live "/".
func (c *Config) IsCustomRoot() bool {
	cleaned := filepath.Clean(c.RootDir)
	return cleaned != "/" && cleaned != ""
}

// ShouldUseOffline determines whether a transaction with maxImpact should be staged for @sre offline update.
func (c *Config) ShouldUseOffline(maxImpact string, forceOffline, forceOnline bool) bool {
	if forceOnline || c.IsCustomRoot() {
		return false
	}
	if forceOffline {
		return true
	}
	if maxImpact != "critical_runtime" {
		return false
	}
	switch c.OfflinePolicy {
	case "always":
		return true
	case "never":
		return false
	default: // "auto": use @sre offline updates on interactive desktops, avoid kicking SSH/containers offline
		if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
			return false
		}
		if _, err := os.Stat("/.dockerenv"); err == nil {
			return false
		}
		if _, err := os.Stat("/run/.containerenv"); err == nil {
			return false
		}
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") != ""
	}
}

func (c *Config) LoadRepos() ([]RepoConfig, error) {
	entries, err := os.ReadDir(c.ReposDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var repos []RepoConfig
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.ReposDir(), e.Name()))
		if err != nil {
			return nil, err
		}
		var rc RepoConfig
		rc.Priority = 50
		rc.Enabled = true
		if _, err := toml.Decode(string(raw), &rc); err != nil {
			return nil, fmt.Errorf("parse repo %s: %w", e.Name(), err)
		}
		if rc.MirrorGroup != "" && len(rc.Mirrors) == 0 {
			if mg, err := c.LoadMirrorGroup(rc.MirrorGroup); err == nil {
				for _, m := range mg.Mirrors {
					if m.Enabled && m.URL != "" {
						rc.Mirrors = append(rc.Mirrors, m.URL)
					}
				}
			}
		}
		if len(rc.Arches) == 0 {
			rc.Arches = c.Arches
		}
		repos = append(repos, rc)
	}
	sort.Slice(repos, func(i, j int) bool {
		if repos[i].Priority != repos[j].Priority {
			return repos[i].Priority > repos[j].Priority
		}
		return repos[i].Name < repos[j].Name
	})
	return repos, nil
}

func (c *Config) LoadMirrorGroup(name string) (*MirrorGroup, error) {
	path := filepath.Join(c.MirrorsDir(), name+".toml")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var mg MirrorGroup
	if _, err := toml.Decode(string(raw), &mg); err != nil {
		return nil, err
	}
	if mg.Name == "" {
		mg.Name = name
	}
	return &mg, nil
}

func (c *Config) SaveMirrorGroup(mg *MirrorGroup) error {
	if err := os.MkdirAll(c.MirrorsDir(), 0755); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(mg); err != nil {
		return err
	}
	path := filepath.Join(c.MirrorsDir(), mg.Name+".toml")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
