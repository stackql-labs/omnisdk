// Package funcs is the helper library the document's Go-template programs are written against.
//
// These are replicated deliberately, not imported: the documents are the contract, and a helper's
// behaviour is part of how a document reads. Keeping them here means the set is enumerable and
// testable rather than inherited. text/template's own builtins (index, printf, len, urlquery, eq,
// and, or, not, with, range, define, template, break) are NOT redefined — a document leaning on a
// builtin must get the builtin.
package funcs

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"text/template"

	"github.com/stackql-labs/omnisdk/pkg/encode"
)

// Map is the helper set, ready for template.Funcs.
func Map() template.FuncMap {
	return template.FuncMap{
		"getRegexpFirstMatch": func(input, pattern string) (string, error) {
			r, err := regexp.Compile(pattern)
			if err != nil {
				return "", err
			}
			match := r.FindStringSubmatch(input)
			if match == nil {
				// A response transform fails its statement this way, as it did in any-sdk.
				return "", fmt.Errorf("no match found for pattern %q in input %q", pattern, input)
			}
			if len(match) > 1 {
				return match[1], nil
			}
			return match[0], nil
		},
		"toJson":            ToJSON,
		"jsonMapFromString": JSONMapFromString,
		"plus1":             Plus1,
		"kindOf":            KindOf,
		"toInt":             ToInt,
		"toBool":            ToBool,
		// index OVERRIDES the builtin. Documents index optional response fields several levels deep
		// (index . "placement" "availabilityZone") on records that legitimately lack them; the builtin
		// errors on indexing nil, which would turn an absent optional field into a failed audit rather
		// than a null. Tolerating the miss is what makes the documents' own programs run.
		"index": Index,
		// safeIndex is the same tolerant walk under the name newer documents use for it.
		"safeIndex": Index,
		"separator": Separator,
		// split decomposes a compound identifier. A provider routinely returns one value that
		// contains several — an ARM resource id carries the subscription and the resource group in
		// its path — and a caller joining on one of those parts has no way to reach it otherwise.
		"split": Split,
	}
}

// ToInt implements the document helper's permissive conversion: absent or
// unparseable values become zero and floating point values are truncated.
func ToInt(v any) int {
	switch number := v.(type) {
	case string:
		var result int
		_, _ = fmt.Sscanf(number, "%d", &result)
		return result
	case float64:
		return int(number)
	case json.Number:
		if integer, err := number.Int64(); err == nil {
			return int(integer)
		}
		fraction, _ := number.Float64()
		return int(fraction)
	default:
		return 0
	}
}

// ToBool accepts booleans and the literal string "true", matching the
// provider template helper. Other values, including absent fields, are false.
func ToBool(v any) bool {
	switch flag := v.(type) {
	case bool:
		return flag
	case string:
		return flag == "true"
	default:
		return false
	}
}

// Names are the helpers this package provides, for asserting coverage against a document.
func Names() []string {
	out := make([]string, 0, len(Map()))
	for k := range Map() {
		out = append(out, k)
	}
	return out
}

// Split cuts s on sep. The separator comes first so the call reads as the operation applied to the
// value, matching the other helpers here and Go template's own pipeline order.
func Split(sep, s string) []string { return strings.Split(s, sep) }

// ToJSON renders a value as JSON, as every omnisdk sink renders it. Templates use it to emit a
// fragment verbatim, so nothing is HTML-escaped and a number is never written in exponent form.
func ToJSON(v any) (string, error) {
	b, err := encode.JSON(v)
	if err != nil {
		return "", fmt.Errorf("toJson: %w", err)
	}
	return string(b), nil
}

// JSONMapFromString parses a JSON object from a string. An empty string is an empty map, because a
// document uses this on a request context that is legitimately absent.
func JSONMapFromString(s string) (map[string]any, error) {
	if s == "" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("jsonMapFromString: %w", err)
	}
	return m, nil
}

// Plus1 increments — documents use it to turn a 0-based range index into AWS's 1-based list
// parameters (Filter.1, Filter.2, …).
func Plus1(v any) (int, error) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int(rv.Int()) + 1, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int(rv.Uint()) + 1, nil
	case reflect.Float32, reflect.Float64:
		return int(rv.Float()) + 1, nil
	default:
		return 0, fmt.Errorf("plus1: not a number: %T", v)
	}
}

// KindOf names a value's kind, which is how a document branches on whether a decoded field came back
// as a single object or a list — the central ambiguity of XML-to-map decoding, where a one-element
// list is indistinguishable from a scalar.
func KindOf(v any) string {
	if v == nil {
		return "invalid"
	}
	return reflect.ValueOf(v).Kind().String()
}

// Separator returns a callable that yields "" the first time and sep every time after — how the
// documents join a JSON array without a trailing comma. It is STATEFUL by design, which is safe here
// because a template is parsed and executed per response: each execution calls separator afresh, so
// no two responses ever share one.
func Separator(sep string) func() string {
	first := true
	return func() string {
		if first {
			first = false
			return ""
		}
		return sep
	}
}

// Index walks keys into nested maps and slices, returning nil at the first miss instead of erroring.
// A miss is an answer — the field is absent — so it must be expressible as null rather than fatal.
func Index(item any, keys ...any) any {
	cur := item
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		rv := reflect.ValueOf(cur)
		switch rv.Kind() {
		case reflect.Map:
			kv := reflect.ValueOf(k)
			if !kv.IsValid() || !kv.Type().AssignableTo(rv.Type().Key()) {
				return nil
			}
			got := rv.MapIndex(kv)
			if !got.IsValid() {
				return nil
			}
			cur = got.Interface()
		case reflect.Slice, reflect.Array:
			i, err := Plus1(k)
			if err != nil {
				return nil
			}
			i-- // Plus1 is the only numeric coercion here; undo its increment
			if i < 0 || i >= rv.Len() {
				return nil
			}
			cur = rv.Index(i).Interface()
		default:
			return nil
		}
	}
	return cur
}
