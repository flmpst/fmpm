package downloader

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Item struct {
	Name     string
	Filename string   // basename saved in cacheDir
	URLs     []string // candidate mirror URLs (failover order)
	SHA256   string   // mandatory expected SHA256
}

type Downloader struct {
	CacheDir    string
	Concurrency int
	Timeout     time.Duration
}

func New(cacheDir string, concurrency, timeoutSec int) *Downloader {
	if concurrency <= 0 {
		concurrency = 4
	}
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	return &Downloader{
		CacheDir:    cacheDir,
		Concurrency: concurrency,
		Timeout:     time.Duration(timeoutSec) * time.Second,
	}
}

// DownloadAll concurrently downloads all missing items into CacheDir with multi-mirror failover
// and mandatory SHA256 verification. Returns local paths in the same order as items.
func (d *Downloader) DownloadAll(items []Item) ([]string, error) {
	if err := os.MkdirAll(d.CacheDir, 0755); err != nil {
		return nil, err
	}
	paths := make([]string, len(items))
	if len(items) == 0 {
		return paths, nil
	}

	client := &http.Client{Timeout: d.Timeout}
	sem := make(chan struct{}, d.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error

	for i, item := range items {
		wg.Add(1)
		go func(idx int, it Item) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			baseName := filepath.Base(it.Filename)
			if baseName == "" || baseName == "." || baseName == ".." || baseName != it.Filename {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("download %s failed: invalid filename %q", it.Name, it.Filename)
				}
				mu.Unlock()
				return
			}
			dest := filepath.Join(d.CacheDir, baseName)
			if err := verifyFileSHA256(dest, it.SHA256); err == nil {
				paths[idx] = dest
				return
			}

			var lastErr error
			for _, u := range it.URLs {
				if err := downloadOne(client, u, dest, it.SHA256); err == nil {
					paths[idx] = dest
					return
				} else {
					lastErr = err
				}
			}

			mu.Lock()
			if firstErr == nil {
				firstErr = fmt.Errorf("download %s failed: %w", it.Name, lastErr)
			}
			mu.Unlock()
		}(i, item)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return paths, nil
}

func downloadOne(client *http.Client, url, dest, wantSHA string) error {
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}

	want := strings.ToLower(strings.TrimSpace(wantSHA))
	if want == "" {
		_ = os.Remove(tmp)
		return fmt.Errorf("missing expected sha256 for %s", filepath.Base(dest))
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		_ = os.Remove(tmp)
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", filepath.Base(dest), got, want)
	}
	return os.Rename(tmp, dest)
}

func verifyFileSHA256(path, wantSHA string) error {
	want := strings.ToLower(strings.TrimSpace(wantSHA))
	if want == "" {
		return fmt.Errorf("missing expected sha256")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != strings.ToLower(strings.TrimSpace(wantSHA)) {
		return fmt.Errorf("sha256 mismatch")
	}
	return nil
}
