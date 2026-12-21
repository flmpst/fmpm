package tx

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/flp"
	"github.com/klauspost/compress/zstd"
)

func buildTestFLP(t *testing.T, outPath string, meta flp.Meta, files map[string]string) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)

	var tsv strings.Builder
	var totalSize int64
	for p, content := range files {
		sum := sha256.Sum256([]byte(content))
		fmt.Fprintf(&tsv, "/%s\treg\t0644\t0\t0\t%d\t%s\t-\n", p, len(content), hex.EncodeToString(sum[:]))
		totalSize += int64(len(content))
	}
	meta.MetaVersion = 2
	meta.InstallSize = totalSize
	metaBytes, _ := json.Marshal(meta)

	writeMem := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0644, Size: int64(len(data)), Typeflag: tar.TypeReg, ModTime: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	writeMem(flp.MetaEntryPath, metaBytes)
	writeMem(flp.FilesEntryPath, []byte(tsv.String()))
	for p, content := range files {
		writeMem(p, []byte(content))
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallUpgradeThreeWayConfigMergeAndStaleCleanup(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "sysroot")
	cfg := config.Default(root)
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	eng := NewEngine(cfg, database)

	// 1. Install v1.0 with a config file and a file that will become stale in v2.0
	p1 := filepath.Join(tmp, "app-1.0-1-x86_64.flp")
	buildTestFLP(t, p1, flp.Meta{
		Name: "app", Version: "1.0", Release: 1, Arch: "x86_64",
		Backup: []string{"/etc/app.conf"}, Impact: "session",
	}, map[string]string{
		"usr/bin/app":    "bin-v1",
		"usr/share/old":  "obsolete",
		"etc/app.conf":   "default-v1\n",
	})

	impact, _, err := eng.InstallLocalArchives([]string{p1}, InstallOptions{Manual: true})
	if err != nil {
		t.Fatalf("install v1 failed: %v", err)
	}
	if impact != "session" {
		t.Fatalf("expected impact=session, got %s", impact)
	}

	// Simulate user editing /etc/app.conf
	confPath := filepath.Join(root, "etc", "app.conf")
	if err := os.WriteFile(confPath, []byte("user-custom\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2. Upgrade to v2.0: config changed in package too -> must keep user-custom and write .fmnew; old file removed
	p2 := filepath.Join(tmp, "app-2.0-1-x86_64.flp")
	buildTestFLP(t, p2, flp.Meta{
		Name: "app", Version: "2.0", Release: 1, Arch: "x86_64",
		Backup: []string{"/etc/app.conf"}, Impact: "none",
	}, map[string]string{
		"usr/bin/app":  "bin-v2",
		"etc/app.conf": "default-v2\n",
	})

	_, notes, err := eng.InstallLocalArchives([]string{p2}, InstallOptions{Manual: true})
	if err != nil {
		t.Fatalf("upgrade v2 failed: %v", err)
	}
	if len(notes) == 0 {
		t.Fatalf("expected .fmnew config merge notice")
	}

	gotConf, _ := os.ReadFile(confPath)
	if string(gotConf) != "user-custom\n" {
		t.Fatalf("user config was overwritten: %q", string(gotConf))
	}
	gotNew, err := os.ReadFile(confPath + ".fmnew")
	if err != nil || string(gotNew) != "default-v2\n" {
		t.Fatalf("expected .fmnew with default-v2, got %q (err=%v)", string(gotNew), err)
	}
	if _, err := os.Stat(filepath.Join(root, "usr", "share", "old")); !os.IsNotExist(err) {
		t.Fatalf("stale file /usr/share/old was not removed on upgrade")
	}
}

func TestMultiArchSameSharedFileCoexistence(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "sysroot")
	cfg := config.Default(root)
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	eng := NewEngine(cfg, database)

	p64 := filepath.Join(tmp, "zlib-1.3.1-1-x86_64.flp")
	p32 := filepath.Join(tmp, "zlib-1.3.1-1-i386.flp")
	buildTestFLP(t, p64, flp.Meta{
		Name: "zlib", Version: "1.3.1", Release: 1, Arch: "x86_64", MultiArch: "same",
	}, map[string]string{
		"usr/lib/libz.so.1":       "elf64",
		"usr/share/doc/zlib/COPY": "identical-license",
	})
	buildTestFLP(t, p32, flp.Meta{
		Name: "zlib", Version: "1.3.1", Release: 1, Arch: "i386", MultiArch: "same",
	}, map[string]string{
		"usr/lib32/libz.so.1":     "elf32",
		"usr/share/doc/zlib/COPY": "identical-license",
	})

	if _, _, err := eng.InstallLocalArchives([]string{p64, p32}, InstallOptions{Manual: true}); err != nil {
		t.Fatalf("multi_arch=same install failed: %v", err)
	}
	owners, err := database.GetFileOwners("/usr/share/doc/zlib/COPY")
	if err != nil || len(owners) != 2 {
		t.Fatalf("expected 2 owners for shared identical doc file, got %+v (err=%v)", owners, err)
	}
}

func TestDBOnlyBootstrapAndCrashRecoveryRollback(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "sysroot")
	cfg := config.Default(root)
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	eng := NewEngine(cfg, database)

	// --db-only should record package without touching disk
	p := filepath.Join(tmp, "base-1.0-1-x86_64.flp")
	buildTestFLP(t, p, flp.Meta{
		Name: "base", Version: "1.0", Release: 1, Arch: "x86_64",
	}, map[string]string{"usr/bin/base": "bin"})

	if _, _, err := eng.InstallLocalArchives([]string{p}, InstallOptions{DBOnly: true, Manual: true}); err != nil {
		t.Fatalf("db-only failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "usr", "bin", "base")); !os.IsNotExist(err) {
		t.Fatalf("db-only should not write files to disk")
	}

	// Simulate interrupted uncommitted journal and verify Recover() restores backup cleanly
	targetFile := filepath.Join(root, "etc", "critical.conf")
	_ = os.MkdirAll(filepath.Dir(targetFile), 0755)
	_ = os.WriteFile(targetFile, []byte("new-half-written"), 0644)
	bakFile := targetFile + ".fmpm-old.tx-crash"
	_ = os.WriteFile(bakFile, []byte("original-good"), 0644)

	j := &Journal{
		TxID:        "tx-crash",
		StartedAt:   time.Now().Unix(),
		DBCommitted: false,
		Entries: []JournalEntry{
			{FinalPath: targetFile, BackupPath: bakFile},
		},
	}
	if err := eng.writeJournal(j); err != nil {
		t.Fatal(err)
	}
	msg, err := eng.Recover()
	if err != nil {
		t.Fatalf("Recover failed: %v", err)
	}
	if !strings.Contains(msg, "rolled back") {
		t.Fatalf("expected rollback message, got %q", msg)
	}
	restored, _ := os.ReadFile(targetFile)
	if string(restored) != "original-good" {
		t.Fatalf("expected original-good restored, got %q", string(restored))
	}
}
