package tx

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flmpst/fmpm/internal/triggers"
	"github.com/flmpst/libsolver/v2"
)

type RemoveTarget struct {
	Name string
	Arch string
}

// RemovePackages executes an atomic transactional removal of the specified installed packages,
// preserving shared multi_arch=same files owned by other packages, pre-disabling removed systemd units,
// cleaning empty directories whose refcount drops to 0, and running remove triggers.
func (e *Engine) RemovePackages(targets []RemoveTarget) (string, error) {
	if len(targets) == 0 {
		return libsolver.ImpactNone, nil
	}
	lock, err := AcquireLock(e.Cfg.LockPath())
	if err != nil {
		return "", err
	}
	defer lock.Release()

	// Phase 1: Validate all targets exist & are not essential
	type pkgToRemove struct {
		name    string
		arch    string
		version string
		impact  string
		files   []string
		dirs    []string
	}
	removingSet := make(map[string]bool)
	for _, t := range targets {
		removingSet[t.Name+"@"+t.Arch] = true
	}

	var list []pkgToRemove
	maxImpact := libsolver.ImpactNone
	var touchedPaths []string

	for _, t := range targets {
		pkg, err := e.DB.GetPackage(t.Name, t.Arch)
		if err != nil {
			return "", err
		}
		if pkg == nil {
			return "", fmt.Errorf("package %s:%s is not installed", t.Name, t.Arch)
		}
		if pkg.Essential {
			return "", fmt.Errorf("cannot remove essential package %s:%s", t.Name, t.Arch)
		}
		maxImpact = libsolver.MaxImpact(maxImpact, pkg.Impact)

		files, err := e.DB.GetPackageFiles(t.Name, t.Arch)
		if err != nil {
			return "", err
		}
		dirs, err := e.DB.GetPackageDirs(t.Name, t.Arch)
		if err != nil {
			return "", err
		}

		var rmFiles []string
		for _, f := range files {
			owners, _ := e.DB.GetFileOwners(f.Path)
			stillOwned := false
			for _, o := range owners {
				if !removingSet[o.PkgName+"@"+o.PkgArch] {
					stillOwned = true
					break
				}
			}
			if !stillOwned {
				rmFiles = append(rmFiles, f.Path)
				touchedPaths = append(touchedPaths, f.Path)
			}
		}

		list = append(list, pkgToRemove{
			name:    pkg.Name,
			arch:    pkg.Arch,
			version: pkg.Version,
			impact:  pkg.Impact,
			files:   rmFiles,
			dirs:    dirs,
		})
	}

	// Phase 2: Build journal & pre-disable removed systemd units
	txID := fmt.Sprintf("tx-rm-%x", time.Now().UnixNano())
	journal := &Journal{TxID: txID, StartedAt: time.Now().Unix()}
	for _, item := range list {
		for _, p := range item.files {
			journal.Entries = append(journal.Entries, JournalEntry{
				FinalPath:  filepath.Join(e.Cfg.RootDir, strings.TrimPrefix(p, "/")),
				RemoveOnly: true,
			})
		}
	}
	if err := e.writeJournal(journal); err != nil {
		return maxImpact, err
	}
	if !e.Cfg.IsCustomRoot() {
		e.disableRemovedUnits(touchedPaths)
	}

	// Phase 3: Move files to .fmpm-old.<txid> backups
	for i := range journal.Entries {
		ent := &journal.Entries[i]
		if _, err := os.Lstat(ent.FinalPath); err == nil {
			bak := ent.FinalPath + ".fmpm-old." + txID
			if err := os.Rename(ent.FinalPath, bak); err != nil {
				e.rollbackJournal(journal, false)
				return maxImpact, fmt.Errorf("remove %s: %w", ent.FinalPath, err)
			}
			ent.BackupPath = bak
			ent.Applied = true
		}
	}

	// Phase 4: Commit DB removals in a single SQLite transaction
	allTriggers, _ := triggers.LoadAll(e.Cfg.TriggersDir())
	matchedTriggers := triggers.Match(allTriggers, touchedPaths, "remove")

	mode := "online"
	if e.Cfg.IsCustomRoot() {
		mode = "root"
	}
	err = e.DB.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO transactions(timestamp, success, mode) VALUES(?, 1, ?)`, time.Now().Unix(), mode)
		if err != nil {
			return err
		}
		dbTxID, _ := res.LastInsertId()

		for _, item := range list {
			if _, err := tx.Exec(`DELETE FROM packages WHERE name = ? AND arch = ?`, item.name, item.arch); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO transaction_items(txid, pkg_name, pkg_arch, old_version, new_version, action) VALUES(?, ?, ?, ?, '', ?)`,
				dbTxID, item.name, item.arch, item.version, libsolver.ActionRemove); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM file_entries WHERE path NOT IN (SELECT path FROM pkg_files)`); err != nil {
			return err
		}
		for _, t := range matchedTriggers {
			if err := e.DB.QueueTriggerTx(tx, t.Name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.rollbackJournal(journal, false)
		return maxImpact, fmt.Errorf("db commit remove: %w", err)
	}

	journal.DBCommitted = true
	_ = e.writeJournal(journal)

	// Phase 5: Post-Commit cleanup (.fmpm-old, empty unreferenced dirs, triggers)
	for _, ent := range journal.Entries {
		if ent.BackupPath != "" {
			_ = os.Remove(ent.BackupPath)
		}
	}
	for _, item := range list {
		for _, d := range item.dirs {
			if ref, err := e.DB.DirRefCount(d); err == nil && ref == 0 {
				_ = os.Remove(filepath.Join(e.Cfg.RootDir, strings.TrimPrefix(d, "/")))
			}
		}
	}
	for _, t := range matchedTriggers {
		skipped, tErr := triggers.Run(t, e.Cfg.RootDir, e.Cfg.IsCustomRoot())
		if tErr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", tErr)
		} else if !skipped {
			_ = e.DB.ClearPendingTrigger(t.Name)
		}
	}

	// Phase 6: Clean
	_ = os.Remove(e.Cfg.JournalPath())
	return maxImpact, nil
}
