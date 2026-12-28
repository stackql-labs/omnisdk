package omnisdk_test

import (
	"context"
	"errors"
	"fmt"
	sdk "github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type injectedFactory struct{ base sdk.ClientContextFactory }
type injectedCall struct{ sdk.ClientContext }

func (f injectedFactory) NewCall(ctx context.Context, b sdk.CallBinding, aliases ...string) (sdk.ClientContext, error) {
	c, e := f.base.NewCall(ctx, b, aliases...)
	if e != nil {
		return nil, e
	}
	return injectedCall{c}, nil
}
func fixtureBinding(tenant string) sdk.CallBinding {
	return sdk.CallBinding{Issuer: "example", Tenant: tenant, Subject: "reader", Method: "verified", BindingRevision: "one", PolicyRevision: "one"}
}
func TestClientContextBindAdmission(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprint(custom), func(t *testing.T) {
			const queries, width, limit = 100, 16, 32
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Limits: sdk.ClientLimits{Host: limit}})
			if custom {
				f = injectedFactory{f}
			}
			var active, peak, completed atomic.Int32
			full := make(chan struct{})
			var release sync.Once
			source, err := sdk.NewRelation("local.source", nil, map[string]sdk.ColumnType{"id": {Type: "string"}}, func(context.Context, map[string]any) (sdk.Rows, error) {
				rows := make([]sdk.Row, width)
				for i := range rows {
					rows[i] = sdk.Row{"id": fmt.Sprint(i)}
				}
				return &handleRows{rows: rows}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			detail, err := sdk.NewRelation("local.detail", []sdk.Param{{Name: "owner", Required: true}}, map[string]sdk.ColumnType{"id": {Type: "string"}}, func(ctx context.Context, in map[string]any) (sdk.Rows, error) {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				if n >= limit {
					release.Do(func() { close(full) })
				}
				select {
				case <-full:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				completed.Add(1)
				return &handleRows{rows: []sdk.Row{{"id": in["owner"]}}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			q, err := query.New([]query.Join{query.NewJoin(query.NewResource("s", source.Address()), query.Base), query.NewJoin(query.NewResource("d", detail.Address()), query.Inner, query.NewCompare(query.Eq, query.NewColumn("d", "owner"), query.NewColumn("s", "id")))}, nil, []query.Output{query.NewOutput("id", query.NewColumn("d", "id"))})
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			runs := map[string]bool{}
			for i := range queries {
				c, err := f.NewCall(ctx, fixtureBinding(fmt.Sprint(i%5)))
				if err != nil {
					t.Fatal(err)
				}
				if runs[c.Scope().RunID()] {
					t.Fatal("duplicate run")
				}
				runs[c.Scope().RunID()] = true
				res, err := sdk.Resolve(c, q, map[string]sdk.Table{"s": source, "d": detail})
				if err != nil {
					t.Fatal(err)
				}
				p, err := sdk.NewGraphQuery(c, "unused", res.Graph(), sdk.Args{Params: res.Params(), Tuning: sdk.Tuning{Parallelism: width}, Relations: map[string]sdk.Relation{source.Address(): source, detail.Address(): detail}})
				if err != nil {
					t.Fatal(err)
				}
				wg.Go(func() {
					defer c.Close()
					<-start
					rows, e := p.Open(c)
					if e != nil {
						t.Error(e)
						return
					}
					defer rows.Close()
					count := 0
					for rows.Next() {
						count++
					}
					if count != width || rows.Err() != nil {
						t.Errorf("rows %d: %v", count, rows.Err())
					}
				})
			}
			close(start)
			wg.Wait()
			t.Logf("%d queries, %d lookups, peak %d, active after close %d", queries, completed.Load(), peak.Load(), active.Load())
			if peak.Load() != limit || active.Load() != 0 || completed.Load() != queries*width {
				t.Fail()
			}
		})
	}
}
func TestClientContextDomains(t *testing.T) {
	for _, custom := range []bool{false, true} {
		f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Limits: sdk.ClientLimits{Host: 3, Tenant: 1, Provider: 1, Requests: 2, Bytes: 20}})
		if custom {
			f = injectedFactory{f}
		}
		newCall := func(tenant string) sdk.ClientContext {
			c, e := f.NewCall(t.Context(), fixtureBinding(tenant))
			if e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { c.Close() })
			return c
		}
		a, b, other := newCall("a"), newCall("b"), newCall("a")
		d := sdk.Demand{Provider: "shared", Attempt: true, Bytes: 10}
		token, e := a.Acquire(t.Context(), d)
		if e != nil {
			t.Fatal(e)
		}
		wait := func(c sdk.ClientContext, d sdk.Demand) {
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
			defer stop()
			if grant, err := c.Acquire(ctx, d); !errors.Is(err, context.DeadlineExceeded) {
				if grant != nil {
					grant.Release()
				}
				t.Fatalf("expected blocked admission, got %v", err)
			}
		}
		wait(other, sdk.Demand{Provider: "other"})
		wait(b, d)
		wait(b, sdk.Demand{Bytes: 11})
		next, e := b.Acquire(t.Context(), sdk.Demand{Provider: "other", Bytes: 10})
		if e != nil {
			t.Fatal(e)
		}
		next.Release()
		done := make(chan error, 1)
		go func() { _, err := other.Acquire(context.Background(), d); done <- err }()
		other.Close()
		if !errors.Is(<-done, context.Canceled) {
			t.Fatal("queued call survived close")
		}
		token.Release()
		token.Release()
		next, e = a.Acquire(t.Context(), d)
		if e != nil {
			t.Fatal(e)
		}
		next.Release()
		if _, err := a.Acquire(t.Context(), d); !errors.Is(err, sdk.ErrClientLimit) {
			t.Fatal("retry escaped request budget", err)
		}
		p, err := sdk.Prepare(a, "", sdk.Recover("x", "absent", "", "1"), sdk.NewLedger("collection", t.TempDir(), "run"), sdk.Args{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Open(b); !errors.Is(err, authorization.ErrDenied) {
			t.Fatal("foreign plan accepted", err)
		}
	}
}
func TestClientContextIdentity(t *testing.T) {
	f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true})
	for _, method := range []string{"local_os", "postgres_password", "scram", "mtls", "http", "mcp", "grpc"} {
		b := fixtureBinding("a")
		b.Method = method
		b.ApprovedClaims = map[string]any{"nested": map[string]any{"key": "safe"}}
		c, err := f.NewCall(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		i := c.Scope().Identity()
		i.Claims()["nested"].(map[string]any)["key"] = "changed"
		if i.AuthenticationMethod() != method || i.Claims()["nested"].(map[string]any)["key"] != "safe" {
			t.Fatal("identity snapshot changed")
		}
		c.Close()
		b.Expires = time.Now().Add(-time.Second)
		if _, err = f.NewCall(t.Context(), b); err == nil {
			t.Fatal("expired")
		}
		b.Expires = time.Time{}
		b.Effective = "other"
		if _, err = f.NewCall(t.Context(), b); err == nil {
			t.Fatal("delegated")
		}
	}
}
func TestClientContextTransportBudget(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprint("retry=", retry), func(t *testing.T) {
			start := time.Now()
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := attempts.Add(1)
				if retry && n == 1 {
					w.Header().Set("Retry-After", "1")
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				page := r.URL.Query().Get("page")
				if page == "" {
					page = "1"
				}
				fmt.Fprintf(w, `{"items":[{"id":"%s"}],"result_info":{"page":%s,"total_pages":3}}`, page, page)
			}))
			defer srv.Close()
			f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Limits: sdk.ClientLimits{Host: 1, Provider: 1, Requests: 2, Timeout: 5 * time.Second}})
			c, err := f.NewCall(t.Context(), fixtureBinding("a"))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			g, err := sdk.NewGraph([]sdk.Node{sdk.NewNode("n", "stackql_unstable_numbered.things.items", nil)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			p, err := sdk.NewGraphQuery(c, authRegistry, g, sdk.Args{Endpoint: srv.URL, Tuning: sdk.Tuning{RetryTries: 3}})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := p.Open(c)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
			}
			if retry && time.Since(start) < time.Second {
				t.Fatal("Retry-After bypassed")
			}
			if attempts.Load() != 2 || !errors.Is(rows.Err(), sdk.ErrClientLimit) {
				t.Fatalf("attempts %d, error %v", attempts.Load(), rows.Err())
			}
		})
	}
}
func TestClientContextAliasIsolation(t *testing.T) {
	var active, peak, requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); v > old && !peak.CompareAndSwap(old, v); old = peak.Load() {
		}
		requests.Add(1)
		time.Sleep(5 * time.Millisecond)
		if r.Header.Get("Authorization") != "Bearer "+r.URL.Query().Get("region") {
			t.Error("wrong caller credentials")
		}
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()
	registry := tenancyRegistry(t, srv.URL)
	f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Limits: sdk.ClientLimits{Host: 16, Provider: 1, Timeout: 5 * time.Second}})
	var wg sync.WaitGroup
	for i := range 12 {
		name := fmt.Sprintf("tenant%d", i)
		b := fixtureBinding(name)
		b.Providers.ProviderAliases = map[string]sdk.ProviderBinding{name: {Provider: "demo", Tenancy: "shared", Auth: &sdk.Auth{Type: "bearer", Credentials: name}, Params: map[string]string{"region": name}}}
		c, err := f.NewCall(t.Context(), b, name)
		if err != nil {
			t.Fatal(err)
		}
		b.Providers.ProviderAliases[name].Auth.Credentials = "rotated"
		wg.Go(func() {
			defer c.Close()
			p, err := sdk.NewSelectFromCatalog(c, registry, name+".things.items", sdk.Args{})
			if err != nil {
				t.Error(err)
				return
			}
			rows, err := p.Open(c)
			if err != nil {
				t.Error(err)
				return
			}
			defer rows.Close()
			for rows.Next() {
			}
			if err = rows.Err(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if requests.Load() != 12 || peak.Load() != 1 {
		t.Fatalf("requests %d, peak %d", requests.Load(), peak.Load())
	}
}
func TestClientContextSessionOwnership(t *testing.T) {
	f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true})
	a, err := f.NewCall(t.Context(), fixtureBinding("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := f.NewCall(t.Context(), fixtureBinding("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	session, err := sdk.NewClientSession(a, sdk.Args{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Snapshot(b); !errors.Is(err, authorization.ErrDenied) {
		t.Fatal(err)
	}
	if err = session.UnsetProvider(b, "x"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatal(err)
	}
}

func TestClientContextSharedCache(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprint(custom), func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"items":[{"name":"value%d"}]}`, hits.Add(1))
			}))
			defer server.Close()
			args, dir := cachedArgs(t, server.URL), cachedFixture(t)
			f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true})
			if custom {
				f = injectedFactory{f}
			}
			q, err := query.New([]query.Join{query.NewJoin(query.NewResource("i", cachedAddress), query.Base)}, nil, []query.Output{query.NewOutput("name", query.NewColumn("i", "name"))})
			if err != nil {
				t.Fatal(err)
			}
			run := func(b sdk.CallBinding, want string) {
				t.Helper()
				c, err := f.NewCall(t.Context(), b)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				table, err := sdk.DescribeTable(c, dir, cachedAddress)
				if err != nil {
					t.Fatal(err)
				}
				resolved, err := sdk.Resolve(c, q, map[string]sdk.Table{"i": table})
				if err != nil {
					t.Fatal(err)
				}
				plan, err := sdk.NewGraphQuery(c, dir, resolved.Graph(), args)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := plan.Open(c)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				if !rows.Next() || rows.Row()["name"] != want || rows.Next() || rows.Err() != nil {
					t.Fatalf("unexpected partition, requests %d, error %v", hits.Load(), rows.Err())
				}
			}
			a := fixtureBinding("a")
			run(a, "value1")
			run(fixtureBinding("b"), "value2")
			run(a, "value1")
			a.PolicyRevision = "two"
			run(a, "value3")
			a.BindingRevision = "rotated"
			run(a, "value4")
			a.Subject = "another"
			run(a, "value5")
		})
	}
}

func TestClientContextRecheckBeforeNextPage(t *testing.T) {
	var revoked atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		revoked.Store(true)
		fmt.Fprint(w, `{"items":[{"id":"1"}],"result_info":{"page":1,"total_pages":3}}`)
	}))
	defer srv.Close()
	f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Validate: func(ctx context.Context, _ sdk.CallScope) error {
		if revoked.Load() {
			return authorization.ErrDenied
		}
		return ctx.Err()
	}, Limits: sdk.ClientLimits{Host: 1, Timeout: 5 * time.Second}})
	c, err := f.NewCall(t.Context(), fixtureBinding("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	g, err := sdk.NewGraph([]sdk.Node{sdk.NewNode("n", "stackql_unstable_numbered.things.items", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := sdk.NewGraphQuery(c, authRegistry, g, sdk.Args{Endpoint: srv.URL, Tuning: sdk.Tuning{RetryTries: 1}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := p.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if hits.Load() != 1 || !errors.Is(rows.Err(), authorization.ErrDenied) {
		t.Fatalf("hits %d, error %v", hits.Load(), rows.Err())
	}
}

func TestClientContextProviderSpacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 60 * time.Millisecond
		f := sdk.NewClientContextFactory(sdk.ClientOptions{TrustedLocal: true, Limits: sdk.ClientLimits{ProviderInterval: delay, Requests: 2}})
		a, err := f.NewCall(t.Context(), fixtureBinding("a"))
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		b, err := f.NewCall(t.Context(), fixtureBinding("b"))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		d := sdk.Demand{Provider: "shared", Attempt: true}
		start := time.Now()
		r, err := a.Acquire(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		r.(interface{ Backoff(time.Duration) }).Backoff(2 * delay)
		r.Release()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		if v, e := b.Acquire(ctx, d); e == nil {
			v.Release()
			t.Fatal("bypassed backoff")
		} else if !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal(e)
		}
		v, e := b.Acquire(t.Context(), sdk.Demand{Provider: "other", Attempt: true})
		if e != nil {
			t.Fatal(e)
		}
		v.Release()
		v, e = b.Acquire(t.Context(), d)
		if e != nil {
			t.Fatal(e)
		}
		v.Release()
		if time.Since(start) < 2*delay {
			t.Fatal("backoff violated")
		}
		v, e = a.Acquire(t.Context(), d)
		if e != nil {
			t.Fatal(e)
		}
		v.Release()
		if time.Since(start) < 3*delay {
			t.Fatal("interval violated")
		}
	})
}
