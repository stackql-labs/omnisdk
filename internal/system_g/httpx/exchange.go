package httpx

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/admit"
	"github.com/stackql-labs/omnisdk/internal/system_g/buffer"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/record"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/retry"
	"github.com/stackql-labs/omnisdk/internal/system_g/trace"
	"github.com/stackql-labs/omnisdk/internal/system_g/value"
	"github.com/stackql-labs/omnisdk/pkg/jsonpath"
)

// KeyStatus is the response record key carrying the numeric HTTP status; the body is under
// facade.AnonymousPayload. The resolved request URL rides along under KeyURL (see request.go), so a
// failure (e.g. NewRequireOK on a 403) can name the site instead of leaving the caller to guess.
const KeyStatus = "status"

// Make returns the InnerFactory (bound → operator) for a Request. The generic exchange
// substitutes {name} templates from the bound row, runs the request-path transform chain over the
// built request record, sends, and drives the configured continuation, emitting one response
// record per response. reqT is the request pipeline — zero or more facade.Transforms over the
// request record (e.g. SigV4), each built with ReqEdge and applied in order. Bearer auth needs no
// transform — it is a templated header.
// decode turns a raw response body into the agnostic document that continuation paths are read
// against (see docValue). It is a drop-in transform: mxj/XML today (transform.NewXMLToAgnostic),
// swappable when its lossiness bites, or JSON — the encoding is not welded into httpx. nil means
// "JSON by default" (so JSON callers pass nothing), which is the only encoding httpx knows on its
// own; anything else is injected. reqT is the request pipeline (e.g. SigV4).
func Make(req Request, decode facade.Transform, reqT ...facade.Transform) func(bound map[string]any) facade.Operator {
	return func(bound map[string]any) facade.Operator {
		// client is resolved from ctx at Open, so the run's decision wins over this default.
		return &op{req: req, bound: bound, decode: decode, reqT: reqT, client: nil}
	}
}

var errIgnoredRead = errors.New("httpx: ignored read response")

type op struct {
	req    Request
	bound  map[string]any
	decode facade.Transform
	reqT   []facade.Transform
	client *http.Client
	// lastHeader is the most recent successful response's header, for a continuation read from it.
	lastHeader http.Header
}

// Open fetches at most the run's pages-ahead responses before its reader takes them, so a slow
// reader stops the paging.
func (o *op) Open(ctx context.Context) facade.Records {
	buf := buffer.NewBuffer(1, 1024, buffer.PagesAhead(ctx))
	go func() {
		var cerr error
		defer func() {
			if errors.Is(cerr, errIgnoredRead) {
				cerr = nil
			}
			buf.Complete(cerr)
		}()
		switch o.req.Continuation.Kind {
		case ContPoll:
			cerr = o.poll(ctx, buf)
		case ContPaginate:
			cerr = o.paginate(ctx, buf)
		case ContPageNumber:
			cerr = o.pageNumber(ctx, buf)
		case ContFollow:
			cerr = o.follow(ctx, buf)
		case ContLink:
			cerr = o.link(ctx, buf)
		default:
			cerr = o.once(ctx, buf, "")
		}
	}()
	return buf.Reader()
}

func (o *op) once(ctx context.Context, buf facade.Buffer, token string) error {
	status, body, reqURL, err := o.do(ctx, token, "")
	if err != nil {
		return err
	}
	return emit(ctx, buf, status, body, reqURL)
}

func (o *op) poll(ctx context.Context, buf facade.Buffer) error {
	c := o.req.Continuation
	for i := 0; i < c.MaxAttempts; i++ {
		status, body, reqURL, err := o.do(ctx, "", "")
		if err != nil {
			return err
		}
		if o.docValue(body, c.StatusPath) == c.DoneValue {
			return emit(ctx, buf, status, body, reqURL)
		}
		select {
		case <-time.After(c.Interval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("httpx: poll of %s did not reach %s=%s after %d attempts",
		subst(o.req.URL, o.bound), c.StatusPath, c.DoneValue, c.MaxAttempts)
}

func (o *op) paginate(ctx context.Context, buf facade.Buffer) error {
	token := ""
	seen := map[string]bool{}
	for page := 0; WithinPageLimit(ctx, page); page++ {
		status, body, reqURL, err := o.do(ctx, token, "")
		if err != nil {
			return err
		}
		if err := emit(ctx, buf, status, body, reqURL); err != nil {
			return err
		}
		var next string
		if o.req.Continuation.TokenFromHeader {
			next = o.lastHeader.Get(o.req.Continuation.NextTokenPath)
		} else {
			next = o.docValue(body, o.req.Continuation.NextTokenPath)
		}
		if next == "" {
			return nil
		}
		if seen[next] {
			return fmt.Errorf("httpx: pagination token did not advance")
		}
		seen[next] = true
		token = next
	}
	return nil
}

// pageNumber reads the current page and total count from the same response.
// A missing terminator is a single page, as on the any-sdk path.
func (o *op) pageNumber(ctx context.Context, buf facade.Buffer) error {
	c := o.req.Continuation
	// The first request names no page: the API's first page may be 0 or 1, and its echo says which.
	token := ""
	for page := 0; WithinPageLimit(ctx, page); page++ {
		status, body, reqURL, err := o.do(ctx, token, "")
		if err != nil {
			return err
		}
		if err := emit(ctx, buf, status, body, reqURL); err != nil {
			return err
		}
		current, err := strconv.ParseInt(o.docValue(body, c.NextTokenPath), 10, 64)
		if err != nil {
			return nil
		}
		total, err := strconv.ParseInt(o.docValue(body, c.TerminatorPath), 10, 64)
		if err != nil || current >= total {
			return nil
		}
		requested, _ := strconv.ParseInt(token, 10, 64)
		if current < requested {
			return fmt.Errorf("httpx: page_number response did not advance: requested %s, received %d", token, current)
		}
		token = strconv.FormatInt(current+1, 10)
	}
	return nil
}

// follow paginates by following an absolute next-link URL from each response (Azure nextLink,
// GCP nextPageToken-as-URL), rather than a token query param. NextTokenPath yields the link.
func (o *op) follow(ctx context.Context, buf facade.Buffer) error {
	next := ""
	seen := map[string]bool{}
	for page := 0; WithinPageLimit(ctx, page); page++ {
		status, body, reqURL, err := o.do(ctx, "", next)
		if err != nil {
			return err
		}
		if err := emit(ctx, buf, status, body, reqURL); err != nil {
			return err
		}
		next = o.docValue(body, o.req.Continuation.NextTokenPath)
		if next == "" {
			return nil
		}
		if seen[next] {
			return fmt.Errorf("httpx: pagination URL did not advance")
		}
		seen[next] = true
	}
	return nil
}

// link paginates by following the rel="next" URL in a response header, until a response has none.
func (o *op) link(ctx context.Context, buf facade.Buffer) error {
	name := o.req.Continuation.LinkHeader
	if name == "" {
		name = "Link"
	}
	next := ""
	seen := map[string]bool{}
	for page := 0; WithinPageLimit(ctx, page); page++ {
		status, body, reqURL, err := o.do(ctx, "", next)
		if err != nil {
			return err
		}
		if err := emit(ctx, buf, status, body, reqURL); err != nil {
			return err
		}
		if next = nextLink(o.lastHeader.Values(name)); next == "" {
			return nil
		}
		if seen[next] {
			return fmt.Errorf("httpx: pagination link did not advance")
		}
		seen[next] = true
	}
	return nil
}

// nextLink is the rel="next" target among Link header values, "" where there is none.
func nextLink(values []string) string {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
			if !ok {
				continue
			}
			for _, p := range strings.Split(params, ";") {
				k, val, _ := strings.Cut(strings.TrimSpace(p), "=")
				if strings.EqualFold(k, "rel") && strings.Trim(val, `"`) == "next" {
					return strings.Trim(strings.TrimSpace(target), "<>")
				}
			}
		}
	}
	return ""
}

// do builds a request record and sends it through the request-path transform chain. token (if
// set) is added as the paginate token param; overrideURL (if set) is used verbatim as the request
// URL, skipping templating and query assembly — for follow's absolute next-links.
func (o *op) do(ctx context.Context, token, overrideURL string) (int, []byte, string, error) {
	reqBody := o.req.Body
	headerToken := ""
	if token != "" && o.req.Continuation.TokenInHeader && o.req.Continuation.TokenParam != "" {
		headerToken, token = token, "" // sent as a header, not in the query
	}
	if token != "" && o.req.Continuation.TokenInBody && o.req.Continuation.TokenParam != "" {
		params := make(map[string]any, len(reqBody.Params)+1)
		for k, v := range reqBody.Params {
			params[k] = v
		}
		params[o.req.Continuation.TokenParam] = token
		reqBody.Params = params
		if reqBody.Encoding == "" {
			reqBody.Encoding = EncodingJSON
		}
		token = "" // sent in the body, not the query
	}
	body, contentType := buildBody(reqBody, o.bound)

	u := overrideURL
	if u == "" {
		u = subst(o.req.URL, o.bound)
		q := url.Values{}
		for k, v := range o.req.Query {
			// A parameter that is one input with no value is not sent: an optional input nothing
			// supplied is absent from the request, never present and blank.
			if name := wholeParam(v); name != "" && str(o.bound[name]) == "" {
				continue
			}
			q.Set(subst(k, o.bound), subst(v, o.bound))
		}
		verbatim := token != "" && o.req.Continuation.TokenParam != "" && o.req.Continuation.TokenEncoding == "none"
		if token != "" && o.req.Continuation.TokenParam != "" && !verbatim {
			q.Set(o.req.Continuation.TokenParam, token)
		}
		if verbatim {
			q.Del(o.req.Continuation.TokenParam)
		}
		encoded := q.Encode()
		if verbatim {
			if encoded != "" {
				encoded += "&"
			}
			encoded += url.QueryEscape(o.req.Continuation.TokenParam) + "=" + token
		}
		if encoded != "" {
			// A URL that already carries a query gets its parameters appended, not a second "?".
			// Every AWS Query-API operation is declared as "/?Action=…&Version=…", so joining with
			// "?" unconditionally produced a path the service reads as one long parameter.
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u += sep + encoded
		}
	}

	// Before templated headers or transforms attach credentials or sign.
	if err := requestpolicy.CheckDestination(ctx, u); err != nil {
		return 0, nil, u, err
	}
	header := http.Header{}
	for k, v := range o.req.Headers {
		header.Set(subst(k, o.bound), subst(v, o.bound))
	}
	if headerToken != "" {
		header.Set(o.req.Continuation.TokenParam, headerToken)
	}
	if contentType != "" && header.Get("Content-Type") == "" {
		header.Set("Content-Type", contentType)
	}

	var rec facade.Record = NewRequestRecord(subst(o.req.Method, o.bound), u, header, body)
	for _, t := range o.reqT {
		if t == nil {
			continue
		}
		if _, dispatch := t.(facade.RequestAuthenticator); dispatch {
			continue
		}
		next, err := t.Apply(rec) // rec is a Record, read by the transform as a Page
		if err != nil {
			return 0, nil, u, err
		}
		if next != nil {
			rec = next
		}
	}
	status, respBody, err := o.send(ctx, rec)
	return status, respBody, u, err
}

// send performs a (possibly signed) request record, recovering from ephemeral failures per the
// run's shared RetryPolicy (retry.From(ctx); a no-op policy = no retry). A 2xx returns at once; a
// transport error or a >=400 status is handed to the policy, which decides whether to reattempt
// and staggers the wait. A status the policy declines to retry (e.g. 404) is returned to the
// caller unchanged, so downstream branching still sees it.
func (o *op) send(ctx context.Context, rec facade.Record) (int, []byte, error) {
	// Admission: hold one concurrency slot for this backend (keyed by host) across all attempts,
	// so concurrent requests to the same account/service are bounded. No admissions set = open.
	tok, err := admit.From(ctx).For(scopeOf(URL(rec))).Acquire(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer tok.Release()

	pol := retry.From(ctx)
	start := time.Now()
	var prev time.Duration
	_, query := CredentialNames(o.reqT...)
	for i := 0; ; i++ {
		status, body, header, err := o.sendOnce(ctx, rec)
		logWire(ctx, Method(rec), URL(rec), query, status, err, body)
		if err == nil && status < 400 {
			o.lastHeader = header
			return status, body, nil
		}
		wait, ok := pol.Recover(ctx, facade.Attempt{
			Index: i, Status: status, Err: err,
			RetryAfter: retryAfter(header), Elapsed: time.Since(start), PrevWait: prev,
		})
		if !ok {
			if err == nil && status >= 400 && o.req.Read && ignoredReadStatus(ctx, status, body) {
				return status, nil, errIgnoredRead
			}
			return status, body, err // give up: permanent, or no retry policy
		}
		prev = wait
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	}
}

// logWire records one attempt to the run's trace sink (io.Discard = silent): the request line and
// its outcome. Failures carry the response body, so a 403 is visible in the traffic log — not just
// on stderr as a bare error. Request bodies and headers are never logged (they carry the bearer /
// jwt-bearer assertion); credentials placed in the query are redacted from the URL.
func logWire(ctx context.Context, method, rawURL string, query []string, status int, err error, body []byte) {
	w := trace.Writer(ctx)
	if w == io.Discard {
		return
	}
	rawURL = RedactQuery(rawURL, query)
	switch {
	case err != nil:
		fmt.Fprintf(w, "http %s %s → transport error: %v\n", method, rawURL, err)
	case status >= 400:
		fmt.Fprintf(w, "http %s %s → %d %s\n", method, rawURL, status, string(body))
	default:
		fmt.Fprintf(w, "http %s %s → %d\n", method, rawURL, status)
	}
}

// Redacted stands in for a credential's value in diagnostics.
const Redacted = "[redacted]"

// CredentialNames gathers the header and query parameter names the transforms place credentials in.
func CredentialNames(ts ...facade.Transform) (headers, query []string) {
	for _, t := range ts {
		if p, ok := t.(facade.CredentialPlacer); ok {
			h, q := p.CredentialNames()
			headers, query = append(headers, h...), append(query, q...)
		}
	}
	return headers, query
}

// RedactQuery replaces the named query parameters' values, keeping the rest of the URL as sent.
func RedactQuery(rawURL string, names []string) string {
	if len(names) == 0 {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.RawQuery == "" {
		return rawURL
	}
	pairs := strings.Split(u.RawQuery, "&")
	for i, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		if name, err := url.QueryUnescape(key); err == nil && slices.Contains(names, name) {
			pairs[i] = key + "=" + Redacted
		}
	}
	u.RawQuery = strings.Join(pairs, "&")
	return u.String()
}

// redactURLError redacts the query credentials in the URL a transport error names.
func redactURLError(err error, query []string) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		failed.URL = RedactQuery(failed.URL, query)
	}
	return err
}

// sendOnce performs exactly one request and returns the status, body, and response header. Its
// errors name the URL with the query credentials redacted.
func (o *op) sendOnce(ctx context.Context, rec facade.Record) (int, []byte, http.Header, error) {
	client := checkRedirects(ctx, ClientFrom(ctx, o.client))
	ctx, cancel := requestContext(ctx, client)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, Method(rec), URL(rec), bytes.NewReader(ReqBody(rec)))
	if err != nil {
		return 0, nil, nil, err
	}
	for k, vs := range Header(rec) {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if err := facade.CheckTransport(ctx, "transport/http/"+req.URL.Host, req.Method); err != nil {
		return 0, nil, nil, err
	}
	for _, transform := range o.reqT {
		if auth, ok := transform.(facade.RequestAuthenticator); ok {
			if err := auth.Authenticate(ctx, req, ReqBody(rec)); err != nil {
				return 0, nil, nil, err
			}
		}
	}
	_, query := CredentialNames(o.reqT...)
	trace.Charge(ctx, 1, 0, 0)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, redactURLError(refusedDestination(err), query)
	}
	defer resp.Body.Close()
	payload, err := readBody(ctx, resp, RedactQuery(URL(rec), query))
	if err != nil {
		return 0, nil, resp.Header, err
	}
	trace.Charge(ctx, 0, uint64(len(payload)), 0)
	return resp.StatusCode, payload, resp.Header, nil
}

// scopeOf is the admission scope key for a request URL: its host (scheme+host), a provider-
// agnostic proxy for "the same backend" — all calls to one service endpoint share a limiter. The
// sdk can key more precisely (by account) later; host is the correct default here.
func scopeOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	return u.Scheme + "://" + u.Host
}

// retryAfter parses a Retry-After header (delta-seconds or HTTP-date) into a duration (0 if
// absent/unparseable). It is the server's own backpressure signal.
func retryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func buildBody(b Body, bound map[string]any) (body []byte, contentType string) {
	// A body supplied whole is sent as it stands, placeholders resolved. The caller has stated the
	// entire content, so composing one from named parameters would be second-guessing it.
	if len(b.Raw) > 0 {
		switch b.Encoding {
		case EncodingXML:
			// The whole body is a document in JSON; XML is how this call takes it.
			var doc map[string]any
			if err := decodeNumbers([]byte(subst(string(b.Raw), bound)), &doc); err != nil {
				return []byte(subst(string(b.Raw), bound)), "application/xml"
			}
			return xmlDoc(doc), "application/xml"
		case EncodingForm:
			return []byte(subst(string(b.Raw), bound)), "application/x-www-form-urlencoded"
		default:
			return []byte(subst(string(b.Raw), bound)), "application/json"
		}
	}
	switch b.Encoding {
	case EncodingForm:
		vals := url.Values{}
		for k, v := range b.Params {
			vals.Set(k, substAny(v, bound))
		}
		return []byte(vals.Encode()), "application/x-www-form-urlencoded"
	case EncodingJSON, EncodingXML:
		m := make(map[string]any, len(b.Params))
		for k, v := range b.Params {
			s, ok := v.(string)
			switch {
			case !ok:
				m[k] = v
			case wholeParam(s) != "":
				// A value that is one placeholder and nothing else takes the bound value as it is,
				// so a boolean or a number stays one in the JSON rather than becoming its text.
				m[k] = bound[wholeParam(s)]
			default:
				m[k] = subst(s, bound)
			}
		}
		if b.Encoding == EncodingXML {
			return xmlDoc(m), "application/xml"
		}
		bs, _ := json.Marshal(m)
		return bs, "application/json"
	default:
		return nil, ""
	}
}

// wholeParam is the name s consists of when s is exactly one placeholder, else "".
func wholeParam(s string) string {
	if m := reParam.FindStringSubmatchIndex(s); m != nil && m[0] == 0 && m[1] == len(s) {
		return s[m[2]:m[3]]
	}
	return ""
}

// IsPlaceholder reports whether s is exactly one {name} placeholder that substitution resolves.
func IsPlaceholder(s string) bool { return wholeParam(s) != "" }

// A parameter name may carry dots and hyphens: AWS's Query API indexes list parameters as
// Filter.1.Name, and a pattern of word characters alone leaves those placeholders unsubstituted and
// sends the template text as the value. Likewise statuses[] and $filter. Kept narrow: raw JSON
// bodies are substituted too.
var reParam = regexp.MustCompile(`\{([a-zA-Z0-9_.\[\]$-]+)\}`)

// subst replaces every {name} in s with the bound value (empty if absent).
func subst(s string, bound map[string]any) string {
	return reParam.ReplaceAllStringFunc(s, func(m string) string {
		return str(bound[m[1:len(m)-1]])
	})
}

func substAny(v any, bound map[string]any) string {
	if s, ok := v.(string); ok {
		return subst(s, bound)
	}
	return str(v)
}

// docValue reads a continuation path off the decoded response. The decoder is swappable: nil =
// JSON (the only encoding httpx knows unaided); otherwise the injected decode transform turns the
// raw body into an agnostic document (mxj/XML, or anything else) and the path is read off that.
// So JSON and XML differ only in the decoder — no encoding is welded into the continuation logic.
func (o *op) docValue(raw []byte, path string) string {
	selection, err := TokenSelection(path)
	if err != nil {
		return ""
	}
	// Documents write the path as JSONPath ("$.NextToken") or as a bare key; both mean the same.
	path = strings.TrimPrefix(strings.TrimPrefix(path, "$"), ".")
	if path == "" {
		return ""
	}
	var doc any
	if o.decode == nil {
		if decodeNumbers(raw, &doc) != nil {
			return JSONPath(raw, path)
		}
	} else {
		rec, err := o.decode.Apply(record.NewRecord(map[string]facade.Value{
			facade.AnonymousPayload: value.NewBytesValue(raw),
		}))
		if err != nil || rec == nil {
			return ""
		}
		var ok bool
		if doc, ok = rec.Doc(facade.AnonymousPayload); !ok {
			return ""
		}
	}
	if selection != nil {
		if values := selection.Values(doc); len(values) > 0 {
			return str(values[0])
		}
		return ""
	}
	// An XML reply is wrapped in elements naming the call (<ListXResponse><ListXResult>); the token
	// is beneath them. A single-key object is such a wrapper and is looked through.
	for range 3 {
		// A key may itself contain dots (@odata.nextLink): as a whole name first, then as a path.
		if m, ok := doc.(map[string]any); ok {
			if v, ok := m[path].(string); ok && v != "" {
				return v
			}
			// A protocol may case the echoed token differently from its parameter (EC2: NextToken
			// sent, nextToken returned).
			for k, raw := range m {
				if v, ok := raw.(string); ok && v != "" && strings.EqualFold(k, path) {
					return v
				}
			}
		}
		if v := DocPath(doc, path); v != "" {
			return v
		}
		m, ok := doc.(map[string]any)
		if !ok || len(m) != 1 {
			return ""
		}
		for _, inner := range m {
			doc = inner
		}
	}
	return ""
}

// TokenSelection parses a continuation path with a bracket selector ($[-1:].id,
// $.links[?(@.rel=="next")].href). A path without one is nil: docValue reads it as keys.
func TokenSelection(path string) (jsonpath.Selection, error) {
	if !strings.Contains(path, "[") {
		return nil, nil
	}
	return jsonpath.Parse(path)
}

// DocPath returns the string at a dotted path in an agnostic document tree ("" if
// missing/non-scalar). Encoding-agnostic: works on whatever a decode transform produced. A
// segment landing on a list (e.g. mxj's repeated elements) descends its first element, so a
// single-occurrence XML element reads the same whether the decoder yields a map or a 1-list.
func DocPath(doc any, path string) string {
	m := doc
	for _, seg := range strings.Split(path, ".") {
		if arr, ok := m.([]any); ok {
			if len(arr) == 0 {
				return ""
			}
			m = arr[0]
		}
		obj, ok := m.(map[string]any)
		if !ok {
			return ""
		}
		m = obj[seg]
	}
	if arr, ok := m.([]any); ok {
		if len(arr) == 0 {
			return ""
		}
		m = arr[0]
	}
	return str(m)
}

// JSONPath returns the string at a dotted path in a JSON body ("" if missing/non-scalar). It is
// DocPath over a JSON decode — the built-in default decoder.
func JSONPath(body []byte, path string) string {
	if path == "" {
		return ""
	}
	var m any
	if err := decodeNumbers(body, &m); err != nil {
		return ""
	}
	return DocPath(m, path)
}

// decodeNumbers is json.Unmarshal keeping each number as the text it was written as, so a 64-bit
// value — an id, a page token — is not rounded through a float64 nor written back in exponent form.
func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}

func emit(ctx context.Context, buf facade.Buffer, status int, body []byte, reqURL string) error {
	rec := record.NewRecord(map[string]facade.Value{
		KeyStatus:               value.NewBytesValue([]byte(strconv.Itoa(status))),
		KeyURL:                  value.NewBytesValue([]byte(reqURL)),
		facade.AnonymousPayload: value.NewBytesValue(body),
	})
	if err := buf.Append(ctx, rec); err != nil {
		if errors.Is(err, buffer.ErrAllReadersClosed) {
			return nil
		}
		return err
	}
	return nil
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}
