package scraper

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// eventLog is a durable, append-only JSONL record of everything the scraper
// does across runs: <data>/scrape-log.jsonl. One JSON object per line with an
// "event" discriminator (run_start, manifests_mirrored, installer_downloaded,
// error, run_end), so continual runs leave an auditable download history that
// is easy to grep or post-process.
type eventLog struct {
	mu sync.Mutex
	f  *os.File
}

// openEventLog opens (or creates) the log for appending. Returns nil on
// failure — a nil *eventLog is safe to use and simply drops events.
func openEventLog(dataDir string) *eventLog {
	path := filepath.Join(dataDir, "scrape-log.jsonl")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Printf("event log disabled: %v", err)
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Printf("event log disabled: %v", err)
		return nil
	}
	return &eventLog{f: f}
}

func (l *eventLog) log(ev map[string]any) {
	if l == nil {
		return
	}
	ev["time"] = time.Now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.f.Write(append(line, '\n'))
}

func (l *eventLog) close() {
	if l == nil {
		return
	}
	l.f.Close()
}
