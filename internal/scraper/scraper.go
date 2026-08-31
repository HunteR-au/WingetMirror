// Package scraper mirrors packages from the winget-pkgs manifest repository:
// it copies the YAML manifests for selected packages/versions into the local
// data directory and downloads every referenced installer payload, verifying
// each against the SHA256 declared in its manifest.
package scraper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"wingetmirror/internal/manifest"
)

type Options struct {
	DataDir            string
	Source             Source
	Packages           []string
	All                bool
	VersionsPerPackage int // latest N versions; <= 0 means all
	Concurrency        int
	SkipInstallers     bool
	// RefreshManifests re-fetches manifests from the source even when the
	// version is already mirrored locally. Without it, already-mirrored
	// versions are served from disk and only missing installer payloads are
	// fetched — the cheap path for continual re-runs.
	RefreshManifests bool
	// IgnoreLedger re-downloads payloads that the ledger records as
	// previously downloaded-and-pruned.
	IgnoreLedger bool
	// MaxRunBytes is a hard cap on payload bytes kept on disk in this run
	// (<= 0 = unlimited). Payloads that do not fit are deferred, not failed:
	// a later run (typically after -prune-payloads) picks them up.
	MaxRunBytes int64
	// Blacklist blocks packages by identifier, publisher, pattern or Unicode
	// script. Nil means no blocking.
	Blacklist *Blacklist
	// Retries is the number of extra attempts per download for transient
	// failures (unexpected EOF, connection resets, HTTP 5xx/429).
	Retries    int
	HTTPClient *http.Client
}

// Stats accumulates results across the run.
type Stats struct {
	mu                sync.Mutex
	Packages          int
	Versions          int // versions fetched from the source this run
	VersionsCached    int // versions already mirrored locally
	Installers          int
	InstallersSkipped   int // payloads already present locally
	InstallersPruned    int // payloads absent but recorded in the ledger
	InstallersDeferred  int // payloads skipped because of the download budget
	PackagesBlacklisted int
	BytesDownloaded     int64
	Errors              []string

	events *eventLog
	ledger *Ledger
	budget *budget
}

func (s *Stats) addError(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print("ERROR: " + msg)
	s.mu.Lock()
	s.Errors = append(s.Errors, msg)
	s.mu.Unlock()
	s.events.log(map[string]any{"event": "error", "message": msg})
}

// Run mirrors the requested packages. Individual failures are collected in
// Stats.Errors; only setup problems return an error.
func Run(ctx context.Context, opts Options) (*Stats, error) {
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	if opts.Concurrency < 1 {
		opts.Concurrency = 1
	}

	pkgs := opts.Packages
	if opts.All {
		log.Printf("enumerating all packages from %s ...", opts.Source.Description())
		all, err := opts.Source.AllPackageIDs()
		if err != nil {
			return nil, err
		}
		log.Printf("found %d packages", len(all))
		pkgs = all
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no packages requested")
	}

	ledger, err := LoadLedger(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("load ledger: %w", err)
	}
	defer ledger.Close()
	if n := ledger.Count(); n > 0 && !opts.IgnoreLedger {
		log.Printf("ledger: %d previously pruned payload(s) will not be re-downloaded (%s)", n, LedgerPath(opts.DataDir))
	}

	stats := &Stats{
		events: openEventLog(opts.DataDir),
		ledger: ledger,
		budget: newBudget(opts.MaxRunBytes),
	}
	defer stats.events.close()
	stats.events.log(map[string]any{
		"event":              "run_start",
		"source":             opts.Source.Description(),
		"packages_requested": len(pkgs),
		"max_run_bytes":      opts.MaxRunBytes,
	})
	defer func() {
		stats.BytesDownloaded = stats.budget.Used()
		stats.events.log(map[string]any{
			"event":               "run_end",
			"packages":            stats.Packages,
			"versions_fetched":    stats.Versions,
			"versions_cached":     stats.VersionsCached,
			"installers":          stats.Installers,
			"installers_cached":   stats.InstallersSkipped,
			"installers_pruned":   stats.InstallersPruned,
			"installers_deferred": stats.InstallersDeferred,
			"blacklisted":         stats.PackagesBlacklisted,
			"bytes_downloaded":    stats.BytesDownloaded,
			"errors":              len(stats.Errors),
		})
	}()

	// Identifier-only blacklist rules apply before any network traffic.
	if opts.Blacklist.RuleCount() > 0 {
		kept := pkgs[:0]
		for _, p := range pkgs {
			if reason, blocked := opts.Blacklist.BlockReasonID(p); blocked {
				recordBlacklisted(stats, p, reason)
			} else {
				kept = append(kept, p)
			}
		}
		pkgs = kept
	}

	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pkgID := range jobs {
				if ctx.Err() != nil {
					return
				}
				processPackage(ctx, &opts, stats, pkgID)
			}
		}()
	}
feed:
	for _, p := range pkgs {
		select {
		case jobs <- p:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	return stats, ctx.Err()
}

func processPackage(ctx context.Context, opts *Options, stats *Stats, pkgID string) {
	versions, err := opts.Source.Versions(pkgID)
	if err != nil {
		stats.addError("%s: %v", pkgID, err)
		return
	}
	if len(versions) == 0 {
		stats.addError("%s: no versions found", pkgID)
		return
	}
	sort.Slice(versions, func(i, j int) bool {
		return manifest.CompareVersions(versions[i], versions[j]) > 0
	})

	want := opts.VersionsPerPackage
	collected := 0
	for _, ver := range versions {
		if ctx.Err() != nil {
			return
		}

		// Already mirrored? Serve from disk: no source fetch, but still make
		// sure every installer payload is present (this also resumes runs
		// that previously failed mid-download).
		if !opts.RefreshManifests {
			if mv := loadCachedVersion(opts.DataDir, pkgID, ver); mv != nil {
				if reason, blocked := opts.Blacklist.BlockReason(mv); blocked {
					recordBlacklisted(stats, pkgID, reason)
					return
				}
				stats.mu.Lock()
				stats.VersionsCached++
				stats.mu.Unlock()
				if !opts.SkipInstallers {
					downloadInstallers(ctx, opts, stats, mv)
				}
				collected++
				if want > 0 && collected >= want {
					break
				}
				continue
			}
		}

		files, err := opts.Source.Files(pkgID, ver)
		if err != nil {
			stats.addError("%s %s: %v", pkgID, ver, err)
			continue
		}
		if len(files) == 0 {
			// Not a version directory (e.g. a sub-package like
			// Microsoft.VisualStudio.2022 under Microsoft.VisualStudio).
			continue
		}
		mv, err := manifest.ParseFiles(files)
		if err != nil {
			stats.addError("%s %s: %v", pkgID, ver, err)
			continue
		}
		if !strings.EqualFold(mv.PackageIdentifier, pkgID) {
			continue // yaml belongs to a differently-named package
		}
		if reason, blocked := opts.Blacklist.BlockReason(mv); blocked {
			recordBlacklisted(stats, pkgID, reason)
			return
		}

		destDir := filepath.Join(opts.DataDir, "manifests",
			sanitizeName(mv.PackageIdentifier), sanitizeName(ver))
		if err := writeManifests(destDir, files); err != nil {
			stats.addError("%s %s: write manifests: %v", pkgID, ver, err)
			continue
		}
		log.Printf("[%s %s] mirrored %d manifest file(s)", pkgID, ver, len(files))
		stats.mu.Lock()
		stats.Versions++
		stats.mu.Unlock()
		stats.events.log(map[string]any{
			"event": "manifests_mirrored", "package": mv.PackageIdentifier,
			"version": mv.PackageVersion, "files": len(files),
		})

		if !opts.SkipInstallers {
			downloadInstallers(ctx, opts, stats, mv)
		}
		collected++
		if want > 0 && collected >= want {
			break
		}
	}
	if collected == 0 {
		stats.addError("%s: no usable manifests found in %d version dir(s)", pkgID, len(versions))
		return
	}
	stats.mu.Lock()
	stats.Packages++
	stats.mu.Unlock()
}

// loadCachedVersion parses an already-mirrored version from the data
// directory. Returns nil (triggering a fresh source fetch) if the version is
// absent, unreadable or malformed.
func loadCachedVersion(dataDir, pkgID, ver string) *manifest.Version {
	dir := filepath.Join(dataDir, "manifests", sanitizeName(pkgID), sanitizeName(ver))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	files := map[string][]byte{}
	for _, e := range entries {
		lower := strings.ToLower(e.Name())
		if e.IsDir() || (!strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil
		}
		files[e.Name()] = data
	}
	if len(files) == 0 {
		return nil
	}
	mv, err := manifest.ParseFiles(files)
	if err != nil || !strings.EqualFold(mv.PackageIdentifier, pkgID) {
		return nil
	}
	return mv
}

func writeManifests(destDir string, files map[string][]byte) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(destDir, sanitizeName(name)), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func downloadInstallers(ctx context.Context, opts *Options, stats *Stats, mv *manifest.Version) {
	for _, inst := range mv.Installers {
		if ctx.Err() != nil {
			return
		}
		instURL, _ := inst["InstallerUrl"].(string)
		sha, _ := inst["InstallerSha256"].(string)
		if instURL == "" {
			stats.addError("%s %s: installer without InstallerUrl", mv.PackageIdentifier, mv.PackageVersion)
			continue
		}
		if !hexRe.MatchString(sha) {
			stats.addError("%s %s: installer %s has no valid InstallerSha256", mv.PackageIdentifier, mv.PackageVersion, instURL)
			continue
		}
		sha = strings.ToLower(sha)
		destDir := filepath.Join(opts.DataDir, "installers", sha)
		if hasPayload(destDir) {
			stats.mu.Lock()
			stats.InstallersSkipped++
			stats.mu.Unlock()
			continue
		}
		// Absent on disk but recorded as downloaded-and-pruned: the payload
		// already made it to the offline side, don't fetch it again.
		if !opts.IgnoreLedger && stats.ledger.Has(sha) {
			stats.mu.Lock()
			stats.InstallersPruned++
			stats.mu.Unlock()
			continue
		}
		// Budget already spent? Defer without even opening a connection.
		if !stats.budget.fits(1) {
			deferForBudget(stats, mv, instURL)
			continue
		}
		fn, size, err := downloadOne(ctx, opts.HTTPClient, instURL, sha, destDir, stats.budget, opts.Retries)
		if errors.Is(err, ErrBudgetExceeded) {
			deferForBudget(stats, mv, instURL)
			continue
		}
		if err != nil {
			hint := ""
			var se *httpStatusError
			if errors.As(err, &se) && se.Code == http.StatusNotFound {
				hint = " (vendor removed the file upstream? common for older versions in winget-pkgs)"
			}
			stats.addError("%s %s: download %s: %v%s", mv.PackageIdentifier, mv.PackageVersion, instURL, err, hint)
			continue
		}
		log.Printf("[%s %s] downloaded %s (%s)", mv.PackageIdentifier, mv.PackageVersion, fn, fmtSize(size))
		stats.mu.Lock()
		stats.Installers++
		stats.mu.Unlock()
		stats.events.log(map[string]any{
			"event": "installer_downloaded", "package": mv.PackageIdentifier,
			"version": mv.PackageVersion, "sha256": sha, "file": fn,
			"size": size, "url": instURL,
		})
	}
}

func recordBlacklisted(stats *Stats, pkgID, reason string) {
	log.Printf("[%s] blacklisted: %s", pkgID, reason)
	stats.mu.Lock()
	stats.PackagesBlacklisted++
	stats.mu.Unlock()
	stats.events.log(map[string]any{"event": "blacklisted", "package": pkgID, "reason": reason})
}

func deferForBudget(stats *Stats, mv *manifest.Version, instURL string) {
	log.Printf("[%s %s] deferred (download budget reached): %s", mv.PackageIdentifier, mv.PackageVersion, instURL)
	stats.mu.Lock()
	stats.InstallersDeferred++
	stats.mu.Unlock()
}

func hasPayload(destDir string) bool {
	entries, err := os.ReadDir(destDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			return true
		}
	}
	return false
}

// downloadOne fetches url into destDir, retrying transient failures
// (truncated bodies / unexpected EOF, connection resets, HTTP 5xx/429) with
// exponential backoff. Permanent failures — 404s from vendors that removed
// the file, hash mismatches, budget exhaustion — fail immediately.
func downloadOne(ctx context.Context, client *http.Client, rawURL, wantSha, destDir string, b *budget, retries int) (string, int64, error) {
	for attempt := 0; ; attempt++ {
		fn, size, err := downloadAttempt(ctx, client, rawURL, wantSha, destDir, b)
		if err == nil || attempt >= retries || !retryable(err) {
			return fn, size, err
		}
		log.Printf("transient download error (%v), retry %d/%d: %s", err, attempt+1, retries, rawURL)
		if werr := backoff(ctx, attempt); werr != nil {
			return "", 0, werr
		}
	}
}

// downloadAttempt performs a single fetch of url into destDir, verifying its
// SHA256 matches wantSha, and returns the stored filename and size. Bytes are
// reserved against the budget as they stream; if the file is discarded for
// any reason its reservation is released, so the budget always reflects bytes
// actually kept on disk.
func downloadAttempt(ctx context.Context, client *http.Client, rawURL, wantSha, destDir string, b *budget) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, err
	}
	// Some vendors gate downloads on a recognizable user agent; mimic winget.
	req.Header.Set("User-Agent", "winget-cli WindowsPackageManager/1.7 (WingetMirror)")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, &httpStatusError{Code: resp.StatusCode, Status: resp.Status}
	}
	// Known size that cannot fit: defer before reading the body.
	if resp.ContentLength > 0 && !b.fits(resp.ContentLength) {
		return "", 0, ErrBudgetExceeded
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(destDir, ".download-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()

	bw := &budgetWriter{b: b}
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			os.Remove(tmpName)
			b.release(bw.n)
		}
	}()

	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h, bw), resp.Body)
	if err != nil {
		return "", 0, err // includes ErrBudgetExceeded from mid-stream cap
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != wantSha {
		return "", 0, &permanentError{fmt.Errorf("sha256 mismatch: manifest %s, downloaded %s", wantSha, got)}
	}

	fn := payloadFilename(resp, wantSha)
	final := filepath.Join(destDir, fn)
	os.Remove(final) // replace any partial/old file
	if err := os.Rename(tmpName, final); err != nil {
		return "", 0, err
	}
	committed = true
	return fn, size, nil
}

// payloadFilename picks a filename for the stored installer: the
// Content-Disposition name, else the final (post-redirect) URL path
// basename, else the hash itself.
func payloadFilename(resp *http.Response, sha string) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := sanitizeName(params["filename"]); fn != "" && fn != "_" {
				return fn
			}
		}
	}
	base := path.Base(resp.Request.URL.Path)
	if fn := sanitizeName(base); fn != "" && fn != "_" && fn != "." {
		return fn
	}
	return sha + ".bin"
}

var invalidNameChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

// sanitizeName makes s safe as a single Windows path component.
func sanitizeName(s string) string {
	s = invalidNameChars.ReplaceAllString(s, "_")
	s = strings.Trim(s, " .")
	if len(s) > 150 {
		s = s[:150]
	}
	if s == "" {
		return "_"
	}
	return s
}

// FormatSize renders a byte count human-readably (binary units).
func FormatSize(n int64) string { return fmtSize(n) }

func fmtSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
