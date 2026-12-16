package ghclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

const githubAPIBase = "https://api.github.com/"

// RateLimit holds the most recently observed REST rate-limit state.
type RateLimit struct {
	Limit     int       `json:"limit"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"reset_at"`
}

// Client wraps a go-gh authenticated http.Client, capturing rate-limit headers
// from every response, caching ETags so unchanged resources return 304 (which
// does not count against the primary REST budget), and surfacing a typed
// RateLimitedError when GitHub returns 403/429.
type Client struct {
	http    *http.Client
	baseURL string

	mu          sync.Mutex
	last        RateLimit
	etags       map[string]EtagEntry
	viewerLogin string
}

// EtagEntry is the cached response for one path. The Body is the raw HTTP
// response body, base64-encoded by encoding/json when persisted. UsedAt is
// the last time the entry was looked up or stored, so PruneEtags can drop
// paths that are no longer polled (e.g. repos that fell out of discovery).
type EtagEntry struct {
	ETag   string    `json:"etag"`
	Body   []byte    `json:"body"`
	UsedAt time.Time `json:"used_at,omitempty"`
}

func New() (*Client, error) {
	hc, err := api.DefaultHTTPClient()
	if err != nil {
		return nil, err
	}
	return &Client{http: hc, baseURL: githubAPIBase, etags: map[string]EtagEntry{}}, nil
}

// NewForTest constructs a Client pointed at a custom baseURL — used by tests
// to wire the client to an httptest.NewServer. The baseURL must end in "/".
func NewForTest(hc *http.Client, baseURL string) *Client {
	return &Client{http: hc, baseURL: baseURL, etags: map[string]EtagEntry{}}
}

// Get performs an authenticated GET, transparently using a cached body when
// the server returns 304 Not Modified. Decodes the JSON response into v.
//
// Returns *RateLimitedError on 403/429.
func (c *Client) Get(path string, v any) error {
	req, err := http.NewRequest(http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	cached, hasCache := c.lookupEtag(path)
	if hasCache {
		req.Header.Set("If-None-Match", cached.ETag)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.recordRateLimit(resp)

	switch {
	case resp.StatusCode == http.StatusNotModified && hasCache:
		if v == nil {
			return nil
		}
		return json.NewDecoder(bytes.NewReader(cached.Body)).Decode(v)

	case resp.StatusCode >= 400:
		return responseError(http.MethodGet, path, resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	etag := resp.Header.Get("ETag")
	if isUsefulETag(etag) {
		c.storeEtag(path, EtagEntry{ETag: etag, Body: body})
	} else {
		// Server returned a degenerate ETag (e.g. GitHub's notifications
		// endpoint returns W/"" as a sentinel). Caching it is worse than
		// useless: the server would 304 on every subsequent If-None-Match
		// even after content changes. Drop any existing cache entry so a
		// stale body from a previous run can't be replayed.
		c.deleteEtag(path)
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(body, v)
}

// isUsefulETag reports whether an ETag value is non-empty and not a
// degenerate weak/strong empty placeholder. GitHub's /notifications endpoint
// returns `W/""` for every response regardless of content, which would cause
// every If-None-Match to match itself; we must not cache those.
func isUsefulETag(etag string) bool {
	if etag == "" {
		return false
	}
	trimmed := strings.TrimPrefix(etag, "W/")
	return trimmed != "" && trimmed != `""`
}

// Patch performs an authenticated PATCH. body may be nil for an empty body.
// Returns *RateLimitedError on 403/429. Used for endpoints like
// PATCH /notifications/threads/{id} where the request side-effect is the
// point and no response body decoding is needed.
func (c *Client) Patch(path string, body any) error {
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(http.MethodPatch, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.recordRateLimit(resp)

	if resp.StatusCode >= 400 {
		return responseError(http.MethodPatch, path, resp)
	}
	return nil
}

// Delete performs an authenticated DELETE. No body is sent. Used for
// endpoints like DELETE /notifications/threads/{id} that side-effect
// without returning a body.
// Returns *RateLimitedError on 403/429.
func (c *Client) Delete(path string) error {
	req, err := http.NewRequest(http.MethodDelete, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.recordRateLimit(resp)

	if resp.StatusCode >= 400 {
		return responseError(http.MethodDelete, path, resp)
	}
	return nil
}

// GraphQL posts an authenticated GraphQL query to /graphql and decodes the
// `data` portion of the response into v. Returns an error if the response
// contains GraphQL `errors[]` or is a rate-limit response.
func (c *Client) GraphQL(query string, vars map[string]any, v any) error {
	body, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": vars,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+"graphql", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.recordRateLimit(resp)

	if resp.StatusCode >= 400 {
		return responseError(http.MethodPost, "graphql", resp)
	}

	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return err
	}
	if len(envelope.Errors) > 0 {
		msgs := make([]string, len(envelope.Errors))
		for i, e := range envelope.Errors {
			msgs[i] = e.Message
		}
		return fmt.Errorf("graphql errors: %s", strings.Join(msgs, "; "))
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(envelope.Data, v)
}

// GraphQLBestEffort runs a GraphQL query and unmarshals whatever data
// came back even when the response contains per-field errors (e.g. one
// aliased subselection couldn't resolve while others did). Returns an
// error only on HTTP failure, malformed JSON, rate limits, or when
// errors[] came back with no data at all. The caller inspects v to see
// which fields are populated.
//
// Use the regular GraphQL method for queries where any error should
// abort; use this one for batched lookups where partial success is OK.
func (c *Client) GraphQLBestEffort(query string, vars map[string]any, v any) error {
	body, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": vars,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+"graphql", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	c.recordRateLimit(resp)

	if resp.StatusCode >= 400 {
		return responseError(http.MethodPost, "graphql", resp)
	}

	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return err
	}
	noData := len(envelope.Data) == 0 || string(envelope.Data) == "null"
	if noData && len(envelope.Errors) > 0 {
		msgs := make([]string, len(envelope.Errors))
		for i, e := range envelope.Errors {
			msgs[i] = e.Message
		}
		return fmt.Errorf("graphql errors: %s", strings.Join(msgs, "; "))
	}
	if v == nil || noData {
		return nil
	}
	return json.Unmarshal(envelope.Data, v)
}

// Etags returns a defensive copy of the current ETag cache, suitable for
// persisting alongside other state.
func (c *Client) Etags() map[string]EtagEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]EtagEntry, len(c.etags))
	for k, v := range c.etags {
		out[k] = v
	}
	return out
}

// SetEtags seeds the ETag cache, typically from a previously-persisted
// state file. Nil or empty map is a no-op. Entries with degenerate ETags
// are dropped so a stale body from a previous binary version cannot be
// replayed against an endpoint whose ETag is a sentinel value.
func (c *Client) SetEtags(m map[string]EtagEntry) {
	if len(m) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for k, v := range m {
		if !isUsefulETag(v.ETag) {
			continue
		}
		if v.UsedAt.IsZero() {
			// Saved before UsedAt existed: give it a full prune window.
			v.UsedAt = now
		}
		c.etags[k] = v
	}
}

// PruneEtags drops cache entries not used within maxAge. Without this the
// cache grows forever: every repo ever polled keeps its last response body,
// and the whole cache is rewritten to state.json on every poll.
func (c *Client) PruneEtags(maxAge time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cutoff := time.Now().Add(-maxAge)
	for k, v := range c.etags {
		if v.UsedAt.Before(cutoff) {
			delete(c.etags, k)
		}
	}
}

// Viewer returns the authenticated user's login. Cached after the first call.
func (c *Client) Viewer() (string, error) {
	c.mu.Lock()
	cached := c.viewerLogin
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var u struct {
		Login string `json:"login"`
	}
	if err := c.Get("user", &u); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.viewerLogin = u.Login
	c.mu.Unlock()
	return u.Login, nil
}

func (c *Client) RateLimit() RateLimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

func (c *Client) lookupEtag(path string) (EtagEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.etags[path]
	if ok {
		e.UsedAt = time.Now()
		c.etags[path] = e
	}
	return e, ok
}

func (c *Client) storeEtag(path string, e EtagEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.UsedAt = time.Now()
	c.etags[path] = e
}

func (c *Client) deleteEtag(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.etags, path)
}

func (c *Client) recordRateLimit(resp *http.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v := resp.Header.Get("X-RateLimit-Limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.last.Limit = n
		}
	}
	if v := resp.Header.Get("X-RateLimit-Remaining"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.last.Remaining = n
		}
	}
	if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			c.last.ResetAt = time.Unix(n, 0)
		}
	}
}

// responseError converts a >=400 response into *RateLimitedError when GitHub
// is actually throttling us, or *HTTPError otherwise.
//
// A bare 403 is not a rate limit: GitHub also returns 403 for SAML/SSO
// enforcement and missing permissions (e.g. Actions disabled for this token).
// Treating those as rate limits used to freeze the whole runs panel and back
// off polling whenever one monitored repo was inaccessible. GitHub's docs
// identify primary limits by X-RateLimit-Remaining: 0 and secondary limits by
// Retry-After or a "rate limit" message, so only those qualify.
func responseError(method, path string, resp *http.Response) error {
	raw, _ := io.ReadAll(resp.Body)
	if isRateLimitResponse(resp, raw) {
		return &RateLimitedError{
			Status:     resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Body:       string(raw),
		}
	}
	return &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
}

func isRateLimitResponse(resp *http.Response, body []byte) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return resp.Header.Get("Retry-After") != "" ||
			resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			bytes.Contains(bytes.ToLower(body), []byte("rate limit"))
	}
	return false
}

// HTTPError carries the HTTP status of a failed REST or GraphQL call so
// callers can distinguish retryable transient failures (5xx) from permanent
// client errors (4xx).
type HTTPError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// IsServerError reports whether the status is a 5xx, indicating a
// transient server-side failure worth retrying.
func (e *HTTPError) IsServerError() bool {
	return e.Status >= 500 && e.Status < 600
}

// AsHTTPError checks if err wraps an *HTTPError and returns it.
func AsHTTPError(err error) (*HTTPError, bool) {
	var he *HTTPError
	if errors.As(err, &he) {
		return he, true
	}
	return nil, false
}

// RateLimitedError is returned when GitHub responds 403/429.
type RateLimitedError struct {
	Status     int
	RetryAfter time.Duration
	Body       string
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("rate limited (HTTP %d); retry after %s", e.Status, e.RetryAfter)
}

// AsRateLimited checks if err is a *RateLimitedError and returns it.
func AsRateLimited(err error) (*RateLimitedError, bool) {
	var rl *RateLimitedError
	if errors.As(err, &rl) {
		return rl, true
	}
	return nil, false
}

func parseRetryAfter(h string) time.Duration {
	if h == "" {
		return 30 * time.Second
	}
	if n, err := strconv.Atoi(h); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		d := time.Until(t)
		if d < 0 {
			return 30 * time.Second
		}
		return d
	}
	return 30 * time.Second
}
