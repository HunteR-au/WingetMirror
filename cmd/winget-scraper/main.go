// winget-scraper mirrors packages from Microsoft's winget-pkgs repository
// (manifests + installer payloads) into a filesystem data directory that
// winget-server can serve to offline clients.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"wingetmirror/internal/repo"
	"wingetmirror/internal/scraper"
)

// printStatus audits the data directory: every version's installers are
// cross-checked against the content-addressed payload store and the pruned
// ledger. Returns the process exit code (1 when payloads are genuinely
// missing — neither on disk nor in the ledger).
func printStatus(dataDir string) int {
	r, err := repo.Load(dataDir)
	if err != nil {
		log.Print(err)
		return 1
	}
	ledger, err := scraper.LoadLedger(dataDir)
	if err != nil {
		log.Print(err)
		return 1
	}
	totalVersions, totalMissing, totalPruned := 0, 0, 0
	for _, pkg := range r.Packages {
		for _, ve := range pkg.Versions {
			totalVersions++
			present, pruned, missing := 0, 0, 0
			for _, inst := range ve.Manifest.Installers {
				sha, _ := inst["InstallerSha256"].(string)
				if sha == "" {
					continue
				}
				sha = strings.ToLower(sha)
				if _, onDisk := r.InstallerFile(sha); onDisk {
					present++
				} else if ledger.Has(sha) {
					pruned++
				} else {
					missing++
				}
			}
			state := "ok"
			switch {
			case missing > 0:
				state = fmt.Sprintf("MISSING %d payload(s)", missing)
			case pruned > 0 && present == 0:
				state = "pruned (in ledger)"
			case pruned > 0:
				state = "partially pruned (in ledger)"
			}
			totalMissing += missing
			totalPruned += pruned
			fmt.Printf("%-50s %-20s %d on disk, %d pruned  %s\n",
				pkg.ID, ve.Manifest.PackageVersion, present, pruned, state)
		}
	}
	fmt.Printf("\n%d package(s), %d version(s); payloads: %d on disk, %d in ledger\n",
		len(r.Packages), totalVersions, len(r.InstallerFiles), ledger.Count())
	if totalMissing > 0 {
		fmt.Printf("%d payload(s) missing (not on disk, not in ledger) — re-run the scraper to fetch them\n", totalMissing)
		return 1
	}
	return 0
}

// prunePayloads records every stored payload in the ledger and then deletes
// it. Each entry is fsynced to the ledger before its payload is removed, so
// a crash can never lose the record of a deleted file.
func prunePayloads(dataDir string) int {
	r, err := repo.Load(dataDir)
	if err != nil {
		log.Print(err)
		return 1
	}
	if len(r.InstallerFiles) == 0 {
		log.Print("no installer payloads on disk — nothing to prune")
		return 0
	}
	// Map payloads back to package/version for a readable ledger.
	type owner struct{ pkg, ver string }
	owners := map[string]owner{}
	for _, pkg := range r.Packages {
		for _, ve := range pkg.Versions {
			for _, inst := range ve.Manifest.Installers {
				if sha, _ := inst["InstallerSha256"].(string); sha != "" {
					owners[strings.ToLower(sha)] = owner{pkg.ID, ve.Manifest.PackageVersion}
				}
			}
		}
	}
	ledger, err := scraper.LoadLedger(dataDir)
	if err != nil {
		log.Print(err)
		return 1
	}
	defer ledger.Close()

	var freed int64
	pruned := 0
	for sha, fn := range r.InstallerFiles {
		dir := filepath.Join(dataDir, "installers", sha)
		var size int64
		if st, err := os.Stat(filepath.Join(dir, fn)); err == nil {
			size = st.Size()
		}
		e := scraper.LedgerEntry{Sha256: sha, File: fn, Size: size}
		if o, ok := owners[sha]; ok {
			e.Package, e.Version = o.pkg, o.ver
		}
		if err := ledger.Add(e); err != nil {
			log.Printf("ledger write failed, NOT deleting %s: %v", dir, err)
			return 1
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("delete %s: %v", dir, err)
			continue
		}
		freed += size
		pruned++
	}
	log.Printf("pruned %d payload(s), freed %.1f GiB; recorded in %s", pruned, float64(freed)/(1<<30), scraper.LedgerPath(dataDir))
	log.Printf("future runs will skip these payloads; pass -ignore-ledger to re-download them")
	return 0
}

func main() {
	log.SetFlags(log.Ltime)

	dataDir := flag.String("data", "data", "mirror data directory (shared with winget-server)")
	packagesArg := flag.String("packages", "", "comma-separated PackageIdentifiers to mirror (e.g. Git.Git,7zip.7zip)")
	packagesFile := flag.String("packages-file", "", "file with one PackageIdentifier per line (# comments allowed)")
	all := flag.Bool("all", false, "mirror EVERY package in winget-pkgs (requires -repo or -fetch-repo; this is terabytes of installers)")
	versions := flag.Int("versions", 1, "latest N versions per package (0 = all versions)")
	concurrency := flag.Int("concurrency", 4, "packages processed in parallel")
	skipInstallers := flag.Bool("skip-installers", false, "mirror manifests only, do not download installer payloads")
	repoPath := flag.String("repo", "", "local winget-pkgs copy: git clone dir, extracted zip dir, or .zip file (instead of the GitHub API)")
	fetchRepo := flag.Bool("fetch-repo", false, "download the winget-pkgs zipball (several hundred MB) into <data>/cache and use it as the source; cached zip is reused until -refresh-repo or -refresh-repo-days expires it")
	refreshRepo := flag.Bool("refresh-repo", false, "with -fetch-repo: delete the cached zipball and download a fresh snapshot of winget-pkgs (picks up packages/versions published since the last fetch)")
	refreshRepoDays := flag.Int("refresh-repo-days", 0, "with -fetch-repo: re-download the zipball when the cached copy is older than this many days (0 = never expires; -refresh-repo overrides)")
	githubToken := flag.String("github-token", os.Getenv("GITHUB_TOKEN"), "GitHub token for API mode (raises the 60/hour unauthenticated rate limit)")
	timeout := flag.Duration("timeout", 30*time.Minute, "per-request timeout for downloads")
	refresh := flag.Bool("refresh", false, "re-fetch manifests from the source even for versions already mirrored (picks up in-place manifest fixes)")
	status := flag.Bool("status", false, "report what is mirrored in the data directory and exit (flags all installers whose payload is missing)")
	prune := flag.Bool("prune-payloads", false, "record every stored installer payload in the ledger, then delete it to free disk space (run AFTER transferring the data directory); future runs will not re-download them")
	ignoreLedger := flag.Bool("ignore-ledger", false, "re-download payloads even if the ledger records them as previously pruned")
	maxDownload := flag.String("max-download", "1TB", "hard cap on bytes downloaded per run (installer payloads + repo zipball); accepts KB/MB/GB/TB (decimal) or KiB/MiB/GiB/TiB (binary); 0 = unlimited")
	blacklistPath := flag.String("blacklist", "", "YAML blocklist config (default: <data>/blacklist.yaml if it exists); see blacklist.example.yaml")
	retries := flag.Int("retries", 2, "extra attempts per download for transient failures (unexpected EOF, connection resets, HTTP 5xx/429); permanent errors like 404 are never retried")
	flag.Parse()

	if *status {
		os.Exit(printStatus(*dataDir))
	}
	if *prune {
		os.Exit(prunePayloads(*dataDir))
	}

	maxBytes, err := scraper.ParseSize(*maxDownload)
	if err != nil {
		log.Fatal(err)
	}

	var blacklist *scraper.Blacklist
	blPath := *blacklistPath
	if blPath == "" {
		if candidate := filepath.Join(*dataDir, "blacklist.yaml"); fileExists(candidate) {
			blPath = candidate
		}
	}
	if blPath != "" {
		blacklist, err = scraper.LoadBlacklist(blPath)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("blacklist: %d rule(s) loaded from %s", blacklist.RuleCount(), blPath)
	}

	client := &http.Client{Timeout: *timeout}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pkgs, err := collectPackages(*packagesArg, *packagesFile)
	if err != nil {
		log.Fatal(err)
	}
	if len(pkgs) == 0 && !*all {
		fmt.Fprintln(os.Stderr, "nothing to do: pass -packages, -packages-file or -all")
		flag.Usage()
		os.Exit(2)
	}

	source, closer, zipBytes, err := buildSource(ctx, client, *repoPath, *fetchRepo, *refreshRepo, *refreshRepoDays, *githubToken, *dataDir)
	if err != nil {
		log.Fatal(err)
	}
	if maxBytes > 0 && zipBytes > 0 {
		maxBytes -= zipBytes
		if maxBytes <= 0 {
			log.Printf("WARNING: the repo zipball consumed the entire -max-download budget; every payload will be deferred to a later run")
			maxBytes = 1
		}
	}
	if closer != nil {
		defer closer.Close()
	}
	log.Printf("manifest source: %s", source.Description())
	if *all {
		log.Printf("WARNING: -all mirrors the entire winget-pkgs catalog; installer payloads run into terabytes. Consider -skip-installers or a package list.")
	}

	stats, err := scraper.Run(ctx, scraper.Options{
		DataDir:            *dataDir,
		Source:             source,
		Packages:           pkgs,
		All:                *all,
		VersionsPerPackage: *versions,
		Concurrency:        *concurrency,
		SkipInstallers:     *skipInstallers,
		RefreshManifests:   *refresh,
		IgnoreLedger:       *ignoreLedger,
		MaxRunBytes:        maxBytes,
		Blacklist:          blacklist,
		Retries:            *retries,
		HTTPClient:         client,
	})
	if err != nil {
		log.Fatal(err)
	}

	log.Printf("done: %d package(s), %d blacklisted; versions: %d fetched, %d already mirrored; installers: %d downloaded (%s), %d cached on disk, %d in ledger (pruned), %d deferred; %d error(s)",
		stats.Packages, stats.PackagesBlacklisted, stats.Versions, stats.VersionsCached, stats.Installers, scraper.FormatSize(stats.BytesDownloaded),
		stats.InstallersSkipped, stats.InstallersPruned, stats.InstallersDeferred, len(stats.Errors))
	if stats.InstallersDeferred > 0 {
		log.Printf("download budget (-max-download %s) reached: %d payload(s) deferred — transfer the data directory, run -prune-payloads to free space, then re-run to fetch them",
			*maxDownload, stats.InstallersDeferred)
	}
	if len(stats.Errors) > 0 {
		log.Printf("errors:")
		for _, e := range stats.Errors {
			log.Printf("  - %s", e)
		}
		os.Exit(1)
	}
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func collectPackages(commaList, file string) ([]string, error) {
	var pkgs []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") || seen[strings.ToLower(p)] {
			return
		}
		seen[strings.ToLower(p)] = true
		pkgs = append(pkgs, p)
	}
	for _, p := range strings.Split(commaList, ",") {
		add(p)
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			add(sc.Text())
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return pkgs, nil
}

func buildSource(ctx context.Context, client *http.Client, repoPath string, fetchRepo, refreshRepo bool, refreshRepoDays int, token, dataDir string) (scraper.Source, interface{ Close() error }, int64, error) {
	var zipBytes int64
	if fetchRepo && repoPath == "" {
		repoPath = filepath.Join(dataDir, "cache", "winget-pkgs-master.zip")
		if refreshRepo {
			if err := os.Remove(repoPath); err == nil {
				log.Printf("removed cached zipball %s (-refresh-repo)", repoPath)
			} else if !os.IsNotExist(err) {
				return nil, nil, 0, fmt.Errorf("refresh repo cache: %w", err)
			}
		} else if refreshRepoDays > 0 {
			if err := removeZipOlderThan(repoPath, refreshRepoDays); err != nil {
				return nil, nil, 0, fmt.Errorf("refresh repo cache: %w", err)
			}
		}
		log.Printf("downloading winget-pkgs zipball to %s (several hundred MB, skipped if present) ...", repoPath)
		n, err := scraper.FetchRepoZip(client, repoPath)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("fetch winget-pkgs zipball: %w", err)
		}
		zipBytes = n
	} else if refreshRepo || refreshRepoDays > 0 {
		log.Printf("NOTE: -refresh-repo/-refresh-repo-days only affect the zipball cached by -fetch-repo; they have no effect here")
	}
	if repoPath != "" {
		src, closer, err := scraper.NewLocalSource(repoPath)
		return src, closer, zipBytes, err
	}
	return &scraper.GitHubSource{Client: client, Token: token}, nil, 0, nil
}

// removeZipOlderThan deletes the cached zipball when its modification time
// (i.e. when it finished downloading) is more than maxDays ago, so the next
// FetchRepoZip call downloads a fresh snapshot. A missing file is fine.
func removeZipOlderThan(repoPath string, maxDays int) error {
	st, err := os.Stat(repoPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	age := time.Since(st.ModTime())
	ageDays := age.Hours() / 24
	if age <= time.Duration(maxDays)*24*time.Hour {
		log.Printf("cached zipball is %.1f day(s) old (within -refresh-repo-days %d); reusing it", ageDays, maxDays)
		return nil
	}
	if err := os.Remove(repoPath); err != nil {
		return err
	}
	log.Printf("cached zipball is %.1f day(s) old (older than -refresh-repo-days %d); downloading a fresh snapshot", ageDays, maxDays)
	return nil
}
