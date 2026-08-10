// winget-server serves a filesystem mirror (created by winget-scraper) as a
// winget REST source that stock Windows winget clients can consume.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wingetmirror/internal/server"
)

func main() {
	log.SetFlags(log.Ltime)

	dataDir := flag.String("data", "data", "mirror data directory (created by winget-scraper)")
	listen := flag.String("listen", ":8443", "listen address")
	sourceID := flag.String("source-id", "WingetMirror", "source identifier reported to clients")
	externalURL := flag.String("external-url", "", "base URL clients use to reach this server (e.g. https://mirror.corp.local:8443); default: derived from each request's Host header")
	plainHTTP := flag.Bool("http", false, "serve plain HTTP (winget requires HTTPS — testing only)")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (default <data>/tls/server.crt, auto-generated self-signed)")
	tlsKey := flag.String("tls-key", "", "TLS key file (default <data>/tls/server.key)")
	tlsHosts := flag.String("tls-hosts", "", "comma-separated extra hostnames/IPs for the auto-generated certificate")
	reindex := flag.Duration("reindex", 5*time.Minute, "how often to re-scan the data directory for new packages (0 = never)")
	flag.Parse()

	srv, err := server.New(server.Config{
		DataDir:          *dataDir,
		SourceIdentifier: *sourceID,
		ExternalURL:      *externalURL,
	})
	if err != nil {
		log.Fatal(err)
	}
	pkgs, versions, installers := srv.Counts()
	log.Printf("loaded %d package(s), %d version(s), %d mirrored installer(s) from %s", pkgs, versions, installers, *dataDir)
	if pkgs == 0 {
		log.Printf("NOTE: no packages found — run winget-scraper first")
	}

	if *reindex > 0 {
		go func() {
			for range time.Tick(*reindex) {
				if err := srv.Reload(); err != nil {
					log.Printf("reindex failed: %v", err)
				}
			}
		}()
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if *plainHTTP {
		log.Printf("serving PLAIN HTTP on %s — the winget client only accepts HTTPS REST sources; use this for testing with curl only", *listen)
		log.Fatal(httpServer.ListenAndServe())
	}

	certFile := *tlsCert
	keyFile := *tlsKey
	if certFile == "" {
		certFile = filepath.Join(*dataDir, "tls", "server.crt")
	}
	if keyFile == "" {
		keyFile = filepath.Join(*dataDir, "tls", "server.key")
	}
	hosts := splitHosts(*tlsHosts)
	if *externalURL != "" {
		if h := hostFromURL(*externalURL); h != "" {
			hosts = append(hosts, h)
		}
	}
	generated, err := server.EnsureSelfSignedCert(certFile, keyFile, hosts)
	if err != nil {
		log.Fatalf("TLS setup: %v", err)
	}
	if generated {
		log.Printf("generated self-signed certificate %s", certFile)
		log.Printf("clients must trust it: run scripts/Setup-WingetClient.ps1 -ServerUrl https://<this-host>%s -TrustServerCertificate", portSuffix(*listen))
	}
	log.Printf("serving HTTPS on %s (source %q)", *listen, *sourceID)
	log.Printf("client setup: winget source add --name %s --arg https://<this-host>%s/api --type Microsoft.Rest", *sourceID, portSuffix(*listen))
	log.Fatal(httpServer.ListenAndServeTLS(certFile, keyFile))
}

func splitHosts(s string) []string {
	var out []string
	for _, h := range strings.Split(s, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	if hn, err := os.Hostname(); err == nil {
		out = append(out, hn)
	}
	return out
}

func hostFromURL(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	if i := strings.IndexAny(u, "/"); i >= 0 {
		u = u[:i]
	}
	if i := strings.LastIndex(u, ":"); i >= 0 && !strings.Contains(u, "]") {
		u = u[:i]
	}
	return u
}

func portSuffix(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		port := listen[i+1:]
		if port != "" && port != "443" {
			return ":" + port
		}
	}
	return ""
}
