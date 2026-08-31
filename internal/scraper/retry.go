package scraper

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// retryBaseDelay is the first backoff step; each further attempt doubles it.
// A variable so tests can shrink it.
var retryBaseDelay = time.Second

// httpStatusError is a non-2xx response, kept typed so retry logic can
// distinguish transient statuses (5xx, 429, 408) from permanent ones (404).
type httpStatusError struct {
	Code   int
	Status string
}

func (e *httpStatusError) Error() string { return "HTTP " + e.Status }

func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		code >= 500
}

// permanentError marks a failure that a retry cannot fix (e.g. a SHA256
// mismatch against the manifest).
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// retryable reports whether an error is worth another attempt:
// transport-level failures (connection resets, truncated bodies / unexpected
// EOF, DNS blips) and transient HTTP statuses are; 4xx responses, hash
// mismatches, an exhausted download budget and cancellation are not.
func retryable(err error) bool {
	switch {
	case err == nil,
		errors.Is(err, ErrBudgetExceeded),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded):
		return false
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return retryableStatus(se.Code)
	}
	var pe *permanentError
	if errors.As(err, &pe) {
		return false
	}
	return true
}

// backoff sleeps 1s, 2s, 4s, ... for attempt 0, 1, 2, ... or returns early
// if the context is cancelled.
func backoff(ctx context.Context, attempt int) error {
	select {
	case <-time.After(retryBaseDelay << uint(attempt)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// getWithRetry issues GET requests built by mkReq until one returns a
// non-retryable status or the attempts are exhausted. The caller owns the
// returned response body and still has to handle permanent non-2xx statuses.
func getWithRetry(ctx context.Context, client *http.Client, mkReq func() (*http.Request, error), attempts int) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := backoff(ctx, attempt-1); err != nil {
				return nil, err
			}
		}
		req, err := mkReq()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req.WithContext(ctx))
		if err != nil {
			lastErr = err
			continue
		}
		if retryableStatus(resp.StatusCode) {
			resp.Body.Close()
			lastErr = &httpStatusError{Code: resp.StatusCode, Status: resp.Status}
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}
