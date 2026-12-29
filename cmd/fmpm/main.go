package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/i18n"
	"github.com/flmpst/fmpm/internal/repo"
	"github.com/flmpst/fmpm/internal/triggers"
	"github.com/flmpst/fmpm/internal/tx"
	"github.com/flmpst/libsolver/v2"
)

const version = "2.0.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	// Parse global --root if provided before subcommand
	rootDir := ""
	args := os.Args[1:]
	if len(args) >= 2 && (args[0] == "--root" || args[0] == "-r") {
		rootDir = args[1]
		args = args[2:]
	} else if len(args) >= 1 && strings.HasPrefix(args[0], "--root=") {
		rootDir = strings.TrimPrefix(args[0], "--root=")
		args = args[1:]
	}
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "install", "in":
		os.Exit(cmdInstall(rootDir, rest))
	case "install-local":
		os.Exit(cmdInstallLocal(rootDir, rest))
	case "upgrade", "up":
		os.Exit(cmdUpgrade(rootDir, rest))
	case "remove", "rm":
		os.Exit(cmdRemove(rootDir, rest))
	case "autoremove":
		os.Exit(cmdAutoremove(rootDir, rest))
	case "search", "se":
		os.Exit(cmdSearch(rootDir, rest))
	case "info", "if":
		os.Exit(cmdInfo(rootDir, rest))
	case "list", "ls":
		os.Exit(cmdList(rootDir))
	case "owns":
		os.Exit(cmdOwns(rootDir, rest))
	case "hold", "pin":
		os.Exit(cmdPin(rootDir, rest, true))
	case "unhold", "unpin":
		os.Exit(cmdPin(rootDir, rest, false))
	case "update", "ref", "refresh":
		os.Exit(cmdUpdate(rootDir))
	case "mirror":
		os.Exit(cmdMirror(rootDir, rest))
	case "apply-offline":
		os.Exit(cmdApplyOffline(rootDir))
	case "recovery":
		os.Exit(cmdRecovery(rootDir))
	case "triggers":
		os.Exit(cmdTriggers(rootDir, rest))
	case "search-command", "command-not-found":
		os.Exit(cmdSearchCommand(rootDir, rest))
	case "history":
		os.Exit(cmdHistory(rootDir))
	case "version", "-v", "--version":
		fmt.Println(i18n.T("app.banner", version))
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `%s

Usage:
  fmpm [--root <dir>] <command> [options] [args]

Commands:
  install, in         Resolve, download & install packages (or local .flp files)
  upgrade, up         Upgrade installed packages from synced repositories
  remove, rm          Remove packages and dependent cascade safely
  autoremove          Remove orphaned dependency packages
  search, se          Search synced repositories
  info, if            Show package details from synced repositories
  install-local       Install local .flp v2 package(s) directly
  list, ls            List installed packages
  owns <path>         Query which package(s) own a file
  hold / unhold       Pin or unpin a package version (aliases: pin / unpin)
  update, ref         Sync enabled repositories (ETag/304 + OpenPGP + by-hash)
  mirror              Manage mirrors (list | set <name> | add <url> | auto)
  apply-offline       Apply staged @sre offline update plan
  recovery            Recover from an interrupted transaction journal
  triggers            List or run pending system path triggers
  search-command      Find which package provides a command (CNF)
  history             Show transaction history
  version             Show version
`, i18n.T("app.banner", version))
}

func openEnv(rootDir string) (*config.Config, *db.DB, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, nil, err
	}
	database, err := db.Open(cfg.DBPath())
	if err != nil {
		return nil, nil, err
	}
	return cfg, database, nil
}

func cmdInstallLocal(rootDir string, args []string) int {
	fs := flag.NewFlagSet("install-local", flag.ExitOnError)
	rootFlag := fs.String("root", rootDir, "Target root directory (empty-root / chroot support)")
	overwrite := fs.Bool("overwrite", false, "Overwrite untracked files on disk")
	dbOnly := fs.Bool("db-only", false, "Record package in DB without writing files (MLFS bootstrap)")
	forceOnline := fs.Bool("force-online", false, "Apply online even for critical_runtime packages")
	forceOffline := fs.Bool("offline", false, "Stage transaction for @sre offline update")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm install-local [options] <pkg.flp>...")
		return 1
	}

	cfg, database, err := openEnv(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	eng := tx.NewEngine(cfg, database)
	maxImpact, notices, err := eng.InstallLocalArchives(fs.Args(), tx.InstallOptions{
		Overwrite:    *overwrite,
		DBOnly:       *dbOnly,
		Manual:       true,
		ForceOnline:  *forceOnline,
		ForceOffline: *forceOffline,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "transaction failed: %v\n", err)
		return 1
	}

	for _, n := range notices {
		fmt.Println(n)
	}
	switch maxImpact {
	case libsolver.ImpactReboot:
		fmt.Println(i18n.T("tx.reboot_required"))
	case libsolver.ImpactSession:
		fmt.Println(i18n.T("tx.session_restart"))
	}
	fmt.Println(i18n.T("tx.done"))
	return 0
}

func cmdList(rootDir string) int {
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	pkgs, err := database.ListPackages()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	for _, p := range pkgs {
		flags := ""
		if p.Pinned {
			flags += " [pinned]"
		}
		if p.Essential {
			flags += " [essential]"
		}
		fmt.Printf("%s:%s %s-%d%s\n", p.Name, p.Arch, p.Version, p.Release, flags)
	}
	return 0
}

func cmdOwns(rootDir string, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm owns <absolute-path>")
		return 1
	}
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	owners, err := database.GetFileOwners(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if len(owners) == 0 {
		fmt.Printf("%s is not owned by any package\n", args[0])
		return 1
	}
	for _, o := range owners {
		fmt.Printf("%s is owned by %s:%s\n", args[0], o.PkgName, o.PkgArch)
	}
	return 0
}

func cmdPin(rootDir string, args []string, pinned bool) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm hold|unhold <pkg[:arch]>")
		return 1
	}
	name, arch := args[0], ""
	if i := strings.IndexByte(name, ':'); i >= 0 {
		arch = name[i+1:]
		name = name[:i]
	}
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	if err := database.SetPinned(name, arch, pinned); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	state := "unpinned"
	if pinned {
		state = "pinned"
	}
	fmt.Printf("%s: %s\n", args[0], state)
	return 0
}

func cmdUpdate(rootDir string) int {
	cfg, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	repos, err := cfg.LoadRepos()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	for _, rc := range repos {
		if !rc.Enabled {
			continue
		}
		fmt.Printf("Syncing %s (priority=%d)...\n", rc.Name, rc.Priority)
		if err := repo.SyncRepo(cfg, database, rc); err != nil {
			fmt.Fprintf(os.Stderr, "error syncing %s: %v\n", rc.Name, err)
			return 1
		}
	}
	fmt.Println("Repositories synchronized.")
	return 0
}

func cmdMirror(rootDir string, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm mirror <list|set <name>|add <url>|auto> [group]")
		return 1
	}
	cfg, err := config.Load(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	group := "official"

	switch args[0] {
	case "list":
		mg, err := cfg.LoadMirrorGroup(group)
		if err != nil {
			fmt.Fprintf(os.Stderr, "no mirror group %q found: %v\n", group, err)
			return 1
		}
		for _, m := range mg.Mirrors {
			mark := "[ ]"
			if m.Enabled {
				mark = "[*]"
			}
			fmt.Printf("%s %-12s %-8s %s\n", mark, m.Name, m.Region, m.URL)
		}
	case "set":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: fmpm mirror set <name>")
			return 1
		}
		mg, err := cfg.LoadMirrorGroup(group)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		found := false
		var reordered []config.MirrorEntry
		for _, m := range mg.Mirrors {
			if m.Name == args[1] {
				m.Enabled = true
				reordered = append([]config.MirrorEntry{m}, reordered...)
				found = true
			} else {
				reordered = append(reordered, m)
			}
		}
		if !found {
			fmt.Fprintf(os.Stderr, "mirror %q not found in group %q\n", args[1], group)
			return 1
		}
		mg.Mirrors = reordered
		if err := cfg.SaveMirrorGroup(mg); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Printf("Active primary mirror set to %s\n", args[1])
	case "add":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: fmpm mirror add <base-url> [name]")
			return 1
		}
		mg, err := cfg.LoadMirrorGroup(group)
		if err != nil {
			mg = &config.MirrorGroup{Name: group}
		}
		name := fmt.Sprintf("custom-%d", len(mg.Mirrors)+1)
		if len(args) >= 3 {
			name = args[2]
		}
		mg.Mirrors = append([]config.MirrorEntry{{Name: name, Region: "custom", URL: args[1], Enabled: true}}, mg.Mirrors...)
		if err := cfg.SaveMirrorGroup(mg); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Printf("Added mirror %s (%s)\n", name, args[1])
	case "auto":
		mg, err := cfg.LoadMirrorGroup(group)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Println(i18n.T("mirror.testing", len(mg.Mirrors)))
		results := repo.BenchmarkMirrors(mg, "rolling", "core", "x86_64", 5*time.Second)
		mg.Mirrors = make([]config.MirrorEntry, 0, len(results))
		for _, r := range results {
			status := fmt.Sprintf("%dms", r.Latency.Milliseconds())
			if !r.OK {
				status = "FAIL: " + r.Err
			}
			fmt.Printf("  %-12s %-12s %s\n", r.Entry.Name, status, r.Entry.URL)
			mg.Mirrors = append(mg.Mirrors, r.Entry)
		}
		if err := cfg.SaveMirrorGroup(mg); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Println(i18n.T("mirror.updated", group))
	default:
		fmt.Fprintf(os.Stderr, "unknown mirror subcommand: %s\n", args[0])
		return 1
	}
	return 0
}

func cmdApplyOffline(rootDir string) int {
	cfg, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	if err := tx.NewEngine(cfg, database).ApplyOffline(); err != nil {
		fmt.Fprintf(os.Stderr, "apply-offline failed: %v\n", err)
		return 1
	}
	fmt.Println("Offline update applied successfully.")
	return 0
}

func cmdRecovery(rootDir string) int {
	cfg, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	msg, err := tx.NewEngine(cfg, database).Recover()
	if err != nil {
		fmt.Fprintf(os.Stderr, "recovery failed: %v\n", err)
		return 1
	}
	fmt.Println(msg)
	return 0
}

func cmdTriggers(rootDir string, args []string) int {
	cfg, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	pending, err := database.ListPendingTriggers()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	runNow := len(args) > 0 && args[0] == "--run"
	if !runNow {
		for _, name := range pending {
			fmt.Println(name)
		}
		return 0
	}

	all, _ := triggers.LoadAll(cfg.TriggersDir())
	byName := make(map[string]triggers.Trigger, len(all))
	for _, t := range all {
		byName[t.Name] = t
	}
	for _, name := range pending {
		t, ok := byName[name]
		if !ok {
			_ = database.ClearPendingTrigger(name)
			continue
		}
		skipped, err := triggers.Run(t, cfg.RootDir, cfg.IsCustomRoot())
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		} else if !skipped {
			_ = database.ClearPendingTrigger(name)
		}
	}
	return 0
}

func cmdSearchCommand(rootDir string, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm search-command <cmd>")
		return 1
	}
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	hits, err := database.SearchCommands(args[0])
	if err != nil || len(hits) == 0 {
		return 127
	}
	for _, h := range hits {
		fmt.Printf("%s:%s  %s\n", h[0], h[1], h[2])
	}
	return 0
}

func cmdHistory(rootDir string) int {
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	hist, err := database.ListTransactions(20)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	for _, h := range hist {
		fmt.Printf("#%-4d %s  mode=%-10s success=%v\n", h.ID, time.Unix(h.Timestamp, 0).Format(time.RFC3339), h.Mode, h.Success)
	}
	return 0
}
