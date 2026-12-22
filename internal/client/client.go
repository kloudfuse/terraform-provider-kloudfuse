// Package client is the HTTP client the provider uses to talk to a Kloudfuse
// install. Every request goes to the install's base URL; services are reached
// by path (for example /grafana/api/... is proxied by user-mgmt-service).
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultTimeout = 60 * time.Second
	// uploadTimeout bounds a file upload: logs-query-service answers a
	// lookup table's only once Pinot has loaded the rows.
	uploadTimeout     = 10 * time.Minute
	defaultMaxRetries = 3
	defaultMinBackoff = 500 * time.Millisecond
	defaultMaxBackoff = 8 * time.Second
	maxErrorBodyBytes = 4096

	// HeaderManagedBy marks a write as coming from Terraform. user-mgmt-service
	// records the object as Terraform-managed and allows writes to managed
	// objects only when this header is present. Older installs ignore it.
	HeaderManagedBy = "X-Kloudfuse-Managed-By"
	managedByValue  = "terraform"
	// maxResponseBytes bounds a 2xx body. The largest responses are
	// dashboard JSON and object lists, far below this.
	maxResponseBytes = 64 << 20
	// defaultMaxRetryAfter is the longest Retry-After the client waits for.
	// A server asking for longer gets its error returned instead.
	defaultMaxRetryAfter = 60 * time.Second

	// omitHeader as a header's value in a request's extra headers removes
	// that header from the request (used to send a write without
	// HeaderManagedBy).
	omitHeader = "\x00omit"
)

// Config configures a Client.
type Config struct {
	// URL is the base URL of the Kloudfuse install, e.g. https://kfuse.example.com.
	URL string
	// Token is sent as "Authorization: Bearer <token>".
	Token string
	// InsecureSkipVerify disables TLS certificate verification.
	InsecureSkipVerify bool
	// UserAgent is sent on every request.
	UserAgent string
	// MaxRetries is the number of retries after the first attempt. Zero means
	// the default; a negative value disables retries.
	MaxRetries int
	// HTTPClient overrides the underlying client (used by tests).
	HTTPClient *http.Client

	minBackoff    time.Duration
	maxBackoff    time.Duration
	maxRetryAfter time.Duration
}

// Client talks to one Kloudfuse install.
type Client struct {
	baseURL    *url.URL
	token      string
	userAgent  string
	maxRetries int
	minBackoff time.Duration
	maxBackoff time.Duration
	// maxRetryAfter caps how long a Retry-After header is honoured.
	maxRetryAfter time.Duration
	http          *http.Client
	caps          capsCache

	tmplMu   sync.Mutex
	tmplPath string // discovered notification templates API path

	dsMu        sync.Mutex
	datasources map[string]*Datasource // by name, for the provider run
	// nativeHistogram is the platform config's apm.useNativeHistogram.
	nativeHistogram *bool

	// policyMu serializes UpdatePolicyTree: the tree has no version, so two
	// of this provider's own read-modify-writes (Terraform creates contact
	// points in parallel) would otherwise lose one another's change.
	policyMu sync.Mutex
}

// NormalizeToken trims surrounding whitespace, so a token read from a file
// with a trailing newline works, and rejects whitespace or control characters
// inside the token, which would make every request fail with an invalid
// header error.
func NormalizeToken(token string) (string, error) {
	token = strings.TrimSpace(token)
	for _, r := range token {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("the token contains whitespace or control characters: check that it was " +
				"copied whole and, when read from a file, that the file holds only the token")
		}
	}
	return token, nil
}

// New validates cfg and returns a Client.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(strings.TrimRight(cfg.URL, "/"))
	if err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", cfg.URL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid url %q: scheme must be http or https", cfg.URL)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid url %q: missing host", cfg.URL)
	}

	hc := cfg.HTTPClient
	if hc == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("http.DefaultTransport is not an *http.Transport")
		}
		transport := base.Clone()
		if cfg.InsecureSkipVerify {
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in by the user
		}
		hc = &http.Client{Timeout: defaultTimeout, Transport: transport}
	} else {
		copied := *hc
		hc = &copied
	}
	// Never follow redirects: Go turns a redirected POST into a bodiless GET
	// and would resend the bearer token to the redirect target (for example
	// from http:// to https://). Report the target instead.
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return &RedirectError{From: via[len(via)-1].URL.String(), To: req.URL.String()}
	}

	retries := cfg.MaxRetries
	switch {
	case retries == 0:
		retries = defaultMaxRetries
	case retries < 0:
		retries = 0
	}
	minB, maxB := cfg.minBackoff, cfg.maxBackoff
	if minB == 0 {
		minB = defaultMinBackoff
	}
	if maxB == 0 {
		maxB = defaultMaxBackoff
	}
	maxRA := cfg.maxRetryAfter
	if maxRA == 0 {
		maxRA = defaultMaxRetryAfter
	}

	return &Client{
		baseURL:       u,
		token:         cfg.Token,
		userAgent:     cfg.UserAgent,
		maxRetries:    retries,
		minBackoff:    minB,
		maxBackoff:    maxB,
		maxRetryAfter: maxRA,
		http:          hc,
	}, nil
}

// RedirectError is returned when the server answers with a redirect. The
// client does not follow redirects; set url to the final address instead.
type RedirectError struct {
	From string
	To   string
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("server redirected %s to %s; redirects are not followed, set the provider url to the redirect target's base URL (for example https:// instead of http://)", e.From, e.To)
}

// APIError is returned for any non-2xx response.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
	// RawBody is the response body as received (truncated), for callers that
	// need a field Body's message extraction drops.
	RawBody string
}

func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("%s %s: %d: %s", e.Method, e.Path, e.StatusCode, msg)
}

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict reports whether err is a 409 from the API.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

// IsBadRequest reports whether err is a 400 from the API.
func IsBadRequest(err error) bool { return hasStatus(err, http.StatusBadRequest) }

// IsManagedConflict reports whether err is user-mgmt-service's "Managed by
// Terraform" refusal (409 with error managed_by_terraform), as opposed to any
// other conflict.
func IsManagedConflict(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		return false
	}
	var body struct {
		Error string `json:"error"`
	}
	return json.Unmarshal([]byte(apiErr.RawBody), &body) == nil && body.Error == "managed_by_terraform"
}

func hasStatus(err error, code int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == code
}

// Get sends a GET and decodes the JSON response into out (if non-nil).
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	return c.Do(ctx, http.MethodGet, path, query, nil, out)
}

// Post sends body as JSON and decodes the response into out (if non-nil).
func (c *Client) Post(ctx context.Context, path string, body, out any) error {
	return c.Do(ctx, http.MethodPost, path, nil, body, out)
}

// Put sends body as JSON and decodes the response into out (if non-nil).
func (c *Client) Put(ctx context.Context, path string, body, out any) error {
	return c.Do(ctx, http.MethodPut, path, nil, body, out)
}

// Delete sends a DELETE.
func (c *Client) Delete(ctx context.Context, path string) error {
	return c.Do(ctx, http.MethodDelete, path, nil, nil, nil)
}

// Do sends a request with retries and decodes a JSON response into out.
//
// Retries happen on network errors and on 429/502/503/504. Non-idempotent
// methods (POST) are retried only on 429, where the server has not acted.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.do(ctx, method, path, query, nil, body, out, c.maxRetries, isIdempotent(method))
}

// DoWithHeaders is Do with extra request headers (e.g. Grafana's
// X-Disable-Provenance).
func (c *Client) DoWithHeaders(ctx context.Context, method, path string, headers map[string]string, body, out any) error {
	return c.do(ctx, method, path, nil, headers, body, out, c.maxRetries, isIdempotent(method))
}

// DoReadPost is Do for a POST that only reads (a GraphQL query): it is
// retried like a GET.
func (c *Client) DoReadPost(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, http.MethodPost, path, nil, nil, body, out, c.maxRetries, true)
}

// DoOnceWithHeaders is DoOnce with extra request headers.
func (c *Client) DoOnceWithHeaders(ctx context.Context, method, path string, headers map[string]string, body, out any) error {
	return c.do(ctx, method, path, nil, headers, body, out, 0, isIdempotent(method))
}

// DoOnce is Do without automatic retries. Use it for writes whose target is
// resolved by the server at request time, where a retry after a lost
// response could act on something else.
func (c *Client) DoOnce(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.do(ctx, method, path, query, nil, body, out, 0, isIdempotent(method))
}

// isIdempotent: POST and PATCH may have acted on the server before failing,
// so they're only retried when the server certainly didn't act (429).
func isIdempotent(method string) bool {
	return method != http.MethodPost && method != http.MethodPatch
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, headers map[string]string, body, out any, maxRetries int, idempotent bool) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
	}
	return c.doPayload(ctx, method, path, query, headers, payload, out, maxRetries, idempotent)
}

// doPayload is do with the body already encoded (its Content-Type, when it
// isn't JSON, is in headers).
func (c *Client) doPayload(ctx context.Context, method, path string, query url.Values, headers map[string]string, payload []byte, out any, maxRetries int, idempotent bool) error {
	target, err := c.resolve(path, query)
	if err != nil {
		return err
	}

	for attempt := 0; ; attempt++ {
		resp, err := c.send(ctx, method, target, headers, payload)
		if err != nil {
			var redirErr *RedirectError
			if errors.As(err, &redirErr) {
				return fmt.Errorf("%s %s: %w", method, path, redirErr)
			}
			if ctx.Err() != nil || !idempotent || attempt >= maxRetries {
				return fmt.Errorf("%s %s: %w", method, path, err)
			}
			if werr := c.sleep(ctx, c.backoff(attempt)); werr != nil {
				return werr
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return decode(resp, out)
		}

		retryAfter := resp.Header.Get("Retry-After")
		apiErr := readError(resp, method, path)
		if attempt < maxRetries && retryable(resp.StatusCode, idempotent) {
			d, ok := c.retryDelay(ctx, attempt, retryAfter, time.Now())
			if !ok {
				return fmt.Errorf("%w (server asked to retry after %s, longer than the provider waits)", apiErr, strings.TrimSpace(retryAfter))
			}
			if werr := c.sleep(ctx, d); werr != nil {
				return werr
			}
			continue
		}
		return apiErr
	}
}

// resolve joins the base URL and path. path is already escaped: callers
// escape each name segment (url.PathEscape), so a name containing "/" or "%"
// stays one segment. Setting RawPath keeps url.URL from escaping it again.
func (c *Client) resolve(path string, query url.Values) (string, error) {
	rawPath := c.baseURL.EscapedPath() + "/" + strings.TrimLeft(path, "/")
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", fmt.Errorf("invalid request path %q: %w", path, err)
	}
	u := *c.baseURL
	u.Path, u.RawPath = decoded, rawPath
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

func (c *Client) send(ctx context.Context, method, target string, headers map[string]string, payload []byte) (*http.Response, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set(HeaderManagedBy, managedByValue)
	}
	for k, v := range headers {
		if v == omitHeader {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	hc := c.http
	if long, _ := ctx.Value(longRequestKey{}).(bool); long && hc.Timeout != 0 && hc.Timeout < uploadTimeout {
		// A copy shares the transport (and its connections).
		cp := *hc
		cp.Timeout = uploadTimeout
		hc = &cp
	}
	return hc.Do(req)
}

// longRequestKey marks a request's context as one that may take long (a
// file upload the server processes before answering): it gets
// uploadTimeout instead of the client's timeout.
type longRequestKey struct{}

func retryable(status int, idempotent bool) bool {
	switch status {
	case http.StatusTooManyRequests:
		return true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return idempotent
	}
	return false
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.minBackoff << attempt
	if d > c.maxBackoff || d <= 0 {
		d = c.maxBackoff
	}
	return d
}

// retryDelay returns how long to wait before the next attempt. A Retry-After
// header (delay-seconds or HTTP-date) is honoured up to maxRetryAfter; without
// one the exponential backoff applies. ok is false when the server asks for
// longer than maxRetryAfter or longer than ctx's deadline allows, in which
// case retrying early would only fail again.
func (c *Client) retryDelay(ctx context.Context, attempt int, retryAfter string, now time.Time) (d time.Duration, ok bool) {
	ra, has := parseRetryAfter(retryAfter, now)
	if !has {
		return c.backoff(attempt), true
	}
	if ra > c.maxRetryAfter {
		return 0, false
	}
	if deadline, set := ctx.Deadline(); set && now.Add(ra).After(deadline) {
		return 0, false
	}
	return ra, true
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > int64(24*time.Hour/time.Second) {
			secs = int64(24 * time.Hour / time.Second)
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("response body exceeds %d bytes", maxResponseBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	return nil
}

func readError(resp *http.Response, method, path string) *APIError {
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	_, _ = io.Copy(io.Discard, resp.Body)
	return &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: errorMessage(data), RawBody: string(data)}
}

// errorMessage extracts {"message": "..."} or {"error": "..."} when present,
// which covers Grafana and the UMS error shapes; otherwise the raw body.
func errorMessage(data []byte) string {
	var shaped struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &shaped) == nil {
		if shaped.Message != "" {
			return shaped.Message
		}
		if shaped.Error != "" {
			return shaped.Error
		}
	}
	// A proxy in front of the install (the login proxy, a load balancer)
	// answers with an HTML page, which says nothing useful inline.
	if lower := strings.ToLower(strings.TrimSpace(string(data))); strings.HasPrefix(lower, "<") &&
		(strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype html")) {
		if strings.Contains(lower, "/oauth2/sign_in") {
			return "the install's login page: the token wasn't accepted"
		}
		return "an HTML page, not the API: check the URL"
	}
	return string(data)
}
