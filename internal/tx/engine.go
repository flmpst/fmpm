package tx

import (
	"archive/tar"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/flp"
	"github.com/flmpst/fmpm/internal/i18n"
	"github.com/flmpst/fmpm/internal/triggers"
	"github.com/flmpst/libsolver/v2"
)

type InstallOptions struct {
	Overwrite    bool
	DBOnly       bool
	Manual       bool
	ForceOnline  bool
	ForceOffline bool
	Repository   string
}

type JournalEntry struct {
	FinalPath  string `json:"final_path"`
	StagedPath string `json:"staged_path,omitempty"`
	BackupPath string `json:"backup_path,omitempty"`
	RemoveOnly bool   `json:"remove_only,omitempty"`
	Applied    bool   `json:"applied,omitempty"`
}

type Journal struct {
	TxID        string         `json:"tx_id"`
	StartedAt   int64          `json:"started_at"`
	DBCommitted bool           `json:"db_committed"`
	Entries     []JournalEntry `json:"entries"`
}

type OfflinePlan struct {
	CreatedAt int64          `json:"created_at"`
	MaxImpact string         `json:"max_impact"`
	Options   InstallOptions `json:"options,omitempty"`
	Packages  []OfflinePkg   `json:"packages"`
}

type OfflinePkg struct {
	ArchivePath string `json:"archive_path"`
	SHA256      string `json:"sha256"`
	Name        string `json:"name"`
	Arch        string `json:"arch"`
	Version     string `json:"version"`
}

type Engine struct {
	Cfg *config.Config
	DB  *db.DB
}

func NewEngine(cfg *config.Config, database *db.DB) *Engine {
	return &Engine{Cfg: cfg, DB: database}
}

// InstallLocalArchives executes a 6-phase atomic transaction for one or more local .flp archives.
func (e *Engine) InstallLocalArchives(paths []string, opts InstallOptions) (maxImpact string, notices []string, err error) {
	lock, err := AcquireLock(e.Cfg.LockPath())
	if err != nil {
		return "", nil, err
	}
	defer lock.Release()

	// Phase 1 & 2: Read & Verify all packages before touching rootfs
	infos := make([]*flp.PackageInfo, 0, len(paths))
	maxImpact = libsolver.ImpactNone
	for _, p := range paths {
		info, err := flp.ReadPackageInfo(p)
		if err != nil {
			return "", nil, fmt.Errorf("read %s: %w", p, err)
		}
		infos = append(infos, info)
		maxImpact = libsolver.MaxImpact(maxImpact, info.Meta.Impact)
	}

	// Route critical_runtime desktop updates to @sre offline plan if policy requires
	if !opts.DBOnly && e.Cfg.ShouldUseOffline(maxImpact, opts.ForceOffline, opts.ForceOnline) {
		if err := e.stageOfflinePlan(paths, infos, maxImpact, opts); err != nil {
			return maxImpact, nil, err
		}
		return maxImpact, []string{i18n.T("tx.offline_staged", maxImpact, e.Cfg.OfflinePlanPath())}, nil
	}

	if err := e.verifyConflicts(infos, opts.Overwrite); err != nil {
		return maxImpact, nil, err
	}

	txID := fmt.Sprintf("tx-%x", time.Now().UnixNano())
	journal := &Journal{
		TxID:      txID,
		StartedAt: time.Now().Unix(),
	}

	// Fast path: --db-only (for MLFS bootstrap adoption)
	if opts.DBOnly {
		if err := e.commitDBOnly(infos, opts); err != nil {
			return maxImpact, nil, err
		}
		return maxImpact, nil, nil
	}

	// Phase 3: Same-directory staging (.fmpm-new.<txid>) per package — zero EXDEV, zero cross-package contamination
	var touchedPaths []string
	var staleRemovals []string
	var configNotes []string
	var postCommits []struct{ pkg, script string }

	for idx, info := range infos {
		oldPkg, err := e.DB.GetPackage(info.Meta.Name, info.Meta.Arch)
		if err != nil {
			e.cleanupStaged(journal)
			return maxImpact, nil, err
		}
		oldFilesMap := make(map[string]db.FileRecord)
		if oldPkg != nil {
			oldFiles, _ := e.DB.GetPackageFiles(info.Meta.Name, info.Meta.Arch)
			for _, f := range oldFiles {
				oldFilesMap[f.Path] = f
			}
		}

		newFileSet := make(map[string]bool)
		backupSet := make(map[string]bool)
		for _, b := range info.Meta.Backup {
			backupSet[b] = true
		}

		entries, notes, err := e.stageArchive(paths[idx], info, txID, oldFilesMap, backupSet)
		if err != nil {
			e.cleanupStaged(journal)
			return maxImpact, nil, fmt.Errorf("stage %s: %w", info.Meta.Name, err)
		}
		for _, ent := range entries {
			dup := false
			for _, existing := range journal.Entries {
				if existing.FinalPath == ent.FinalPath {
					dup = true
					break
				}
			}
			if !dup {
				journal.Entries = append(journal.Entries, ent)
			}
		}
		configNotes = append(configNotes, notes...)

		for _, mf := range info.Files {
			newFileSet[mf.Path] = true
			touchedPaths = append(touchedPaths, mf.Path)
		}
		for oldPath, oldRec := range oldFilesMap {
			if !newFileSet[oldPath] {
				// Only schedule removal if no other package still owns this shared file
				owners, _ := e.DB.GetFileOwners(oldPath)
				if len(owners) <= 1 {
					if oldRec.IsConfig {
						fullOld := filepath.Join(e.Cfg.RootDir, strings.TrimPrefix(oldPath, "/"))
						if diskSHA, err := flp.HashFile(fullOld); err == nil && oldRec.SHA256 != "" && diskSHA != oldRec.SHA256 {
							configNotes = append(configNotes, fmt.Sprintf("preserved modified config file: %s", oldPath))
							continue
						}
					}
					staleRemovals = append(staleRemovals, oldPath)
				}
			}
		}
		if strings.TrimSpace(info.PostCommit) != "" {
			postCommits = append(postCommits, struct{ pkg, script string }{info.Meta.Name, info.PostCommit})
		}
		notices = append(notices, info.Meta.Notices...)
	}

	for _, sp := range staleRemovals {
		journal.Entries = append(journal.Entries, JournalEntry{
			FinalPath:  filepath.Join(e.Cfg.RootDir, strings.TrimPrefix(sp, "/")),
			RemoveOnly: true,
		})
	}

	// Phase 4: Commit (write journal -> atomic rename -> single SQLite transaction)
	if err := e.writeJournal(journal); err != nil {
		e.cleanupStaged(journal)
		return maxImpact, nil, err
	}

	// Declarative systemd pre-disable for any removed unit files
	if !e.Cfg.IsCustomRoot() {
		e.disableRemovedUnits(staleRemovals)
	}

	// Atomic same-directory rename: move existing -> .fmpm-old.<txid>, move .fmpm-new.<txid> -> final
	for i := range journal.Entries {
		ent := &journal.Entries[i]
		if ent.RemoveOnly {
			if _, err := os.Lstat(ent.FinalPath); err == nil {
				bak := ent.FinalPath + ".fmpm-old." + txID
				if err := os.Rename(ent.FinalPath, bak); err == nil {
					ent.BackupPath = bak
					ent.Applied = true
				}
			}
			continue
		}
		if _, err := os.Lstat(ent.FinalPath); err == nil {
			bak := ent.FinalPath + ".fmpm-old." + txID
			if err := os.Rename(ent.FinalPath, bak); err != nil {
				e.rollbackJournal(journal, false)
				return maxImpact, nil, fmt.Errorf("backup %s: %w", ent.FinalPath, err)
			}
			ent.BackupPath = bak
			ent.Applied = true
		}
		if err := os.Rename(ent.StagedPath, ent.FinalPath); err != nil {
			e.rollbackJournal(journal, false)
			return maxImpact, nil, fmt.Errorf("commit %s: %w", ent.FinalPath, err)
		}
		ent.Applied = true
	}

	// Match triggers to queue inside the same DB transaction
	allTriggers, _ := triggers.LoadAll(e.Cfg.TriggersDir())
	matchedTriggers := triggers.Match(allTriggers, touchedPaths, "install")

	mode := "online"
	if e.Cfg.IsCustomRoot() {
		mode = "root"
	}
	if err := e.commitDB(infos, opts, matchedTriggers, mode); err != nil {
		e.rollbackJournal(journal, false)
		return maxImpact, nil, fmt.Errorf("db commit: %w", err)
	}

	journal.DBCommitted = true
	_ = e.writeJournal(journal)

	// Phase 5: Post-Commit (cleanup .fmpm-old backups, run triggers, post_commit escape hatch)
	for _, ent := range journal.Entries {
		if ent.BackupPath != "" {
			_ = os.Remove(ent.BackupPath)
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
	for _, pc := range postCommits {
		if e.Cfg.IsCustomRoot() {
			notices = append(notices, fmt.Sprintf("skipped post_commit for %s in --root mode", pc.pkg))
			continue
		}
		cmd := exec.Command("sh", "-c", pc.script)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: post_commit for %s failed (non-fatal): %v\n", pc.pkg, err)
		}
	}

	if !e.Cfg.IsCustomRoot() && maxImpact == libsolver.ImpactReboot {
		_ = os.MkdirAll("/run/fmpm", 0755)
		_ = os.WriteFile("/run/fmpm/reboot-required", []byte("reboot\n"), 0644)
	}

	// Phase 6: Clean
	_ = os.Remove(e.Cfg.JournalPath())
	notices = append(configNotes, notices...)
	return maxImpact, notices, nil
}

// Recover inspects an incomplete journal.json after a crash and either rolls back or completes cleanup.
func (e *Engine) Recover() (string, error) {
	lock, err := AcquireLock(e.Cfg.LockPath())
	if err != nil {
		return "", err
	}
	defer lock.Release()

	raw, err := os.ReadFile(e.Cfg.JournalPath())
	if err != nil {
		if os.IsNotExist(err) {
			return "clean: no interrupted transaction journal found", nil
		}
		return "", err
	}
	var j Journal
	if err := json.Unmarshal(raw, &j); err != nil {
		return "", fmt.Errorf("parse journal: %w", err)
	}

	if j.DBCommitted {
		for _, ent := range j.Entries {
			bak := ent.BackupPath
			if bak == "" && j.TxID != "" && ent.FinalPath != "" {
				candidate := ent.FinalPath + ".fmpm-old." + j.TxID
				if _, err := os.Lstat(candidate); err == nil {
					bak = candidate
				}
			}
			if bak != "" {
				_ = os.Remove(bak)
			}
		}
		_ = os.Remove(e.Cfg.JournalPath())
		return fmt.Sprintf("recovered forward: cleaned backups for committed %s", j.TxID), nil
	}

	e.rollbackJournal(&j, true)
	_ = os.Remove(e.Cfg.JournalPath())
	return fmt.Sprintf("rolled back uncommitted %s cleanly", j.TxID), nil
}

// ApplyOffline applies a staged offline-plan.json (invoked inside @sre with --root /mnt/sysroot).
func (e *Engine) ApplyOffline() error {
	raw, err := os.ReadFile(e.Cfg.OfflinePlanPath())
	if err != nil {
		return fmt.Errorf("read offline plan: %w", err)
	}
	var plan OfflinePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return err
	}
	var paths []string
	for _, p := range plan.Packages {
		got, err := flp.HashFile(p.ArchivePath)
		if err != nil {
			return fmt.Errorf("missing offline archive %s: %w", p.ArchivePath, err)
		}
		if got != p.SHA256 {
			return fmt.Errorf("offline archive hash mismatch for %s", p.ArchivePath)
		}
		paths = append(paths, p.ArchivePath)
	}
	opts := plan.Options
	opts.ForceOnline = true
	opts.ForceOffline = false
	if plan.Options == (InstallOptions{}) {
		opts.Manual = true
	}
	if _, _, err := e.InstallLocalArchives(paths, opts); err != nil {
		return err
	}
	return os.Remove(e.Cfg.OfflinePlanPath())
}

func (e *Engine) stageOfflinePlan(paths []string, infos []*flp.PackageInfo, maxImpact string, opts InstallOptions) error {
	offlineDir := filepath.Join(e.Cfg.CacheDir, "offline")
	if err := os.MkdirAll(offlineDir, 0755); err != nil {
		return err
	}
	plan := OfflinePlan{
		CreatedAt: time.Now().Unix(),
		MaxImpact: maxImpact,
		Options:   opts,
	}
	for i, info := range infos {
		absSrc, err := filepath.Abs(paths[i])
		if err != nil {
			return err
		}
		shaPrefix := info.ArchiveSHA
		if len(shaPrefix) > 12 {
			shaPrefix = shaPrefix[:12]
		}
		cacheName := fmt.Sprintf("%s-%s-%s-%s.flp",
			filepath.Base(info.Meta.Name),
			filepath.Base(info.Meta.Version),
			filepath.Base(info.Meta.Arch),
			shaPrefix,
		)
		cachePath := filepath.Join(offlineDir, cacheName)
		if absSrc != cachePath {
			if err := copyFileAtomic(absSrc, cachePath); err != nil {
				return fmt.Errorf("stage offline archive %s: %w", absSrc, err)
			}
		}
		plan.Packages = append(plan.Packages, OfflinePkg{
			ArchivePath: cachePath,
			SHA256:      info.ArchiveSHA,
			Name:        info.Meta.Name,
			Arch:        info.Meta.Arch,
			Version:     info.Meta.Version,
		})
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.Cfg.OfflinePlanPath()), 0755); err != nil {
		return err
	}
	return os.WriteFile(e.Cfg.OfflinePlanPath(), raw, 0644)
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func (e *Engine) verifyConflicts(infos []*flp.PackageInfo, overwrite bool) error {
	txSeen := make(map[string]struct {
		name      string
		arch      string
		multiArch string
		sha       string
	})

	for _, info := range infos {
		for _, f := range info.Files {
			if f.Type == "dir" {
				continue
			}
			// 1. Intra-transaction conflict check
			if prev, ok := txSeen[f.Path]; ok {
				sameShared := prev.name == info.Meta.Name &&
					prev.multiArch == "same" && info.Meta.MultiArch == "same" &&
					prev.sha != "" && prev.sha == f.SHA256
				if !sameShared {
					return fmt.Errorf("intra-transaction file conflict on %s between %s:%s and %s:%s",
						f.Path, prev.name, prev.arch, info.Meta.Name, info.Meta.Arch)
				}
			}
			txSeen[f.Path] = struct {
				name      string
				arch      string
				multiArch string
				sha       string
			}{info.Meta.Name, info.Meta.Arch, info.Meta.MultiArch, f.SHA256}

			// 2. Database conflict check (excluding self-upgrade and multi_arch=same identical SHA256)
			owners, err := e.DB.GetFileOwners(f.Path)
			if err != nil {
				return err
			}
			for _, o := range owners {
				if o.PkgName == info.Meta.Name && o.PkgArch == info.Meta.Arch {
					continue // upgrading self
				}
				if o.PkgName == info.Meta.Name && info.Meta.MultiArch == "same" && f.SHA256 != "" && o.SHA256 == f.SHA256 {
					continue // multi_arch=same shared identical file
				}
				return fmt.Errorf("file conflict: %s is already owned by %s:%s", f.Path, o.PkgName, o.PkgArch)
			}

			// 3. Untracked disk file check
			if !overwrite && len(owners) == 0 {
				full := filepath.Join(e.Cfg.RootDir, strings.TrimPrefix(f.Path, "/"))
				if _, err := os.Lstat(full); err == nil {
					return fmt.Errorf("untracked file exists on disk: %s (pass --overwrite to replace)", f.Path)
				}
			}
		}
	}
	return nil
}

func (e *Engine) stageArchive(archivePath string, info *flp.PackageInfo, txID string, oldFiles map[string]db.FileRecord, backupSet map[string]bool) ([]JournalEntry, []string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	dec, err := flp.OpenDecompressor(f)
	if err != nil {
		return nil, nil, err
	}
	defer dec.Close()

	var entries []JournalEntry
	var notes []string
	stagedByFinal := make(map[string]string)
	tr := tar.NewReader(dec)

	// Build manifest lookup for SHA256 on backup files
	manifestSHA := make(map[string]string, len(info.Files))
	for _, mf := range info.Files {
		manifestSHA[mf.Path] = mf.SHA256
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if hdr.Name == ".FLP" || strings.HasPrefix(hdr.Name, ".FLP/") {
			continue
		}

		cleanRel := filepath.Clean(hdr.Name)
		if cleanRel == "." || cleanRel == ".." || filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) {
			return nil, nil, fmt.Errorf("illegal path in archive: %s", hdr.Name)
		}
		absLogical := "/" + filepath.ToSlash(cleanRel)
		finalPath := filepath.Join(e.Cfg.RootDir, cleanRel)
		if err := ensurePathWithinRoot(e.Cfg.RootDir, filepath.Dir(finalPath)); err != nil {
			return nil, nil, fmt.Errorf("unsafe parent path for %s: %w", hdr.Name, err)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(finalPath, os.FileMode(hdr.Mode)&0777); err != nil {
				return nil, nil, err
			}
			if os.Geteuid() == 0 {
				if err := syscall.Chown(finalPath, hdr.Uid, hdr.Gid); err != nil {
					return nil, nil, err
				}
			}
			if err := os.Chmod(finalPath, tarFileMode(hdr.Mode)); err != nil {
				return nil, nil, err
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(finalPath), 0755); err != nil {
			return nil, nil, err
		}

		// Three-way config merge for backup files during upgrade
		if backupSet[absLogical] && hdr.Typeflag == tar.TypeReg {
			if oldRec, hadOld := oldFiles[absLogical]; hadOld {
				if diskSHA, err := flp.HashFile(finalPath); err == nil {
					newSHA := manifestSHA[absLogical]
					userModified := diskSHA != oldRec.SHA256
					pkgModified := newSHA != oldRec.SHA256
					if userModified && !pkgModified {
						// Keep user's config untouched
						continue
					}
					if userModified && pkgModified {
						// Preserve user's config, write new config as <path>.fmnew
						fmnewPath := finalPath + ".fmnew"
						staged := filepath.Join(filepath.Dir(fmnewPath), "."+filepath.Base(fmnewPath)+".fmpm-new."+txID)
						if err := writeRegFile(staged, tr, hdr, manifestSHA[absLogical]); err != nil {
							return nil, nil, err
						}
						entries = append(entries, JournalEntry{FinalPath: fmnewPath, StagedPath: staged})
						notes = append(notes, i18n.T("tx.config_fmnew", absLogical, absLogical+".fmnew"))
						continue
					}
				}
			}
		}

		stagedPath := filepath.Join(filepath.Dir(finalPath), "."+filepath.Base(finalPath)+".fmpm-new."+txID)
		switch hdr.Typeflag {
		case tar.TypeReg:
			if err := writeRegFile(stagedPath, tr, hdr, manifestSHA[absLogical]); err != nil {
				return nil, nil, err
			}
		case tar.TypeSymlink:
			_ = os.Remove(stagedPath)
			if err := os.Symlink(hdr.Linkname, stagedPath); err != nil {
				return nil, nil, err
			}
		case tar.TypeLink:
			cleanLink := filepath.Clean(hdr.Linkname)
			if cleanLink == "." || cleanLink == ".." || filepath.IsAbs(cleanLink) || strings.HasPrefix(cleanLink, ".."+string(os.PathSeparator)) {
				return nil, nil, fmt.Errorf("illegal hardlink target in archive: %s", hdr.Linkname)
			}
			linkTarget := filepath.Join(e.Cfg.RootDir, cleanLink)
			if err := ensurePathWithinRoot(e.Cfg.RootDir, filepath.Dir(linkTarget)); err != nil {
				return nil, nil, fmt.Errorf("unsafe hardlink target %s: %w", hdr.Linkname, err)
			}
			if staged, ok := stagedByFinal[linkTarget]; ok {
				linkTarget = staged
			}
			_ = os.Remove(stagedPath)
			if err := os.Link(linkTarget, stagedPath); err != nil {
				return nil, nil, err
			}
		default:
			continue
		}

		stagedByFinal[finalPath] = stagedPath
		entries = append(entries, JournalEntry{
			FinalPath:  finalPath,
			StagedPath: stagedPath,
		})
	}
	return entries, notes, nil
}

func tarFileMode(raw int64) os.FileMode {
	mode := os.FileMode(raw & 0777)
	if raw&04000 != 0 {
		mode |= os.ModeSetuid
	}
	if raw&02000 != 0 {
		mode |= os.ModeSetgid
	}
	if raw&01000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

func isPathWithinRoot(rootDir, target string) bool {
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(target)
	if cleanRoot == "/" {
		return strings.HasPrefix(cleanTarget, "/")
	}
	return cleanTarget == cleanRoot || strings.HasPrefix(cleanTarget, cleanRoot+string(os.PathSeparator))
}

func ensurePathWithinRoot(rootDir, dirPath string) error {
	cleanRoot := filepath.Clean(rootDir)
	cleanDir := filepath.Clean(dirPath)
	if !isPathWithinRoot(cleanRoot, cleanDir) {
		return fmt.Errorf("path %s escapes root %s", cleanDir, cleanRoot)
	}
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil || rel == "." {
		return err
	}
	cur := cleanRoot
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(cur)
			if err != nil {
				return err
			}
			var resolved string
			if filepath.IsAbs(target) {
				resolved = filepath.Join(cleanRoot, strings.TrimPrefix(target, "/"))
			} else {
				resolved = filepath.Join(filepath.Dir(cur), target)
			}
			if !isPathWithinRoot(cleanRoot, resolved) {
				return fmt.Errorf("symlink %s -> %s escapes root %s", cur, target, cleanRoot)
			}
			cur = resolved
		}
	}
	return nil
}

func writeRegFile(dest string, r io.Reader, hdr *tar.Header, expectedSHA string) error {
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), r); err != nil {
		out.Close()
		_ = os.Remove(dest)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(dest)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dest)
		return err
	}
	if want := strings.ToLower(strings.TrimSpace(expectedSHA)); want != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if got != want {
			_ = os.Remove(dest)
			return fmt.Errorf("sha256 mismatch extracting %s: got %s, want %s", hdr.Name, got, want)
		}
	}
	// Chown BEFORE Chmod so setuid/setgid bits are not stripped by chown on Linux.
	if os.Geteuid() == 0 {
		if err := syscall.Chown(dest, hdr.Uid, hdr.Gid); err != nil {
			_ = os.Remove(dest)
			return err
		}
	}
	if err := os.Chmod(dest, tarFileMode(hdr.Mode)); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}

func (e *Engine) commitDB(infos []*flp.PackageInfo, opts InstallOptions, matchedTriggers []triggers.Trigger, mode string) error {
	return e.DB.Tx(func(tx *sql.Tx) error {
		reason := db.ReasonDependency
		if opts.Manual {
			reason = db.ReasonManual
		}
		now := time.Now().Unix()

		res, err := tx.Exec(`INSERT INTO transactions(timestamp, success, mode) VALUES(?, 1, ?)`, now, mode)
		if err != nil {
			return err
		}
		txID, _ := res.LastInsertId()

		for _, info := range infos {
			m := info.Meta
			var oldVer sql.NullString
			_ = tx.QueryRow(`SELECT version FROM packages WHERE name = ? AND arch = ?`, m.Name, m.Arch).Scan(&oldVer)

			action := libsolver.ActionInstall
			if oldVer.Valid {
				action = libsolver.ActionUpgrade
				// Clear previous ownership rows before inserting new file set
				if _, err := tx.Exec(`DELETE FROM pkg_files WHERE pkg_name = ? AND pkg_arch = ?`, m.Name, m.Arch); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM pkg_dirs WHERE pkg_name = ? AND pkg_arch = ?`, m.Name, m.Arch); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM pkg_relations WHERE pkg_name = ? AND pkg_arch = ?`, m.Name, m.Arch); err != nil {
					return err
				}
			}

			ess := 0
			if m.Essential {
				ess = 1
			}
			_, err := tx.Exec(`
				INSERT INTO packages(name, arch, version, release, install_reason, essential, multi_arch, impact, install_size, install_time, repository, meta_json)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(name, arch) DO UPDATE SET
					version=excluded.version, release=excluded.release, essential=excluded.essential,
					multi_arch=excluded.multi_arch, impact=excluded.impact, install_size=excluded.install_size,
					install_time=excluded.install_time, repository=excluded.repository, meta_json=excluded.meta_json
			`, m.Name, m.Arch, m.Version, m.Release, reason, ess, m.MultiArch, m.Impact, m.InstallSize, now, opts.Repository, info.RawMeta)
			if err != nil {
				return err
			}

			backupSet := make(map[string]bool, len(m.Backup))
			for _, b := range m.Backup {
				backupSet[b] = true
			}
			for _, f := range info.Files {
				if f.Type == "dir" {
					if _, err := tx.Exec(`INSERT OR IGNORE INTO pkg_dirs(path, pkg_name, pkg_arch) VALUES(?, ?, ?)`, f.Path, m.Name, m.Arch); err != nil {
						return err
					}
					continue
				}
				isCfg := 0
				if backupSet[f.Path] {
					isCfg = 1
				}
				if _, err := tx.Exec(`
					INSERT INTO file_entries(path, type, mode, uid, gid, size, sha256, is_config)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT(path) DO UPDATE SET
						type=excluded.type, mode=excluded.mode, uid=excluded.uid, gid=excluded.gid,
						size=excluded.size, sha256=excluded.sha256, is_config=excluded.is_config
				`, f.Path, f.Type, f.Mode, f.UID, f.GID, f.Size, f.SHA256, isCfg); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT OR IGNORE INTO pkg_files(path, pkg_name, pkg_arch) VALUES(?, ?, ?)`, f.Path, m.Name, m.Arch); err != nil {
					return err
				}
			}

			// Prune orphaned file_entries no longer referenced by any package
			if _, err := tx.Exec(`DELETE FROM file_entries WHERE path NOT IN (SELECT path FROM pkg_files)`); err != nil {
				return err
			}

			_, err = tx.Exec(`INSERT INTO transaction_items(txid, pkg_name, pkg_arch, old_version, new_version, action) VALUES(?, ?, ?, ?, ?, ?)`,
				txID, m.Name, m.Arch, oldVer.String, m.Version, action)
			if err != nil {
				return err
			}
		}

		for _, t := range matchedTriggers {
			if err := e.DB.QueueTriggerTx(tx, t.Name); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *Engine) commitDBOnly(infos []*flp.PackageInfo, opts InstallOptions) error {
	return e.commitDB(infos, opts, nil, "db-only")
}

func (e *Engine) writeJournal(j *Journal) error {
	raw, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.Cfg.JournalPath()), 0755); err != nil {
		return err
	}
	tmp := e.Cfg.JournalPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, e.Cfg.JournalPath())
}

func (e *Engine) cleanupStaged(j *Journal) {
	for _, ent := range j.Entries {
		if ent.StagedPath != "" {
			_ = os.Remove(ent.StagedPath)
		}
	}
}

func (e *Engine) rollbackJournal(j *Journal, isCrashRecovery bool) {
	for i := len(j.Entries) - 1; i >= 0; i-- {
		ent := j.Entries[i]
		bak := ent.BackupPath
		if bak == "" && j.TxID != "" && ent.FinalPath != "" {
			candidate := ent.FinalPath + ".fmpm-old." + j.TxID
			if _, err := os.Lstat(candidate); err == nil {
				bak = candidate
			}
		}
		if bak != "" {
			_ = os.Rename(bak, ent.FinalPath)
		} else if !ent.RemoveOnly && ent.FinalPath != "" {
			if ent.Applied {
				_ = os.Remove(ent.FinalPath)
			} else if isCrashRecovery && ent.StagedPath != "" {
				if _, err := os.Lstat(ent.StagedPath); os.IsNotExist(err) {
					_ = os.Remove(ent.FinalPath)
				}
			}
		}
		if ent.StagedPath != "" {
			_ = os.Remove(ent.StagedPath)
		}
	}
}

func (e *Engine) disableRemovedUnits(paths []string) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "/usr/lib/systemd/system/") &&
			(strings.HasSuffix(p, ".service") || strings.HasSuffix(p, ".socket") || strings.HasSuffix(p, ".timer")) {
			unit := filepath.Base(p)
			_ = exec.Command("systemctl", "disable", "--now", unit).Run()
		}
	}
}
