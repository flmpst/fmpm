package flp

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

const (
	MetaEntryPath       = ".FLP/meta.json"
	FilesEntryPath      = ".FLP/files.tsv"
	PostCommitEntryPath = ".FLP/post_commit"
)

var (
	magicZstd = []byte{0x28, 0xb5, 0x2f, 0xfd}
	magicGzip = []byte{0x1f, 0x8b}
	magicXZ   = []byte{0xfd, 0x37, 0x7a, 0x58, 0x5a, 0x00}
)

type OptDepend struct {
	Pkg    string `json:"pkg"`
	Reason string `json:"reason"`
}

type Meta struct {
	MetaVersion int         `json:"meta_version"`
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	Release     int         `json:"release"`
	Arch        string      `json:"arch"`
	Description string      `json:"description,omitempty"`
	Homepage    string      `json:"homepage,omitempty"`
	Licenses    []string    `json:"licenses"`
	Tags        []string    `json:"tags"`
	Builder     string      `json:"builder,omitempty"`
	BuildTime   int64       `json:"build_time"`
	InstallSize int64       `json:"install_size"`
	Essential   bool        `json:"essential"`
	MultiArch   string      `json:"multi_arch"`
	Impact      string      `json:"impact"`
	Depends     []string    `json:"depends"`
	OptDepends  []OptDepend `json:"optdepends,omitempty"`
	Provides    []string    `json:"provides"`
	Conflicts   []string    `json:"conflicts"`
	Replaces    []string    `json:"replaces"`
	Backup      []string    `json:"backup"`
	Notices     []string    `json:"notices,omitempty"`
}

type ManifestEntry struct {
	Path       string // leading slash, e.g. /usr/bin/hello
	Type       string // reg, dir, sym, lnk
	Mode       int64
	UID        int
	GID        int
	Size       int64
	SHA256     string
	LinkTarget string
}

type PackageInfo struct {
	Meta       Meta
	RawMeta    string
	Files      []ManifestEntry
	PostCommit string
	ArchiveSHA string
}

func OpenDecompressor(r io.Reader) (io.ReadCloser, error) {
	br := bufio.NewReader(r)
	head, err := br.Peek(6)
	if err != nil && err != io.EOF {
		return nil, err
	}
	switch {
	case len(head) >= 4 && bytes.Equal(head[:4], magicZstd):
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(zr), nil
	case len(head) >= 2 && bytes.Equal(head[:2], magicGzip):
		return gzip.NewReader(br)
	case len(head) >= 6 && bytes.Equal(head[:6], magicXZ):
		xr, err := xz.NewReader(br)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(xr), nil
	default:
		return io.NopCloser(br), nil
	}
}

func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ReadPackageInfo reads .FLP/meta.json, .FLP/files.tsv, and optional .FLP/post_commit from archive head.
func ReadPackageInfo(flpPath string) (*PackageInfo, error) {
	sha, err := HashFile(flpPath)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(flpPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec, err := OpenDecompressor(f)
	if err != nil {
		return nil, err
	}
	defer dec.Close()

	tr := tar.NewReader(dec)
	info := &PackageInfo{ArchiveSHA: sha}
	gotMeta := false

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		switch name {
		case ".FLP":
			continue
		case MetaEntryPath:
			raw, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &info.Meta); err != nil {
				return nil, fmt.Errorf("parse %s: %w", MetaEntryPath, err)
			}
			if info.Meta.MultiArch == "" {
				info.Meta.MultiArch = "none"
			}
			if info.Meta.Impact == "" {
				info.Meta.Impact = "none"
			}
			if info.Meta.Release <= 0 {
				info.Meta.Release = 1
			}
			info.RawMeta = string(raw)
			gotMeta = true
		case FilesEntryPath:
			raw, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			info.Files = parseFilesTSV(string(raw))
		case PostCommitEntryPath:
			raw, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			info.PostCommit = string(raw)
		default:
			if strings.HasPrefix(name, ".FLP/") {
				continue
			}
			if gotMeta {
				return info, nil
			}
		}
	}

	if !gotMeta {
		return nil, fmt.Errorf("%s not found in %s", MetaEntryPath, flpPath)
	}
	return info, nil
}

func parseFilesTSV(tsv string) []ManifestEntry {
	var out []ManifestEntry
	for _, line := range strings.Split(tsv, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 8 {
			continue
		}
		mode, _ := strconv.ParseInt(cols[2], 8, 64)
		uid, _ := strconv.Atoi(cols[3])
		gid, _ := strconv.Atoi(cols[4])
		size, _ := strconv.ParseInt(cols[5], 10, 64)
		sha := cols[6]
		if sha == "-" {
			sha = ""
		}
		lnk := cols[7]
		if lnk == "-" {
			lnk = ""
		}
		out = append(out, ManifestEntry{
			Path:       cols[0],
			Type:       cols[1],
			Mode:       mode,
			UID:        uid,
			GID:        gid,
			Size:       size,
			SHA256:     sha,
			LinkTarget: lnk,
		})
	}
	return out
}
