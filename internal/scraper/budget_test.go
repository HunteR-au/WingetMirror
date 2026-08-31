package scraper

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		err  bool
	}{
		{"1TB", 1e12, false},
		{"1tb", 1e12, false},
		{"500GB", 500e9, false},
		{"1.5GB", 1500000000, false},
		{"750GiB", 750 << 30, false},
		{"1TiB", 1 << 40, false},
		{"1024", 1024, false},
		{"0", 0, false},
		{"10 MB", 10e6, false},
		{"", 0, true},
		{"abc", 0, true},
		{"-5GB", 0, true},
	}
	for _, c := range cases {
		got, err := ParseSize(c.in)
		if c.err != (err != nil) {
			t.Errorf("ParseSize(%q) error = %v, want error=%v", c.in, err, c.err)
			continue
		}
		if !c.err && got != c.want {
			t.Errorf("ParseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestBudgetStreamCap(t *testing.T) {
	b := newBudget(10)
	bw := &budgetWriter{b: b}
	n, err := io.Copy(io.MultiWriter(io.Discard, bw), strings.NewReader("12345678"))
	if err != nil || n != 8 {
		t.Fatalf("first write: n=%d err=%v", n, err)
	}
	if b.Used() != 8 {
		t.Fatalf("used = %d, want 8", b.Used())
	}

	// A second stream must be cut off once the cap is hit.
	bw2 := &budgetWriter{b: b}
	_, err = io.Copy(io.MultiWriter(io.Discard, bw2), strings.NewReader("12345678"))
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("second write error = %v, want ErrBudgetExceeded", err)
	}

	// Discarding the aborted file releases its reservation.
	b.release(bw2.n)
	if b.Used() != 8 {
		t.Fatalf("used after release = %d, want 8", b.Used())
	}
	if b.fits(3) {
		t.Error("fits(3) = true with only 2 bytes remaining")
	}
	if !b.fits(2) {
		t.Error("fits(2) = false with 2 bytes remaining")
	}
}

func TestBudgetUnlimited(t *testing.T) {
	b := newBudget(0)
	if !b.fits(1 << 50) || !b.tryAdd(1<<50) {
		t.Error("zero max must mean unlimited")
	}
	var nilB *budget
	if !nilB.fits(1) || nilB.Used() != 0 {
		t.Error("nil budget must behave as unlimited")
	}
}
