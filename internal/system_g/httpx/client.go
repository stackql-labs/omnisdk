package httpx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/readcache"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/trace"
)

// The HTTP client is a RUN policy, carried on ctx alongside retry, admission and the result budget —
// not a constructor argument. Every exchange in a plan, hand-authored or document-compiled, then
// answers to one decision made once at the top, and no builder has to thread a client it does not
// otherwise care about.

type clientKey struct{}
type pageLimitKey struct{}
type maxResponseBytesKey struct{}

// WithPageLimit caps successful pages per resource read. Zero or negative is
// unlimited; retries and polling attempts are separate policies.
func WithPageLimit(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, pageLimitKey{}, limit)
}

func PageLimit(ctx context.Context) int {
	limit, _ := ctx.Value(pageLimitKey{}).(int)
	return limit
}

func WithinPageLimit(ctx context.Context, fetched int) bool {
	limit := PageLimit(ctx)
	return limit <= 0 || fetched < limit
}

// WithMaxResponseBytes caps each response body, after decompression. Zero or
// negative is unlimited.
func WithMaxResponseBytes(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, maxResponseBytesKey{}, limit)
}

func MaxResponseBytes(ctx context.Context) int64 {
	limit, _ := ctx.Value(maxResponseBytesKey{}).(int64)
	return limit
}

// readBody reads a response body within the budget on ctx; over it, nothing is returned.
func readBody(ctx context.Context, resp *http.Response, rawURL string) ([]byte, error) {
	limit := MaxResponseBytes(ctx)
	if limit <= 0 {
		return io.ReadAll(resp.Body)
	}
	if resp.ContentLength > limit {
		return nil, &budgetError{url: rawURL, limit: limit}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, &budgetError{url: rawURL, limit: limit}
	}
	return body, nil
}

type budgetError struct {
	url   string
	limit int64
}

var _ facade.ResponseBudgetError = (*budgetError)(nil)

func (e *budgetError) Error() string {
	return fmt.Sprintf("httpx: response from %s exceeds the %d byte response budget", e.url, e.limit)
}
func (e *budgetError) ResponseLimit() int64 { return e.limit }
func (e *budgetError) RequestURL() string   { return e.url }

// checkRedirects checks every redirect hop against the credential destination policy on ctx:
// net/http strips only its own short list of headers on a cross-host redirect.
func checkRedirects(ctx context.Context, client *http.Client) *http.Client {
	if !requestpolicy.HasCredentialDestinations(ctx) {
		return client
	}
	checked := *client
	checked.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := requestpolicy.CheckDestination(req.Context(), req.URL.String()); err != nil {
			return err
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &checked
}

// refusedDestination drops the url.Error around a refused redirect: its URL may carry secrets.
func refusedDestination(err error) error {
	var refused facade.CredentialDestinationError
	if errors.As(err, &refused) {
		return refused
	}
	return err
}

// DefaultRequestTimeout bounds a request, including reading its response body.
const DefaultRequestTimeout = requestpolicy.DefaultTimeout

// WithRequestTimeout sets the default deadline for each HTTP exchange, including
// reading its body. An explicit client timeout takes precedence.
func WithRequestTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return requestpolicy.WithTimeout(ctx, timeout)
}

func requestContext(ctx context.Context, client *http.Client) (context.Context, context.CancelFunc) {
	if client.Timeout > 0 {
		ctx = requestpolicy.WithTimeout(ctx, client.Timeout)
	}
	return requestpolicy.Context(ctx)
}

// WithClient carries the client every exchange in this run should send with.
func WithClient(ctx context.Context, c *http.Client) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, clientKey{}, c)
}

// ClientFrom returns the run's client, or fallback when none was set (nil fallback = the default).
func ClientFrom(ctx context.Context, fallback *http.Client) *http.Client {
	client, _ := ctx.Value(clientKey{}).(*http.Client)
	if client == nil {
		client = fallback
	}
	if client == nil {
		client = http.DefaultClient
	}
	if proxy, _ := ctx.Value(proxyPortKey{}).(*ProxyPort); proxy != nil {
		return proxy.client(client)
	}
	return client
}

type proxyPortKey struct{}

// ProxyPort keeps proxy-aware copies of the HTTP clients used by one provider policy.
type ProxyPort struct {
	port     string
	mu       sync.Mutex
	base     *http.Client
	adjusted *http.Client
}

func NewProxyPort(port int) *ProxyPort {
	if port <= 0 {
		return nil
	}
	return &ProxyPort{port: strconv.Itoa(port)}
}

func WithProxyPort(ctx context.Context, proxy *ProxyPort) context.Context {
	if current, _ := ctx.Value(proxyPortKey{}).(*ProxyPort); current == proxy {
		return ctx
	}
	return context.WithValue(ctx, proxyPortKey{}, proxy)
}

func (p *ProxyPort) client(base *http.Client) *http.Client {
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	original, ok := transport.(*http.Transport)
	if !ok || original.Proxy == nil {
		return base
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.base == base {
		return p.adjusted
	}
	cloned := original.Clone()
	selectProxy := cloned.Proxy
	cloned.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, err := selectProxy(req)
		if err != nil || proxy == nil {
			return proxy, err
		}
		override := *proxy
		override.Host = net.JoinHostPort(proxy.Hostname(), p.port)
		return &override, nil
	}
	client := *base
	client.Transport = cloned
	p.base, p.adjusted = base, &client
	return &client
}

var (
	insecureOnce   sync.Once
	insecureClient *http.Client
)

// InsecureClient skips TLS certificate verification. It exists for ONE purpose: reaching a mock that
// serves a self-signed certificate. A caller must scope it to a run that has been retargeted at such
// a mock — skipping verification against a real provider would silently accept any certificate on the
// path, which is the failure mode the check exists to prevent.
//
// Built once and shared, so a run does not pay for a new connection pool per exchange.
func InsecureClient() *http.Client {
	insecureOnce.Do(func() {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // mock endpoints only
		insecureClient = &http.Client{Transport: t}
	})
	return insecureClient
}

type readErrorsKey struct{}

func WithReadErrors(ctx context.Context, policy facade.HTTPReadErrorPolicy) context.Context {
	if policy == nil {
		return ctx
	}
	return context.WithValue(ctx, readErrorsKey{}, policy)
}
func ignoredReadStatus(ctx context.Context, status int, body []byte) bool {
	policy, _ := ctx.Value(readErrorsKey{}).(facade.HTTPReadErrorPolicy)
	if policy == nil || !policy.IsIgnored(status) {
		return false
	}
	readcache.MarkIncomplete(ctx)
	if observer, ok := policy.(facade.HTTPReadErrorObserver); ok {
		observer.IgnoredStatus(status, string(body))
	}
	return true
}

// Charge each RoundTrip, including redirects. The slot covers consumption of
// the response body and is returned before net/http follows another hop.
func dispatch(client *http.Client, req *http.Request) (*http.Response, error) {
	c := *client
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = attemptTransport{next}
	return c.Do(req)
}

func AdmittedTransport(next http.RoundTripper) http.RoundTripper { return attemptTransport{next} }

type attemptTransport struct{ next http.RoundTripper }

func (a attemptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	token, err := facade.AdmitAttempt(ctx, requestpolicy.Domain(ctx, req.URL.Host))
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	trace.Charge(ctx, 1, 0, 0)
	resp, err := a.next.RoundTrip(req)
	if err == nil && resp != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
		if gate, ok := token.(interface{ Backoff(time.Duration) }); ok {
			gate.Backoff(retryDelay(resp.Header.Get("Retry-After")))
		}
	}
	if err != nil || resp == nil || resp.Body == nil {
		token.Release()
		return resp, err
	}
	resp.Body = &admittedBody{ReadCloser: resp.Body, token: token}
	return resp, nil
}

type admittedBody struct {
	io.ReadCloser
	token facade.Token
	once  sync.Once
}

func (b *admittedBody) Close() error {
	defer b.once.Do(b.token.Release)
	return b.ReadCloser.Close()
}

func retryDelay(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil {
		return time.Until(deadline)
	}
	return 0
}
