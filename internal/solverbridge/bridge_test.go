package solverbridge

import (
	"encoding/json"
	"testing"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/flp"
	"github.com/flmpst/libsolver/v2"
)

func seedRepoPkg(t *testing.T, database *db.DB, repo string, prio int, meta flp.Meta) {
	t.Helper()
	_, err := database.Conn().Exec(`
		INSERT INTO repositories(name, url, priority, enabled) VALUES(?, 'http://local', ?, 1)
		ON CONFLICT(name) DO UPDATE SET priority=excluded.priority
	`, repo, prio)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(meta)
	_, err = database.Conn().Exec(`
		INSERT OR REPLACE INTO repo_packages(repo, name, arch, version, release, sha256, filename, install_size, meta_json)
		VALUES(?, ?, ?, ?, 1, 'deadbeef', 'pool/pkg.flp', 100, ?)
	`, repo, meta.Name, meta.Arch, meta.Version, string(raw))
	if err != nil {
		t.Fatal(err)
	}
}

func TestBridgeDeepGraphCycleOrderAndRepoPriority(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// Seed a mini deep chain with a cycle (dbus <-> systemd-libs) + dual-repo priority
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "glibc", Version: "2.44", Arch: "x86_64", Essential: true, Impact: "critical_runtime"})
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "dbus", Version: "1.16", Arch: "x86_64", Depends: []string{"glibc>=2.44", "systemd-libs>=256"}})
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "systemd-libs", Version: "257", Arch: "x86_64", Depends: []string{"glibc>=2.44", "dbus>=1.14"}})
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "qt6-base", Version: "6.8", Arch: "x86_64", Depends: []string{"dbus>=1.16", "openssl>=3.4"}})
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "plasma", Version: "6.3", Arch: "x86_64", Depends: []string{"qt6-base>=6.8"}})
	seedRepoPkg(t, database, "core", 100, flp.Meta{Name: "openssl", Version: "3.4.0", Arch: "x86_64", Depends: []string{"glibc>=2.44"}})
	seedRepoPkg(t, database, "thirdparty", 50, flp.Meta{Name: "openssl", Version: "3.5.0", Arch: "x86_64", Depends: []string{"glibc>=2.44"}})

	bridge := New(cfg, database)
	out, _, err := bridge.Resolve([]libsolver.Target{{Name: "plasma", Action: libsolver.ActionInstall}}, false, false)
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if out.Status != "SUCCESS" {
		t.Fatalf("expected SUCCESS, got %+v", out.ConflictReport)
	}
	if out.MaxImpact != libsolver.ImpactCriticalRuntime {
		t.Fatalf("expected critical_runtime max_impact, got %s", out.MaxImpact)
	}

	pos := make(map[string]int)
	var opensslVer, opensslRepo string
	for i, rec := range out.TransactionPlan {
		pos[rec.PackageName] = i
		if rec.PackageName == "openssl" {
			opensslVer = rec.NewVersion
			opensslRepo = rec.Repository
		}
	}
	if opensslVer != "3.4.0" || opensslRepo != "core" {
		t.Fatalf("expected core openssl 3.4.0 (prio 100), got %s from %s", opensslVer, opensslRepo)
	}
	if !(pos["glibc"] < pos["dbus"] && pos["dbus"] < pos["qt6-base"] && pos["qt6-base"] < pos["plasma"]) {
		t.Fatalf("topological order broken: %+v", pos)
	}
}

func TestStripELFSymVer(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"libc.so.6(GLIBC_2.38)(x86_64)", "libc.so.6(x86_64)"},
		{"libstdc++.so.6(GLIBCXX_3.4.30)(x86_64)", "libstdc++.so.6(x86_64)"},
		{"libc.so.6(x86_64)", ""},
		{"libgmp.so.10(x86_64)", ""},
		{"glibc", ""},
	}
	for _, tc := range cases {
		if got := stripELFSymVer(tc.in); got != tc.want {
			t.Errorf("stripELFSymVer(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
