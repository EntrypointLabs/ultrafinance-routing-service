package venue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/upstream"
)

// APIKeyHeader is the header venue APIs such as Jupiter and World read an API key from.
const APIKeyHeader = "x-api-key"

// errorCodePattern matches short, safe error codes that can be shown to callers.
var errorCodePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// APIError is an error reply from a venue backend with its status and a short, safe code.
type APIError struct {
	Venue    Name
	Status   int
	Code     string
	NotFound bool
}

// NewAPIError builds an APIError, keeping the reply's code only if it looks safe to show.
func NewAPIError(name Name, status int, code string, notFound bool) *APIError {
	if !errorCodePattern.MatchString(code) {
		code = ""
	}
	return &APIError{Venue: name, Status: status, Code: code, NotFound: notFound}
}

// Error returns a short message with the venue, HTTP status and code.
func (e *APIError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("%s: http %d", e.Venue, e.Status)
	}
	return fmt.Sprintf("%s: http %d: %s", e.Venue, e.Status, e.Code)
}

// Unwrap maps the reply to a not found, rate limited, invalid order or upstream error; a 401 or 403 refuses our access to the venue, not the caller's request, so it is an upstream error.
func (e *APIError) Unwrap() error {
	if e.NotFound || e.Status == http.StatusNotFound {
		return ErrNotFound
	}
	if e.Status == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		return ErrUpstream
	}
	if e.Status >= 400 && e.Status < 500 {
		return ErrInvalidOrder
	}
	return ErrUpstream
}

// StatusError builds the error for a venue reply with a failing status: a kind whose text reaches the caller (not found, invalid order, rejected, rate limited) names just the venue and the status, and every other kind also names the call for the log.
func StatusError(kind error, name Name, call string, status int) error {
	switch kind {
	case ErrNotFound, ErrInvalidOrder, ErrRejected, ErrRateLimited:
		return fmt.Errorf("%w: %s answered %d", kind, name, status)
	}
	return fmt.Errorf("%w: %s %s: status %d", kind, name, call, status)
}

// HTTP holds the shared web request settings used to build venue clients, and PriceMaxAge, how old a cached price a
// venue checks quotes against may be; zero means DefaultPriceMaxAge.
type HTTP struct {
	Base           http.RoundTripper
	Timeout        time.Duration
	Cooldown       time.Duration
	AttemptTimeout time.Duration
	PriceMaxAge    time.Duration
}

// MaxPriceAge returns PriceMaxAge, or DefaultPriceMaxAge when it is not set.
func (h HTTP) MaxPriceAge() time.Duration {
	if h.PriceMaxAge <= 0 {
		return DefaultPriceMaxAge
	}
	return h.PriceMaxAge
}

// Endpoints builds the main and backup addresses for a venue, failing if they are not set up.
func Endpoints(name, primary string, fallbacks []string) (upstream.Endpoints, error) {
	eps, err := upstream.NewEndpoints(primary, fallbacks...)
	if err != nil {
		return upstream.Endpoints{}, fmt.Errorf("%w: %s: %w", ErrNotConfigured, name, err)
	}
	return eps, nil
}

// Client builds a web client for a venue that switches to backup addresses when the main one fails.
func (h HTTP) Client(name, primary string, fallbacks []string) (string, *http.Client, error) {
	eps, err := Endpoints(name, primary, fallbacks)
	if err != nil {
		return "", nil, err
	}
	rt := upstream.Transport(eps, h.Base, upstream.WithCooldown(h.Cooldown), upstream.WithAttemptTimeout(h.AttemptTimeout))
	return eps.Primary, &http.Client{Timeout: h.Timeout, Transport: rt}, nil
}

// CheckServiceURL checks that the base URL of one of our own services, named by its setting, is a plain https URL, or
// http on this machine.
func CheckServiceURL(setting, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return fmt.Errorf("%s must be a plain https URL", setting)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLocalHost(u.Hostname())) {
		return fmt.Errorf("%s must be https, or http on localhost", setting)
	}
	return nil
}

// isLocalHost reports whether host is this machine.
func isLocalHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// RequestURL joins a base address, a path and extra query values into one full address.
func RequestURL(base, path string, q url.Values) (string, error) {
	prefix, rawQuery, _ := strings.Cut(base, "?")
	merged, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", fmt.Errorf("%w: malformed endpoint query", ErrNotConfigured)
	}
	for k, vs := range q {
		merged[k] = append(merged[k], vs...)
	}
	if len(merged) == 0 {
		return prefix + path, nil
	}
	return prefix + path + "?" + merged.Encode(), nil
}

// RedactURLError rewrites a request error so it no longer shows secret parts of the address.
func RedactURLError(err error) error {
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	target := "upstream"
	if u, parseErr := url.Parse(urlErr.URL); parseErr == nil && u.Host != "" {
		target = u.Scheme + "://" + u.Host
	}
	switch {
	case errors.Is(urlErr.Err, context.Canceled):
		return fmt.Errorf("%s %s: %w", urlErr.Op, target, context.Canceled)
	case errors.Is(urlErr.Err, context.DeadlineExceeded):
		return fmt.Errorf("%s %s: %w", urlErr.Op, target, context.DeadlineExceeded)
	case errors.Is(urlErr.Err, upstream.ErrAttemptTimeout):
		return fmt.Errorf("%s %s: %w", urlErr.Op, target, upstream.ErrAttemptTimeout)
	case urlErr.Timeout():
		return fmt.Errorf("%s %s: request timed out", urlErr.Op, target)
	default:
		return fmt.Errorf("%s %s: request failed", urlErr.Op, target)
	}
}

// Fetch sends a request and returns the reply status and body, naming the call by label and refusing bodies over maxBytes.
func Fetch(hc *http.Client, req *http.Request, label string, maxBytes int) (int, []byte, error) {
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w: %w", label, ErrUpstream, RedactURLError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w: %w", label, ErrUpstream, RedactURLError(err))
	}
	if len(body) > maxBytes {
		return 0, nil, fmt.Errorf("%s response exceeds %d bytes: %w", label, maxBytes, ErrUpstream)
	}
	return resp.StatusCode, body, nil
}

// Endpoint is one venue HTTP API: its base address, web client, API key sent as x-api-key when set, and largest reply it accepts.
type Endpoint struct {
	Base     string
	HTTP     *http.Client
	Key      string
	MaxBytes int
}

// CallJSON sends a request with an optional JSON body within timeout and decodes the JSON reply into out, turning a status of 300 or more into apiError's error.
func (e Endpoint) CallJSON(ctx context.Context, name Name, timeout time.Duration, method, path string, q url.Values, in, out any, apiError func(status int, body []byte) error) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	u, err := RequestURL(e.Base, path, q)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s: encode %s: %w", name, path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("%s: build request: %w", name, RedactURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.Key != "" {
		req.Header.Set(APIKeyHeader, e.Key)
	}
	status, raw, err := Fetch(e.HTTP, req, path, e.MaxBytes)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if status >= 300 {
		return apiError(status, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: decode %s: %w", name, path, ErrUpstream)
	}
	return nil
}
