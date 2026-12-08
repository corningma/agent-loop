package builtin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/tool"
)

// HTTPOptions binds the generic HTTP tool to a policy.
type HTTPOptions struct {
	// AllowHosts is an allowlist of exact hosts or suffixes. Empty allows all,
	// which is only appropriate for trusted, internal deployments.
	AllowHosts []string
	DenyHosts  []string
	Timeout    time.Duration
	MaxChars   int
	Headers    map[string]string
	Client     *http.Client
}

func (o HTTPOptions) hostAllowed(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	matches := func(list []string) bool {
		for _, allowed := range list {
			allowed = strings.ToLower(strings.TrimSpace(allowed))
			if allowed == "" {
				continue
			}
			if host == allowed || strings.HasSuffix(host, "."+allowed) {
				return true
			}
		}
		return false
	}
	if matches(o.DenyHosts) {
		return false
	}
	if len(o.AllowHosts) == 0 {
		return true
	}
	return matches(o.AllowHosts)
}

// HTTPRequestArgs is the argument struct for http_request.
type HTTPRequestArgs struct {
	URL     string            `json:"url" desc:"Absolute URL to call" format:"url"`
	Method  string            `json:"method,omitempty" desc:"HTTP method" enum:"GET,POST,PUT,PATCH,DELETE"`
	Headers map[string]string `json:"headers,omitempty" desc:"Extra request headers"`
	Body    map[string]any    `json:"body,omitempty" desc:"Request body, serialised as JSON"`
	RawBody string            `json:"rawBody,omitempty" desc:"Raw request body; takes precedence over body"`
}

// HTTPRequest returns the http_request tool.
func HTTPRequest(opts HTTPOptions) *tool.Registered {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = 20_000
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{}
	}

	return tool.Define(tool.Definition[HTTPRequestArgs]{
		Name:        "http_request",
		Description: "Perform an HTTP request and return status, headers and body. Hosts outside the configured allowlist are rejected.",
		Timeout:     int64(timeout) + int64(5*time.Second),
		SideEffect:  tool.SideEffectNetwork,
		Tags:        []string{"http"},
		Execute: func(ctx *tool.Context, args HTTPRequestArgs) (tool.Result, error) {
			u, err := url.Parse(args.URL)
			if err != nil {
				return tool.Result{Content: "invalid url: " + err.Error(), IsError: true}, nil
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return tool.Result{}, core.NewError(core.CodeToolDenied, "unsupported protocol %q", u.Scheme)
			}
			if !opts.hostAllowed(u) {
				return tool.Result{}, core.NewError(core.CodeToolDenied,
					"host %q is not allowed by the HTTP tool policy", u.Hostname()).
					WithDetails(map[string]any{"host": u.Hostname()})
			}

			method := strings.ToUpper(strings.TrimSpace(args.Method))
			if method == "" {
				method = http.MethodGet
			}

			var bodyReader io.Reader
			switch {
			case args.RawBody != "":
				bodyReader = strings.NewReader(args.RawBody)
			case len(args.Body) > 0:
				b, mErr := json.Marshal(args.Body)
				if mErr != nil {
					return tool.Result{}, core.Wrap(core.CodeToolExecutionError, mErr, "marshal body")
				}
				bodyReader = strings.NewReader(string(b))
			}

			reqCtx, cancel := contextWithTimeout(ctx, timeout)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
			if err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "build request")
			}
			for k, v := range opts.Headers {
				req.Header.Set(k, v)
			}
			for k, v := range args.Headers {
				req.Header.Set(k, v)
			}
			if bodyReader != nil && req.Header.Get("content-type") == "" {
				req.Header.Set("content-type", "application/json")
			}

			resp, err := client.Do(req)
			if err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "http request failed").WithRetryable(true)
			}
			defer resp.Body.Close()

			raw, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
			if err != nil {
				return tool.Result{}, core.Wrap(core.CodeToolExecutionError, err, "read response body").WithRetryable(true)
			}
			text := string(raw)
			if len(text) > maxChars {
				text = text[:maxChars] + fmt.Sprintf("\n... [truncated %d chars]", len(text)-maxChars)
			}

			headers := map[string]string{}
			for k := range resp.Header {
				headers[k] = resp.Header.Get(k)
			}

			return tool.Result{
				Content: fmt.Sprintf("%d %s\n%s", resp.StatusCode, http.StatusText(resp.StatusCode), text),
				IsError: resp.StatusCode >= 400,
				Data: map[string]any{
					"status":     resp.StatusCode,
					"headers":    headers,
					"bodyLength": len(raw),
				},
			}, nil
		},
	})
}
