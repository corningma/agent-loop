package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/enterprise/agentloop/core"
)

// HTTPClient is the transport used by providers. It is an interface so tests
// can inject a fake without monkey-patching globals.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// PostJSON performs a JSON request with a timeout and maps failures onto
// core.Error with codes the router understands.
func PostJSON(ctx context.Context, client HTTPClient, opts PostOptions) ([]byte, error) {
	if client == nil {
		client = &http.Client{}
	}
	if opts.Method == "" {
		opts.Method = http.MethodPost
	}
	var body io.Reader
	if opts.Body != nil {
		b, err := json.Marshal(opts.Body)
		if err != nil {
			return nil, core.Wrap(core.CodeInternal, err, "%s: marshal request body", opts.Provider)
		}
		body = bytes.NewReader(b)
	}

	tctx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		tctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(tctx, opts.Method, opts.URL, body)
	if err != nil {
		return nil, core.Wrap(core.CodeProviderError, err, "%s: build request", opts.Provider)
	}
	if opts.Body != nil {
		req.Header.Set("content-type", "application/json")
	}
	for k, v := range opts.Headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, core.AbortError(opts.Provider + " request")
		}
		if tctx.Err() != nil {
			return nil, core.NewError(core.CodeProviderTimeout,
				"%s request timed out after %s", opts.Provider, opts.Timeout).
				WithRetryable(true)
		}
		return nil, core.Wrap(core.CodeProviderError, err, "%s request failed", opts.Provider).WithRetryable(true)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, opts.MaxBytes))
	if err != nil {
		return nil, core.Wrap(core.CodeProviderError, err, "%s: read response", opts.Provider).WithRetryable(true)
	}
	if resp.StatusCode >= 400 {
		return nil, MapHTTPError(resp.StatusCode, raw, resp.Header, opts.Provider)
	}
	return raw, nil
}

// PostOptions configures PostJSON.
type PostOptions struct {
	URL      string
	Method   string
	Headers  map[string]string
	Body     any
	Timeout  time.Duration
	Provider string
	MaxBytes int64
}

// MapHTTPError translates an upstream status into a classified error.
func MapHTTPError(status int, body []byte, header http.Header, provider string) error {
	message := extractErrorMessage(body)
	if message == "" {
		message = truncate(string(body), 300)
	}

	details := map[string]any{"status": status}

	switch {
	case status == http.StatusTooManyRequests:
		after := parseRetryAfter(header)
		if after == 0 {
			after = 2 * time.Second
		}
		return core.NewError(core.CodeProviderRateLimit, "%s rate limited: %s", provider, message).
			WithRetryable(true).WithRetryAfter(after).WithDetails(details)

	case status >= 500:
		return core.NewError(core.CodeProviderError, "%s server error %d: %s", provider, status, message).
			WithRetryable(true).WithDetails(details)

	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return core.NewError(core.CodeProviderError, "%s auth failed (%d): %s", provider, status, message).
			WithRetryable(false).WithDetails(details)

	case status == http.StatusNotFound:
		return core.NewError(core.CodeProviderError, "%s not found (404): %s", provider, message).
			WithRetryable(false).WithDetails(details)

	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return core.NewError(core.CodeProviderError, "%s rejected the request (%d): %s", provider, status, message).
			WithRetryable(false).WithDetails(details)

	default:
		return core.NewError(core.CodeProviderError, "%s error %d: %s", provider, status, message).
			WithRetryable(status >= 500).WithDetails(details)
	}
}

func extractErrorMessage(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		if parsed.Message != "" {
			return parsed.Message
		}
	}
	return ""
}

func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	if v := h.Get("retry-after-ms"); v != "" {
		if ms, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return time.Duration(ms) * time.Millisecond
		}
	}
	v := strings.TrimSpace(h.Get("retry-after"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// MapFinishReason normalises provider-specific stop reasons.
func MapFinishReason(reason string) FinishReason {
	switch reason {
	case "tool_calls", "function_call", "tool_use":
		return FinishToolCalls
	case "length", "max_tokens":
		return FinishLength
	case "content_filter", "refusal":
		return FinishFilter
	case "":
		return FinishStop
	default:
		return FinishStop
	}
}

// SafeParseJSON parses a JSON object, returning an empty map on failure so a
// malformed model response never panics the loop.
func SafeParseJSON(s string) map[string]any {
	if strings.TrimSpace(s) == "" {
		return map[string]any{}
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return map[string]any{}
	}
	if v == nil {
		return map[string]any{}
	}
	return v
}

var _ = fmt.Sprintf
