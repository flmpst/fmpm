package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const currentSchemaVersion = 3

const (
	ReasonDependency = 0
	ReasonManual     = 1
	ReasonBuildTemp  = 2
)

type DB struct {
	conn *sql.DB
}

type InstalledPackage struct {
	Name          string
	Arch          string
	Version       string
	Release       int
	InstallReason int
	Pinned        bool
	Essential     bool
	Protected     bool
	MultiArch     string
	Impact        string
	InstallSize   int64
	InstallTime   int64
	Repository    string
	MetaJSON      string
}

type FileRecord struct {
	Path     string
	Type     string
	Mode     int64
	UID      int
	GID      int
	Size     int64
	SHA256   string
	IsConfig bool
}

type FileOwner struct {
	PkgName string
	PkgArch string
	SHA256  string
}

type TxHistory struct {
	ID        int64
	Timestamp int64
	Success   bool
	Mode      string
}

func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	dsn := path + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on"
	conn, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, err
	}
	// Ensure PRAGMAs are always enforced regardless of driver DSN support.
	for _, p := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA foreign_keys=ON`,
		`PRAGMA busy_timeout=5000`,
	} {
		if _, err := conn.Exec(p); err != nil {
			conn.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	if err := migrate(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return &DB{conn: conn}, nil
}

func (d *DB) Close() error { return d.conn.Close() }

func (d *DB) Tx(fn func(tx *sql.Tx) error) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func migrate(conn *sql.DB) error {
	var ver int
	if err := conn.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		return err
	}
	if ver >= currentSchemaVersion {
		return nil
	}

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS packages (
			name           TEXT NOT NULL,
			arch           TEXT NOT NULL,
			version        TEXT NOT NULL,
			release        INTEGER NOT NULL DEFAULT 1,
			install_reason INTEGER NOT NULL DEFAULT 0,
			pinned         INTEGER NOT NULL DEFAULT 0,
			essential      INTEGER NOT NULL DEFAULT 0,
			protected      INTEGER NOT NULL DEFAULT 0,
			multi_arch     TEXT NOT NULL DEFAULT 'none',
			impact         TEXT NOT NULL DEFAULT 'none',
			install_size   INTEGER NOT NULL DEFAULT 0,
			install_time   INTEGER NOT NULL,
			repository     TEXT NOT NULL DEFAULT '',
			meta_json      TEXT NOT NULL,
			PRIMARY KEY (name, arch)
		)`,
		`CREATE TABLE IF NOT EXISTS pkg_relations (
			pkg_name   TEXT NOT NULL,
			pkg_arch   TEXT NOT NULL,
			rel_type   TEXT NOT NULL,
			target     TEXT NOT NULL,
			constraint_expr TEXT NOT NULL DEFAULT '',
			group_id   INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY (pkg_name, pkg_arch) REFERENCES packages(name, arch) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rel_pkg ON pkg_relations(pkg_name, pkg_arch)`,
		`CREATE INDEX IF NOT EXISTS idx_rel_target ON pkg_relations(rel_type, target)`,
		`CREATE TABLE IF NOT EXISTS file_entries (
			path      TEXT PRIMARY KEY,
			type      TEXT NOT NULL,
			mode      INTEGER NOT NULL,
			uid       INTEGER NOT NULL,
			gid       INTEGER NOT NULL,
			size      INTEGER NOT NULL,
			sha256    TEXT NOT NULL DEFAULT '',
			is_config INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS pkg_files (
			path     TEXT NOT NULL,
			pkg_name TEXT NOT NULL,
			pkg_arch TEXT NOT NULL,
			PRIMARY KEY (path, pkg_name, pkg_arch),
			FOREIGN KEY (path) REFERENCES file_entries(path) ON DELETE CASCADE,
			FOREIGN KEY (pkg_name, pkg_arch) REFERENCES packages(name, arch) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pkg_files_owner ON pkg_files(pkg_name, pkg_arch)`,
		`CREATE TABLE IF NOT EXISTS pkg_dirs (
			path     TEXT NOT NULL,
			pkg_name TEXT NOT NULL,
			pkg_arch TEXT NOT NULL,
			PRIMARY KEY (path, pkg_name, pkg_arch),
			FOREIGN KEY (pkg_name, pkg_arch) REFERENCES packages(name, arch) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS repositories (
			name            TEXT PRIMARY KEY,
			url             TEXT NOT NULL,
			priority        INTEGER NOT NULL DEFAULT 50,
			enabled         INTEGER NOT NULL DEFAULT 1,
			gpg_fingerprint TEXT NOT NULL DEFAULT '',
			last_sync       INTEGER NOT NULL DEFAULT 0,
			last_serial     INTEGER NOT NULL DEFAULT 0,
			last_etag       TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS repo_packages (
			repo         TEXT NOT NULL,
			name         TEXT NOT NULL,
			arch         TEXT NOT NULL,
			version      TEXT NOT NULL,
			release      INTEGER NOT NULL DEFAULT 1,
			sha256       TEXT NOT NULL,
			filename     TEXT NOT NULL,
			install_size INTEGER NOT NULL DEFAULT 0,
			meta_json    TEXT NOT NULL,
			PRIMARY KEY (repo, name, arch, version, release)
		)`,
		`CREATE TABLE IF NOT EXISTS repo_commands (
			command  TEXT NOT NULL,
			path     TEXT NOT NULL,
			pkg_name TEXT NOT NULL,
			pkg_arch TEXT NOT NULL,
			repo     TEXT NOT NULL,
			PRIMARY KEY (command, pkg_name, pkg_arch, repo)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_repo_cmd ON repo_commands(command)`,
		`CREATE TABLE IF NOT EXISTS transactions (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp INTEGER NOT NULL,
			success   INTEGER NOT NULL,
			mode      TEXT NOT NULL DEFAULT 'online'
		)`,
		`CREATE TABLE IF NOT EXISTS transaction_items (
			txid        INTEGER NOT NULL,
			pkg_name    TEXT NOT NULL,
			pkg_arch    TEXT NOT NULL,
			old_version TEXT,
			new_version TEXT,
			action      TEXT NOT NULL,
			FOREIGN KEY (txid) REFERENCES transactions(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS pending_triggers (
			trigger_name TEXT PRIMARY KEY,
			queued_at    INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS repo_arch_state (
			repo        TEXT NOT NULL,
			arch        TEXT NOT NULL,
			last_sync   INTEGER NOT NULL DEFAULT 0,
			last_serial INTEGER NOT NULL DEFAULT 0,
			last_etag   TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (repo, arch)
		)`,
		fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion),
	}

	for _, s := range stmts {
		if _, err := conn.Exec(s); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

func (d *DB) GetPackage(name, arch string) (*InstalledPackage, error) {
	var p InstalledPackage
	var pinned, ess, prot int
	err := d.conn.QueryRow(`
		SELECT name, arch, version, release, install_reason, pinned, essential, protected,
		       multi_arch, impact, install_size, install_time, repository, meta_json
		FROM packages WHERE name = ? AND arch = ?
	`, name, arch).Scan(
		&p.Name, &p.Arch, &p.Version, &p.Release, &p.InstallReason,
		&pinned, &ess, &prot, &p.MultiArch, &p.Impact, &p.InstallSize,
		&p.InstallTime, &p.Repository, &p.MetaJSON,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.Pinned = pinned == 1
	p.Essential = ess == 1
	p.Protected = prot == 1
	return &p, nil
}

func (d *DB) ListPackages() ([]InstalledPackage, error) {
	rows, err := d.conn.Query(`
		SELECT name, arch, version, release, install_reason, pinned, essential, protected,
		       multi_arch, impact, install_size, install_time, repository, meta_json
		FROM packages ORDER BY name, arch
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InstalledPackage
	for rows.Next() {
		var p InstalledPackage
		var pinned, ess, prot int
		if err := rows.Scan(
			&p.Name, &p.Arch, &p.Version, &p.Release, &p.InstallReason,
			&pinned, &ess, &prot, &p.MultiArch, &p.Impact, &p.InstallSize,
			&p.InstallTime, &p.Repository, &p.MetaJSON,
		); err != nil {
			return nil, err
		}
		p.Pinned = pinned == 1
		p.Essential = ess == 1
		p.Protected = prot == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

func (d *DB) SetPinned(name, arch string, pinned bool) error {
	v := 0
	if pinned {
		v = 1
	}
	res, err := d.conn.Exec(`UPDATE packages SET pinned = ? WHERE name = ? AND (arch = ? OR ? = '')`, v, name, arch, arch)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("package %s not installed", name)
	}
	return nil
}

func (d *DB) GetFileOwners(path string) ([]FileOwner, error) {
	rows, err := d.conn.Query(`
		SELECT pf.pkg_name, pf.pkg_arch, fe.sha256
		FROM pkg_files pf
		JOIN file_entries fe ON fe.path = pf.path
		WHERE pf.path = ?
	`, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileOwner
	for rows.Next() {
		var o FileOwner
		if err := rows.Scan(&o.PkgName, &o.PkgArch, &o.SHA256); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (d *DB) GetPackageFiles(name, arch string) ([]FileRecord, error) {
	rows, err := d.conn.Query(`
		SELECT fe.path, fe.type, fe.mode, fe.uid, fe.gid, fe.size, fe.sha256, fe.is_config
		FROM pkg_files pf
		JOIN file_entries fe ON fe.path = pf.path
		WHERE pf.pkg_name = ? AND pf.pkg_arch = ?
		ORDER BY fe.path
	`, name, arch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRecord
	for rows.Next() {
		var r FileRecord
		var cfg int
		if err := rows.Scan(&r.Path, &r.Type, &r.Mode, &r.UID, &r.GID, &r.Size, &r.SHA256, &cfg); err != nil {
			return nil, err
		}
		r.IsConfig = cfg == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) GetPackageDirs(name, arch string) ([]string, error) {
	rows, err := d.conn.Query(`SELECT path FROM pkg_dirs WHERE pkg_name = ? AND pkg_arch = ? ORDER BY length(path) DESC`, name, arch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (d *DB) DirRefCount(path string) (int, error) {
	var n int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM pkg_dirs WHERE path = ?`, path).Scan(&n)
	return n, err
}

func (d *DB) QueueTriggerTx(tx *sql.Tx, name string) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO pending_triggers(trigger_name, queued_at) VALUES(?, ?)`, name, time.Now().Unix())
	return err
}

func (d *DB) ListPendingTriggers() ([]string, error) {
	rows, err := d.conn.Query(`SELECT trigger_name FROM pending_triggers ORDER BY queued_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) ClearPendingTrigger(name string) error {
	_, err := d.conn.Exec(`DELETE FROM pending_triggers WHERE trigger_name = ?`, name)
	return err
}

func (d *DB) SearchCommands(cmd string) ([][3]string, error) {
	rows, err := d.conn.Query(`SELECT pkg_name, pkg_arch, path FROM repo_commands WHERE command = ? ORDER BY pkg_name`, cmd)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var a, b, c string
		if err := rows.Scan(&a, &b, &c); err != nil {
			return nil, err
		}
		out = append(out, [3]string{a, b, c})
	}
	return out, rows.Err()
}

func (d *DB) ListTransactions(limit int) ([]TxHistory, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := d.conn.Query(`SELECT id, timestamp, success, mode FROM transactions ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TxHistory
	for rows.Next() {
		var t TxHistory
		var ok int
		if err := rows.Scan(&t.ID, &t.Timestamp, &ok, &t.Mode); err != nil {
			return nil, err
		}
		t.Success = ok == 1
		out = append(out, t)
	}
	return out, rows.Err()
}

func (d *DB) Conn() *sql.DB { return d.conn }
