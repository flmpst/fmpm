package repo

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/flp"
	"github.com/klauspost/compress/zstd"
)

type ReleaseFileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type Release struct {
	FormatVersion int                       `json:"format_version"`
	Channel       string                    `json:"channel"`
	Repo          string                    `json:"repo"`
	Arch          string                    `json:"arch"`
	Serial        int64                     `json:"serial"`
	GeneratedAt   int64                     `json:"generated_at"`
	ExpiresAt     int64                     `json:"expires_at"`
	Files         map[string]ReleaseFileRef `json:"files"`
}

type PackageIndexEntry struct {
	flp.Meta
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
	FileSize int64  `json:"file_size"`
}

type PackagesIndex struct {
	FormatVersion int                 `json:"format_version"`
	Packages      []PackageIndexEntry `json:"packages"`
}

type CommandIndexEntry struct {
	Command string `json:"command"`
	Path    string `json:"path"`
	PkgName string `json:"pkg_name"`
	PkgArch string `json:"pkg_arch"`
}

type CommandsIndex struct {
	FormatVersion int                 `json:"format_version"`
	Commands      []CommandIndexEntry `json:"commands"`
}

type MirrorBenchResult struct {
	Entry   config.MirrorEntry
	Latency time.Duration
	OK      bool
	Err     string
}

// SyncRepo syncs a single repository across its configured architectures using multi-mirror failover,
// ETag conditional requests, OpenPGP Release.json verification, anti-rollback serial, and by-hash SHA256.
func SyncRepo(cfg *config.Config, database *db.DB, rc config.RepoConfig) error {
	if !rc.Enabled || len(rc.Mirrors) == 0 {
		return nil
	}
	client := &http.Client{Timeout: time.Duration(cfg.Download.TimeoutSec) * time.Second}

	for _, arch := range rc.Arches {
		if err := syncRepoArch(cfg, database, client, rc, arch); err != nil {
			return fmt.Errorf("sync %s/%s: %w", rc.Name, arch, err)
		}
	}
	return nil
}

const (
	maxReleaseBytes = 4 << 20   // 4 MiB
	maxSigBytes     = 1 << 20   // 1 MiB
	maxIndexBytes   = 128 << 20 // 128 MiB
)

func syncRepoArch(cfg *config.Config, database *db.DB, client *http.Client, rc config.RepoConfig, arch string) error {
	var lastETag string
	var lastSerial int64
	_ = database.Conn().QueryRow(`SELECT last_etag, last_serial FROM repo_arch_state WHERE repo = ? AND arch = ?`, rc.Name, arch).Scan(&lastETag, &lastSerial)

	var lastErr error
	for _, mirror := range rc.Mirrors {
		baseURL := fmt.Sprintf("%s/%s/%s/%s", strings.TrimRight(mirror, "/"), rc.Channel, rc.Name, arch)
		relURL := baseURL + "/Release.json"

		req, err := http.NewRequest(http.MethodGet, relURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if lastETag != "" {
			req.Header.Set("If-None-Match", lastETag)
		}

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusNotModified {
			resp.Body.Close()
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, relURL)
			continue
		}
		relRaw, err := readLimited(resp.Body, maxReleaseBytes)
		etag := resp.Header.Get("ETag")
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}

		// Verify OpenPGP signature if GPGKey is configured.
		if rc.GPGKey != "" {
			sigBytes, err := httpGetBytes(client, relURL+".sig", maxSigBytes)
			if err != nil {
				lastErr = fmt.Errorf("fetch Release.json.sig: %w", err)
				continue
			}
			keyPath := rc.GPGKey
			if !filepath.IsAbs(keyPath) {
				keyPath = filepath.Join(cfg.KeysDir(), keyPath)
			}
			if err := verifyOpenPGP(relRaw, sigBytes, keyPath); err != nil {
				return fmt.Errorf("Release.json signature failed (%s): %w", mirror, err)
			}
		}

		var rel Release
		if err := json.Unmarshal(relRaw, &rel); err != nil {
			lastErr = err
			continue
		}
		if rel.ExpiresAt > 0 && time.Now().Unix() > rel.ExpiresAt {
			return fmt.Errorf("Release.json from %s expired", mirror)
		}
		if lastSerial > 0 && rel.Serial < lastSerial {
			return fmt.Errorf("anti-rollback violation for %s: got serial %d < local %d", rc.Name, rel.Serial, lastSerial)
		}

		pkgRef, ok := rel.Files["packages"]
		if !ok {
			return fmt.Errorf("Release.json missing packages index")
		}
		pkgIdx, err := fetchVerifiedPackages(client, baseURL, pkgRef)
		if err != nil {
			lastErr = err
			continue
		}

		var cmdIdx *CommandsIndex
		if cfg.FetchCommands {
			if cmdRef, ok := rel.Files["commands"]; ok {
				cmdIdx, _ = fetchVerifiedCommands(client, baseURL, cmdRef)
			}
		}

		return commitRepoIndex(database, rc, arch, mirror, rel.Serial, etag, pkgIdx, cmdIdx)
	}
	return fmt.Errorf("all mirrors failed: %w", lastErr)
}

func sanitizeRefPath(p string) (string, error) {
	if p == "" || strings.Contains(p, "://") || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("illegal release ref path: %q", p)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("illegal release ref path: %q", p)
	}
	return clean, nil
}

func fetchVerifiedPackages(client *http.Client, baseURL string, ref ReleaseFileRef) (*PackagesIndex, error) {
	relPath, err := sanitizeRefPath(ref.Path)
	if err != nil {
		return nil, err
	}
	raw, err := httpGetBytes(client, baseURL+"/"+relPath, maxIndexBytes)
	if err != nil {
		return nil, err
	}
	if err := checkSHA256(raw, ref.SHA256); err != nil {
		return nil, fmt.Errorf("packages index %w", err)
	}
	plain, err := decompressZstd(raw)
	if err != nil {
		return nil, err
	}
	var idx PackagesIndex
	if err := json.Unmarshal(plain, &idx); err != nil {
		return nil, err
	}
	return &idx, nil
}

func fetchVerifiedCommands(client *http.Client, baseURL string, ref ReleaseFileRef) (*CommandsIndex, error) {
	relPath, err := sanitizeRefPath(ref.Path)
	if err != nil {
		return nil, err
	}
	raw, err := httpGetBytes(client, baseURL+"/"+relPath, maxIndexBytes)
	if err != nil {
		return nil, err
	}
	if err := checkSHA256(raw, ref.SHA256); err != nil {
		return nil, err
	}
	plain, err := decompressZstd(raw)
	if err != nil {
		return nil, err
	}
	var idx CommandsIndex
	if err := json.Unmarshal(plain, &idx); err != nil {
		return nil, err
	}
	return &idx, nil
}

func commitRepoIndex(database *db.DB, rc config.RepoConfig, arch, mirror string, serial int64, etag string, pkgIdx *PackagesIndex, cmdIdx *CommandsIndex) error {
	return database.Tx(func(tx *sql.Tx) error {
		now := time.Now().Unix()
		_, err := tx.Exec(`
			INSERT INTO repositories(name, url, priority, enabled, last_sync, last_serial, last_etag)
			VALUES(?, ?, ?, 1, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET
				url=excluded.url, priority=excluded.priority, last_sync=excluded.last_sync,
				last_serial=excluded.last_serial, last_etag=excluded.last_etag
		`, rc.Name, mirror, rc.Priority, now, serial, etag)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			INSERT INTO repo_arch_state(repo, arch, last_sync, last_serial, last_etag)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(repo, arch) DO UPDATE SET
				last_sync=excluded.last_sync, last_serial=excluded.last_serial, last_etag=excluded.last_etag
		`, rc.Name, arch, now, serial, etag)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(`DELETE FROM repo_packages WHERE repo = ? AND arch = ?`, rc.Name, arch); err != nil {
			return err
		}
		for _, p := range pkgIdx.Packages {
			metaJSON, _ := json.Marshal(p.Meta)
			_, err := tx.Exec(`
				INSERT OR REPLACE INTO repo_packages(repo, name, arch, version, release, sha256, filename, install_size, meta_json)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, rc.Name, p.Name, p.Arch, p.Version, p.Release, p.SHA256, p.Filename, p.InstallSize, string(metaJSON))
			if err != nil {
				return err
			}
		}

		if cmdIdx != nil {
			if _, err := tx.Exec(`DELETE FROM repo_commands WHERE repo = ? AND pkg_arch = ?`, rc.Name, arch); err != nil {
				return err
			}
			for _, c := range cmdIdx.Commands {
				_, err := tx.Exec(`
					INSERT OR REPLACE INTO repo_commands(command, path, pkg_name, pkg_arch, repo)
					VALUES(?, ?, ?, ?, ?)
				`, c.Command, c.Path, c.PkgName, c.PkgArch, rc.Name)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// BenchmarkMirrors concurrently measures HEAD latency to Release.json for `fmpm mirror auto`.
func BenchmarkMirrors(mg *config.MirrorGroup, channel, repoName, arch string, timeout time.Duration) []MirrorBenchResult {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	results := make([]MirrorBenchResult, len(mg.Mirrors))
	var wg sync.WaitGroup

	for i, m := range mg.Mirrors {
		wg.Add(1)
		go func(idx int, entry config.MirrorEntry) {
			defer wg.Done()
			target := fmt.Sprintf("%s/%s/%s/%s/Release.json", strings.TrimRight(entry.URL, "/"), channel, repoName, arch)
			start := time.Now()
			resp, err := client.Head(target)
			lat := time.Since(start)
			if err != nil {
				results[idx] = MirrorBenchResult{Entry: entry, Latency: lat, OK: false, Err: err.Error()}
				return
			}
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				results[idx] = MirrorBenchResult{Entry: entry, Latency: lat, OK: true}
			} else {
				results[idx] = MirrorBenchResult{Entry: entry, Latency: lat, OK: false, Err: fmt.Sprintf("HTTP %d", resp.StatusCode)}
			}
		}(i, m)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		if results[i].OK != results[j].OK {
			return results[i].OK
		}
		return results[i].Latency < results[j].Latency
	})
	return results
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	lr := io.LimitReader(r, limit+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeded size limit of %d bytes", limit)
	}
	return data, nil
}

func httpGetBytes(client *http.Client, url string, limit int64) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return readLimited(resp.Body, limit)
}

func checkSHA256(data []byte, want string) error {
	w := strings.ToLower(strings.TrimSpace(want))
	if w == "" {
		return fmt.Errorf("missing expected sha256")
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != w {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", got, w)
	}
	return nil
}

func decompressZstd(data []byte) ([]byte, error) {
	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return readLimited(zr, maxIndexBytes)
}

func verifyOpenPGP(payload, sigBytes []byte, pubKeyPath string) error {
	f, err := os.Open(pubKeyPath)
	if err != nil {
		return fmt.Errorf("open public key %s: %w", pubKeyPath, err)
	}
	defer f.Close()
	keyring, err := openpgp.ReadArmoredKeyRing(f)
	if err != nil {
		return fmt.Errorf("read armored public key: %w", err)
	}
	_, err = openpgp.CheckArmoredDetachedSignature(keyring, bytes.NewReader(payload), bytes.NewReader(sigBytes), nil)
	return err
}
