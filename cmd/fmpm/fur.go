package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/flmpst/fmpm/internal/tx"
)

const defaultFURBaseURL = "https://codeberg.org/flmp-fur"

// installFURTargets builds one or more `fur/<pkg>` recipes by dropping root privileges
// to invoke `pkgbuilder build` as a non-root user, then installs the produced .flp archives
// atomically via the standard local transaction engine.
func installFURTargets(rootDir string, args []string, opts tx.InstallOptions) int {
	builderBin, err := exec.LookPath("pkgbuilder")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: pkgbuilder not found in PATH (required for fur/<pkg> builds)")
		return 1
	}

	furCacheDir := os.Getenv("FMPM_FUR_DIR")
	if furCacheDir == "" {
		baseRoot := rootDir
		if baseRoot == "" {
			baseRoot = "/"
		}
		furCacheDir = filepath.Join(baseRoot, "var", "cache", "fmpm", "fur")
	}
	furBaseURL := os.Getenv("FMPM_FUR_BASE_URL")
	if furBaseURL == "" {
		furBaseURL = defaultFURBaseURL
	}

	buildUID, buildGID, buildHome, buildUser, err := resolveDropPrivUser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	workOut, err := os.MkdirTemp("", "fmpm-fur-out-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer os.RemoveAll(workOut)

	if os.Geteuid() == 0 {
		_ = os.Chown(workOut, int(buildUID), int(buildGID))
		_ = os.Chmod(workOut, 0755)
	}

	var builtArchives []string
	for _, raw := range args {
		pkgName := strings.TrimPrefix(raw, "fur/")
		pkgName = strings.TrimSpace(pkgName)
		if pkgName == "" || strings.ContainsAny(pkgName, "/\\ \t:") {
			fmt.Fprintf(os.Stderr, "error: invalid FUR package name %q\n", raw)
			return 1
		}

		recipeDir := filepath.Join(furCacheDir, pkgName)
		recipeFile := filepath.Join(recipeDir, "recipe.toml")
		if _, statErr := os.Stat(recipeFile); os.IsNotExist(statErr) {
			if err := os.MkdirAll(furCacheDir, 0755); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				return 1
			}
			if os.Geteuid() == 0 {
				_ = os.Chown(furCacheDir, int(buildUID), int(buildGID))
			}
			repoURL := strings.TrimRight(furBaseURL, "/") + "/" + pkgName + ".git"
			fmt.Printf("==> Fetching FUR recipe %s from %s (as %s)...\n", pkgName, repoURL, buildUser)
			cloneCmd := exec.Command("git", "clone", "--depth", "1", repoURL, recipeDir)
			applyDropPriv(cloneCmd, buildUID, buildGID, buildHome, buildUser)
			cloneCmd.Stdout = os.Stdout
			cloneCmd.Stderr = os.Stderr
			if err := cloneCmd.Run(); err != nil {
				fmt.Fprintf(os.Stderr, "error: failed to clone FUR recipe %s: %v\n", pkgName, err)
				return 1
			}
		}

		pkgOutDir := filepath.Join(workOut, pkgName)
		if err := os.MkdirAll(pkgOutDir, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		if os.Geteuid() == 0 {
			_ = os.Chown(pkgOutDir, int(buildUID), int(buildGID))
		}

		fmt.Printf("==> Building FUR package %s with pkgbuilder (as %s)...\n", pkgName, buildUser)
		buildCmd := exec.Command(builderBin, "build", "-o", pkgOutDir, recipeFile)
		applyDropPriv(buildCmd, buildUID, buildGID, buildHome, buildUser)
		buildCmd.Stdout = os.Stdout
		buildCmd.Stderr = os.Stderr
		if err := buildCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "error: pkgbuilder failed for fur/%s: %v\n", pkgName, err)
			return 1
		}

		matches, err := filepath.Glob(filepath.Join(pkgOutDir, "*.flp"))
		if err != nil || len(matches) == 0 {
			fmt.Fprintf(os.Stderr, "error: pkgbuilder produced no .flp archive for fur/%s\n", pkgName)
			return 1
		}
		builtArchives = append(builtArchives, matches...)
	}

	fmt.Printf("==> Installing %d built FUR package(s) atomically...\n", len(builtArchives))
	return executeLocalPaths(rootDir, builtArchives, opts)
}

func resolveDropPrivUser() (uid, gid uint32, home, username string, err error) {
	if os.Geteuid() != 0 {
		u, err := user.Current()
		if err != nil {
			return uint32(os.Getuid()), uint32(os.Getgid()), os.Getenv("HOME"), "current", nil
		}
		uid64, _ := strconv.ParseUint(u.Uid, 10, 32)
		gid64, _ := strconv.ParseUint(u.Gid, 10, 32)
		return uint32(uid64), uint32(gid64), u.HomeDir, u.Username, nil
	}

	// Prefer SUDO_USER when invoked via sudo
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" && sudoUser != "root" {
		if u, err := user.Lookup(sudoUser); err == nil {
			uid64, _ := strconv.ParseUint(u.Uid, 10, 32)
			gid64, _ := strconv.ParseUint(u.Gid, 10, 32)
			return uint32(uid64), uint32(gid64), u.HomeDir, u.Username, nil
		}
	}

	// Fall back to dedicated flmpbuild or nobody account
	for _, cand := range []string{"flmpbuild", "nobody"} {
		if u, err := user.Lookup(cand); err == nil {
			uid64, _ := strconv.ParseUint(u.Uid, 10, 32)
			gid64, _ := strconv.ParseUint(u.Gid, 10, 32)
			return uint32(uid64), uint32(gid64), u.HomeDir, u.Username, nil
		}
	}
	return 0, 0, "", "", fmt.Errorf("cannot drop root privileges for FUR build: no SUDO_USER, flmpbuild, or nobody user found")
}

func applyDropPriv(cmd *exec.Cmd, uid, gid uint32, home, username string) {
	if os.Geteuid() != 0 {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: uid,
			Gid: gid,
		},
	}
	env := os.Environ()
	env = append(env, "HOME="+home, "USER="+username, "LOGNAME="+username)
	cmd.Env = env
}
