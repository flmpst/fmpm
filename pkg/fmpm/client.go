package fmpm

import (
	"codeberg.org/flmp/fmpm/internal/config"
	"codeberg.org/flmp/fmpm/internal/db"
	"codeberg.org/flmp/fmpm/internal/repo"
	"codeberg.org/flmp/fmpm/internal/tx"
)

// Client provides a clean, zero-CGO Go API for sysmanager and other Go services.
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
	return c.DB.Close()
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
