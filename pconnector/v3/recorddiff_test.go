// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v3_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/conduitio/conduit-commons/opencdc"
)

// diffRecords reports the first place two record slices differ, as a field
// path, or "" when they are equal. It exists instead of cmp.Diff because the
// differential fuzz target feeds it arbitrarily nested structured data, and
// cmp.Diff's cost grows exponentially with nesting depth — a fuzz input of a
// few hundred bytes can describe a hundred levels, which would show up as a
// fuzz timeout rather than as the pass it is. This walk is linear.
//
// The comparison is exact in the ways that matter on the data path:
//
//   - nil and empty are different, for slices and for maps. protobuf itself
//     distinguishes them (an implicit-presence bytes field decodes empty to
//     nil, a oneof one to an empty slice), and a connector can observe the
//     difference, so the two decode paths must not disagree about it.
//   - a value's Go type is part of the value: int64(1) is not uint64(1) is not
//     json.Number("1") is not float64(1). That typing is the whole point of
//     the v3 wire format.
//   - NaN equals NaN, and the float is compared by bit pattern otherwise, so
//     -0.0 and 0.0 are different.
//
// TestRepresentativeRecordsParityIncludingUnexported covers what this walk
// cannot see (opencdc.Record's unexported serializer field).
func diffRecords(want, got []opencdc.Record) string {
	if (want == nil) != (got == nil) {
		return fmt.Sprintf("records: nil-ness differs (want nil=%t, got nil=%t)", want == nil, got == nil)
	}
	if len(want) != len(got) {
		return fmt.Sprintf("records: length differs (want %d, got %d)", len(want), len(got))
	}
	for i := range want {
		if d := diffRecord(want[i], got[i]); d != "" {
			return fmt.Sprintf("records[%d].%s", i, d)
		}
	}
	return ""
}

func diffRecord(want, got opencdc.Record) string {
	if d := diffRawBytes(want.Position, got.Position); d != "" {
		return "Position: " + d
	}
	if want.Operation != got.Operation {
		return fmt.Sprintf("Operation: want %d, got %d", want.Operation, got.Operation)
	}
	if d := diffMetadata(want.Metadata, got.Metadata); d != "" {
		return "Metadata: " + d
	}
	if d := diffData(want.Key, got.Key); d != "" {
		return "Key: " + d
	}
	if d := diffData(want.Payload.Before, got.Payload.Before); d != "" {
		return "Payload.Before: " + d
	}
	if d := diffData(want.Payload.After, got.Payload.After); d != "" {
		return "Payload.After: " + d
	}
	return ""
}

func diffRawBytes(want, got []byte) string {
	if (want == nil) != (got == nil) {
		return fmt.Sprintf("nil-ness differs (want nil=%t, got nil=%t)", want == nil, got == nil)
	}
	if !bytes.Equal(want, got) {
		return fmt.Sprintf("want %q, got %q", want, got)
	}
	return ""
}

func diffMetadata(want, got opencdc.Metadata) string {
	if (want == nil) != (got == nil) {
		return fmt.Sprintf("nil-ness differs (want nil=%t, got nil=%t)", want == nil, got == nil)
	}
	if len(want) != len(got) {
		return fmt.Sprintf("length differs (want %d, got %d)", len(want), len(got))
	}
	for k, v := range want {
		gv, ok := got[k]
		if !ok {
			return fmt.Sprintf("key %q missing", k)
		}
		if v != gv {
			return fmt.Sprintf("key %q: want %q, got %q", k, v, gv)
		}
	}
	return ""
}

func diffData(want, got opencdc.Data) string {
	switch w := want.(type) {
	case nil:
		if got != nil {
			return fmt.Sprintf("want nil, got %T", got)
		}
		return ""
	case opencdc.RawData:
		g, ok := got.(opencdc.RawData)
		if !ok {
			return fmt.Sprintf("want opencdc.RawData, got %T", got)
		}
		return diffRawBytes(w, g)
	case opencdc.StructuredData:
		g, ok := got.(opencdc.StructuredData)
		if !ok {
			return fmt.Sprintf("want opencdc.StructuredData, got %T", got)
		}
		return diffStructured(map[string]any(w), map[string]any(g))
	default:
		return fmt.Sprintf("unexpected data type %T", want)
	}
}

func diffStructured(want, got map[string]any) string {
	if (want == nil) != (got == nil) {
		return fmt.Sprintf("nil-ness differs (want nil=%t, got nil=%t)", want == nil, got == nil)
	}
	if len(want) != len(got) {
		return fmt.Sprintf("length differs (want %d keys, got %d: %v vs %v)",
			len(want), len(got), sortedKeys(want), sortedKeys(got))
	}
	for _, k := range sortedKeys(want) {
		gv, ok := got[k]
		if !ok {
			return fmt.Sprintf("key %q missing", k)
		}
		if d := diffValue(want[k], gv); d != "" {
			return fmt.Sprintf("[%q]: %s", k, d)
		}
	}
	return ""
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func diffValue(want, got any) string {
	switch w := want.(type) {
	case nil:
		if got != nil {
			return fmt.Sprintf("want nil, got %T(%v)", got, got)
		}
		return ""
	case bool:
		return diffTyped(w, got)
	case string:
		return diffTyped(w, got)
	case int64:
		return diffTyped(w, got)
	case uint64:
		return diffTyped(w, got)
	case json.Number:
		return diffTyped(w, got)
	case float64:
		g, ok := got.(float64)
		if !ok {
			return fmt.Sprintf("want float64(%v), got %T(%v)", w, got, got)
		}
		// Bit-pattern comparison: NaN equals NaN and -0.0 does not equal 0.0.
		if math.Float64bits(w) != math.Float64bits(g) {
			return fmt.Sprintf("want float64 bits %#x, got %#x", math.Float64bits(w), math.Float64bits(g))
		}
		return ""
	case []byte:
		g, ok := got.([]byte)
		if !ok {
			return fmt.Sprintf("want []byte, got %T(%v)", got, got)
		}
		return diffRawBytes(w, g)
	case []any:
		g, ok := got.([]any)
		if !ok {
			return fmt.Sprintf("want []any, got %T(%v)", got, got)
		}
		if (w == nil) != (g == nil) {
			return fmt.Sprintf("list nil-ness differs (want nil=%t, got nil=%t)", w == nil, g == nil)
		}
		if len(w) != len(g) {
			return fmt.Sprintf("list length differs (want %d, got %d)", len(w), len(g))
		}
		for i := range w {
			if d := diffValue(w[i], g[i]); d != "" {
				return fmt.Sprintf("[%d]: %s", i, d)
			}
		}
		return ""
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Sprintf("want map[string]any, got %T(%v)", got, got)
		}
		return diffStructured(w, g)
	default:
		return fmt.Sprintf("unexpected value type %T", want)
	}
}

// diffTyped compares two values that must have the same comparable Go type.
func diffTyped[T comparable](want T, got any) string {
	g, ok := got.(T)
	if !ok {
		return fmt.Sprintf("want %T(%v), got %T(%v)", want, want, got, got)
	}
	if want != g {
		return fmt.Sprintf("want %T(%v), got %T(%v)", want, want, g, g)
	}
	return ""
}
