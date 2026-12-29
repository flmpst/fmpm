package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/downloader"
	"github.com/flmpst/fmpm/internal/i18n"
	"github.com/flmpst/fmpm/internal/solverbridge"
	"github.com/flmpst/fmpm/internal/tx"
	"github.com/flmpst/libsolver/v2"
)

func cmdInstall(rootDir string, args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	rootFlag := fs.String("root", rootDir, "Target root directory")
	yes := fs.Bool("y", false, "Skip confirmation prompt")
	dryRun := fs.Bool("dry-run", false, "Print resolved plan without executing")
	overwrite := fs.Bool("overwrite", false, "Overwrite untracked files on disk")
	dbOnly := fs.Bool("db-only", false, "Record in DB without writing files")
	forceOnline := fs.Bool("force-online", false, "Apply online even for critical_runtime packages")
	forceOffline := fs.Bool("offline", false, "Stage transaction for @sre offline update")
	allowRemove := fs.Bool("allow-remove", false, "Allow removing protected packages to resolve conflicts")
	allowVendor := fs.Bool("allow-vendor-change", false, "Allow switching repository vendor")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm install [options] <pkg|.flp>...")
		return 1
	}

	// If all arguments are fur/<pkg> targets, build non-root via pkgbuilder and install atomically
	allFUR := true
	for _, a := range fs.Args() {
		if !strings.HasPrefix(a, "fur/") {
			allFUR = false
			break
		}
	}
	if allFUR {
		return installFURTargets(*rootFlag, fs.Args(), tx.InstallOptions{
			Overwrite:    *overwrite,
			DBOnly:       *dbOnly,
			Manual:       true,
			ForceOnline:  *forceOnline,
			ForceOffline: *forceOffline,
		})
	}

	// If all arguments are local .flp files, route directly to local transactional install
	allLocal := true
	for _, a := range fs.Args() {
		if !strings.HasSuffix(a, ".flp") {
			info, err := os.Stat(a)
			if err != nil || !info.Mode().IsRegular() {
				allLocal = false
				break
			}
		}
	}
	if allLocal {
		return executeLocalPaths(*rootFlag, fs.Args(), tx.InstallOptions{
			Overwrite:    *overwrite,
			DBOnly:       *dbOnly,
			Manual:       true,
			ForceOnline:  *forceOnline,
			ForceOffline: *forceOffline,
		})
	}

	cfg, database, err := openEnv(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	var targets []libsolver.Target
	requestedNames := make(map[string]bool)
	for _, raw := range fs.Args() {
		targets = append(targets, libsolver.Target{Name: raw, Action: libsolver.ActionInstall})
		name := raw
		if i := strings.IndexByte(name, ':'); i >= 0 {
			name = name[:i]
		}
		requestedNames[name] = true
	}

	bridge := solverbridge.New(cfg, database)
	out, remoteIdx, err := bridge.Resolve(targets, *allowRemove, *allowVendor)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return executeSolverPlan(cfg, database, out, remoteIdx, requestedNames, *yes, *dryRun, *overwrite, *forceOnline, *forceOffline)
}

func cmdUpgrade(rootDir string, args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	rootFlag := fs.String("root", rootDir, "Target root directory")
	yes := fs.Bool("y", false, "Skip confirmation prompt")
	dryRun := fs.Bool("dry-run", false, "Print resolved plan without executing")
	overwrite := fs.Bool("overwrite", false, "Overwrite untracked files on disk")
	forceOnline := fs.Bool("force-online", false, "Apply online even for critical_runtime packages")
	forceOffline := fs.Bool("offline", false, "Stage transaction for @sre offline update")
	allowRemove := fs.Bool("allow-remove", false, "Allow removing protected packages")
	allowVendor := fs.Bool("allow-vendor-change", false, "Allow switching repository vendor")
	_ = fs.Parse(args)

	cfg, database, err := openEnv(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	bridge := solverbridge.New(cfg, database)
	out, remoteIdx, err := bridge.ResolveUpgradeAll(fs.Args(), *allowRemove, *allowVendor)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return executeSolverPlan(cfg, database, out, remoteIdx, nil, *yes, *dryRun, *overwrite, *forceOnline, *forceOffline)
}

func cmdRemove(rootDir string, args []string) int {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	rootFlag := fs.String("root", rootDir, "Target root directory")
	yes := fs.Bool("y", false, "Skip confirmation prompt")
	dryRun := fs.Bool("dry-run", false, "Print resolved plan without executing")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm remove [options] <pkg[:arch]>...")
		return 1
	}

	cfg, database, err := openEnv(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	var targets []libsolver.Target
	for _, raw := range fs.Args() {
		targets = append(targets, libsolver.Target{Name: raw, Action: libsolver.ActionRemove})
	}

	bridge := solverbridge.New(cfg, database)
	out, remoteIdx, err := bridge.Resolve(targets, true, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return executeSolverPlan(cfg, database, out, remoteIdx, nil, *yes, *dryRun, false, true, false)
}

func cmdAutoremove(rootDir string, args []string) int {
	fs := flag.NewFlagSet("autoremove", flag.ExitOnError)
	rootFlag := fs.String("root", rootDir, "Target root directory")
	yes := fs.Bool("y", false, "Skip confirmation prompt")
	dryRun := fs.Bool("dry-run", false, "Print orphan packages without removing")
	_ = fs.Parse(args)

	cfg, database, err := openEnv(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	bridge := solverbridge.New(cfg, database)
	orphans, err := bridge.FindOrphans()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if len(orphans) == 0 {
		fmt.Println("No orphaned dependency packages to remove.")
		return 0
	}

	var rmTargets []tx.RemoveTarget
	fmt.Println(i18n.T("tx.summary_header"))
	for _, p := range orphans {
		fmt.Printf("  REMOVE   %s:%s (%s) [orphan]\n", p.Name, p.Arch, p.Version)
		rmTargets = append(rmTargets, tx.RemoveTarget{Name: p.Name, Arch: p.Arch})
	}
	if *dryRun {
		return 0
	}
	if !*yes && !confirmPrompt() {
		fmt.Println(i18n.T("tx.aborted"))
		return 0
	}

	if _, err := tx.NewEngine(cfg, database).RemovePackages(rmTargets); err != nil {
		fmt.Fprintf(os.Stderr, "autoremove failed: %v\n", err)
		return 1
	}
	fmt.Println(i18n.T("tx.done"))
	return 0
}

func cmdSearch(rootDir string, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm search <query>")
		return 1
	}
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	q := "%" + strings.ToLower(args[0]) + "%"
	rows, err := database.Conn().Query(`
		SELECT repo, name, arch, version, release, meta_json
		FROM repo_packages
		WHERE lower(name) LIKE ? OR lower(meta_json) LIKE ?
		ORDER BY name, version DESC LIMIT 50
	`, q, q)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var repoName, name, arch, ver, metaJSON string
		var rel int
		if err := rows.Scan(&repoName, &name, &arch, &ver, &rel, &metaJSON); err == nil {
			fmt.Printf("%s/%s:%s %s-%d\n", repoName, name, arch, ver, rel)
			count++
		}
	}
	if count == 0 {
		fmt.Println("No matching packages found.")
	}
	return 0
}

func cmdInfo(rootDir string, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: fmpm info <pkg>")
		return 1
	}
	_, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	var repoName, name, arch, ver, metaJSON string
	var rel int
	var size int64
	err = database.Conn().QueryRow(`
		SELECT repo, name, arch, version, release, install_size, meta_json
		FROM repo_packages WHERE name = ? ORDER BY version DESC LIMIT 1
	`, args[0]).Scan(&repoName, &name, &arch, &ver, &rel, &size, &metaJSON)
	if err != nil {
		fmt.Fprintf(os.Stderr, "package %q not found in synced repositories\n", args[0])
		return 1
	}
	fmt.Printf("Name:         %s\nArch:         %s\nVersion:      %s-%d\nRepository:   %s\nInstall Size: %d bytes\n",
		name, arch, ver, rel, repoName, size)
	return 0
}

func executeSolverPlan(
	cfg *config.Config,
	database *db.DB,
	out libsolver.OutputData,
	remoteIdx map[string]solverbridge.RemoteRecord,
	requestedNames map[string]bool,
	yes, dryRun, overwrite, forceOnline, forceOffline bool,
) int {
	if out.Status != "SUCCESS" {
		if out.ConflictReport != nil {
			fmt.Fprintf(os.Stderr, "%s\n", out.ConflictReport.Message)
			for _, s := range out.ConflictReport.Suggestions {
				fmt.Fprintf(os.Stderr, "  建议: %s\n", s)
			}
		} else {
			fmt.Fprintln(os.Stderr, "dependency resolution failed")
		}
		return 1
	}
	if len(out.TransactionPlan) == 0 {
		fmt.Println("Nothing to do — system is already up to date.")
		return 0
	}

	fmt.Println(i18n.T("tx.summary_header"))
	var installs []libsolver.TransactionRecord
	var removes []tx.RemoveTarget
	for _, rec := range out.TransactionPlan {
		switch rec.Action {
		case libsolver.ActionRemove:
			fmt.Printf("  %-9s %s:%s %s [%s]\n", rec.Action, rec.PackageName, rec.Architecture, rec.OldVersion, rec.Reason)
			removes = append(removes, tx.RemoveTarget{Name: rec.PackageName, Arch: rec.Architecture})
		case libsolver.ActionUpgrade, libsolver.ActionDowngrade:
			fmt.Printf("  %-9s %s:%s %s -> %s (%s)\n", rec.Action, rec.PackageName, rec.Architecture, rec.OldVersion, rec.NewVersion, rec.Repository)
			installs = append(installs, rec)
		default:
			fmt.Printf("  %-9s %s:%s %s (%s)\n", rec.Action, rec.PackageName, rec.Architecture, rec.NewVersion, rec.Repository)
			installs = append(installs, rec)
		}
	}
	if dryRun {
		return 0
	}
	if !yes && !confirmPrompt() {
		fmt.Println(i18n.T("tx.aborted"))
		return 0
	}

	eng := tx.NewEngine(cfg, database)

	// Download & install/upgrade packages first (or remove if pure removal)
	if len(installs) > 0 {
		repoMap := make(map[string]config.RepoConfig)
		if repos, err := cfg.LoadRepos(); err == nil {
			for _, rc := range repos {
				repoMap[rc.Name] = rc
			}
		}

		var dlItems []downloader.Item
		for _, rec := range installs {
			key := fmt.Sprintf("%s@%s:%s#%s", rec.PackageName, rec.Architecture, rec.NewVersion, rec.Repository)
			rr, ok := remoteIdx[key]
			if !ok {
				rr, ok = remoteIdx[fmt.Sprintf("%s@%s:%s", rec.PackageName, rec.Architecture, rec.NewVersion)]
			}
			if !ok {
				fmt.Fprintf(os.Stderr, "error: missing remote record for %s:%s %s\n", rec.PackageName, rec.Architecture, rec.NewVersion)
				return 1
			}
			rc, ok := repoMap[rr.Repo]
			if !ok || len(rc.Mirrors) == 0 {
				fmt.Fprintf(os.Stderr, "error: no mirrors configured for repository %s\n", rr.Repo)
				return 1
			}
			var urls []string
			for _, m := range rc.Mirrors {
				urls = append(urls, fmt.Sprintf("%s/%s/%s/%s/%s",
					strings.TrimRight(m, "/"), rc.Channel, rc.Name, rr.Arch, rr.Filename))
			}
			dlItems = append(dlItems, downloader.Item{
				Name:     rr.Name,
				Filename: filepath.Base(rr.Filename),
				URLs:     urls,
				SHA256:   rr.SHA256,
			})
		}

		dl := downloader.New(filepath.Join(cfg.CacheDir, "packages"), cfg.Download.Concurrency, cfg.Download.TimeoutSec)
		localPaths, err := dl.DownloadAll(dlItems)
		if err != nil {
			fmt.Fprintf(os.Stderr, "download failed: %v\n", err)
			return 1
		}

		// Install each package preserving manual vs dependency install_reason
		for i, p := range localPaths {
			rec := installs[i]
			isManual := requestedNames[rec.PackageName]
			maxImpact, notices, err := eng.InstallLocalArchives([]string{p}, tx.InstallOptions{
				Overwrite:    overwrite,
				Manual:       isManual,
				ForceOnline:  forceOnline,
				ForceOffline: forceOffline,
				Repository:   rec.Repository,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "install failed (%s): %v\n", rec.PackageName, err)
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
		}
	}

	if len(removes) > 0 {
		if _, err := eng.RemovePackages(removes); err != nil {
			fmt.Fprintf(os.Stderr, "remove failed: %v\n", err)
			return 1
		}
	}

	fmt.Println(i18n.T("tx.done"))
	return 0
}

func executeLocalPaths(rootDir string, paths []string, opts tx.InstallOptions) int {
	cfg, database, err := openEnv(rootDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer database.Close()

	eng := tx.NewEngine(cfg, database)
	maxImpact, notices, err := eng.InstallLocalArchives(paths, opts)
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

func confirmPrompt() bool {
	fmt.Print(i18n.T("tx.confirm"))
	rd := bufio.NewReader(os.Stdin)
	line, _ := rd.ReadString('\n')
	ans := strings.TrimSpace(strings.ToLower(line))
	return ans == "" || ans == "y" || ans == "yes"
}
