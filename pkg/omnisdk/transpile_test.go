package omnisdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

const (
	iamUsers            = "stackql_unstable_aws.iam.users"
	iamAttachedPolicies = "stackql_unstable_aws.iam.attached_user_policies"
)

/*
This file is a worked specification of what a SQL front end (stackql) must produce to run a
"simple" query — joins, functions and projections only — through the facade. It asserts the
MAPPING, not the network: whether the calls go out correctly is covered by projection_test.go.
*/

/*
The query:

	SELECT u.UserName, p.PolicyName
	FROM aws.iam.users u INNER JOIN aws.iam.attached_user_policies p ON p.UserName = u.UserName
	where region = 'us-east-1'
	;

The join is a REAL dependency, which is why it is the example: list_attached_user_policies
requires UserName, so the child cannot be listed at all without the parent. A pair that both
list flat (Google networks and subnetworks) would make the edge look optional, which is the
opposite of what a transpiler has to reason about.

Every clause lands in exactly one place, and the whole of it is three arguments to
NewGraphQuery: a directory, a Graph and Args. The graph is keyed by ALIAS, as the query is:
u and p are the identities, the addresses are what they run.
*/
func TestTranspileSimpleJoin(t *testing.T) {
	requireCorpus(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	// FROM and JOIN name the relations. Each table reference is one node: its alias and the address
	// it runs.
	nodes := []omnisdk.Node{
		omnisdk.NewNode("u", iamUsers, nil),
		omnisdk.NewNode("p", iamAttachedPolicies, nil),
	}

	// ON p.UserName = u.UserName becomes a β edge. It is DIRECTED, and here the direction is forced:
	// only users can be listed without the other, so users produces and the policies consume. `via`
	// turns the joined value into the parameter the API takes, and `provides` names it.
	join := omnisdk.NewWiring(
		"p",
		[]omnisdk.Inbound{omnisdk.NewInbound("u", "UserName", "user_name")},
		"golang_template_json_v0.1.0",
		`{"UserName":"{{ .user_name }}"}`,
		"UserName",
	)

	// The SELECT list becomes one projection per node. A computed column is a function call; a
	// column the join needs is retained even where the user never asked for it, because the
	// projection REPLACES the row and the edge reads it afterwards.
	usersSelect, err := omnisdk.NewProjection("u", []omnisdk.SelectColumn{
		omnisdk.NewSelectColumn("UserName", omnisdk.NewField("UserName")),
	})
	if err != nil {
		t.Fatalf("users projection: %v", err)
	}
	policiesSelect, err := omnisdk.NewProjection("p", []omnisdk.SelectColumn{
		omnisdk.NewSelectColumn("PolicyName", omnisdk.NewField("PolicyName")),
	})
	if err != nil {
		t.Fatalf("policies projection: %v", err)
	}

	g, err := omnisdk.NewGraphWithProjections(nodes, []omnisdk.Wiring{join},
		[]omnisdk.Projection{usersSelect, policiesSelect})
	if err != nil {
		t.Fatalf("graph: %v", err)
	}

	// The WHERE conjuncts the targets accept as request inputs are pushdown, and pushdown is exactly
	// Args.Params. This query has none beyond the scope the signing needs.
	args := omnisdk.Args{Params: map[string]string{"region": "us-east-1"}}

	// The mapping itself, clause by clause, asserted against the graph a transpiler would emit.
	var got []string
	for _, n := range g.Nodes() {
		got = append(got, n.Alias()+"="+n.Address())
	}
	if want := []string{"u=" + iamUsers, "p=" + iamAttachedPolicies}; !reflect.DeepEqual(got, want) {
		t.Errorf("FROM/JOIN -> nodes = %v, want %v", got, want)
	}

	ws := g.Wirings()
	if len(ws) != 1 {
		t.Fatalf("ON -> wirings = %d, want 1", len(ws))
	}
	w := ws[0]
	if w.To() != "p" {
		t.Errorf("the consumer is the side that cannot list alone; got %s", w.To())
	}
	in := w.Inbound()
	if len(in) != 1 || in[0].From() != "u" || in[0].Src() != "UserName" {
		t.Errorf("ON -> inbound = %#v", in)
	}
	if !reflect.DeepEqual(w.Provides(), []string{"UserName"}) {
		t.Errorf("via builds the consumer's parameter; provides = %v", w.Provides())
	}

	// One projection per node, carrying that relation's share of the select list.
	wantCols := map[string][]string{
		"u": {"UserName"},
		"p": {"PolicyName"},
	}
	for _, p := range g.Projections() {
		var got []string
		for _, c := range p.Columns() {
			got = append(got, c.Out())
		}
		if want := wantCols[p.Alias()]; !reflect.DeepEqual(got, want) {
			t.Errorf("SELECT -> %s columns = %v, want %v", p.Alias(), got, want)
		}
	}

	// Composition is the last assertion: an exchange whose required input nothing supplies, or an
	// edge onto a node the graph does not run, fails HERE — before a request is made.
	if _, err := omnisdk.NewGraphQuery(testClient(nil), corpus, g, args); err != nil {
		t.Fatalf("plan: %v", err)
	}
}

// withoutPolicies names a user the IAM stub reports no attached policies for; empty means none.
var withoutPolicies string

// iamStub answers ListUsers with alice and bob, and ListAttachedUserPolicies with one policy named
// after the user asked about — so the join is visible in the rows.
func iamStub(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		switch r.Form.Get("Action") {
		case "ListUsers":
			fmt.Fprint(w, `<ListUsersResponse><ListUsersResult><Users>`+
				`<member><UserName>alice</UserName><UserId>id-alice</UserId></member><member><UserName>bob</UserName><UserId>id-bob</UserId></member>`+
				`</Users></ListUsersResult></ListUsersResponse>`)
		case "CreateUser":
			if r.Form.Get("UserName") == "taken" {
				http.Error(w, "EntityAlreadyExists", http.StatusConflict)
				return
			}
			if r.Form.Get("UserName") == "fail" {
				http.Error(w, "internal", http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, `<CreateUserResponse><CreateUserResult><User><UserName>%s</UserName><Arn>arn:aws:iam::1:user/%s</Arn></User></CreateUserResult></CreateUserResponse>`,
				r.Form.Get("UserName"), r.Form.Get("UserName"))
		case "UpdateUser":
			fmt.Fprint(w, `<UpdateUserResponse><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></UpdateUserResponse>`)
		case "DeleteUser":
			fmt.Fprint(w, `<DeleteUserResponse><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></DeleteUserResponse>`)
		case "ListAccessKeys":
			if r.Form.Get("UserName") == withoutPolicies {
				fmt.Fprint(w, `<ListAccessKeysResponse><ListAccessKeysResult><AccessKeyMetadata/></ListAccessKeysResult></ListAccessKeysResponse>`)
				return
			}
			fmt.Fprintf(w, `<ListAccessKeysResponse><ListAccessKeysResult><AccessKeyMetadata>`+
				`<member><UserName>%s</UserName><AccessKeyId>key-%s</AccessKeyId><Status>Active</Status></member>`+
				`</AccessKeyMetadata></ListAccessKeysResult></ListAccessKeysResponse>`, r.Form.Get("UserName"), r.Form.Get("UserName"))
		case "GetAccessKeyLastUsed":
			if r.Form.Get("AccessKeyId") == "" {
				http.Error(w, "AccessKeyId is required", http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `<GetAccessKeyLastUsedResponse><GetAccessKeyLastUsedResult><UserName>x</UserName>`+
				`<AccessKeyLastUsed><ServiceName>s3</ServiceName></AccessKeyLastUsed></GetAccessKeyLastUsedResult></GetAccessKeyLastUsedResponse>`)
		case "GetUser":
			fmt.Fprintf(w, `<GetUserResponse><GetUserResult><User><UserName>%s</UserName></User></GetUserResult></GetUserResponse>`,
				r.Form.Get("UserName"))
		case "ListAttachedUserPolicies":
			if r.Form.Get("UserName") == withoutPolicies {
				fmt.Fprint(w, `<ListAttachedUserPoliciesResponse><ListAttachedUserPoliciesResult><AttachedPolicies/>`+
					`</ListAttachedUserPoliciesResult></ListAttachedUserPoliciesResponse>`)
				return
			}
			fmt.Fprintf(w, `<ListAttachedUserPoliciesResponse><ListAttachedUserPoliciesResult><AttachedPolicies>`+
				`<member><PolicyName>%s-policy</PolicyName></member>`+
				`</AttachedPolicies></ListAttachedUserPoliciesResult></ListAttachedUserPoliciesResponse>`, r.Form.Get("UserName"))
		default:
			http.Error(w, "unexpected action "+r.Form.Get("Action"), http.StatusBadRequest)
		}
	}))
}

/*
The real-world query, end to end:

		SELECT u.UserName, p.PolicyName
		FROM aws.iam.users u INNER JOIN aws.iam.attached_user_policies p ON p.UserName = u.UserName
		where region = 'us-east-1'
		;

	 1. The front end states it as a query.Unresolved: resources, joins, bindings and projection exactly
	    as written. Nothing a document would have to say.
	 2. Each resource is described from the documents: its select methods, their parameters and
	    columns. The handle aws.iam.users names a provider this registry publishes as
	    stackql_unstable_aws; that naming is the front end's, so it is stated here, not inferred.
	 3. Resolve places each binding — the ON becomes an edge, directed by which side's methods require
	    UserName; region becomes a query-wide param — and the graph runs.
*/
func TestRealWorldQueryEndToEnd(t *testing.T) {
	requireCorpus(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	srv := iamStub(t)
	defer srv.Close()

	// 1. The query, as written.
	q, err := query.New(
		[]query.Join{
			query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Inner,
				query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{
			query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1")),
		},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("PolicyName", query.NewColumn("p", "PolicyName")),
		},
	)
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	// 2. What the documents say about each resource.
	providers := map[string]string{"aws": "stackql_unstable_aws"}
	tables := map[string]omnisdk.Table{}
	for _, j := range q.From() {
		r := j.Resource()
		provider, rest, _ := strings.Cut(r.Handle(), ".")
		tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, providers[provider]+"."+rest)
		if err != nil {
			t.Fatalf("describe %s: %v", r.Alias(), err)
		}
		tables[r.Alias()] = tbl
	}

	// 3. Resolve and run.
	res, err := omnisdk.Resolve(testClient(nil), q, tables)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, res.Graph(), omnisdk.Args{Endpoint: srv.URL, Params: res.Params()})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		r := rows.Row()
		got = append(got, fmt.Sprintf("%v/%v", r["UserName"], r["PolicyName"]))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	sort.Strings(got)
	if want := []string{"alice/alice-policy", "bob/bob-policy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// runQuery resolves q against the corpus and returns its rows as "col=value" strings, sorted, and
// the IAM calls made as "action|signing region".
func runQuery(t *testing.T, q query.Unresolved) ([]string, []string) {
	t.Helper()
	rows, made, err := tryQuery(t, q)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	return rows, made
}

// tryQuery is runQuery returning the run's error rather than failing on it.
func tryQuery(t *testing.T, q query.Unresolved) (got []string, made []string, runErr error) {
	t.Helper()
	return tryQueryWith(t, q, nil, nil)
}

// tryQueryWith is tryQuery with the run's Args adjusted, and each request shown to seen before it
// is answered.
func tryQueryWith(t *testing.T, q query.Unresolved, adjust func(*omnisdk.Args), onRequest func(*http.Request)) (got []string, made []string, runErr error) {
	t.Helper()
	requireCorpus(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	var seen calls
	stub := iamStub(t)
	defer stub.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if onRequest != nil {
			onRequest(r)
		}
		call := r.Form.Get("Action") + "|" + signingRegion(r.Header.Get("Authorization"))
		if r.Form.Get("Action") == "GetAccessKeyLastUsed" {
			call += "|" + r.Form.Get("AccessKeyId")
		}
		if (strings.HasSuffix(r.Form.Get("Action"), "User") && r.Form.Get("Action") != "GetUser") || r.Form.Get("Action") == "ListAccessKeys" {
			call += "|" + r.Form.Get("UserName") + r.Form.Get("NewPath")
		}
		seen.add(call)
		stub.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	tables := map[string]omnisdk.Table{}
	for _, j := range q.From() {
		_, rest, _ := strings.Cut(j.Resource().Handle(), ".")
		tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_aws."+rest)
		if err != nil {
			t.Fatalf("describe: %v", err)
		}
		tables[j.Resource().Alias()] = tbl
	}
	if tg := q.Target(); tg != nil {
		_, rest, _ := strings.Cut(tg.Resource().Handle(), ".")
		tbl, err := omnisdk.DescribeMutation(testClient(nil), corpus, "stackql_unstable_aws."+rest, tg.Verb().String())
		if err != nil {
			t.Fatalf("describe target: %v", err)
		}
		tables[tg.Resource().Alias()] = tbl
	}
	res, err := omnisdk.Resolve(testClient(nil), q, tables)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	args := omnisdk.Args{Endpoint: srv.URL, Params: res.Params()}
	if adjust != nil {
		adjust(&args)
	}
	call := callerClient(nil, args.Caller)
	pl, err := omnisdk.NewGraphQuery(call, corpus, res.Graph(), args)
	if err != nil {
		return nil, nil, err
	}
	rows, err := pl.Open(call)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cols []string
		for k, v := range rows.Row() {
			cols = append(cols, fmt.Sprintf("%s=%v", k, v))
		}
		sort.Strings(cols)
		got = append(got, strings.Join(cols, ","))
	}
	runErr = rows.Err()
	sort.Strings(got)
	made = seen.matching("")
	sort.Strings(made)
	return got, made, runErr
}

func mustQuery(t *testing.T, from []query.Join, where []query.Predicate, sel []query.Output) query.Unresolved {
	t.Helper()
	q, err := query.New(from, where, sel)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return q
}

// SELECT u.UserName FROM aws.iam.users u WHERE region = 'us-east-1' AND u.UserName <> 'bob'
// <> binds nothing, so it is a filter on the rows.
func TestFilterThatCannotBind(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base)},
		[]query.Predicate{
			query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1")),
			query.NewCompare(query.Ne, query.NewColumn("u", "UserName"), query.NewLiteral("bob")),
		},
		[]query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))},
	)
	rows, _ := runQuery(t, q)
	if want := []string{"UserName=alice"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// SELECT u.UserName FROM aws.iam.users u WHERE region IN ('us-east-1', 'us-west-2')
// The query runs once per region, each request signed into its own.
func TestInListFansOut(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base)},
		[]query.Predicate{query.NewIn(query.NewColumn("", "region"),
			query.NewCollection(query.NewLiteral("us-east-1"), query.NewLiteral("us-west-2")))},
		[]query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))},
	)
	rows, made := runQuery(t, q)
	if want := []string{"UserName=alice", "UserName=alice", "UserName=bob", "UserName=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"ListUsers|us-east-1", "ListUsers|us-west-2"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// all is AND as stackql sends it: NOT (NOT a OR NOT b).
func all(ps ...query.Predicate) query.Predicate {
	negated := make([]query.Predicate, 0, len(ps))
	for _, p := range ps {
		negated = append(negated, query.NewNot(p))
	}
	return query.NewNot(query.NewOr(negated...))
}

// SELECT u.UserName FROM aws.iam.users u
// WHERE (region = 'us-east-1' AND u.UserName = 'alice') OR (region = 'us-west-2' AND u.UserName = 'bob')
// Each branch fixes region and UserName together: one GetUser per distinct pair, never every
// combination, and each request's rows checked against the branches it was sent for.
func TestOrOfEqualityBranchesSendsEachPair(t *testing.T) {
	east := func(user string) query.Predicate {
		return all(regionEq(), query.NewEq(query.NewColumn("u", "UserName"), query.NewLiteral(user)))
	}
	west := func(user string) query.Predicate {
		return all(query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-west-2")), query.NewEq(query.NewColumn("u", "UserName"), query.NewLiteral(user)))
	}
	not := func(user string) query.Predicate {
		return query.NewCompare(query.Ne, query.NewColumn("u", "UserName"), query.NewLiteral(user))
	}
	for _, tc := range []struct {
		name       string
		where      query.Predicate
		sent, rows []string
		err        string
	}{
		{"pairs", query.NewOr(east("alice"), west("bob")),
			[]string{"us-east-1|alice", "us-west-2|bob"}, []string{"UserName=alice", "UserName=bob"}, ""},
		{"identical branch", query.NewOr(east("alice"), all(query.NewEq(query.NewColumn("u", "UserName"), query.NewLiteral("alice")), regionEq()), west("bob")),
			[]string{"us-east-1|alice", "us-west-2|bob"}, []string{"UserName=alice", "UserName=bob"}, ""},
		{"row two branches match", query.NewOr(east("alice"), all(east("alice"), not("zed"))),
			[]string{"us-east-1|alice"}, []string{"UserName=alice"}, ""},
		{"nested", query.NewOr(query.NewOr(east("alice"), all(west("bob"), not("zed"))), east("carol")),
			[]string{"us-east-1|alice", "us-east-1|carol", "us-west-2|bob"}, []string{"UserName=alice", "UserName=bob", "UserName=carol"}, ""},
		{"branch condition", query.NewOr(all(east("alice"), not("alice")), west("bob")),
			[]string{"us-east-1|alice", "us-west-2|bob"}, []string{"UserName=bob"}, ""},
		// The second branch fixes only region, so the OR stays a filter and nothing supplies region.
		{"branch that does not fit", query.NewOr(east("alice"), query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-west-2"))),
			nil, nil, "unsatisfied required inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := mustQuery(t,
				[]query.Join{query.NewJoin(users("u"), query.Base)},
				[]query.Predicate{tc.where},
				[]query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))},
			)
			var mu sync.Mutex
			var sent []string
			rows, _, err := tryQueryWith(t, q, nil, func(r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				sent = append(sent, signingRegion(r.Header.Get("Authorization"))+"|"+r.Form.Get("UserName"))
			})
			sort.Strings(sent)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || len(sent) != 0 {
					t.Fatalf("sent = %v, err = %v; want nothing sent and %q", sent, err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(sent, tc.sent) || !reflect.DeepEqual(rows, tc.rows) {
				t.Fatalf("sent = %v, rows = %v, err = %v; want %v and %v", sent, rows, err, tc.sent, tc.rows)
			}
		})
	}
}

// SELECT * FROM aws.lambda.functions f
// WHERE (region = 'us-east-1' AND f.function_name = 'one') OR (region = 'us-west-2' AND f.function_name = 'two')
// The branches supply function_name, so the star expands to GetFunction's columns, not ListFunctions'.
func TestOrBranchesChooseTheStarColumns(t *testing.T) {
	requireCorpus(t)
	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_aws.lambda.functions")
	if err != nil {
		t.Fatal(err)
	}
	pair := func(region, name string) query.Predicate {
		return all(query.NewEq(query.NewColumn("", "region"), query.NewLiteral(region)), query.NewEq(query.NewColumn("f", "function_name"), query.NewLiteral(name)))
	}
	q := mustQuery(t, []query.Join{query.NewJoin(query.NewResource("f", "aws.lambda.functions"), query.Base)},
		[]query.Predicate{query.NewOr(pair("us-east-1", "one"), pair("us-west-2", "two"))},
		[]query.Output{query.NewOutput("", query.NewStar(""))})
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"f": tbl})
	if err != nil {
		t.Fatal(err)
	}
	var columns []string
	for _, p := range res.Graph().Projections() {
		for _, c := range p.Columns() {
			columns = append(columns, c.Out())
		}
	}
	if !slices.Contains(columns, "code") || slices.Contains(columns, "function_name") {
		t.Fatalf("columns = %v, want GetFunction's", columns)
	}
}

// The branches' requests share the run's limiter, a caller's cancel stops them, and a failed request
// ends the run with its error.
func TestOrBranchRequestsAreBoundedCancellableAndFail(t *testing.T) {
	run := func(ctx context.Context, tuning omnisdk.Tuning, answer func(id string) error) ([]string, error) {
		var mu sync.Mutex
		var requested []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			mu.Lock()
			requested = append(requested, id)
			mu.Unlock()
			if err := answer(id); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, `[{"id":%q}]`, id)
		}))
		defer srv.Close()
		widgets, err := omnisdk.DescribeTable(testClient(nil), authRegistry, "stackql_unstable_widgets.things.widgets")
		if err != nil {
			t.Fatal(err)
		}
		var branches []query.Predicate
		for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
			branches = append(branches, query.NewEq(query.NewColumn("w", "id"), query.NewLiteral(id)))
		}
		q := mustQuery(t, []query.Join{query.NewJoin(query.NewResource("w", "widgets"), query.Base)},
			[]query.Predicate{query.NewOr(branches...)}, []query.Output{query.NewOutput("id", query.NewColumn("w", "id"))})
		res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"w": widgets})
		if err != nil {
			t.Fatal(err)
		}
		pl, err := omnisdk.NewGraphQuery(testClient(nil), authRegistry, res.Graph(), omnisdk.Args{Endpoint: srv.URL, Params: res.Params(), Tuning: tuning})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := pl.Open(testClient(ctx))
		if err == nil {
			for rows.Next() {
			}
			err = errors.Join(rows.Err(), rows.Close())
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requested), err
	}
	t.Run("bounded", func(t *testing.T) {
		var active, peak atomic.Int32
		requested, err := run(t.Context(), omnisdk.Tuning{Parallelism: 2}, func(string) error {
			n := active.Add(1)
			defer active.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			return nil
		})
		if err != nil || len(requested) != 6 || peak.Load() > 2 {
			t.Fatalf("requested = %v, peak = %d, err = %v; want 6 requests, at most 2 at once", requested, peak.Load(), err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requested, err := run(ctx, omnisdk.Tuning{Parallelism: 1}, func(string) error {
			cancel()
			time.Sleep(50 * time.Millisecond)
			return nil
		})
		if (err != nil && !errors.Is(err, context.Canceled)) || len(requested) >= 6 {
			t.Fatalf("requested = %v, err = %v; want the run stopped before every request", requested, err)
		}
	})
	t.Run("failing child", func(t *testing.T) {
		_, err := run(t.Context(), omnisdk.Tuning{Parallelism: 2}, func(id string) error {
			if id == "c" {
				return errors.New("boom")
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("err = %v, want the failed request's error", err)
		}
	})
}

// SELECT a.UserName AS a, b.UserName AS b FROM aws.iam.users a INNER JOIN aws.iam.users b
// ON a.UserId = b.UserId WHERE region = 'us-east-1'
// Neither side takes UserId as a parameter, so the join is local — and b is listed once, not once
// per row of a.
func TestJoinNeitherSideNeeds(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("a", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("b", "aws.iam.users"), query.Inner,
				query.NewEq(query.NewColumn("a", "UserId"), query.NewColumn("b", "UserId"))),
		},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{
			query.NewOutput("a", query.NewColumn("a", "UserName")),
			query.NewOutput("b", query.NewColumn("b", "UserName")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"a=alice,b=alice", "a=bob,b=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"ListUsers|us-east-1", "ListUsers|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one listing per reference", made)
	}
}

// The same join is a probe of b by a's value, not a filter over every pair: no row filter remains,
// and b carries the equality as its match condition.
func TestJoinNeitherSideNeedsIsAProbe(t *testing.T) {
	requireCorpus(t)
	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_aws.iam.users")
	if err != nil {
		t.Fatal(err)
	}
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("a", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("b", "aws.iam.users"), query.Inner,
				query.NewEq(query.NewColumn("a", "UserId"), query.NewColumn("b", "UserId"))),
		},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{query.NewOutput("a", query.NewColumn("a", "UserName"))},
	)
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"a": tbl, "b": tbl})
	if err != nil {
		t.Fatal(err)
	}
	if f := res.Graph().Filters(); len(f) != 0 {
		t.Errorf("filters = %v, want none", f)
	}
	for _, n := range res.Graph().Nodes() {
		if want := map[string]int{"a": 0, "b": 1}[n.Alias()]; len(n.On()) != want {
			t.Errorf("%s: %d match conditions, want %d", n.Alias(), len(n.On()), want)
		}
	}
}

// SELECT u.UserName FROM aws.iam.users u WHERE region = 'us-east-1' AND u.UserName IN ('alice', 'bob')
// UserName is a parameter of get_user, so the table runs once per name rather than listing.
func TestInListOnATableParameterFansOut(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base)},
		[]query.Predicate{
			query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1")),
			query.NewIn(query.NewColumn("u", "UserName"),
				query.NewCollection(query.NewLiteral("alice"), query.NewLiteral("bob"))),
		},
		[]query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))},
	)
	rows, made := runQuery(t, q)
	if want := []string{"UserName=alice", "UserName=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"GetUser|us-east-1", "GetUser|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one GetUser per name", made)
	}
}

// SELECT u.UserName, p.PolicyName FROM aws.iam.users u INNER JOIN aws.iam.attached_user_policies p
// ON p.UserName = split_part(u.UserName, 'l', 1) WHERE region = 'us-east-1'
// The join value is computed by the producer before it travels the edge: alice → "a", bob → "bob".
func TestJoinOnAComputedValue(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Inner,
				query.NewEq(query.NewColumn("p", "UserName"),
					query.NewCall("split_part", query.NewColumn("u", "UserName"), query.NewLiteral("l"), query.NewLiteral(1)))),
		},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("PolicyName", query.NewColumn("p", "PolicyName")),
		},
	)
	rows, _ := runQuery(t, q)
	if want := []string{"PolicyName=a-policy,UserName=alice", "PolicyName=bob-policy,UserName=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// SELECT u.UserName, split_part(p.PolicyName, u.UserName, 2) AS suffix FROM ... ON p.UserName = u.UserName
// An output reading two tables is computed on the finished row.
func TestOutputAcrossTables(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Inner,
				query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("suffix", query.NewCall("split_part",
				query.NewColumn("p", "PolicyName"), query.NewColumn("u", "UserName"), query.NewLiteral(2))),
		},
	)
	rows, _ := runQuery(t, q)
	if want := []string{"UserName=alice,suffix=-policy", "UserName=bob,suffix=-policy"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// rowKeys are the column names of a runQuery row.
func rowKeys(row string) []string {
	var out []string
	for _, kv := range strings.Split(row, ",") {
		k, _, _ := strings.Cut(kv, "=")
		out = append(out, k)
	}
	return out
}

var usersColumns = []string{"arn", "create_date", "password_last_used", "path", "permissions_boundary", "tags", "user_id", "user_name"}

// SELECT * FROM aws.iam.users u WHERE region = 'us-east-1'
// The star is the columns the document declares for the row.
func TestSelectStar(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{query.NewOutput("", query.NewStar(""))},
	)
	rows, _ := runQuery(t, q)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want alice and bob", rows)
	}
	for _, r := range rows {
		if got := rowKeys(r); !reflect.DeepEqual(got, usersColumns) {
			t.Errorf("columns = %v, want %v", got, usersColumns)
		}
	}
	if !strings.Contains(rows[0], "user_name=alice") || !strings.Contains(rows[1], "user_name=bob") {
		t.Errorf("rows = %v", rows)
	}
}

// SELECT u.*, p.PolicyName FROM aws.iam.users u INNER JOIN aws.iam.attached_user_policies p ON ...
func TestQualifiedStarBesideAColumn(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("u", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Inner,
				query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))},
		[]query.Output{
			query.NewOutput("", query.NewStar("u")),
			query.NewOutput("PolicyName", query.NewColumn("p", "PolicyName")),
		},
	)
	rows, _ := runQuery(t, q)
	want := append([]string{"PolicyName"}, usersColumns...)
	sort.Strings(want)
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	for _, r := range rows {
		if got := rowKeys(r); !reflect.DeepEqual(got, want) {
			t.Errorf("columns = %v, want %v", got, want)
		}
	}
}

// SELECT * over a self-join names every column twice: ambiguous, so resolution refuses it.
func TestStarOverASelfJoinIsAmbiguous(t *testing.T) {
	requireCorpus(t)
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("a", "aws.iam.users"), query.Base),
			query.NewJoin(query.NewResource("b", "aws.iam.users"), query.Inner,
				query.NewEq(query.NewColumn("a", "UserName"), query.NewColumn("b", "UserName"))),
		},
		nil,
		[]query.Output{query.NewOutput("", query.NewStar(""))},
	)
	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, iamUsers)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if _, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"a": tbl, "b": tbl}); err == nil {
		t.Error("resolved a star whose columns collide")
	}
}

func users(alias string) query.Resource { return query.NewResource(alias, "aws.iam.users") }

func regionEq() query.Predicate {
	return query.NewEq(query.NewColumn("", "region"), query.NewLiteral("us-east-1"))
}

func mustMutation(t *testing.T, tg query.Target, from []query.Join, where []query.Predicate, ret []query.Output) query.Unresolved {
	t.Helper()
	q, err := query.NewMutation(tg, from, where, ret)
	if err != nil {
		t.Fatalf("mutation: %v", err)
	}
	return q
}

// INSERT INTO aws.iam.users (UserName) VALUES ('carol') RETURNING UserName, Arn
func TestInsertConstantFunction(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewCall("lower", query.NewLiteral("CAROL")))),
		nil, []query.Predicate{regionEq()}, nil,
	)
	_, made := runQuery(t, q)
	if want := []string{"CreateUser|us-east-1|carol"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

func TestInsertValuesReturning(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewLiteral("carol"))),
		nil, []query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("t", "UserName")),
			query.NewOutput("Arn", query.NewColumn("t", "Arn")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"Arn=arn:aws:iam::1:user/carol,UserName=carol"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"CreateUser|us-east-1|carol"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// INSERT INTO aws.iam.users (UserName) SELECT split_part(u.UserName, 'l', 1) FROM aws.iam.users u
// One effect per source row, each value computed on the source before it travels the edge.
func TestInsertSelect(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName",
			query.NewCall("split_part", query.NewColumn("u", "UserName"), query.NewLiteral("l"), query.NewLiteral(1)))),
		[]query.Join{query.NewJoin(users("u"), query.Base)},
		[]query.Predicate{regionEq()},
		nil,
	)
	_, made := runQuery(t, q)
	want := []string{"CreateUser|us-east-1|a", "CreateUser|us-east-1|bob", "ListUsers|us-east-1"}
	if !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// UPDATE aws.iam.users SET NewPath = '/x/' WHERE UserName IN ('alice', 'bob')
func TestUpdateFansOutOverItsWhere(t *testing.T) {
	q := mustMutation(t,
		query.NewUpdate(users("t"), query.NewAssignment("NewPath", query.NewLiteral("/x/"))),
		nil,
		[]query.Predicate{regionEq(), query.NewIn(query.NewColumn("t", "UserName"),
			query.NewCollection(query.NewLiteral("alice"), query.NewLiteral("bob")))},
		nil,
	)
	_, made := runQuery(t, q)
	if want := []string{"UpdateUser|us-east-1|alice/x/", "UpdateUser|us-east-1|bob/x/"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// DELETE FROM aws.iam.users WHERE UserName = 'alice'
func TestDelete(t *testing.T) {
	q := mustMutation(t, query.NewDelete(users("t")), nil,
		[]query.Predicate{regionEq(), query.NewEq(query.NewColumn("", "UserName"), query.NewLiteral("alice"))},
		nil,
	)
	_, made := runQuery(t, q)
	if want := []string{"DeleteUser|us-east-1|alice"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// A failed effect is sent once, never retried, and reported as possibly applied.
func TestFailedEffectIsNotRetried(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewLiteral("fail"))),
		nil, []query.Predicate{regionEq()}, nil,
	)
	_, made, err := tryQuery(t, q)
	if err == nil || !strings.Contains(err.Error(), "may or may not have taken effect") || !errors.Is(err, omnisdk.ErrOutcomeUnknown) {
		t.Errorf("err = %v, want the outcome reported as unknown", err)
	}
	if want := []string{"CreateUser|us-east-1|fail"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want exactly one attempt", made)
	}
}

// DELETE FROM aws.iam.users WHERE Path <> '/keep/'
// Path is no parameter of delete_user: the condition could only be checked after the effect.
func TestMutationRefusesAConditionItCannotTake(t *testing.T) {
	requireCorpus(t)
	q := mustMutation(t, query.NewDelete(users("t")), nil,
		[]query.Predicate{query.NewCompare(query.Ne, query.NewColumn("t", "Path"), query.NewLiteral("/keep/"))},
		nil,
	)
	tbl, err := omnisdk.DescribeMutation(testClient(nil), corpus, iamUsers, "delete")
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if _, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"t": tbl}); err == nil {
		t.Error("resolved a delete whose condition would apply after the effect")
	}
}

// INSERT INTO google.storage.buckets (project, name, location) VALUES ('demo', 'my-bucket', 'US')
// RETURNING name, location
// project is a declared query parameter. name and location are declared nowhere: the method takes a
// JSON body, so they are its fields. RETURNING reads the created bucket.
func TestInsertIntoAJSONBody(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	var method, rawQuery, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/token") {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost {
			method, rawQuery, body = r.Method, r.URL.RawQuery, string(b)
		}
		fmt.Fprint(w, `{"kind":"storage#bucket","id":"my-bucket","name":"my-bucket","location":"US"}`)
	}))
	defer srv.Close()

	const address = "stackql_unstable_google.storage.buckets"
	q := mustMutation(t,
		query.NewInsert(query.NewResource("b", "google.storage.buckets"),
			query.NewAssignment("project", query.NewLiteral("demo")),
			query.NewAssignment("name", query.NewLiteral("my-bucket")),
			query.NewAssignment("location", query.NewLiteral("US")),
		),
		nil, nil,
		[]query.Output{
			query.NewOutput("name", query.NewColumn("b", "name")),
			query.NewOutput("location", query.NewColumn("b", "location")),
		},
	)
	tbl, err := omnisdk.DescribeMutation(testClient(nil), corpus, address, "insert")
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"b": tbl})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, res.Graph(), omnisdk.Args{Endpoint: srv.URL, Params: res.Params()})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rows.Close()
	var got []omnisdk.Row
	for rows.Next() {
		got = append(got, rows.Row())
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	if method != http.MethodPost {
		t.Errorf("method = %q, want POST", method)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body %q is not JSON: %v", body, err)
	}
	if sent["name"] != "my-bucket" || sent["location"] != "US" {
		t.Errorf("body = %s, want name and location as its fields", body)
	}
	if !strings.Contains(rawQuery, "project=demo") || strings.Contains(rawQuery, "my-bucket") {
		t.Errorf("query = %q, want project there and the body fields not", rawQuery)
	}
	if len(got) != 1 || got[0]["name"] != "my-bucket" || got[0]["location"] != "US" {
		t.Errorf("rows = %v, want the created bucket", got)
	}
}

func insertCarol(t *testing.T) query.Unresolved {
	return mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewLiteral("carol"))),
		nil, []query.Predicate{regionEq()}, nil,
	)
}

// With a journal, the effect's intent is on disk before its request reaches the provider.
func TestJournaledEffectIsRecordedBeforeItsRequest(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "journal", "run-1.jsonl")
	var atRequest string
	_, made, err := tryQueryWith(t, insertCarol(t),
		func(a *omnisdk.Args) { a.Journal = &omnisdk.Journal{State: state, RunID: "run-1"} },
		func(r *http.Request) {
			if r.Form.Get("Action") == "CreateUser" {
				b, _ := os.ReadFile(path)
				atRequest = string(b)
			}
		})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := []string{"CreateUser|us-east-1|carol"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
	if !strings.Contains(atRequest, `"t/`) {
		t.Fatalf("journal at request time = %q, want the intent already recorded", atRequest)
	}
	if !strings.Contains(atRequest, "stackql_unstable_aws.iam.users:insert") {
		t.Errorf("journal = %q, want the insert exchange named", atRequest)
	}
}

// If the intent cannot be recorded, the request is never made.
func TestUnrecordableEffectIsNotAttempted(t *testing.T) {
	state := t.TempDir()
	// The run's journal file cannot be opened for append: a directory stands where it would be.
	if err := os.MkdirAll(filepath.Join(state, "journal", "run-1.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, made, err := tryQueryWith(t, insertCarol(t),
		func(a *omnisdk.Args) { a.Journal = &omnisdk.Journal{State: state, RunID: "run-1"} }, nil)
	if err == nil || !strings.Contains(err.Error(), "was not attempted") || !errors.Is(err, omnisdk.ErrNotAttempted) {
		t.Errorf("err = %v, want the effect reported as not attempted", err)
	}
	if len(made) != 0 {
		t.Errorf("calls = %v, want none", made)
	}
}

// Opting in without naming the run is refused: which run a record belongs to is scope.
func TestJournalNeedsARunID(t *testing.T) {
	_, _, err := tryQueryWith(t, insertCarol(t),
		func(a *omnisdk.Args) { a.Journal = &omnisdk.Journal{State: t.TempDir()} }, nil)
	if err == nil || !strings.Contains(err.Error(), "run id") {
		t.Errorf("err = %v, want a missing run id refused", err)
	}
}

// A 4xx is the provider refusing the request: the effect did not happen, and is reported so.
func TestRejectedEffectIsReportedAsRejected(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewLiteral("taken"))),
		nil, []query.Predicate{regionEq()}, nil,
	)
	_, _, err := tryQuery(t, q)
	if err == nil || !strings.Contains(err.Error(), "was rejected") || !errors.Is(err, omnisdk.ErrRejected) {
		t.Errorf("err = %v, want the effect reported as rejected", err)
	}
}

// SELECT u.UserName, p.PolicyName FROM aws.iam.users u LEFT JOIN aws.iam.attached_user_policies p
// ON p.UserName = u.UserName WHERE region = 'us-east-1'
// bob has no policies: his row stays, without a PolicyName.
func TestLeftJoinKeepsTheUnmatched(t *testing.T) {
	withoutPolicies = "bob"
	defer func() { withoutPolicies = "" }()
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("u"), query.Base),
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Left,
				query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("PolicyName", query.NewColumn("p", "PolicyName")),
		},
	)
	rows, _ := runQuery(t, q)
	if want := []string{"PolicyName=<nil>,UserName=bob", "PolicyName=alice-policy,UserName=alice"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// SELECT a.UserName AS a, b.UserName AS b FROM aws.iam.users a LEFT JOIN aws.iam.users b
// ON b.UserId = a.UserId AND b.UserName <> 'bob' WHERE region = 'us-east-1'
// The <> is part of the match, not a filter: bob stays, unmatched. b is listed once.
func TestLeftJoinConditionDecidesTheMatch(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("a"), query.Base),
			query.NewJoin(users("b"), query.Left,
				query.NewEq(query.NewColumn("b", "UserId"), query.NewColumn("a", "UserId")),
				query.NewCompare(query.Ne, query.NewColumn("b", "UserName"), query.NewLiteral("bob"))),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("a", query.NewColumn("a", "UserName")),
			query.NewOutput("b", query.NewColumn("b", "UserName")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"a=alice,b=alice", "a=bob,b=<nil>"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"ListUsers|us-east-1", "ListUsers|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one listing per reference", made)
	}
}

// FROM aws.iam.attached_user_policies p LEFT JOIN aws.iam.users u ON p.UserName = u.UserName
// p is preserved but cannot list without u's UserName: nothing to preserve.
func TestLeftJoinRefusesAPreservedSideThatNeedsTheOther(t *testing.T) {
	requireCorpus(t)
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Base),
			query.NewJoin(users("u"), query.Left,
				query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
		},
		nil, nil,
	)
	pt, err := omnisdk.DescribeTable(testClient(nil), corpus, iamAttachedPolicies)
	if err != nil {
		t.Fatal(err)
	}
	ut, err := omnisdk.DescribeTable(testClient(nil), corpus, iamUsers)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"p": pt, "u": ut}); err == nil {
		t.Error("resolved a left join whose preserved side needs the joined one")
	}
}

// INSERT INTO aws.iam.users (UserName) VALUES ('carol'), ('dave') — one effect per row.
func TestInsertSeveralValuesRows(t *testing.T) {
	row := func(name string) []query.Assignment {
		return []query.Assignment{query.NewAssignment("UserName", query.NewLiteral(name))}
	}
	q := mustMutation(t, query.NewInsertRows(users("t"), row("carol"), row("dave")), nil, []query.Predicate{regionEq()}, nil)
	_, made := runQuery(t, q)
	if want := []string{"CreateUser|us-east-1|carol", "CreateUser|us-east-1|dave"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want %v", made, want)
	}
}

// INSERT INTO google.storage.buckets (project, name, location) VALUES ('demo','a','US'), ('demo','b','EU')
// Each row's body fields go together, in its own request.
func TestInsertSeveralRowsIntoAJSONBody(t *testing.T) {
	requireCorpus(t)
	t.Setenv("GOOGLE_CREDENTIALS", serviceAccountKey(t))
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/token") {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		if r.Method == http.MethodPost {
			bodies = append(bodies, r.URL.Query().Get("project")+" "+string(b))
		}
		mu.Unlock()
		fmt.Fprint(w, `{"kind":"storage#bucket"}`)
	}))
	defer srv.Close()
	row := func(name, loc string) []query.Assignment {
		return []query.Assignment{
			query.NewAssignment("project", query.NewLiteral("demo")),
			query.NewAssignment("name", query.NewLiteral(name)),
			query.NewAssignment("location", query.NewLiteral(loc)),
		}
	}
	q := mustMutation(t, query.NewInsertRows(query.NewResource("b", "google.storage.buckets"), row("a", "US"), row("b", "EU")), nil, nil, nil)
	tbl, err := omnisdk.DescribeMutation(testClient(nil), corpus, "stackql_unstable_google.storage.buckets", "insert")
	if err != nil {
		t.Fatal(err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"b": tbl})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, res.Graph(), omnisdk.Args{Endpoint: srv.URL})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	rows.Close()
	sort.Strings(bodies)
	want := []string{`demo {"location":"EU","name":"b"}`, `demo {"location":"US","name":"a"}`}
	if !reflect.DeepEqual(bodies, want) {
		t.Errorf("requests = %v, want %v", bodies, want)
	}
}

// SELECT u.UserName, upper(u.UserName) AS shout FROM aws.iam.users u
// WHERE region = 'us-east-1' AND regexp_like(u.UserName, '(?i)^A') AND json_extract('{"k":1}', '$.k') = 1
// Catalogue functions project and filter like any other.
func TestCatalogueFunctionsInAQuery(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{query.NewJoin(users("u"), query.Base)},
		[]query.Predicate{
			regionEq(),
			query.NewTest(query.NewCall("regexp_like", query.NewColumn("u", "UserName"), query.NewLiteral("(?i)^A"))),
			query.NewEq(query.NewCall("json_extract", query.NewLiteral(`{"k":1}`), query.NewLiteral("$.k")), query.NewLiteral(1)),
		},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("shout", query.NewCall("upper", query.NewColumn("u", "UserName"))),
		},
	)
	rows, _ := runQuery(t, q)
	if want := []string{"UserName=alice,shout=ALICE"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// SELECT u.UserName, k.AccessKeyId FROM aws.iam.users u INNER JOIN aws.iam.access_keys k
// ON k.UserName = u.UserName WHERE region = 'us-east-1'
// UserName is optional on ListAccessKeys, and without it the API lists only the caller's keys. So it
// is sent: one request per user, not one unscoped listing filtered afterwards.
func TestJoinIntoAnOptionalParameterIsAnEdge(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("u"), query.Base),
			query.NewJoin(query.NewResource("k", "aws.iam.access_keys"), query.Inner,
				query.NewEq(query.NewColumn("k", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("AccessKeyId", query.NewColumn("k", "AccessKeyId")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"AccessKeyId=key-alice,UserName=alice", "AccessKeyId=key-bob,UserName=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if want := []string{"ListAccessKeys|us-east-1|alice", "ListAccessKeys|us-east-1|bob", "ListUsers|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one ListAccessKeys per user", made)
	}
}

// users u LEFT JOIN access_keys k ON k.UserName = u.UserName LEFT JOIN access_key_last_useds l
// ON l.AccessKeyId = k.AccessKeyId — bob has no keys, so there is no AccessKeyId to ask about: his row
// stays unmatched and no GetAccessKeyLastUsed is sent for him.
func TestLeftJoinSendsNothingForAMissingValue(t *testing.T) {
	withoutPolicies = "bob"
	defer func() { withoutPolicies = "" }()
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("u"), query.Base),
			query.NewJoin(query.NewResource("k", "aws.iam.access_keys"), query.Left,
				query.NewEq(query.NewColumn("k", "UserName"), query.NewColumn("u", "UserName"))),
			query.NewJoin(query.NewResource("l", "aws.iam.access_key_last_useds"), query.Left,
				query.NewEq(query.NewColumn("l", "AccessKeyId"), query.NewColumn("k", "AccessKeyId"))),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("AccessKeyId", query.NewColumn("k", "AccessKeyId")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"AccessKeyId=<nil>,UserName=bob", "AccessKeyId=key-alice,UserName=alice"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	var lastUsed []string
	for _, c := range made {
		if strings.HasPrefix(c, "GetAccessKeyLastUsed") {
			lastUsed = append(lastUsed, c)
		}
	}
	if want := []string{"GetAccessKeyLastUsed|us-east-1|key-alice"}; !reflect.DeepEqual(lastUsed, want) {
		t.Errorf("GetAccessKeyLastUsed calls = %v, want only alice's key", lastUsed)
	}
}

// SELECT name FROM azure.storage.storage_accounts WHERE subscription_id = 'sub'
// list and check_name_availability both need only subscription_id; check_name_availability needs a
// request body the query does not have, so list is the read.
func TestTiedMethodsPreferTheRead(t *testing.T) {
	requireCorpus(t)
	q := mustQuery(t,
		[]query.Join{query.NewJoin(query.NewResource("a", "azure.storage.storage_accounts"), query.Base)},
		[]query.Predicate{query.NewEq(query.NewColumn("a", "subscription_id"), query.NewLiteral("sub"))},
		[]query.Output{query.NewOutput("name", query.NewColumn("a", "name"))},
	)
	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_azure.storage.storage_accounts")
	if err != nil {
		t.Fatal(err)
	}
	res, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"a": tbl})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	t.Setenv("AZURE_TENANT_ID", "t")
	t.Setenv("AZURE_CLIENT_ID", "c")
	t.Setenv("AZURE_CLIENT_SECRET", "s")
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/token") {
			fmt.Fprint(w, `{"access_token":"tok"}`)
			return
		}
		path = r.Method + " " + r.URL.Path
		fmt.Fprint(w, `{"value":[{"name":"acct"}]}`)
	}))
	defer srv.Close()
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, res.Graph(), omnisdk.Args{Endpoint: srv.URL, Params: res.Params()})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	rows.Close()
	if path != "GET /subscriptions/sub/providers/Microsoft.Storage/storageAccounts" {
		t.Errorf("request = %q, want the list", path)
	}
}

// Microsoft Graph declares every collection response by $ref to components/responses, under 2XX.
// Both of these failed with "declares no columns" / "no table has a column".
func TestResponsesDeclaredByRefHaveColumns(t *testing.T) {
	requireCorpus(t)
	for addr, out := range map[string]query.Output{
		"stackql_unstable_entra_id.applications.applications":       query.NewOutput("", query.NewStar("")),
		"stackql_unstable_entra_id.directory_roles.directory_roles": query.NewOutput("displayName", query.NewColumn("", "displayName")),
	} {
		tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, addr)
		if err != nil {
			t.Fatal(err)
		}
		q := mustQuery(t, []query.Join{query.NewJoin(query.NewResource("r", addr), query.Base)}, nil, []query.Output{out})
		if _, err := omnisdk.Resolve(testClient(nil), q, map[string]omnisdk.Table{"r": tbl}); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

// Every S3 request is signed with its payload hash, which S3 requires.
func TestS3RequestsCarryThePayloadHash(t *testing.T) {
	requireCorpus(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	var hash, signed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash, signed = r.Header.Get("X-Amz-Content-Sha256"), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets><Bucket><Name>b</Name></Bucket></Buckets></ListAllMyBucketsResult>`)
	}))
	defer srv.Close()
	g, err := omnisdk.NewGraph([]omnisdk.Node{omnisdk.NewNode("b", "stackql_unstable_aws.s3.buckets", nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := omnisdk.NewGraphQuery(testClient(nil), corpus, g, omnisdk.Args{Endpoint: srv.URL, Params: map[string]string{"region": "us-east-1"}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	rows, err := pl.Open(testClient(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	rows.Close()
	if hash == "" || !strings.Contains(signed, "x-amz-content-sha256") {
		t.Errorf("X-Amz-Content-Sha256 = %q, Authorization = %q; want the hash sent and signed", hash, signed)
	}
}

// A list declaring no objectKey reads its rows from the default $.items: googleadmin tokens expose
// the token's columns, not the envelope's (etag, items, kind).
func TestDefaultObjectKeyIsItems(t *testing.T) {
	requireCorpus(t)
	tbl, err := omnisdk.DescribeTable(testClient(nil), corpus, "stackql_unstable_googleadmin.directory.tokens")
	if err != nil {
		t.Skipf("corpus has no googleadmin tokens: %v", err)
	}
	for _, m := range tbl.Methods() {
		cols := m.Columns()
		if slices.Contains(cols, "items") || !slices.Contains(cols, "clientId") {
			t.Errorf("%s columns = %v, want a token's", m.Method(), cols)
		}
	}
}

// users u LISTED JOIN access_keys k ON k.UserName = u.UserName — the same join as above, forced to
// list: one ListAccessKeys with no UserName, matched on its rows, where Inner sends one per user. The
// listing here answers for the caller only, so nothing matches — the risk the caller took on.
func TestListedJoinListsOnce(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("u"), query.Base),
			query.NewJoin(query.NewResource("k", "aws.iam.access_keys"), query.Listed,
				query.NewEq(query.NewColumn("k", "UserName"), query.NewColumn("u", "UserName"))),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("UserName", query.NewColumn("u", "UserName")),
			query.NewOutput("AccessKeyId", query.NewColumn("k", "AccessKeyId")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"ListAccessKeys|us-east-1|", "ListUsers|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one listing of each", made)
	}
	if len(rows) != 0 {
		t.Errorf("rows = %v, want none: the caller-only listing matches no user", rows)
	}
}

// users a CROSS JOIN users b: every pair, each reference listed once.
func TestCrossJoin(t *testing.T) {
	q := mustQuery(t,
		[]query.Join{
			query.NewJoin(users("a"), query.Base),
			query.NewJoin(users("b"), query.Cross),
		},
		[]query.Predicate{regionEq()},
		[]query.Output{
			query.NewOutput("a", query.NewColumn("a", "UserName")),
			query.NewOutput("b", query.NewColumn("b", "UserName")),
		},
	)
	rows, made := runQuery(t, q)
	if want := []string{"a=alice,b=alice", "a=alice,b=bob", "a=bob,b=alice", "a=bob,b=bob"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want every pair", rows)
	}
	if want := []string{"ListUsers|us-east-1", "ListUsers|us-east-1"}; !reflect.DeepEqual(made, want) {
		t.Errorf("calls = %v, want one listing per reference", made)
	}
	if _, err := query.New([]query.Join{query.NewJoin(users("a"), query.Base),
		query.NewJoin(users("b"), query.Cross, query.NewEq(query.NewColumn("a", "UserName"), query.NewColumn("b", "UserName")))},
		nil, nil); err == nil {
		t.Error("a cross join with an ON was accepted")
	}
}

// The predicates SQL spells as operators run on the SQL path, and their NULL handling is SQL's:
// IS NULL is never unknown; LIKE and BETWEEN with a NULL are; || with a NULL is NULL.
func TestOperatorFunctionsOnTheQueryPath(t *testing.T) {
	run := func(where query.Predicate, sel ...query.Output) []string {
		t.Helper()
		if len(sel) == 0 {
			sel = []query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))}
		}
		rows, _ := runQuery(t, mustQuery(t,
			[]query.Join{query.NewJoin(users("u"), query.Base)},
			[]query.Predicate{regionEq(), where}, sel))
		return rows
	}
	name := query.NewColumn("u", "UserName")
	call := func(fn string, args ...query.Expr) query.Predicate { return query.NewTest(query.NewCall(fn, args...)) }
	for label, c := range map[string]struct {
		where query.Predicate
		want  []string
	}{
		"like":        {call("like", query.NewLiteral("AL%"), name), []string{"UserName=alice"}},
		"not like":    {query.NewNot(call("like", query.NewLiteral("al%"), name)), []string{"UserName=bob"}},
		"between":     {call("between", name, query.NewLiteral("b"), query.NewLiteral("c")), []string{"UserName=bob"}},
		"is null":     {call("is_null", query.NewColumn("u", "PasswordLastUsed")), []string{"UserName=alice", "UserName=bob"}},
		"is not null": {query.NewNot(call("is_null", name)), []string{"UserName=alice", "UserName=bob"}},
	} {
		if got := run(c.where); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: rows = %v, want %v", label, got, c.want)
		}
	}
	got := run(call("like", query.NewLiteral("bob"), name),
		query.NewOutput("tag", query.NewCall("||", name, query.NewLiteral("-"), query.NewCall("cast", query.NewLiteral("7.0"), query.NewLiteral("integer")))))
	if !reflect.DeepEqual(got, []string{"tag=bob-7"}) {
		t.Errorf("|| and cast: rows = %v", got)
	}
}

func TestSourceOnlyFilterPreventsDependentRequests(t *testing.T) {
	q := mustQuery(t, []query.Join{
		query.NewJoin(users("u"), query.Base),
		query.NewJoin(users("v"), query.Inner, query.NewEq(query.NewColumn("v", "UserName"), query.NewColumn("u", "UserName"))),
	}, []query.Predicate{regionEq(), query.NewCompare(query.Ne, query.NewColumn("u", "UserName"), query.NewLiteral("alice"))}, []query.Output{query.NewOutput("UserName", query.NewColumn("v", "UserName"))})
	rows, calls, err := tryQueryWith(t, q, nil, func(r *http.Request) {
		if r.Form.Get("Action") == "GetUser" && r.Form.Get("UserName") == "alice" {
			t.Error("rejected source row triggered a dependent request")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, []string{"UserName=bob"}) || !reflect.DeepEqual(calls, []string{"GetUser|us-east-1", "ListUsers|us-east-1"}) {
		t.Fatalf("rows=%v calls=%v", rows, calls)
	}
}

func TestOptionalSideWhereDoesNotFabricateUnmatchedRows(t *testing.T) {
	withoutPolicies = "bob"
	defer func() { withoutPolicies = "" }()
	q := mustQuery(t, []query.Join{
		query.NewJoin(users("u"), query.Base),
		query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Left, query.NewEq(query.NewColumn("p", "UserName"), query.NewColumn("u", "UserName"))),
	}, []query.Predicate{regionEq(), query.NewEq(query.NewCall("coalesce", query.NewColumn("p", "PolicyName"), query.NewLiteral("missing")), query.NewLiteral("missing"))}, []query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))})
	rows, _ := runQuery(t, q)
	if !reflect.DeepEqual(rows, []string{"UserName=bob"}) {
		t.Fatalf("optional-side WHERE rows = %v", rows)
	}
}

func TestSQLiteWhereAliasesRespectSourceColumnPrecedence(t *testing.T) {
	for _, alias := range []string{"upper_name", "UserName"} {
		t.Run(alias, func(t *testing.T) {
			value := "ALICE"
			if alias == "UserName" {
				value = "alice"
			}
			q := mustQuery(t, []query.Join{query.NewJoin(users("u"), query.Base)}, []query.Predicate{regionEq(), query.NewEq(query.NewColumn("", alias), query.NewLiteral(value))}, []query.Output{query.NewOutput(alias, query.NewCall("upper", query.NewColumn("u", "UserName")))})
			rows, _ := runQuery(t, q)
			if !reflect.DeepEqual(rows, []string{alias + "=ALICE"}) {
				t.Fatalf("alias WHERE rows = %v", rows)
			}
		})
	}
}

func TestQualifiedFanoutInputFeedsDependentRequest(t *testing.T) {
	q := mustQuery(t, []query.Join{
		query.NewJoin(query.NewResource("p", "aws.iam.attached_user_policies"), query.Base),
		query.NewJoin(users("u"), query.Inner, query.NewEq(query.NewColumn("u", "UserName"), query.NewColumn("p", "UserName"))),
	}, []query.Predicate{regionEq(), query.NewIn(query.NewColumn("p", "UserName"), query.NewCollection(query.NewLiteral("alice"), query.NewLiteral("bob")))}, []query.Output{query.NewOutput("UserName", query.NewColumn("u", "UserName"))})
	rows, calls := runQuery(t, q)
	if !reflect.DeepEqual(rows, []string{"UserName=alice", "UserName=bob"}) {
		t.Fatalf("qualified fanout rows = %v, calls=%v", rows, calls)
	}
}

func TestConstantMutationPredicateRunsBeforeEffects(t *testing.T) {
	for _, value := range []int{0, 1} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			q := mustMutation(t, query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewLiteral("carol"))), nil, []query.Predicate{regionEq(), query.NewEq(query.NewLiteral(value), query.NewLiteral(1))}, []query.Output{query.NewOutput("UserName", query.NewColumn("t", "UserName"))})
			rows, calls := runQuery(t, q)
			if value == 0 {
				if len(rows) != 0 || len(calls) != 0 {
					t.Fatalf("false predicate produced rows=%v, requests=%v", rows, calls)
				}
			} else if !reflect.DeepEqual(rows, []string{"UserName=carol"}) || !reflect.DeepEqual(calls, []string{"CreateUser|us-east-1|carol"}) {
				t.Fatalf("true predicate rows=%v requests=%v", rows, calls)
			}
		})
	}
}

func TestInsertSelectReturningStarUsesOnlyTargetColumns(t *testing.T) {
	q := mustMutation(t,
		query.NewInsert(users("t"), query.NewAssignment("UserName", query.NewColumn("u", "UserName"))),
		[]query.Join{query.NewJoin(users("u"), query.Base)}, []query.Predicate{regionEq()},
		[]query.Output{query.NewOutput("", query.NewStar(""))},
	)
	rows, made := runQuery(t, q)
	if len(rows) != 2 {
		t.Fatalf("returning rows=%v", rows)
	}
	for _, row := range rows {
		if !strings.Contains(row, "arn=arn:aws:iam::1:user/") || !strings.Contains(row, "user_name=") {
			t.Fatalf("returning row=%s", row)
		}
	}
	expected := []string{"CreateUser|us-east-1|alice", "CreateUser|us-east-1|bob", "ListUsers|us-east-1"}
	if !reflect.DeepEqual(made, expected) {
		t.Fatalf("calls=%v want=%v", made, expected)
	}
}
