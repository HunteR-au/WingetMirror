package scraper

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// ErrBudgetExceeded marks a payload that was deferred because downloading it
// would push the run past its byte budget. It is an expected condition, not a
// failure: after freeing space (prune + transfer) the next run fetches it.
var ErrBudgetExceeded = errors.New("download budget for this run exceeded")

// budget enforces a hard cap on the bytes a run keeps on disk. Reservations
// happen chunk-by-chunk as streams are written, so concurrent downloads can
// never collectively overshoot the cap by more than one buffer per stream.
type budget struct {
	mu   sync.Mutex
	max  int64 // <= 0 means unlimited
	used int64
}

func newBudget(max int64) *budget { return &budget{max: max} }

func (b *budget) unlimited() bool { return b == nil || b.max <= 0 }

func (b *budget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// fits reports whether n more bytes would still be within budget.
func (b *budget) fits(n int64) bool {
	if b.unlimited() {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used+n <= b.max
}

// tryAdd reserves n bytes, or reserves nothing and returns false if that
// would exceed the cap.
func (b *budget) tryAdd(n int64) bool {
	if b.unlimited() {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.max {
		return false
	}
	b.used += n
	return true
}

// release returns bytes to the budget (used when a partially-written file is
// deleted again).
func (b *budget) release(n int64) {
	if b.unlimited() || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
}

// budgetWriter reserves every chunk it is asked to write and fails the write
// with ErrBudgetExceeded once the budget is exhausted, aborting the download
// mid-stream (its io.Copy caller sees the error). n tracks this file's
// reservation so it can be released if the file is discarded.
type budgetWriter struct {
	b *budget
	n int64
}

func (w *budgetWriter) Write(p []byte) (int, error) {
	if !w.b.tryAdd(int64(len(p))) {
		return 0, ErrBudgetExceeded
	}
	w.n += int64(len(p))
	return len(p), nil
}

// ParseSize parses a human-readable byte size: a plain number is bytes;
// suffixes KB/MB/GB/TB are decimal (10^3..10^12) and KiB/MiB/GiB/TiB are
// binary (2^10..2^40). Case-insensitive; fractions like "1.5TB" are allowed;
// "0" means unlimited.
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	units := []struct {
		suffix string
		mult   float64
	}{
		{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1},
	}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			mult = u.mult
			t = strings.TrimSpace(strings.TrimSuffix(t, u.suffix))
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid size %q (examples: 500GB, 1TB, 750GiB, 0 for unlimited)", s)
	}
	return int64(v * mult), nil
}
