package omnisdk

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/bind"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/record"
	"github.com/stackql-labs/omnisdk/internal/system_g/value"
	"github.com/stackql-labs/omnisdk/pkg/query"
)

// Two values share a join key exactly when compareValues calls them equal, so a probe finds what a
// scan would have kept.
func TestJoinKeyAgreesWithCompare(t *testing.T) {
	vals := []any{nil, 0, -0.0, "0", "-0", 1, 1.0, "1", "1.0", "1e0", " 1", "01", 2, "abc", "ABC", "",
		true, "true", "1e-4000", "1e-5000", "Inf", "NaN", "Inf", "+Inf", "-Inf", 1.5, "1.50"}
	for _, a := range vals {
		for _, b := range vals {
			c, ok := compareValues(a, b)
			eq := ok && c == 0
			ka, oka := joinKey(a)
			kb, okb := joinKey(b)
			if got := oka && okb && ka == kb; got != eq {
				t.Errorf("%#v vs %#v: keys equal = %v, compare equal = %v", a, b, got, eq)
			}
		}
	}
}

// A boolean column equals SQLite's 1 and 0 when compared with a numeric literal.
func TestBooleanComparesWithNumericLiteral(t *testing.T) {
	col := query.NewColumn("f", "is_in_use")
	zero, one := query.NewLiteral(int64(0)), query.NewLiteral(int64(1))
	for _, c := range []struct {
		name string
		p    query.Predicate
		want string
	}{
		{"= 0", query.NewEq(col, zero), "scratch"},
		{"0 =", query.NewEq(zero, col), "scratch"},
		{"= 1", query.NewEq(col, one), "datasets"},
		{"<> 0", query.NewCompare(query.Ne, col, zero), "datasets"},
		{"IN (0)", query.NewIn(col, query.NewCollection(zero)), "scratch"},
		{"= false", query.NewEq(col, query.NewLiteral(false)), "scratch"},
		{"= 'false'", query.NewEq(col, query.NewLiteral("false")), "scratch"},
		{"= 2", query.NewEq(col, query.NewLiteral(int64(2))), ""},
	} {
		var got []string
		for _, fs := range []struct {
			name  string
			inUse bool
		}{{"datasets", true}, {"scratch", false}} {
			truth, err := filterTransform{}.eval(c.p, map[string]any{hidden("f", "is_in_use"): fs.inUse})
			if err != nil {
				t.Fatal(err)
			}
			if truth == isTrue {
				got = append(got, fs.name)
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("is_in_use %s matched %v, want %q", c.name, got, c.want)
		}
	}
}

type feed struct {
	rows chan facade.Record
	cur  facade.Record
}

func (f *feed) Next(ctx context.Context) bool {
	r, ok := <-f.rows
	f.cur = r
	return ok
}
func (f *feed) Record() facade.Record { return f.cur }
func (f *feed) Err() error            { return nil }
func (f *feed) Close() error          { return nil }

func row(m map[string]any) facade.Record {
	return record.NewRecord(map[string]facade.Value{facade.AnonymousPayload: value.NewDocValue(m)})
}

// A probe streams: a matching row recorded after the reader started still reaches it, a row with
// another key never does, and the reader ends when the recording does.
func TestProbeStreamsMatchesOnly(t *testing.T) {
	src := &feed{rows: make(chan facade.Record)}
	store := &replayStore{entries: map[string]*replayEntry{}}
	e := store.entry("k", func() facade.Records { return src })
	r := &probeReader{e: e, column: "id", key: mustKey(t, 7)}

	got := make(chan string, 10)
	go func() {
		for r.Next(context.Background()) {
			m, _ := bind.DocMap(r.Record())
			got <- fmt.Sprint(m["n"])
		}
		close(got)
	}()
	src.rows <- row(map[string]any{"id": 1, "n": "a"})
	src.rows <- row(map[string]any{"id": "7", "n": "b"})
	select {
	case n := <-got:
		if n != "b" {
			t.Fatalf("first = %q, want b", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("matching row did not stream before the recording finished")
	}
	src.rows <- row(map[string]any{"id": 7.0, "n": "c"})
	src.rows <- row(map[string]any{"n": "no id"})
	close(src.rows)
	var rest []string
	for n := range got {
		rest = append(rest, n)
	}
	if fmt.Sprint(rest) != "[c]" {
		t.Errorf("rest = %v, want [c]", rest)
	}
}

func mustKey(t *testing.T, v any) string {
	t.Helper()
	k, ok := joinKey(v)
	if !ok {
		t.Fatalf("no key for %v", v)
	}
	return k
}

func TestJoinKeepsAdjacentLargeProviderIdentifiersDistinct(t *testing.T) {
	a, b := "3236826943903762397", "3236826943903762398"
	if order, ok := compareValues(a, b); !ok || order >= 0 {
		t.Fatalf("distinct identifiers collapsed: %d %v", order, ok)
	}
	ka, _ := joinKey(a)
	kb, _ := joinKey(b)
	if ka == kb {
		t.Fatal("distinct identifiers share a hash probe")
	}
	for _, equivalent := range []any{int64(3236826943903762397), "3236826943903762397.0", "3.236826943903762397e18"} {
		if order, ok := compareValues(a, equivalent); !ok || order != 0 {
			t.Fatalf("equivalent value %v differs", equivalent)
		}
		key, _ := joinKey(equivalent)
		if key != ka {
			t.Fatalf("equivalent value %v hashes differently", equivalent)
		}
	}
}

func TestExactJoinParsingBoundsExponentExpansion(t *testing.T) {
	if _, ok := exactNumber("1e-1000000000"); ok {
		t.Fatal("unbounded exponent accepted")
	}
	if _, ok := exactNumber("0.000000000000000000000000000001"); !ok {
		t.Fatal("ordinary decimal rejected")
	}
	a, _ := joinKey("1e-1000000000")
	b, _ := joinKey("0")
	order, ok := compareValues("1e-1000000000", "0")
	if !ok || order == 0 || a == b {
		t.Fatal("bounded textual comparison and hash disagree")
	}
}

func TestRunReplayLimit(t *testing.T) {
	ctx := withReplayLimit(context.Background(), 3)
	store := ctx.Value(replayKey{}).(*replayStore)
	var entries []*replayEntry
	for _, key := range []string{"x", "y"} {
		entries = append(entries, store.entry(key, func() facade.Records {
			return staticOp{rows: []map[string]any{{"id": 1}, {"id": 2}, {"id": 3}, {"id": 4}}}.Open(testClient(ctx))
		}))
	}
	total := 0
	for _, entry := range entries {
		reader := entry.reader()
		for reader.Next(ctx) {
			total++
		}
		if reader.Err() != ErrReplayLimit {
			t.Errorf("expected explicit limit failure, got %v", reader.Err())
		}
		reader.Close()
	}
	if total != 3 {
		t.Errorf("retained %d rows across two recordings", total)
	}
}
