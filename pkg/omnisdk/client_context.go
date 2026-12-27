package omnisdk

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/stackql-labs/omnisdk/public/authentication"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/public/authorization"
)

type Identity = facade.CallIdentity
type CallScope = facade.CallScope
type Reservation = facade.Token
type ClientContextFactory interface {
	NewCall(context.Context, CallBinding, ...string) (ClientContext, error)
}
type ClientContext interface {
	context.Context
	Scope() CallScope
	Policies() Policies
	Acquire(context.Context, Demand) (Reservation, error)
	Close() error
}
type Policies interface {
	Providers() ProviderPolicy
	IAM() AccessPolicy
	Disclosure() DisclosurePolicy
	Resources() ResourcePolicy
	Coordination() CoordinationPolicy
	Observability() ObservabilityPolicy
}
type ProviderPolicy interface {
	Configure(CallScope, Args) (Args, error)
}
type AccessPolicy interface {
	Check(context.Context, CallScope) error
	Caller() authorization.Session
}
type DisclosurePolicy interface {
	Redaction() Redaction
	Destinations() CredentialDestinationPolicy
}
type ResourcePolicy interface{ Budget() PlanningBudget }
type CoordinationPolicy interface {
	AllowState(CallScope, string, string) error
}
type ObservabilityPolicy interface{ Observe(CallScope, string) }

// CallBinding is trusted host input. Never decode it from a query or request body.
type CallBinding struct {
	Subject, Tenant, Issuer, Method, Effective, BindingRevision, PolicyRevision string                `json:"-"`
	Expires                                                                     time.Time             `json:"-"`
	ApprovedClaims                                                              map[string]any        `json:"-"`
	Caller                                                                      authorization.Session `json:"-"`
	Providers                                                                   Args                  `json:"-"`
}
type Demand struct {
	Statement bool
	// Retained is a nonblocking byte charge held until the owning cursor releases its store.
	Retained bool
	Provider string
	Worker   bool
	Bytes    uint64
	Attempt  bool
}

// ClientLimits coordinates a factory's active statements, bind workers and transport
// attempts in separate pools. Requests counts attempts per call. Bytes
// accounts for encoded replay rows and index keys, not Go heap overhead.
// Zero disables a threshold.
type ClientLimits struct {
	// ProviderInterval spaces attempt starts within each shared quota domain.
	ProviderInterval                         time.Duration
	Host, Tenant, Principal, Provider, Queue int
	Requests, Bytes                          uint64
	Timeout                                  time.Duration
}
type ClientOptions struct {
	// LatchRoot shares collection leases across independent state directories.
	// Empty retains the original in-ledger registry.
	LatchRoot           string
	Redaction           Redaction
	Limits              ClientLimits
	Validate            func(context.Context, CallScope) error
	AuthorizeDelegation func(context.Context, CallScope) error
	Coordination        CoordinationPolicy
	Observer            ObservabilityPolicy
	// TrustedLocal permits application-owned provider options in Args.
	TrustedLocal bool
}
type factory struct {
	domain  string
	options ClientOptions
	mu      sync.Mutex
	active  map[bucket]int
	bytes   uint64
	waiting []*waiter
	next    map[string]time.Time
	wake    *time.Timer
	wakeAt  time.Time
}

func NewClientContextFactory(o ClientOptions) ClientContextFactory {
	return &factory{domain: rand.Text(), options: o, active: make(map[bucket]int)}
}

type scope struct {
	domain                                                           string
	subject, tenant, issuer, method, effective, run, binding, policy string
	expires                                                          time.Time
	claims                                                           []byte
}

func (s scope) Identity() Identity           { return s }
func (s scope) Principal() string            { return s.subject }
func (s scope) Tenant() string               { return s.tenant }
func (s scope) Issuer() string               { return s.issuer }
func (s scope) AuthenticationMethod() string { return s.method }
func (s scope) Claims() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(s.claims, &m)
	return m
}
func (s scope) ExpiresAt() time.Time       { return s.expires }
func (s scope) EffectivePrincipal() string { return s.effective }
func (s scope) RunID() string              { return s.run }
func (s scope) BindingRevision() string    { return s.binding }
func (s scope) PolicyRevision() string     { return s.policy }

type clientCall struct {
	context.Context
	cancel       context.CancelFunc
	f            *factory
	s            scope
	caller       authorization.Session
	args         Args
	requests     uint64
	requestLimit uint64
	once         sync.Once
	held         sync.WaitGroup
}

func (c *clientCall) Scope() CallScope                          { return c.s }
func (c *clientCall) Policies() Policies                        { return c }
func (c *clientCall) Providers() ProviderPolicy                 { return c }
func (c *clientCall) IAM() AccessPolicy                         { return c }
func (c *clientCall) Disclosure() DisclosurePolicy              { return c }
func (c *clientCall) Resources() ResourcePolicy                 { return c }
func (c *clientCall) Coordination() CoordinationPolicy          { return c }
func (c *clientCall) Observability() ObservabilityPolicy        { return c }
func (c *clientCall) Caller() authorization.Session             { return c.caller }
func (c *clientCall) Redaction() Redaction                      { return c.args.Redaction }
func (c *clientCall) Destinations() CredentialDestinationPolicy { return c.args.CredentialDestinations }
func (c *clientCall) Budget() PlanningBudget {
	l := c.f.options.Limits
	return PlanningBudget{MaxRequests: c.requestLimit, MaxPeakBytes: l.Bytes}
}
func (c *clientCall) AllowState(s CallScope, path, collection string) error {
	if p := c.f.options.Coordination; p != nil {
		return p.AllowState(s, path, collection)
	}
	if !c.f.options.TrustedLocal {
		return authorization.ErrDenied
	}
	return nil
}
func (c *clientCall) Observe(s CallScope, event string) {
	if o := c.f.options.Observer; o != nil {
		o.Observe(s, event)
	}
}
func (c *clientCall) Check(ctx context.Context, s CallScope) error {
	if err := c.Err(); err != nil {
		return err
	}
	if s.RunID() != c.s.run {
		return authorization.ErrDenied
	}
	if v := c.f.options.Validate; v != nil {
		return v(ctx, s)
	}
	return ctx.Err()
}
func (c *clientCall) Close() error {
	c.once.Do(func() {
		c.cancel()
		// Serialize cancellation with the last possible admission before waiting.
		c.f.mu.Lock()
		c.f.schedule()
		c.f.mu.Unlock()
		c.held.Wait()
		c.Observe(c.s, "close")
	})
	return nil
}
func (f *factory) NewCall(parent context.Context, b CallBinding, aliases ...string) (ClientContext, error) {
	if parent == nil || b.Subject == "" || b.Tenant == "" || b.Issuer == "" || b.Method == "" {
		return nil, authorization.ErrDenied
	}
	if b.Effective == "" {
		b.Effective = b.Subject
	}
	if b.Caller != nil && (b.Caller.Principal() == nil || b.Caller.Principal().ID() != b.Effective) {
		return nil, authorization.ErrDenied
	}
	if b.Caller == nil && !f.options.TrustedLocal {
		return nil, authorization.ErrDenied
	}

	if deadline, ok := b.Caller.(interface{ ExpiresAt() time.Time }); ok {
		expiry := deadline.ExpiresAt()
		if !expiry.IsZero() && (b.Expires.IsZero() || expiry.Before(b.Expires)) {
			b.Expires = expiry
		}
	}
	if !b.Expires.IsZero() && !time.Now().Before(b.Expires) {
		return nil, authorization.ErrDenied
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	l := f.options.Limits
	if l.Host < 0 || l.Tenant < 0 || l.Provider < 0 || l.Principal < 0 || l.Queue < 0 || l.Timeout < 0 || l.ProviderInterval < 0 {
		return nil, errors.New("invalid client limits")
	}
	claims, err := json.Marshal(b.ApprovedClaims)
	if err != nil {
		return nil, errors.New("invalid claims")
	}
	s := scope{f.domain, b.Subject, b.Tenant, b.Issuer, b.Method, b.Effective, rand.Text(), b.BindingRevision, b.PolicyRevision, b.Expires, claims}
	if s.binding == "" {
		s.binding = s.run
	}
	if s.policy == "" {
		s.policy = s.run
	}
	if b.Subject != b.Effective {
		if f.options.AuthorizeDelegation == nil || b.Caller == nil {
			return nil, authorization.ErrDenied
		}
		if err = f.options.AuthorizeDelegation(parent, s); err != nil {
			return nil, err
		}
	}
	if v := f.options.Validate; v != nil {
		if err = v(parent, s); err != nil {
			return nil, err
		}
	}
	for _, alias := range aliases {
		if _, ok := b.Providers.ProviderAliases[alias]; !ok {
			return nil, authorization.ErrDenied
		}
		if b.Caller != nil {
			if err = authorization.Check(b.Caller.Context(parent), "provider/"+alias, "use"); err != nil {
				return nil, err
			}
		}
	}
	a, err := copyClientArgs(b.Providers)
	if err != nil {
		return nil, err
	}
	if len(aliases) > 0 {
		m := map[string]ProviderBinding{}
		for _, k := range aliases {
			m[k] = a.ProviderAliases[k]
		}
		a.ProviderAliases = m
	}
	if f.options.Redaction != nil {
		a.Redaction = f.options.Redaction
	}
	if r, ok := b.Caller.(interface{ RequestLimit() uint64 }); ok && r.RequestLimit() > 0 && (l.Requests == 0 || r.RequestLimit() < l.Requests) {
		l.Requests = r.RequestLimit()
	}
	if fields, ok := b.Caller.(interface{ ProtectedField(string) bool }); ok {
		base := a.Redaction
		a.Redaction = redactFunc(func(column string, credential bool) bool {
			return credential || fields.ProtectedField(column) || (base != nil && base.Drop(column, credential))
		})
	}
	deadline := b.Expires
	if t := time.Now().Add(l.Timeout); l.Timeout > 0 && (deadline.IsZero() || t.Before(deadline)) {
		deadline = t
	}
	if b.Caller != nil {
		parent = b.Caller.Context(parent)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline.IsZero() {
		ctx, cancel = context.WithCancel(parent)
	} else {
		ctx, cancel = context.WithDeadline(parent, deadline)
	}
	c := &clientCall{requestLimit: l.Requests, Context: ctx, cancel: cancel, f: f, s: s, caller: b.Caller, args: a}
	c.Observe(s, "open")
	return c, nil
}

// LocalBinding is for an explicitly selected standalone process identity.
func LocalBinding() (CallBinding, error) {
	verifier, err := authentication.NewLocalOS("os")
	if err != nil {
		return CallBinding{}, err
	}
	u, err := verifier.Authenticate(context.Background(), authentication.Evidence{})
	if err != nil {
		return CallBinding{}, err
	}
	return CallBinding{Issuer: "os", Subject: u.Subject(), Tenant: u.Subject(), Method: "local_os"}, nil
}
func identityKey(s CallScope) string {
	i := s.Identity()
	raw, _ := json.Marshal([]string{i.Issuer(), i.Tenant(), i.Principal(), s.EffectivePrincipal()})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func scopeKey(s CallScope) string {
	var domain string
	if native, ok := s.(scope); ok {
		domain = native.domain
	}
	i := s.Identity()
	raw, _ := json.Marshal([]string{domain, i.Issuer(), i.Tenant(), i.Principal(), s.EffectivePrincipal(), s.BindingRevision(), s.PolicyRevision()})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func (c *clientCall) Configure(s CallScope, a Args) (Args, error) {
	if c.s.run != s.RunID() {
		return Args{}, authorization.ErrDenied
	}
	if c.args.ProviderAliases != nil || c.args.AuthByProvider != nil {
		b, err := copyClientArgs(c.args)
		if err != nil {
			return Args{}, err
		}
		a.ProviderAliases, a.AuthByProvider = b.ProviderAliases, b.AuthByProvider
		a.bindingVersion, a.sharedPolicies = b.bindingVersion, b.sharedPolicies
	}
	if !c.f.options.TrustedLocal {
		b, err := copyClientArgs(c.args)
		if err != nil {
			return Args{}, err
		}
		a.ProviderAliases, a.AuthByProvider, a.cred = b.ProviderAliases, b.AuthByProvider, b.cred
		a.TuningByProvider, a.sharedPolicies = b.TuningByProvider, b.sharedPolicies
		a.Endpoint, a.InsecureSkipTLSVerify = b.Endpoint, b.InsecureSkipTLSVerify
		a.Log, a.HTTPObserver, a.SiteObserver = b.Log, b.HTTPObserver, b.SiteObserver
		a.ReadCache, a.ReadCachePartition = b.ReadCache, b.ReadCachePartition
		a.Tuning = b.Tuning
		a.DocumentVerifier = b.DocumentVerifier
		a.awsRoleSources = b.awsRoleSources
		a.bindingVersion = b.bindingVersion
		a.Principal, a.RBAC = b.Principal, b.RBAC
		a.Redaction, a.CredentialDestinations = b.Redaction, b.CredentialDestinations
	}
	return a, nil
}
func validateCall(c ClientContext) error {
	if c == nil || c.Scope() == nil || c.Policies() == nil {
		return authorization.ErrDenied
	}
	if err := c.Err(); err != nil {
		return err
	}
	s, p := c.Scope(), c.Policies()
	i := s.Identity()
	if i == nil || i.Tenant() == "" || i.Principal() == "" || i.Issuer() == "" || i.AuthenticationMethod() == "" || s.EffectivePrincipal() == "" || s.RunID() == "" || s.PolicyRevision() == "" || s.BindingRevision() == "" || p.IAM() == nil || p.Resources() == nil || p.Providers() == nil || p.Disclosure() == nil || p.Coordination() == nil || p.Observability() == nil {
		return authorization.ErrDenied
	}
	if t := i.ExpiresAt(); !t.IsZero() && !time.Now().Before(t) {
		return authorization.ErrDenied
	}
	if a := p.IAM().Caller(); a != nil && (a.Principal() == nil || a.Principal().ID() != s.EffectivePrincipal()) {
		return authorization.ErrDenied
	}
	return p.IAM().Check(c, s)
}
func narrow(a, b uint64) uint64 {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}
func budget(c ClientContext, b PlanningBudget) PlanningBudget {
	l := c.Policies().Resources().Budget()
	b.MaxRequests = narrow(b.MaxRequests, l.MaxRequests)
	b.MaxPeakBytes = narrow(b.MaxPeakBytes, l.MaxPeakBytes)
	return b
}
func configureCall(c ClientContext, a Args) (Args, error) {
	if err := validateCall(c); err != nil {
		return Args{}, err
	}
	p := c.Policies()
	a, err := p.Providers().Configure(c.Scope(), a)
	if err != nil {
		return Args{}, err
	}
	if a.Caller != nil && p.IAM().Caller() == nil {
		return Args{}, authorization.ErrDenied
	}
	if a.Caller != nil && (a.Caller.Principal() == nil || a.Caller.Principal().ID() != c.Scope().EffectivePrincipal()) {
		return Args{}, authorization.ErrDenied
	}
	a.Caller = p.IAM().Caller()
	if a.RequireCaller && a.Caller == nil {
		return Args{}, authorization.ErrDenied
	}
	if d := p.Disclosure().Destinations(); d != nil {
		a.CredentialDestinations = d
	}
	if r := p.Disclosure().Redaction(); r != nil {
		a.Redaction = r
	}
	if a.Journal != nil {
		if err = p.Coordination().AllowState(c.Scope(), a.Journal.State, ""); err != nil {
			return Args{}, err
		}
	}
	a.SQLPlanning = budget(c, a.SQLPlanning)
	if a.ReadCache != nil && a.ReadCachePartition != "" {
		a.ReadCachePartition = scopeKey(c.Scope()) + "/" + a.ReadCachePartition
	}
	return a, nil
}

func (c *clientCall) LatchRoot() string { return c.f.options.LatchRoot }
