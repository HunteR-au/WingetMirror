// Package server implements the winget REST source API on top of the
// filesystem repository, plus static serving of mirrored installer payloads.
package server

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"wingetmirror/internal/manifest"
	"wingetmirror/internal/repo"
	"wingetmirror/internal/rest"
)

// SupportedVersions is advertised via GET /information. The winget client
// picks the highest version it also supports; the schemas are additive across
// these versions so one response shape serves them all.
var SupportedVersions = []string{
	"1.0.0", "1.1.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0", "1.9.0", "1.10.0",
}

type Config struct {
	DataDir          string
	SourceIdentifier string
	// ExternalURL, when set (e.g. https://mirror.corp.local:8443), is used as
	// the base for rewritten installer URLs. When empty the base is derived
	// from each request's Host header.
	ExternalURL string
}

type Server struct {
	cfg Config

	mu    sync.RWMutex
	repo  *repo.Repo
	index []*pkgEntry
}

// pkgEntry is the precomputed search index for one package.
type pkgEntry struct {
	pkg        *repo.Package
	fields     map[string][]string // PackageMatchField -> candidate values
	normalized []string            // NormalizedPackageNameAndPublisher values
}

func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Reload re-reads the data directory and atomically swaps the index.
func (s *Server) Reload() error {
	r, err := repo.Load(s.cfg.DataDir)
	if err != nil {
		return err
	}
	index := make([]*pkgEntry, 0, len(r.Packages))
	for _, pkg := range r.Packages {
		index = append(index, buildEntry(pkg))
	}
	s.mu.Lock()
	s.repo = r
	s.index = index
	s.mu.Unlock()
	return nil
}

// Counts returns (packages, versions, locally mirrored installers).
func (s *Server) Counts() (int, int, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	versions := 0
	for _, p := range s.repo.Packages {
		versions += len(p.Versions)
	}
	return len(s.repo.Packages), versions, len(s.repo.InstallerFiles)
}

func buildEntry(pkg *repo.Package) *pkgEntry {
	e := &pkgEntry{
		pkg: pkg,
		fields: map[string][]string{
			"PackageIdentifier": {pkg.ID},
		},
	}
	add := func(field string, values ...string) {
		for _, v := range values {
			if v == "" {
				continue
			}
			found := false
			for _, existing := range e.fields[field] {
				if strings.EqualFold(existing, v) {
					found = true
					break
				}
			}
			if !found {
				e.fields[field] = append(e.fields[field], v)
			}
		}
	}
	seenNorm := map[string]bool{}
	for _, ve := range pkg.Versions {
		m := ve.Manifest
		add("PackageName", m.PackageName())
		add("Moniker", m.Moniker())
		add("Tag", m.Tags()...)
		add("Command", m.Commands()...)
		add("PackageFamilyName", m.PackageFamilyNames()...)
		add("ProductCode", m.ProductCodes()...)
		add("UpgradeCode", m.UpgradeCodes()...)
		add("HasInstallerType", m.InstallerTypes()...)
		if norm := normalizeNameAndPublisher(m.PackageName(), m.Publisher()); norm != "" && !seenNorm[norm] {
			seenNorm[norm] = true
			e.normalized = append(e.normalized, norm)
		}
	}
	return e
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/information", s.handleInformation)
	mux.HandleFunc("POST /api/manifestSearch", s.handleSearch)
	mux.HandleFunc("GET /api/packageManifests/{id}", s.handleManifest)
	mux.HandleFunc("GET /installers/{sha}/{file}", s.handleInstaller)
	mux.HandleFunc("GET /{$}", s.handleRoot)
	return logMiddleware(mux)
}

func (s *Server) handleInformation(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, rest.InformationResponse{Data: rest.Information{
		SourceIdentifier:        s.cfg.SourceIdentifier,
		ServerSupportedVersions: SupportedVersions,
	}})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	var req rest.ManifestSearchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid search request: "+err.Error())
		return
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var results []rest.SearchResult
	for _, e := range s.index {
		if !s.matches(e, &req) {
			continue
		}
		results = append(results, buildSearchResult(e.pkg))
		if req.MaximumResults > 0 && len(results) >= req.MaximumResults {
			break
		}
	}
	if len(results) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, rest.SearchResponse{Data: results})
}

// matches implements winget REST search semantics: a package is a candidate
// if it matches the Query or any Inclusion (or everything is fetched / no
// criteria were given), and it must then satisfy every Filter.
func (s *Server) matches(e *pkgEntry, req *rest.ManifestSearchRequest) bool {
	include := req.FetchAllManifests ||
		(req.Query == nil && len(req.Inclusions) == 0)
	if !include && req.Query != nil && s.queryMatches(e, *req.Query) {
		include = true
	}
	if !include {
		for _, inc := range req.Inclusions {
			if s.filterMatches(e, inc, false) {
				include = true
				break
			}
		}
	}
	if !include {
		return false
	}
	for _, f := range req.Filters {
		if !s.filterMatches(e, f, true) {
			return false
		}
	}
	return true
}

// queryFields are the fields a bare Query keyword is matched against,
// mirroring winget's default search behavior.
var queryFields = []string{"PackageIdentifier", "PackageName", "Moniker", "Command", "Tag"}

func (s *Server) queryMatches(e *pkgEntry, m rest.SearchRequestMatch) bool {
	for _, field := range queryFields {
		if matchStrings(e.fields[field], m) {
			return true
		}
	}
	return false
}

// filterMatches evaluates one Inclusion/Filter. lenientUnknown controls the
// result for match fields this server has no data for: Filters should not
// wipe out all results (true), while Inclusions should not match (false).
func (s *Server) filterMatches(e *pkgEntry, f rest.SearchRequestFilter, lenientUnknown bool) bool {
	switch f.PackageMatchField {
	case "Market":
		return true // this mirror serves every market
	case "NormalizedPackageNameAndPublisher":
		kw := normalizeString(f.RequestMatch.KeyWord)
		for _, v := range e.normalized {
			var ok bool
			switch f.RequestMatch.MatchType {
			case "Exact", "CaseInsensitive":
				ok = v == kw
			case "StartsWith":
				ok = strings.HasPrefix(v, kw)
			default:
				ok = strings.Contains(v, kw)
			}
			if ok {
				return true
			}
		}
		return false
	default:
		values, known := e.fields[f.PackageMatchField]
		if !known {
			return lenientUnknown
		}
		return matchStrings(values, f.RequestMatch)
	}
}

func matchStrings(values []string, m rest.SearchRequestMatch) bool {
	kw := m.KeyWord
	for _, v := range values {
		var ok bool
		switch m.MatchType {
		case "Exact":
			ok = v == kw
		case "CaseInsensitive":
			ok = strings.EqualFold(v, kw)
		case "StartsWith":
			ok = strings.HasPrefix(strings.ToLower(v), strings.ToLower(kw))
		default:
			// Substring, Wildcard, Fuzzy, FuzzySubstring and anything new:
			// case-insensitive substring is a serviceable superset.
			ok = strings.Contains(strings.ToLower(v), strings.ToLower(kw))
		}
		if ok {
			return true
		}
	}
	return false
}

func buildSearchResult(pkg *repo.Package) rest.SearchResult {
	latest := pkg.Latest()
	res := rest.SearchResult{
		PackageIdentifier: pkg.ID,
		PackageName:       latest.PackageName(),
		Publisher:         latest.Publisher(),
	}
	for _, ve := range pkg.Versions {
		m := ve.Manifest
		res.Versions = append(res.Versions, rest.SearchVersion{
			PackageVersion:               m.PackageVersion,
			Channel:                      m.Channel,
			PackageFamilyNames:           m.PackageFamilyNames(),
			ProductCodes:                 m.ProductCodes(),
			AppsAndFeaturesEntryVersions: m.AppsAndFeaturesEntryVersions(),
			UpgradeCodes:                 m.UpgradeCodes(),
		})
	}
	return res
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	versionQ := r.URL.Query().Get("Version")
	channelQ := r.URL.Query().Get("Channel")

	s.mu.RLock()
	defer s.mu.RUnlock()

	pkg := s.repo.Get(id)
	if pkg == nil {
		writeError(w, http.StatusNotFound, "package not found: "+id)
		return
	}
	base := s.baseURL(r)
	var versions []map[string]any
	for _, ve := range pkg.Versions {
		m := ve.Manifest
		if versionQ != "" && !strings.EqualFold(m.PackageVersion, versionQ) {
			continue
		}
		if channelQ != "" && !strings.EqualFold(m.Channel, channelQ) {
			continue
		}
		versions = append(versions, s.rewriteVersion(m, base))
	}
	if len(versions) == 0 {
		writeError(w, http.StatusNotFound, "no matching version for package "+pkg.ID)
		return
	}
	writeJSON(w, http.StatusOK, rest.ManifestResponse{Data: map[string]any{
		"PackageIdentifier": pkg.ID,
		"Versions":          versions,
	}})
}

// rewriteVersion clones the REST version object and points every installer
// whose payload is mirrored locally at this server's /installers route. The
// SHA256 is unchanged — the payload is byte-identical to the original.
func (s *Server) rewriteVersion(m *manifest.Version, base string) map[string]any {
	vm := maps.Clone(m.RESTVersion())
	rewritten := make([]map[string]any, 0, len(m.Installers))
	for _, inst := range m.Installers {
		ni := maps.Clone(inst)
		sha := strings.ToLower(manifestString(ni["InstallerSha256"]))
		if fn, ok := s.repo.InstallerFile(sha); ok {
			ni["InstallerUrl"] = base + "/installers/" + sha + "/" + url.PathEscape(fn)
		}
		rewritten = append(rewritten, ni)
	}
	vm["Installers"] = rewritten
	return vm
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.ExternalURL != "" {
		return strings.TrimRight(s.cfg.ExternalURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) handleInstaller(w http.ResponseWriter, r *http.Request) {
	sha := strings.ToLower(r.PathValue("sha"))
	if !shaRe.MatchString(sha) {
		http.NotFound(w, r)
		return
	}
	s.mu.RLock()
	fn, ok := s.repo.InstallerFile(sha)
	dataDir := s.repo.DataDir
	s.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, dataDir+"/installers/"+sha+"/"+fn)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	pkgs, versions, installers := s.Counts()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "WingetMirror REST source %q\n\n", s.cfg.SourceIdentifier)
	fmt.Fprintf(w, "packages:   %d\nversions:   %d\ninstallers: %d\n\n", pkgs, versions, installers)
	fmt.Fprintf(w, "endpoints:\n  GET  /api/information\n  POST /api/manifestSearch\n  GET  /api/packageManifests/{PackageIdentifier}\n  GET  /installers/{sha256}/{file}\n\n")
	fmt.Fprintf(w, "add on a client (admin shell):\n  winget source add --name %s --arg %s/api --type Microsoft.Rest\n",
		s.cfg.SourceIdentifier, s.baseURL(r))
}

// normalizeNameAndPublisher approximates winget's name+publisher
// normalization used for correlating installed (ARP) applications: lowercase
// letters and digits only, name then publisher concatenated.
func normalizeNameAndPublisher(name, publisher string) string {
	return normalizeString(name) + normalizeString(publisher)
}

func normalizeString(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func manifestString(v any) string {
	s, _ := v.(string)
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("server: write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, rest.ErrorResponse{ErrorCode: status, ErrorMessage: msg})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %s %s", r.Method, r.URL.Path, rec.status,
			time.Since(start).Round(time.Millisecond), r.RemoteAddr)
	})
}
