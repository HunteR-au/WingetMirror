package scraper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func fastRetries(t *testing.T) {
	t.Helper()
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })
}

// The download must survive an HTTP 500 and a truncated body (unexpected
// EOF), succeeding on the third attempt.
func TestDownloadOneRetriesTransient(t *testing.T) {
	fastRetries(t)
	payload := []byte("hello installer payload")
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			// Declare more bytes than we send, then return: the client sees
			// an unexpected EOF mid-body.
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.Write(payload[:5])
		default:
			w.Write(payload)
		}
	}))
	defer srv.Close()

	fn, size, err := downloadOne(context.Background(), srv.Client(),
		srv.URL+"/tool-1.0.zip", sha, t.TempDir(), newBudget(0), 2)
	if err != nil {
		t.Fatalf("downloadOne: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
	if fn != "tool-1.0.zip" || size != int64(len(payload)) {
		t.Errorf("fn=%q size=%d", fn, size)
	}
}

// A 404 is permanent: exactly one request, no retries.
func TestDownloadOneNoRetryOn404(t *testing.T) {
	fastRetries(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	_, _, err := downloadOne(context.Background(), srv.Client(),
		srv.URL+"/gone.zip", "0000000000000000000000000000000000000000000000000000000000000000",
		t.TempDir(), newBudget(0), 3)
	var se *httpStatusError
	if !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Fatalf("err = %v, want httpStatusError 404", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("attempts = %d, want 1 (404 must not be retried)", got)
	}
}

// A SHA256 mismatch is permanent: the data is wrong, not the transport.
func TestDownloadOneNoRetryOnShaMismatch(t *testing.T) {
	fastRetries(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte("not the expected content"))
	}))
	defer srv.Close()

	_, _, err := downloadOne(context.Background(), srv.Client(),
		srv.URL+"/f.zip", "1111111111111111111111111111111111111111111111111111111111111111",
		t.TempDir(), newBudget(0), 3)
	var pe *permanentError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want permanentError (sha mismatch)", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("attempts = %d, want 1 (mismatch must not be retried)", got)
	}
}

func TestRetryableClassification(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{ErrBudgetExceeded, false},
		{context.Canceled, false},
		{&httpStatusError{Code: 404}, false},
		{&httpStatusError{Code: 403}, false},
		{&httpStatusError{Code: 429}, true},
		{&httpStatusError{Code: 500}, true},
		{&httpStatusError{Code: 503}, true},
		{&permanentError{errors.New("sha256 mismatch")}, false},
		{errors.New("unexpected EOF"), true}, // transport errors default to retryable
		{fmt.Errorf("wrap: %w", ErrBudgetExceeded), false},
	}
	for _, c := range cases {
		if got := retryable(c.err); got != c.want {
			t.Errorf("retryable(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
