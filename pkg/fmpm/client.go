package fmpm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/repo"
	"github.com/flmpst/fmpm/internal/solverbridge"
	"github.com/flmpst/fmpm/internal/tx"
	"github.com/flmpst/libsolver/v2"
	"github.com/BurntSushi/toml"
)

// RepoPackage is the public read-only view of a package in synced repositories.
type RepoPackage struct {
	Name         string `json:"name"`
	Version      string `json:"version"`
	Architecture string `json:"architecture"`
	Description  string `json:"description"`
	Repository   string `json:"repository"`
	Impact       string `json:"impact,omitempty"`
}

// RepoSummary is the public read-only view of a configured repository.
type RepoSummary struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Priority int    `json:"priority"`
}

// OfflinePlan is the public view of a staged @sre offline update plan.
type OfflinePlan = tx.OfflinePlan

// Client provides a clean, zero-CGO public Go API for sysmanager and other Go services.
// Callers never touch fmpm.db or internal paths directly.
type Client struct {
	Cfg    *config.Config
	DB     *db.DB
	Engine *tx.Engine
}

func Open(rootDir string) (*Client, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		return nil, err
	}
	return &Client{
		Cfg:    cfg,
		DB:     database,
		Engine: tx.NewEngine(cfg, database),
	}, nil
}

func (c *Client) Close() error {
	if c == nil || c.DB == nil {
		return nil
	}
	return c.DB.Close()
}

func (c *Client) PackageInfo(name string) (*RepoPackage, error) {
	if name == "" {
		return nil, fmt.Errorf("fmpm: package name is empty")
	}
	var p RepoPackage
	var metaJSON string
	err := c.DB.Conn().QueryRow(`
		SELECT name, version, arch, repo, meta_json
		FROM repo_packages WHERE name = ? ORDER BY version DESC LIMIT 1
	`, name).Scan(&p.Name, &p.Version, &p.Architecture, &p.Repository, &metaJSON)
	if err != nil {
		return nil, fmt.Errorf("fmpm: package %s not found", name)
	}
	var meta struct {
		Description string `json:"description"`
		Impact      string `json:"impact"`
	}
	_ = json.Unmarshal([]byte(metaJSON), &meta)
	p.Description = meta.Description
	p.Impact = meta.Impact
	return &p, nil
}

func (c *Client) SearchPackages(query string) ([]RepoPackage, error) {
	if query == "" {
		return []RepoPackage{}, nil
	}
	q := "%" + strings.ToLower(query) + "%"
	rows, err := c.DB.Conn().Query(`
		SELECT name, version, arch, repo, meta_json
		FROM repo_packages
		WHERE lower(name) LIKE ? OR lower(meta_json) LIKE ?
		ORDER BY name, version DESC LIMIT 50
	`, q, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []RepoPackage
	for rows.Next() {
		var p RepoPackage
		var metaJSON string
		if err := rows.Scan(&p.Name, &p.Version, &p.Architecture, &p.Repository, &metaJSON); err != nil {
			continue
		}
		var meta struct {
			Description string `json:"description"`
			Impact      string `json:"impact"`
		}
		_ = json.Unmarshal([]byte(metaJSON), &meta)
		p.Description = meta.Description
		p.Impact = meta.Impact
		result = append(result, p)
	}
	if result == nil {
		result = []RepoPackage{}
	}
	return result, rows.Err()
}

func (c *Client) ListKnownPackageNames() ([]string, error) {
	rows, err := c.DB.Conn().Query(`SELECT DISTINCT name FROM repo_packages ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			names = append(names, n)
		}
	}
	return names, rows.Err()
}

func (c *Client) RepoList() ([]RepoSummary, error) {
	repos, err := c.Cfg.LoadRepos()
	if err != nil {
		return nil, err
	}
	out := make([]RepoSummary, 0, len(repos))
	for _, rc := range repos {
		if !rc.Enabled {
			continue
		}
		u := ""
		if len(rc.Mirrors) > 0 {
			u = rc.Mirrors[0]
		}
		out = append(out, RepoSummary{
			Name:     rc.Name,
			URL:      u,
			Priority: rc.Priority,
		})
	}
	return out, nil
}

func (c *Client) RepoAdd(name, url string, priority int) error {
	if name == "" || url == "" {
		return fmt.Errorf("fmpm: repo name and url are required")
	}
	if priority <= 0 {
		priority = 50
	}
	if err := os.MkdirAll(c.Cfg.ReposDir(), 0755); err != nil {
		return err
	}
	rc := config.RepoConfig{
		Name:     name,
		Channel:  "rolling",
		Priority: priority,
		Enabled:  true,
		Arches:   c.Cfg.Arches,
		Mirrors:  []string{url},
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(rc); err != nil {
		return err
	}
	dest := filepath.Join(c.Cfg.ReposDir(), name+".toml")
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

func (c *Client) RepoRemove(name string) error {
	dest := filepath.Join(c.Cfg.ReposDir(), name+".toml")
	if err := os.Remove(dest); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("fmpm: repo %s not found", name)
		}
		return err
	}
	return nil
}

func (c *Client) SyncAllRepos() error {
	repos, err := c.Cfg.LoadRepos()
	if err != nil {
		return err
	}
	for _, rc := range repos {
		if err := repo.SyncRepo(c.Cfg, c.DB, rc); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) InstallLocal(paths []string, opts tx.InstallOptions) (string, []string, error) {
	return c.Engine.InstallLocalArchives(paths, opts)
}

func (c *Client) ApplyOffline() error {
	return c.Engine.ApplyOffline()
}

func (c *Client) Recover() (string, error) {
	return c.Engine.Recover()
}

func (c *Client) PendingOfflineUpdate() (*OfflinePlan, error) {
	raw, err := os.ReadFile(c.Cfg.OfflinePlanPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var plan OfflinePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

func (c *Client) HasInterruptedJournal() bool {
	_, err := os.Stat(c.Cfg.JournalPath())
	return err == nil
}

func (c *Client) NeedsReboot() bool {
	_, err := os.Stat(filepath.Join(c.Cfg.RootDir, "run", "fmpm", "reboot-required"))
	return err == nil
}

// InstalledPackage is the public read-only view of an installed package in fmpm.db.
type InstalledPackage = db.InstalledPackage

// ListInstalled returns all currently installed packages across all architectures.
func (c *Client) ListInstalled() ([]InstalledPackage, error) {
	return c.DB.ListPackages()
}

// PlanAction runs the libsolver CDCL SAT solver for a single action ("INSTALL", "UPGRADE", "REMOVE")
// and returns the full transitive transaction plan without mutating disk or database state.
func (c *Client) PlanAction(action, target string) (*libsolver.OutputData, error) {
	bridge := solverbridge.New(c.Cfg, c.DB)
	targets := []libsolver.Target{{Name: target, Action: strings.ToUpper(action)}}
	out, _, err := bridge.Resolve(targets, false, false)
	if err != nil {
		return nil, err
	}
	return &out, nil
}
