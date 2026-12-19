package docx

import (
	"bytes"
	"fmt"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/record"
	"github.com/stackql-labs/omnisdk/internal/system_g/value"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// redactedHeaders carry credentials whichever auth method is configured.
var redactedHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "X-Amz-Security-Token"}

// requestObservation reports each request; headers and query name the auth method's credentials.
type requestObservation struct {
	observer       facade.HTTPObserver
	headers, query []string
}

func newRequestObservation(observer facade.HTTPObserver, reqT []facade.Transform) requestObservation {
	headers, query := httpx.CredentialNames(reqT...)
	return requestObservation{observer: observer, headers: append(headers, redactedHeaders...), query: query}
}

func (o requestObservation) Apply(page facade.Page) (facade.Record, error) {
	method, url, header, body := httpx.Method(page), httpx.URL(page), httpx.Header(page), httpx.ReqBody(page)
	o.observer.HTTPRequest(method, httpx.RedactQuery(url, o.query), bytes.Clone(body))
	if h, ok := o.observer.(facade.HTTPRequestHeaderObserver); ok {
		h.HTTPRequestHeader(o.redact(header))
	}
	return httpx.NewRequestRecord(method, url, header, body), nil
}

func (o requestObservation) redact(header http.Header) http.Header {
	out := header.Clone()
	for name, values := range out {
		if slices.ContainsFunc(o.headers, func(n string) bool { return strings.EqualFold(n, name) }) {
			for i := range values {
				values[i] = httpx.Redacted
			}
		}
	}
	return out
}

type responseObservation struct{ observer facade.HTTPObserver }

func (o responseObservation) Apply(page facade.Page) (facade.Record, error) {
	status := page.Bytes(httpx.KeyStatus)
	code, _ := strconv.Atoi(string(status))
	body := page.Bytes(facade.AnonymousPayload)
	o.observer.HTTPResponse(code, bytes.Clone(body))
	return record.NewRecord(map[string]facade.Value{httpx.KeyStatus: value.NewBytesValue(status), httpx.KeyURL: value.NewBytesValue(page.Bytes(httpx.KeyURL)), facade.AnonymousPayload: value.NewBytesValue(body)}), nil
}

type rowsObservation struct{ observer facade.HTTPObserver }

func (o rowsObservation) Apply(page facade.Page) (facade.Record, error) {
	doc, _ := page.Doc(facade.AnonymousPayload)
	o.observer.HTTPRows(doc)
	return record.NewRecord(map[string]facade.Value{facade.AnonymousPayload: value.NewDocValue(doc)}), nil
}

type responseDecodeDiagnostic struct{ facade.Transform }

func (d responseDecodeDiagnostic) Apply(page facade.Page) (facade.Record, error) {
	result, err := d.Transform.Apply(page)
	if err != nil {
		return nil, fmt.Errorf("error processing response: %w", err)
	}
	return result, nil
}
