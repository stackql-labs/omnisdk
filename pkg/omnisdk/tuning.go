package omnisdk

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/admit"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/plan"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
	"github.com/stackql-labs/omnisdk/internal/system_g/retry"
	"github.com/stackql-labs/omnisdk/pkg/docparse/aot"
)

// DefaultRequestTimeout is the fallback deadline for a request and its response.
const DefaultRequestTimeout = httpx.DefaultRequestTimeout

// ProviderTuning overrides request settings for one provider.
// Zero fields inherit the global Tuning value, then library defaults. Whole-run
// budgets (Timeout, Limit, Parallelism, buffering) stay global.
type ProviderTuning struct {
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// PageLimit inherits when zero; negative explicitly removes a global cap.
	PageLimit int `json:"page_limit,omitempty"`
	// MaxResponseBytes inherits when zero; negative explicitly removes a global cap.
	MaxResponseBytes int64 `json:"max_response_bytes,omitempty"`
	// ProxyPort replaces the port on the proxy selected by the HTTP transport.
	// Zero inherits; -1 uses the transport's original proxy port.
	ProxyPort int `json:"proxy_port,omitempty"`
	// RequestTimeout uses a negative duration to explicitly disable its deadline.
	RequestTimeout time.Duration `json:"request_timeout,omitempty"`
	// RetryTries, RetryRate and MaxPerHost configure HTTP retries and admission,
	// with the same meaning as their global Tuning counterparts.
	RetryTries int     `json:"retry_tries,omitempty"`
	RetryRate  float64 `json:"retry_rate,omitempty"`
	MaxPerHost int     `json:"max_per_host,omitempty"`
}

type providerPlan struct {
	plan.Plan
	provider string
}

func (p providerPlan) Exchanges() []plan.ExchangeSpec {
	specs := p.Plan.Exchanges()
	out := make([]plan.ExchangeSpec, len(specs))
	for i, spec := range specs {
		var permissions []facade.Permission
		if p.provider != "" && spec.Name() != "" {
			permissions = []facade.Permission{{Resource: "native/" + p.provider + "/" + spec.Name(), Action: "execute"}, {Resource: "credential/" + p.provider, Action: "use"}}
		}
		out[i] = plan.WithAccess(providerExchange{ExchangeSpec: spec, provider: p.provider}, false, permissions...)
	}
	return out
}

type providerExchange struct {
	plan.ExchangeSpec
	provider string
}

func (s providerExchange) Make(bound map[string]any) facade.Operator {
	return providerOperator{Operator: s.ExchangeSpec.Make(bound), provider: s.provider}
}

type providerOperator struct {
	facade.Operator
	provider string
}

func (o providerOperator) Open(ctx context.Context) facade.Records {
	return o.Operator.Open(requestpolicy.ForProvider(ctx, o.provider))
}

type providerPolicy struct {
	pageLimit        int
	maxResponseBytes int64
	proxy            *httpx.ProxyPort
	timeout          time.Duration
	retry            facade.RetryPolicy
	admissions       facade.Admissions
}

type providerPolicies struct {
	tuning       Tuning
	byProvider   map[string]ProviderTuning
	scopeTuning  map[string]ProviderTuning
	destinations facade.CredentialDestinationPolicy
	mu           sync.Mutex
	policies     map[string]providerPolicy
}

func newProviderPolicies(args Args) facade.RequestPolicy {
	if args.sharedPolicies != nil {
		return args.sharedPolicies
	}
	scopes := map[string]ProviderTuning{}
	for _, binding := range args.ProviderAliases {
		scopes[scopeName(binding.Provider, binding.Tenancy)] = binding.Tuning
	}
	return &providerPolicies{tuning: args.Tuning, byProvider: maps.Clone(args.TuningByProvider), scopeTuning: scopes,
		destinations: args.CredentialDestinations, policies: map[string]providerPolicy{}}
}

func (p *providerPolicies) ForProvider(ctx context.Context, name string) context.Context {
	name = strings.TrimPrefix(name, aot.DefaultProviderPrefix)
	p.mu.Lock()
	policy, ok := p.policies[name]
	if !ok {
		t := p.tuning
		o, found := p.byProvider[aot.DefaultProviderPrefix+name]
		if !found {
			o = p.byProvider[name]
		}
		provider, _, scoped := strings.Cut(name, "\x00")
		if scoped {
			o, found = p.byProvider[aot.DefaultProviderPrefix+provider]
			if !found {
				o = p.byProvider[provider]
			}
			o = mergeProviderTuning(o, p.scopeTuning[name])
		}
		if o.RequestTimeout != 0 {
			t.RequestTimeout = o.RequestTimeout
		}
		if o.PageLimit != 0 {
			t.PageLimit = o.PageLimit
		}
		if o.MaxResponseBytes != 0 {
			t.MaxResponseBytes = o.MaxResponseBytes
		}
		if o.RetryTries != 0 {
			t.RetryTries = o.RetryTries
		}
		if o.RetryRate != 0 {
			t.RetryRate = o.RetryRate
		}
		if o.MaxPerHost != 0 {
			t.MaxPerHost = o.MaxPerHost
		}
		policy = providerPolicy{timeout: t.RequestTimeout, pageLimit: t.PageLimit, maxResponseBytes: t.MaxResponseBytes,
			proxy: httpx.NewProxyPort(o.ProxyPort),
			retry: retry.New(retry.Config{
				Tries:    orInt(t.RetryTries, 4),
				Backoff:  retry.NewDecorrelatedJitter(250*time.Millisecond, 30*time.Second),
				Governor: retry.NewRateGovernor(orFloat(t.RetryRate, 20), 5),
			}),
			admissions: admit.PerScope(orInt(t.MaxPerHost, 8)),
		}
		maximum := o.MaxConcurrent
		if maximum == 0 && scoped {
			maximum = orInt(t.MaxPerHost, 8)
		}
		if maximum > 0 {
			policy.admissions = scopedAdmissions{inner: policy.admissions, total: admit.NewSemaphore(maximum)}
		}
		p.policies[name] = policy
	}
	p.mu.Unlock()
	ctx = httpx.WithRequestTimeout(ctx, policy.timeout)
	ctx = httpx.WithPageLimit(ctx, policy.pageLimit)
	ctx = httpx.WithMaxResponseBytes(ctx, policy.maxResponseBytes)
	ctx = httpx.WithProxyPort(ctx, policy.proxy)
	ctx = retry.WithPolicy(ctx, policy.retry)
	provider, _, _ := strings.Cut(name, "\x00")
	ctx = requestpolicy.WithCredentialDestinations(ctx, provider, p.destinations)
	return admit.WithAdmissions(ctx, policy.admissions)
}

func mergeProviderTuning(base, override ProviderTuning) ProviderTuning {
	if override.MaxConcurrent != 0 {
		base.MaxConcurrent = override.MaxConcurrent
	}
	if override.RequestTimeout != 0 {
		base.RequestTimeout = override.RequestTimeout
	}
	if override.PageLimit != 0 {
		base.PageLimit = override.PageLimit
	}
	if override.MaxResponseBytes != 0 {
		base.MaxResponseBytes = override.MaxResponseBytes
	}
	if override.ProxyPort != 0 {
		base.ProxyPort = override.ProxyPort
	}
	if override.RetryTries != 0 {
		base.RetryTries = override.RetryTries
	}
	if override.RetryRate != 0 {
		base.RetryRate = override.RetryRate
	}
	if override.MaxPerHost != 0 {
		base.MaxPerHost = override.MaxPerHost
	}
	return base
}

type scopedAdmissions struct {
	inner facade.Admissions
	total facade.Limiter
}

func (a scopedAdmissions) For(key string) facade.Limiter {
	return joinedLimiter{a.total, a.inner.For(key)}
}

type joinedLimiter struct{ total, host facade.Limiter }

func (l joinedLimiter) Acquire(ctx context.Context) (facade.Token, error) {
	first, err := l.total.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	second, err := l.host.Acquire(ctx)
	if err != nil {
		first.Release()
		return nil, err
	}
	return joinedToken{first, second}, nil
}

type joinedToken struct{ first, second facade.Token }

func (t joinedToken) Release() { t.second.Release(); t.first.Release() }
