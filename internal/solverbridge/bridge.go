package solverbridge

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/flmpst/fmpm/internal/config"
	"github.com/flmpst/fmpm/internal/db"
	"github.com/flmpst/fmpm/internal/flp"
	"github.com/flmpst/libsolver/v2"
)

type RemoteRecord struct {
	Repo     string
	Name     string
	Arch     string
	Version  string
	Release  int
	SHA256   string
	Filename string
	Priority int
	Meta     flp.Meta
}

type Bridge struct {
	Cfg *config.Config
	DB  *db.DB
}

func New(cfg *config.Config, database *db.DB) *Bridge {
	return &Bridge{Cfg: cfg, DB: database}
}

func (b *Bridge) loadState() ([]libsolver.Package, []libsolver.Package, map[string]RemoteRecord, error) {
	installed, err := b.DB.ListPackages()
	if err != nil {
		return nil, nil, nil, err
	}

	repoPrio := make(map[string]int)
	if repos, err := b.Cfg.LoadRepos(); err == nil {
		for _, rc := range repos {
			repoPrio[rc.Name] = rc.Priority
		}
	}

	var localPkgs []libsolver.Package
	for _, p := range installed {
		var meta flp.Meta
		_ = json.Unmarshal([]byte(p.MetaJSON), &meta)
		sp := metaToSolverPkg(meta, p.Repository, repoPrio[p.Repository])
		sp.Name = p.Name
		sp.Architecture = p.Arch
		sp.Version = p.Version
		sp.Essential = p.Essential
		sp.Protected = p.Protected
		sp.Pinned = p.Pinned
		sp.MultiArch = p.MultiArch
		sp.Impact = p.Impact
		localPkgs = append(localPkgs, sp)
	}

	rows, err := b.DB.Conn().Query(`
		SELECT rp.repo, rp.name, rp.arch, rp.version, rp.release, rp.sha256, rp.filename, rp.meta_json,
		       COALESCE(r.priority, 50)
		FROM repo_packages rp
		LEFT JOIN repositories r ON r.name = rp.repo
	`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()

	var remotePkgs []libsolver.Package
	remoteIndex := make(map[string]RemoteRecord)
	for rows.Next() {
		var rec RemoteRecord
		var metaJSON string
		if err := rows.Scan(&rec.Repo, &rec.Name, &rec.Arch, &rec.Version, &rec.Release,
			&rec.SHA256, &rec.Filename, &metaJSON, &rec.Priority); err != nil {
			return nil, nil, nil, err
		}
		_ = json.Unmarshal([]byte(metaJSON), &rec.Meta)
		if p, ok := repoPrio[rec.Repo]; ok && p > 0 {
			rec.Priority = p
		}
		sp := metaToSolverPkg(rec.Meta, rec.Repo, rec.Priority)
		sp.Name = rec.Name
		sp.Architecture = rec.Arch
		sp.Version = rec.Version
		remotePkgs = append(remotePkgs, sp)

		key := fmt.Sprintf("%s@%s:%s#%s", rec.Name, rec.Arch, rec.Version, rec.Repo)
		if prev, exists := remoteIndex[key]; !exists || rec.Release > prev.Release {
			remoteIndex[key] = rec
		}
		// Also index without repo suffix for fallback lookup
		plainKey := fmt.Sprintf("%s@%s:%s", rec.Name, rec.Arch, rec.Version)
		if prev, exists := remoteIndex[plainKey]; !exists || rec.Priority > prev.Priority || (rec.Priority == prev.Priority && rec.Release > prev.Release) {
			remoteIndex[plainKey] = rec
		}
	}
	return localPkgs, remotePkgs, remoteIndex, rows.Err()
}

func (b *Bridge) Resolve(targets []libsolver.Target, allowRemove, allowVendorChange bool) (libsolver.OutputData, map[string]RemoteRecord, error) {
	localPkgs, remotePkgs, remoteIndex, err := b.loadState()
	if err != nil {
		return libsolver.OutputData{}, nil, err
	}

	// Auto-upgrade semantics (Issue #20): if user runs `install <pkg>` on an already-installed pkg
	// that has a strictly newer remote version, promote action to UPGRADE.
	localByName := make(map[string]libsolver.Package)
	for _, lp := range localPkgs {
		localByName[lp.Name] = lp
		localByName[lp.Name+":"+lp.Architecture] = lp
	}
	normTargets := make([]libsolver.Target, 0, len(targets))
	for _, t := range targets {
		if t.Action == libsolver.ActionInstall {
			if lp, ok := localByName[t.Name]; ok {
				hasNewer := false
				for _, rp := range remotePkgs {
					if rp.Name == lp.Name && rp.Architecture == lp.Architecture && libsolver.CompareEVR(rp.Version, lp.Version) > 0 {
						hasNewer = true
						break
					}
				}
				if hasNewer {
					t.Action = libsolver.ActionUpgrade
				}
			}
		}
		normTargets = append(normTargets, t)
	}

	out := libsolver.Resolve(libsolver.InputData{
		Request: libsolver.Request{
			Targets:           normTargets,
			AllowRemove:       allowRemove,
			AllowVendorChange: allowVendorChange,
		},
		LocalDB:    localPkgs,
		RemoteRepo: remotePkgs,
	})
	return out, remoteIndex, nil
}

// ResolveUpgradeAll builds upgrade targets for all installed packages that have a newer remote candidate.
func (b *Bridge) ResolveUpgradeAll(onlyNames []string, allowRemove, allowVendorChange bool) (libsolver.OutputData, map[string]RemoteRecord, error) {
	localPkgs, remotePkgs, remoteIndex, err := b.loadState()
	if err != nil {
		return libsolver.OutputData{}, nil, err
	}
	filter := make(map[string]bool)
	for _, n := range onlyNames {
		filter[n] = true
	}

	var targets []libsolver.Target
	for _, lp := range localPkgs {
		if lp.Pinned {
			continue
		}
		if len(filter) > 0 && !filter[lp.Name] && !filter[lp.Name+":"+lp.Architecture] {
			continue
		}
		hasNewer := false
		for _, rp := range remotePkgs {
			if rp.Name == lp.Name && rp.Architecture == lp.Architecture && libsolver.CompareEVR(rp.Version, lp.Version) > 0 {
				hasNewer = true
				break
			}
		}
		if hasNewer {
			targets = append(targets, libsolver.Target{
				Name:   lp.Name + ":" + lp.Architecture,
				Action: libsolver.ActionUpgrade,
			})
		}
	}
	if len(targets) == 0 {
		return libsolver.OutputData{Status: "SUCCESS", MaxImpact: libsolver.ImpactNone}, remoteIndex, nil
	}

	out := libsolver.Resolve(libsolver.InputData{
		Request: libsolver.Request{
			Targets:           targets,
			AllowRemove:       allowRemove,
			AllowVendorChange: allowVendorChange,
		},
		LocalDB:    localPkgs,
		RemoteRepo: remotePkgs,
	})
	return out, remoteIndex, nil
}

// FindOrphans returns installed dependency-reason packages not required by any other installed package.
func (b *Bridge) FindOrphans() ([]db.InstalledPackage, error) {
	installed, err := b.DB.ListPackages()
	if err != nil {
		return nil, err
	}
	referenced := make(map[string]bool)
	for _, p := range installed {
		var meta flp.Meta
		_ = json.Unmarshal([]byte(p.MetaJSON), &meta)
		for _, rawDep := range meta.Depends {
			for _, alt := range strings.Split(rawDep, "|") {
				depName, _ := splitDepConstraint(strings.TrimSpace(alt))
				if depName != "" {
					referenced[depName] = true
				}
			}
		}
	}

	var orphans []db.InstalledPackage
	for _, p := range installed {
		if p.InstallReason != db.ReasonDependency || p.Essential || p.Protected || p.Pinned {
			continue
		}
		needed := referenced[p.Name]
		if !needed {
			var meta flp.Meta
			_ = json.Unmarshal([]byte(p.MetaJSON), &meta)
			for _, prov := range meta.Provides {
				pName, _ := splitProvide(prov)
				if referenced[pName] {
					needed = true
					break
				}
			}
		}
		if !needed {
			orphans = append(orphans, p)
		}
	}
	return orphans, nil
}

func metaToSolverPkg(m flp.Meta, repoName string, prio int) libsolver.Package {
	sp := libsolver.Package{
		Name:         m.Name,
		Version:      m.Version,
		Architecture: m.Arch,
		Essential:    m.Essential,
		MultiArch:    m.MultiArch,
		Impact:       m.Impact,
		Repository:   repoName,
		RepoPriority: prio,
	}
	for _, rawDep := range m.Depends {
		rawDep = strings.TrimSpace(rawDep)
		if rawDep == "" {
			continue
		}
		var group libsolver.DependencyGroup
		for _, alt := range strings.Split(rawDep, "|") {
			name, constraint := splitDepConstraint(strings.TrimSpace(alt))
			if name != "" {
				group.Alternatives = append(group.Alternatives, libsolver.Dependency{
					Name:       name,
					Constraint: constraint,
				})
				// Allow unversioned SONAME provides (e.g. "libc.so.6(x86_64)") to satisfy
				// ELF symbol-versioned deps (e.g. "libc.so.6(GLIBC_2.38)(x86_64)") emitted
				// by pkgbuilder when local DB packages do not record DT_VERDEF versions.
				if base := stripELFSymVer(name); base != "" && base != name {
					group.Alternatives = append(group.Alternatives, libsolver.Dependency{
						Name:       base,
						Constraint: constraint,
					})
				}
			}
		}
		if len(group.Alternatives) > 0 {
			sp.Dependencies = append(sp.Dependencies, group)
		}
	}
	if len(m.Provides) > 0 {
		sp.Provides = make(map[string][]string)
		for _, rawProv := range m.Provides {
			name, ver := splitProvide(rawProv)
			if name != "" {
				sp.Provides[name] = append(sp.Provides[name], ver)
			}
		}
	}
	if len(m.Conflicts) > 0 {
		sp.Conflicts = make(map[string]string)
		for _, rawConf := range m.Conflicts {
			name, constraint := splitDepConstraint(strings.TrimSpace(rawConf))
			if name != "" {
				sp.Conflicts[name] = constraint
			}
		}
	}
	if len(m.Replaces) > 0 {
		sp.Replaces = make(map[string]string)
		for _, rawRep := range m.Replaces {
			name, constraint := splitDepConstraint(strings.TrimSpace(rawRep))
			if name != "" {
				sp.Replaces[name] = constraint
			}
		}
	}
	return sp
}

func splitDepConstraint(s string) (name, constraint string) {
	for _, op := range []string{">=", "<=", "!=", "=", ">", "<"} {
		if idx := strings.Index(s, op); idx > 0 {
			return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx:])
		}
	}
	return strings.TrimSpace(s), ""
}

func splitProvide(s string) (name, ver string) {
	if idx := strings.IndexByte(s, '='); idx > 0 {
		return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+1:])
	}
	return strings.TrimSpace(s), ""
}

// stripELFSymVer converts "<soname>(<symver>)(<arch>)" (e.g. "libc.so.6(GLIBC_2.38)(x86_64)")
// to "<soname>(<arch>)" (e.g. "libc.so.6(x86_64)"). Returns "" if s does not match.
func stripELFSymVer(s string) string {
	firstOpen := strings.IndexByte(s, '(')
	if firstOpen <= 0 {
		return ""
	}
	firstClose := strings.IndexByte(s[firstOpen+1:], ')')
	if firstClose < 0 {
		return ""
	}
	firstClose += firstOpen + 1
	rest := s[firstClose+1:]
	if len(rest) >= 3 && rest[0] == '(' && rest[len(rest)-1] == ')' && !strings.ContainsRune(rest[1:len(rest)-1], '(') {
		return s[:firstOpen] + rest
	}
	return ""
}
