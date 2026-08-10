// Package repo loads the on-disk mirror data directory into memory.
//
// Data layout:
//
//	<data>/manifests/<PackageIdentifier>/<version>/*.yaml   winget YAML manifests
//	<data>/installers/<sha256>/<filename>                   installer payloads
package repo

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"wingetmirror/internal/manifest"
)

// VersionEntry is one loaded package version.
type VersionEntry struct {
	Dir      string // directory the manifests were loaded from
	Manifest *manifest.Version
}

// Package groups all loaded versions of one package, newest first.
type Package struct {
	ID       string
	Versions []*VersionEntry
}

// Latest returns the newest version's manifest.
func (p *Package) Latest() *manifest.Version {
	return p.Versions[0].Manifest
}

// Repo is an immutable snapshot of the data directory.
type Repo struct {
	DataDir        string
	Packages       []*Package        // sorted by ID
	InstallerFiles map[string]string // lowercase sha256 -> stored filename

	byID map[string]*Package // lowercase ID -> package
}

// Load reads every manifest and indexes every stored installer under dataDir.
// Individual malformed manifests are logged and skipped rather than failing
// the whole load.
func Load(dataDir string) (*Repo, error) {
	r := &Repo{
		DataDir:        dataDir,
		InstallerFiles: map[string]string{},
		byID:           map[string]*Package{},
	}

	manifestsRoot := filepath.Join(dataDir, "manifests")
	pkgDirs, err := os.ReadDir(manifestsRoot)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", manifestsRoot, err)
	}

	for _, pkgDir := range pkgDirs {
		if !pkgDir.IsDir() {
			continue
		}
		pkgPath := filepath.Join(manifestsRoot, pkgDir.Name())
		verDirs, err := os.ReadDir(pkgPath)
		if err != nil {
			log.Printf("repo: skipping %s: %v", pkgPath, err)
			continue
		}
		for _, verDir := range verDirs {
			if !verDir.IsDir() {
				continue
			}
			verPath := filepath.Join(pkgPath, verDir.Name())
			mv, err := loadVersionDir(verPath)
			if err != nil {
				log.Printf("repo: skipping %s: %v", verPath, err)
				continue
			}
			key := strings.ToLower(mv.PackageIdentifier)
			pkg := r.byID[key]
			if pkg == nil {
				pkg = &Package{ID: mv.PackageIdentifier}
				r.byID[key] = pkg
				r.Packages = append(r.Packages, pkg)
			}
			pkg.Versions = append(pkg.Versions, &VersionEntry{Dir: verPath, Manifest: mv})
		}
	}

	for _, pkg := range r.Packages {
		sort.Slice(pkg.Versions, func(i, j int) bool {
			return manifest.CompareVersions(
				pkg.Versions[i].Manifest.PackageVersion,
				pkg.Versions[j].Manifest.PackageVersion) > 0
		})
	}
	sort.Slice(r.Packages, func(i, j int) bool { return r.Packages[i].ID < r.Packages[j].ID })

	if err := r.scanInstallers(); err != nil {
		return nil, err
	}
	return r, nil
}

func loadVersionDir(dir string) (*manifest.Version, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		lower := strings.ToLower(e.Name())
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files[e.Name()] = data
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no manifest files")
	}
	return manifest.ParseFiles(files)
}

func (r *Repo) scanInstallers() error {
	root := filepath.Join(r.DataDir, "installers")
	shaDirs, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", root, err)
	}
	for _, shaDir := range shaDirs {
		if !shaDir.IsDir() || len(shaDir.Name()) != 64 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, shaDir.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			r.InstallerFiles[strings.ToLower(shaDir.Name())] = f.Name()
			break
		}
	}
	return nil
}

// Get looks a package up by identifier, case-insensitively.
func (r *Repo) Get(id string) *Package {
	return r.byID[strings.ToLower(id)]
}

// InstallerFile returns the stored filename for a lowercase sha256, if the
// installer payload is mirrored locally.
func (r *Repo) InstallerFile(sha string) (string, bool) {
	fn, ok := r.InstallerFiles[sha]
	return fn, ok
}
