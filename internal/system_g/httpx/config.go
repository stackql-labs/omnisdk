// Package httpx is the generic, config-driven HTTP exchange. Every HTTP exchange is a data
// instance of a finite vocabulary (Request/Body/Continuation) — not bespoke code per exchange.
// String fields are templates: {name} is substituted from the bound input row. Auth is not part
// of the config: it composes as a sign transform (bearer is just a templated header).
package httpx

import "time"

// Encoding of a request body.
type Encoding string

const (
	EncodingNone Encoding = "none"
	EncodingForm Encoding = "form" // application/x-www-form-urlencoded
	EncodingJSON Encoding = "json" // application/json
	// EncodingXML writes the body as XML: each key an element, a map its children, a list one element
	// per member under the list's own key — {"TagSet":{"Tag":[a,b]}} is <TagSet><Tag>a</Tag><Tag>b</Tag></TagSet>.
	EncodingXML Encoding = "xml" // application/xml
)

// ContinuationKind selects how multi-response calls are driven.
type ContinuationKind string

const (
	ContNone       ContinuationKind = "none"
	ContPaginate   ContinuationKind = "paginate"    // re-request with a next-token query param until absent
	ContPageNumber ContinuationKind = "page_number" // increment current page until total pages
	ContPoll       ContinuationKind = "poll"        // re-request until a status field reaches DoneValue
	ContFollow     ContinuationKind = "follow"      // follow an absolute next-link URL until absent (Azure nextLink)
	ContLink       ContinuationKind = "link"        // follow a response header's rel="next" URL until absent (RFC 8288 Link)
)

// Body is the request body: an encoding and templated params (string values are substituted;
// non-string values pass through, so JSON bodies can carry bools/numbers).
type Body struct {
	Encoding Encoding
	Params   map[string]any
	// Raw is a body supplied whole, for a call whose content is the caller's document rather than a
	// set of named parameters. It wins over Params: a caller that has stated the whole body has said
	// everything about it.
	Raw []byte
}

// Continuation drives multi-response calls. Paths are dotted paths into the decoded response.
type Continuation struct {
	Kind ContinuationKind

	// paginate: read NextTokenPath from each response; if present, re-request sending it as
	// query/body param TokenParam, until absent.
	NextTokenPath  string
	TerminatorPath string
	TokenParam     string
	// TokenEncoding "none" preserves the token's bytes in the query string.
	TokenEncoding string
	// TokenInBody sends the token as a request-body field rather than a query parameter (AWS's JSON
	// protocols).
	TokenInBody bool
	// TokenInHeader sends the token as request header TokenParam.
	TokenInHeader bool
	// TokenFromHeader reads the next token verbatim from response header NextTokenPath.
	TokenFromHeader bool
	// LinkHeader names the header a link continuation reads; empty is "Link".
	LinkHeader string

	// poll: re-request (same URL) until the value at StatusPath equals DoneValue.
	StatusPath  string
	DoneValue   string
	Interval    time.Duration
	MaxAttempts int
}

// Request fully describes one HTTP exchange as data. Every string is a {name} template.
type Request struct {
	// Read marks an operation that has no mutation or authentication effects.
	Read         bool
	Method       string
	URL          string
	Query        map[string]string
	Headers      map[string]string
	Body         Body
	Continuation Continuation
}
