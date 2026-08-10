package scraper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LedgerEntry records one installer payload that was downloaded and then
// intentionally pruned from disk — typically after the data directory was
// transferred to the offline side. The ledger is what lets continual scrape
// runs free the bulky payload store without ever re-downloading anything.
type LedgerEntry struct {
	Sha256   string `json:"sha256"`
	File     string `json:"file,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Package  string `json:"package,omitempty"`
	Version  string `json:"version,omitempty"`
	PrunedAt string `json:"pruned_at"`
}

// Ledger is the append-only record at <data>/ledger.jsonl. Entries are
// deduplicated by sha256 on load; appends are synced to disk before Add
// returns so a payload is never deleted without its record being durable.
type Ledger struct {
	mu   sync.Mutex
	path string
	shas map[string]bool
	f    *os.File // lazily opened for append
}

func LedgerPath(dataDir string) string {
	return filepath.Join(dataDir, "ledger.jsonl")
}

// LoadLedger reads the ledger, tolerating a missing file (empty ledger).
func LoadLedger(dataDir string) (*Ledger, error) {
	l := &Ledger{path: LedgerPath(dataDir), shas: map[string]bool{}}
	f, err := os.Open(l.path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e LedgerEntry
		if json.Unmarshal(line, &e) == nil && e.Sha256 != "" {
			l.shas[strings.ToLower(e.Sha256)] = true
		}
	}
	return l, sc.Err()
}

// Has reports whether a payload with this sha256 was previously pruned.
func (l *Ledger) Has(sha string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.shas[strings.ToLower(sha)]
}

func (l *Ledger) Count() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.shas)
}

// Add appends an entry and fsyncs before returning. Duplicate sha256s are
// silently ignored.
func (l *Ledger) Add(e LedgerEntry) error {
	e.Sha256 = strings.ToLower(e.Sha256)
	if e.PrunedAt == "" {
		e.PrunedAt = time.Now().UTC().Format(time.RFC3339)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.shas[e.Sha256] {
		return nil
	}
	if l.f == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		l.f = f
	}
	if _, err := l.f.Write(append(line, '\n')); err != nil {
		return err
	}
	if err := l.f.Sync(); err != nil {
		return err
	}
	l.shas[e.Sha256] = true
	return nil
}

func (l *Ledger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}
