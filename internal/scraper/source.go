package scraper

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// DefaultRepoZipURL is the zipball of the entire microsoft/winget-pkgs
// manifest repository — the community repo backing Microsoft's official
// "winget" source.
const DefaultRepoZipURL = "https://github.com/microsoft/winget-pkgs/archive/refs/heads/master.zip"

// Source provides winget-pkgs manifest content, either remotely via the
// GitHub API or from a local clone/zipball.
type Source interface {
	// Versions lists the version directory names available for a package.
	Versions(pkgID string) ([]string, error)
	// Files returns the manifest YAML files (name -> content) of one version.
	Files(pkgID, version string) (map[string][]byte, error)
	// AllPackageIDs enumerates every package identifier in the repository.
	AllPackageIDs() ([]string, error)
	Description() string
}

// packageRelPath maps a PackageIdentifier to its winget-pkgs directory, e.g.
// Microsoft.PowerToys -> manifests/m/Microsoft/PowerToys.
func packageRelPath(pkgID string) string {
	segs := strings.Split(pkgID, ".")
	parts := append([]string{"manifests", strings.ToLower(pkgID[:1])}, segs...)
	return path.Join(parts...)
}

// --- GitHub API source -----------------------------------------------------

// GitHubSource reads manifests straight from the microsoft/winget-pkgs repo
// via the GitHub contents API. Good for small package lists; unauthenticated
// requests are rate-limited to 60/hour, so pass a token for bigger runs or
// use a local repo copy instead.
type GitHubSource struct {
	Client *http.Client
	Token  string
	Ref    string // git ref, default "master"
}

type ghEntry struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	DownloadURL string `json:"download_url"`
}

func (g *GitHubSource) Description() string {
	return "GitHub API (microsoft/winget-pkgs@" + g.ref() + ")"
}

func (g *GitHubSource) ref() string {
	if g.Ref == "" {
		return "master"
	}
	return g.Ref
}

func (g *GitHubSource) listDir(relPath string) ([]ghEntry, error) {
	u := "https://api.github.com/repos/microsoft/winget-pkgs/contents/" + relPath + "?ref=" + g.ref()
	resp, err := getWithRetry(context.Background(), g.Client, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "WingetMirror-scraper")
		if g.Token != "" {
			req.Header.Set("Authorization", "Bearer "+g.Token)
		}
		return req, nil
	}, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("not found in winget-pkgs: %s (package identifiers are case-sensitive here)", relPath)
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub API rate limit hit (%s); pass -github-token or use -repo/-fetch-repo", resp.Status)
	default:
		return nil, fmt.Errorf("GitHub API %s: %s", relPath, resp.Status)
	}
	var entries []ghEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("GitHub API %s: %w", relPath, err)
	}
	return entries, nil
}

func (g *GitHubSource) Versions(pkgID string) ([]string, error) {
	entries, err := g.listDir(packageRelPath(pkgID))
	if err != nil {
		return nil, err
	}
	var versions []string
	for _, e := range entries {
		if e.Type == "dir" {
			versions = append(versions, e.Name)
		}
	}
	return versions, nil
}

func (g *GitHubSource) Files(pkgID, version string) (map[string][]byte, error) {
	entries, err := g.listDir(packageRelPath(pkgID) + "/" + version)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		lower := strings.ToLower(e.Name)
		if e.Type != "file" || (!strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml")) {
			continue
		}
		data, err := g.fetchRaw(e.DownloadURL)
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", e.Name, err)
		}
		files[e.Name] = data
	}
	return files, nil
}

func (g *GitHubSource) fetchRaw(u string) ([]byte, error) {
	// No Authorization header here: download_url points at a raw-content
	// host, not the API.
	resp, err := getWithRetry(context.Background(), g.Client, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "WingetMirror-scraper")
		return req, nil
	}, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Code: resp.StatusCode, Status: resp.Status}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (g *GitHubSource) AllPackageIDs() ([]string, error) {
	return nil, errors.New("enumerating every package requires a local repository copy: use -repo or -fetch-repo")
}

// --- Local filesystem / zip source ------------------------------------------

// FSSource reads manifests from a local copy of winget-pkgs: a git clone, an
// extracted zipball, or a .zip file directly.
type FSSource struct {
	fsys fs.FS
	desc string
}

// NewLocalSource opens dirOrZip (a directory or a .zip) and locates the
// manifests/ tree inside it. The returned closer is non-nil for zip files.
func NewLocalSource(dirOrZip string) (*FSSource, io.Closer, error) {
	info, err := os.Stat(dirOrZip)
	if err != nil {
		return nil, nil, err
	}
	var fsys fs.FS
	var closer io.Closer
	if info.IsDir() {
		fsys = os.DirFS(dirOrZip)
	} else {
		zr, err := zip.OpenReader(dirOrZip)
		if err != nil {
			return nil, nil, fmt.Errorf("open %s: %w", dirOrZip, err)
		}
		fsys = zr
		closer = zr
	}
	rooted, err := rootAtManifests(fsys)
	if err != nil {
		if closer != nil {
			closer.Close()
		}
		return nil, nil, fmt.Errorf("%s: %w", dirOrZip, err)
	}
	return &FSSource{fsys: rooted, desc: "local copy (" + dirOrZip + ")"}, closer, nil
}

// rootAtManifests returns fsys re-rooted so that "manifests" is a top-level
// directory, tolerating the winget-pkgs-master/ wrapper dir in zipballs.
func rootAtManifests(fsys fs.FS) (fs.FS, error) {
	if st, err := fs.Stat(fsys, "manifests"); err == nil && st.IsDir() {
		return fsys, nil
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if st, err := fs.Stat(fsys, path.Join(e.Name(), "manifests")); err == nil && st.IsDir() {
			return fs.Sub(fsys, e.Name())
		}
	}
	return nil, errors.New("no manifests/ directory found (expected a winget-pkgs clone or zipball)")
}

func (s *FSSource) Description() string { return s.desc }

func (s *FSSource) Versions(pkgID string) ([]string, error) {
	entries, err := fs.ReadDir(s.fsys, packageRelPath(pkgID))
	if err != nil {
		return nil, fmt.Errorf("not found in local winget-pkgs copy: %s (identifiers are case-sensitive)", pkgID)
	}
	var versions []string
	for _, e := range entries {
		if e.IsDir() {
			versions = append(versions, e.Name())
		}
	}
	return versions, nil
}

func (s *FSSource) Files(pkgID, version string) (map[string][]byte, error) {
	dir := packageRelPath(pkgID) + "/" + version
	entries, err := fs.ReadDir(s.fsys, dir)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		lower := strings.ToLower(e.Name())
		if e.IsDir() || (!strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml")) {
			continue
		}
		data, err := fs.ReadFile(s.fsys, dir+"/"+e.Name())
		if err != nil {
			return nil, err
		}
		files[e.Name()] = data
	}
	return files, nil
}

func (s *FSSource) AllPackageIDs() ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	err := fs.WalkDir(s.fsys, "manifests", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		lower := strings.ToLower(p)
		if d.IsDir() || (!strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml")) {
			return nil
		}
		// p = manifests/<letter>/<seg...>/<version>/<file>.yaml
		pkgDir := path.Dir(path.Dir(p))
		segs := strings.Split(pkgDir, "/")
		if len(segs) < 3 {
			return nil
		}
		id := strings.Join(segs[2:], ".")
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// FetchRepoZip downloads the winget-pkgs zipball to destPath unless it
// already exists, retrying once on a transient failure. This is several
// hundred megabytes. Returns the number of bytes newly downloaded (0 when the
// zip was already present) so callers can charge it against a run's download
// budget.
func FetchRepoZip(client *http.Client, destPath string) (int64, error) {
	n, err := fetchRepoZipAttempt(client, destPath)
	if err != nil && retryable(err) {
		log.Printf("retrying winget-pkgs zipball download after transient error: %v", err)
		if berr := backoff(context.Background(), 0); berr != nil {
			return 0, berr
		}
		return fetchRepoZipAttempt(client, destPath)
	}
	return n, err
}

func fetchRepoZipAttempt(client *http.Client, destPath string) (int64, error) {
	if st, err := os.Stat(destPath); err == nil && st.Size() > 0 {
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodGet, DefaultRepoZipURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "WingetMirror-scraper")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, &httpStatusError{Code: resp.StatusCode, Status: resp.Status}
	}
	tmp := destPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return 0, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return n, os.Rename(tmp, destPath)
}
