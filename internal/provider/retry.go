package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// postRequest describes one JSON POST to an OpenAI-compatible endpoint.
type postRequest struct {
	op     string // short operation name used in errors and logs: chat, stream, embed
	path   string
	body   []byte
	accept string
	model  string // model name for logs; defaults to OpenAICompatible.Model
}

// post sends the request, retrying transport failures and retryable HTTP
// statuses with exponential backoff (or the server's Retry-After). Backoff
// waits honor ctx. On success the caller owns resp.Body and must close it.
// Every non-2xx response body is read (bounded) and closed here.
func (p OpenAICompatible) post(ctx context.Context, request postRequest) (*http.Response, int, error) {
	client := p.client()
	retries := nonNegative(p.MaxRetries)
	url := strings.TrimRight(p.BaseURL, "/") + request.path
	model := request.model
	if model == "" {
		model = p.Model
	}
	for attempt := 0; ; attempt++ {
		attempts := attempt + 1
		p.logf("%s request attempt=%d model=%s", request.op, attempts, model)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(request.body))
		if err != nil {
			return nil, attempts, &Error{Op: "create " + request.op + " request", Attempts: attempts, Err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		if request.accept != "" {
			req.Header.Set("Accept", request.accept)
		}
		if p.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.APIKey)
		}

		var failure *Error
		resp, err := client.Do(req)
		switch {
		case err != nil:
			failure = classifiedError(request.op+" request", err, attempts)
			if !contextRetryable(ctx, err) || attempt >= retries {
				return nil, attempts, failure
			}
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp, attempts, nil
		default:
			data, readErr := p.readBody(ctx, "read "+request.op+" error response", resp.Body, attempts)
			_ = resp.Body.Close()
			if readErr != nil {
				return nil, attempts, readErr
			}
			retryable := retryableStatus(resp.StatusCode)
			var retryAfter time.Duration
			if retryable {
				retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			}
			failure = httpStatusError(request.op, resp.StatusCode, data, retryAfter)
			failure.Attempts = attempts
			if !retryable || attempt >= retries {
				return nil, attempts, failure
			}
		}

		p.logf("%s request failed; retrying attempt=%d error=%v", request.op, attempts, failure)
		delay := retryDelay(p.RetryBackoff, attempt)
		if failure.RetryAfter > 0 {
			delay = failure.RetryAfter
		}
		if waitErr := waitForRetry(ctx, delay); waitErr != nil {
			return nil, attempts, classifiedError(request.op+" retry", waitErr, attempts)
		}
	}
}

// readBody reads at most the configured response limit and classifies
// failures, including deadlines that fire while the body is being read.
func (p OpenAICompatible) readBody(ctx context.Context, op string, body io.Reader, attempts int) ([]byte, error) {
	data, err := readResponseBody(body, p.responseLimit())
	if err != nil {
		return nil, responseError(ctx, op, err, attempts)
	}
	return data, nil
}

func readResponseBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: maximum is %d bytes", ErrResponseTooLarge, limit)
	}
	return data, nil
}

// retryableStatus reports whether a status is transient. 501 and 505 signal
// that the server will never support the request, so retrying only adds load.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported:
		return false
	}
	return status == http.StatusTooManyRequests || status >= 500
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := time.ParseDuration(value + "s"); err == nil {
		if seconds > 0 {
			return seconds
		}
		return 0
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

func retryDelay(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 100 * time.Millisecond
	}
	if base > 5*time.Second {
		base = 5 * time.Second
	}
	delay := base
	for range attempt {
		if delay >= 2500*time.Millisecond {
			return 5 * time.Second
		}
		delay *= 2
	}
	if delay > 5*time.Second {
		return 5 * time.Second
	}
	return delay
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
