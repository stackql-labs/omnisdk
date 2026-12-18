package stackqldoc

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
	"github.com/stackql/stackql-provider-registry/signing/pqsig"
)

// Option configures how a bundle is resolved.
type Option func(*settings)

type settings struct {
	prefix   string
	docs     DocCache
	docKey   string
	verifier pqsig.Verifier
	verify   bool
}

// WithVerifier authenticates every provider and service document before parsing.
// Passing nil is an error, not a request to disable verification.
func WithVerifier(v pqsig.Verifier) Option {
	return func(s *settings) { s.verifier, s.verify = v, true }
}

// DocCache holds parsed service documents across catalogs. A parsed document is read-only, so one
// entry serves every concurrent reader.
type DocCache interface {
	Get(key string) (Doc, bool)
	Put(key string, d Doc, cost int64)
}

// WithDocCache keeps parsed documents in c, keyed under root — the directory the documents are
// read from. Two views of a registry are two roots, so a client's patched documents never serve
// another client. A document's key includes its size and modification time, so a rewritten file is
// parsed afresh.
func WithDocCache(c DocCache, root string) Option {
	return func(s *settings) { s.docs, s.docKey = c, root }
}

// underKey places a catalog's documents beneath its directory within the cache's root.
func underKey(dir string) Option {
	return func(s *settings) { s.docKey = path.Join(s.docKey, dir) }
}

// docCost estimates a parsed document's footprint from its source size: decoded YAML carries
// several times its text in node and map overhead.
const docCost = 4

// WithProviderPrefix sets the namespace document-derived addresses live under. Empty means none — a
// caller that treats the documents as authoritative can drop it deliberately, which is different from
// forgetting it was there.
func WithProviderPrefix(prefix string) Option {
	return func(s *settings) { s.prefix = prefix }
}

func resolveSettings(opts []Option) settings {
	s := settings{prefix: aot.DefaultProviderPrefix}
	for _, o := range opts {
		o(&s)
	}
	if s.verify {
		// A shared parse cache may contain documents read without verification, or
		// under a different trust store. Verified reads never use those entries.
		s.docs = nil
	}
	return s
}

func (s settings) readDocument(fsys fs.FS, file string) ([]byte, error) {
	if s.verify && s.verifier == nil {
		return nil, fmt.Errorf("stackqldoc: %s: nil document verifier", file)
	}
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, fmt.Errorf("stackqldoc: read %s: %w", file, err)
	}
	if s.verify {
		data, err = s.verifier.Verify(data)
		if err != nil {
			return nil, fmt.Errorf("stackqldoc: verify %s: %w", file, err)
		}
	}
	return data, nil
}

// Open resolves a provider bundle — provider.yaml plus the service documents beside it — into
// addressable exchanges. Service documents are parsed LAZILY: a provider lists hundreds and each is
// megabytes, so resolving an address must not cost the whole catalogue.
func Open(fsys fs.FS, opts ...Option) (aot.Catalog, error) {
	st := resolveSettings(opts)
	b, err := st.readDocument(fsys, "provider.yaml")
	if err != nil {
		return nil, fmt.Errorf("stackqldoc: open provider: %w", err)
	}
	p, err := ParseProvider(b)
	if err != nil {
		return nil, err
	}
	c := &catalog{fsys: fsys, provider: p, files: map[string]string{}, missing: map[string]string{},
		prefix: st.prefix, docs: st.docs, docKey: st.docKey, settings: st}
	// A provider lists every service it could offer; only those whose document is present here are
	// addressable. Which is which is a fact about the bundle, so it is settled once, up front.
	//
	// A provider may list one service several times, at several versions, and not every entry names a
	// document. An entry without one, or naming one that is absent, is skipped; where several have
	// documents, the one marked preferred wins, else the first. Settling by list order alone let an
	// entry with no document replace one with, and the catalog then tried to read the services
	// directory itself.
	preferredSet := map[string]bool{}
	for _, s := range p.Services() {
		reference := s.Ref()
		if split, ok := s.(interface{ ResourceRef() string }); ok && split.ResourceRef() != "" {
			reference = split.ResourceRef()
		}
		if reference == "" {
			continue
		}
		file, err := bundlePath(reference, "provider.yaml")
		if err != nil {
			return nil, err
		}
		if fi, err := fs.Stat(fsys, file); err != nil || !fi.Mode().IsRegular() {
			if _, have := c.files[s.Name()]; !have {
				c.missing[s.Name()] = file
			}
			continue
		}
		pref := false
		if ps, ok := s.(interface{ Preferred() bool }); ok {
			pref = ps.Preferred()
		}
		if _, have := c.files[s.Name()]; have && (!pref || preferredSet[s.Name()]) {
			continue
		}
		c.files[s.Name()] = file
		preferredSet[s.Name()] = pref
		delete(c.missing, s.Name())
	}
	return c, nil
}

// A catalog holds NO parsed documents itself. A query spans several services and several providers,
// so holding documents would make the working set the sum of every document touched instead of the
// exchanges actually needed. A document is parsed, its exchange resolved, and the document released;
// a resolved exchange is self-contained and never refers back to it. Where documents should outlive a
// query — parsing a large one costs more than a request — a DocCache holds them, under a budget it
// enforces, rather than every catalog holding its own.
type catalog struct {
	fsys     fs.FS
	provider aot.Provider
	settings settings

	prefix string // the namespace addresses live under

	docs   DocCache // parsed documents shared across catalogs; nil parses every time
	docKey string

	mu      sync.Mutex
	files   map[string]string // service → document path, for services actually present
	missing map[string]string // service → the document path the provider names but the bundle lacks
}

func (c *catalog) Provider() aot.Provider { return c.provider }

func (c *catalog) Services() []string {
	out := make([]string, 0, len(c.files))
	for name := range c.files {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (c *catalog) Resources(service string) ([]string, error) {
	doc, err := c.doc(service)
	if err != nil {
		return nil, err
	}
	return doc.Resources(), nil
}

func (c *catalog) Methods(service, resource string) ([]aot.Method, error) {
	doc, err := c.doc(service)
	if err != nil {
		return nil, err
	}
	return doc.Methods(resource)
}

func (c *catalog) Paths() []string {
	var out []string
	for _, svc := range c.Services() {
		// Parse and DISCARD. A sweep touches every service, and retaining them all defeats the point
		// of an on-demand catalog: the whole bundle parsed is ~65MB of live heap, carried forever for
		// a listing the caller asked for once. Only a service someone actually addresses stays
		// resident.
		doc, err := c.doc(svc)
		if err != nil {
			continue // a service whose document will not parse contributes no addresses
		}
		for _, res := range doc.Resources() {
			if _, err := doc.Select(res); err != nil {
				continue // no SELECT: nothing to address yet
			}
			out = append(out, c.address(svc, res))
		}
	}
	sort.Strings(out)
	return out
}

func (c *catalog) Operations(addr, verb string) ([]aot.AOTExchange, error) {
	_, svc, res, err := c.split(addr)
	if err != nil {
		return nil, err
	}
	doc, err := c.doc(svc)
	if err != nil {
		return nil, err
	}
	return doc.Verb(res, verb)
}

func (c *catalog) Operation(addr, method string) (aot.AOTExchange, bool, error) {
	_, svc, res, err := c.split(addr)
	if err != nil {
		return nil, false, err
	}
	doc, err := c.doc(svc)
	if err != nil {
		return nil, false, err
	}
	d, ok := doc.(*document)
	if !ok {
		return nil, false, nil
	}
	if _, declared := d.Components.Resources[res].Methods[method]; !declared {
		return nil, false, nil
	}
	ex, err := d.resolve(res, method, true)
	return ex, true, err
}

func (c *catalog) Exchange(addr string) (aot.AOTExchange, error) {
	prov, svc, res, err := c.split(addr)
	if err != nil {
		return nil, err
	}
	if prov != c.prefix+c.provider.Name() {
		return nil, fmt.Errorf("stackqldoc: address %q is not for provider %q", addr,
			c.prefix+c.provider.Name())
	}
	doc, err := c.doc(svc)
	if err != nil {
		return nil, err
	}
	return doc.Select(res)
}

// address is the dot-path for a resource: the document's own provider/service/resource, under the
// document-derived namespace.
func (c *catalog) Address(service, resource string) (string, bool) {
	doc, err := c.doc(service)
	if err != nil {
		return "", false
	}
	if !slices.Contains(doc.Resources(), resource) {
		return "", false
	}
	return c.address(service, resource), true
}

func (c *catalog) address(service, resource string) string {
	return c.prefix + c.provider.Name() + "." + service + "." + resource
}

// split parses an address against THIS catalog's provider. A provider name may contain dots
// (googleapis.com declares itself "google", but another may not), so the provider is matched by
// prefix rather than by counting segments.
func (c *catalog) split(addr string) (provider, service, resource string, err error) {
	full := c.prefix + c.provider.Name()
	rest, ok := strings.CutPrefix(addr, full+".")
	if !ok {
		return "", "", "", fmt.Errorf("stackqldoc: address %q is not for provider %q", addr, full)
	}
	service, resource, ok = strings.Cut(rest, ".")
	if !ok || service == "" || resource == "" {
		return "", "", "", fmt.Errorf("stackqldoc: address %q is not <provider>.<service>.<resource>", addr)
	}
	return full, service, resource, nil
}

// doc reads and parses a service document, retaining nothing. The caller keeps what it resolved, not
// what it was resolved from.
func (c *catalog) doc(service string) (Doc, error) {
	c.mu.Lock()
	file, ok := c.files[service]
	known := c.servicesLocked()
	c.mu.Unlock()
	if !ok {
		c.mu.Lock()
		absent, declared := c.missing[service]
		c.mu.Unlock()
		if declared {
			return nil, fmt.Errorf("stackqldoc: service %q names document %s, which is not in this bundle", service, absent)
		}
		return nil, fmt.Errorf("stackqldoc: service %q has no document in this bundle (have %d services)",
			service, len(known))
	}
	aliases := false
	if p, ok := c.provider.(*provider); ok {
		aliases = p.doc.Config.SnakeCaseAliases
	}
	var key string
	if c.docs != nil {
		if fi, err := fs.Stat(c.fsys, file); err == nil {
			key = fmt.Sprintf("%s/%s\x00%d\x00%d\x00%t", c.docKey, file, fi.Size(), fi.ModTime().UnixNano(), aliases)
			if d, ok := c.docs.Get(key); ok {
				return c.contextualDocument(d, service, file), nil
			}
		}
	}
	b, err := c.settings.readDocument(c.fsys, file)
	if err != nil {
		return nil, fmt.Errorf("stackqldoc: read %s: %w", file, err)
	}
	d, err := Parse(b)
	if err != nil {
		return nil, err
	}
	if parsed, ok := d.(*document); ok && c.provider != nil {
		parsed.source, parsed.resolver = file, bundleResolver{catalog: c}
		parsed.providerName = c.provider.Name()
		parsed.serviceName = service
		if p, ok := c.provider.(*provider); ok {
			parsed.snakeAliases = p.doc.Config.SnakeCaseAliases
			parsed.providerConfig = p.doc.Config
		}
	}
	if key != "" {
		c.docs.Put(key, d, int64(len(b))*docCost)
	}
	return d, nil
}

func (c *catalog) servicesLocked() []string {
	out := make([]string, 0, len(c.files))
	for name := range c.files {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// MissingDocuments are the services the provider names a document for that the bundle lacks, with
// the path it names. They are not addressable; an analyzer reports them.
func (c *catalog) MissingDocuments() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.missing))
	for k, v := range c.missing {
		out[k] = v
	}
	return out
}

func (c *catalog) ResourceNames(service string) (map[string]string, error) {
	doc, err := c.doc(service)
	if err != nil {
		return nil, err
	}
	named, ok := doc.(interface{ ResourceNames() map[string]string })
	if ok {
		return named.ResourceNames(), nil
	}
	names := make(map[string]string)
	for _, key := range doc.Resources() {
		names[key] = key
	}
	return names, nil
}

// Context belongs to the catalog, not a cached parse of unchanged service bytes.
func (c *catalog) contextualDocument(doc Doc, service, file string) Doc {
	parsed, ok := doc.(*document)
	if !ok {
		return doc
	}
	clone := *parsed
	clone.source, clone.resolver = file, bundleResolver{catalog: c}
	clone.providerName, clone.serviceName = c.provider.Name(), service
	if provider, ok := c.provider.(*provider); ok {
		clone.providerConfig = provider.doc.Config
		clone.snakeAliases = provider.doc.Config.SnakeCaseAliases
	}
	return &clone
}
