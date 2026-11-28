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
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// This file builds wire bytes by hand, because the shapes that matter here are
// the ones no encoder in this repo produces: duplicate fields, oneof fields set
// twice, wire-type mismatches, invalid UTF-8, truncation, deep nesting. They
// are what separates a decoder that agrees with protobuf from one that only
// agrees on its own output.
//
// Field numbers are spelled out rather than imported, so a renumbering in the
// proto file breaks these tests loudly instead of silently moving with it.

// -- wire builders ------------------------------------------------------------

func bytesField(num protowire.Number, v []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), v)
}

func stringField(num protowire.Number, v string) []byte {
	return bytesField(num, []byte(v))
}

func varintField(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), v)
}

func fixed64Field(num protowire.Number, v uint64) []byte {
	return protowire.AppendFixed64(protowire.AppendTag(nil, num, protowire.Fixed64Type), v)
}

func concat(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// envelope wraps record bodies as the repeated field 1 of a
// Source_Run_Response / Destination_Run_Request.
func envelope(recordBodies ...[]byte) []byte {
	fields := make([][]byte, 0, len(recordBodies))
	for _, body := range recordBodies {
		fields = append(fields, bytesField(1, body))
	}
	return concat(fields...)
}

// Record field builders (position 1, operation 2, metadata 3, key 4, payload 5).
func recPosition(v []byte) []byte  { return bytesField(1, v) }
func recOperation(v uint64) []byte { return varintField(2, v) }
func recMetadata(entry []byte) []byte {
	return bytesField(3, entry)
}
func recKey(data []byte) []byte       { return bytesField(4, data) }
func recPayload(change []byte) []byte { return bytesField(5, change) }

// Change field builders (before 1, after 2).
func changeAfter(data []byte) []byte  { return bytesField(2, data) }
func changeBefore(data []byte) []byte { return bytesField(1, data) }

// Data field builders (raw_data 1, structured_data 2).
func dataRaw(v []byte) []byte       { return bytesField(1, v) }
func dataStruct(body []byte) []byte { return bytesField(2, body) }

// Struct/map entry builders (fields 1; entry key 1, value 2).
func structEntry(entry []byte) []byte { return bytesField(1, entry) }
func entryKey(k string) []byte        { return stringField(1, k) }
func entryValue(v []byte) []byte      { return bytesField(2, v) }

// Value kind builders.
func valNull(v uint64) []byte      { return varintField(1, v) }
func valBool(v uint64) []byte      { return varintField(2, v) }
func valDouble(bits uint64) []byte { return fixed64Field(3, bits) }
func valString(v string) []byte    { return stringField(4, v) }
func valInt64(v uint64) []byte     { return varintField(5, v) }
func valUint64(v uint64) []byte    { return varintField(6, v) }
func valBytes(v []byte) []byte     { return bytesField(7, v) }
func valList(body []byte) []byte   { return bytesField(8, body) }
func valStruct(body []byte) []byte { return bytesField(9, body) }
func valDecimal(v string) []byte   { return stringField(10, v) }
func listItem(value []byte) []byte { return bytesField(1, value) }

// structuredAfter builds a payload whose after is structured data with one
// field holding the given Value body.
func structuredAfter(key string, value []byte) []byte {
	return recPayload(changeAfter(dataStruct(structEntry(concat(entryKey(key), entryValue(value))))))
}

// nestedStructValue builds a Value nested depth levels deep, deeper than the
// fast path's nesting limit at the sizes used below, so the fast path has to
// defer to protobuf.
func nestedStructValue(depth int) []byte {
	value := valInt64(1)
	for i := 0; i < depth; i++ {
		value = valStruct(structEntry(concat(entryKey("n"), entryValue(value))))
	}
	return value
}

// -- corpus -------------------------------------------------------------------

// malformedCorpus returns the hand-written malformed and non-canonical wire
// inputs. Every case is an input the fast path must not decode on its own
// authority: each one either is broken, or has a shape whose meaning is decided
// by protobuf's merge and unknown-field rules rather than by the schema.
func malformedCorpus(tb testing.TB) map[string][]byte {
	tb.Helper()

	validRecord := concat(
		recPosition([]byte("pos")),
		recOperation(1),
		recMetadata(concat(entryKey("k"), entryValue([]byte("v")))),
		recKey(dataRaw([]byte("key"))),
		recPayload(changeAfter(dataStruct(structEntry(concat(entryKey("f"), entryValue(valInt64(42))))))),
	)
	valid := envelope(validRecord)

	corpus := map[string][]byte{
		// Envelope level.
		"envelope-unknown-field":         concat(varintField(2, 7), valid),
		"envelope-trailing-garbage":      concat(valid, []byte{0xff}),
		"envelope-record-wrong-wiretype": varintField(1, 3),
		"envelope-zero-field-number":     {0x00, 0x00},
		"envelope-group-wiretype":        protowire.AppendTag(nil, 1, protowire.StartGroupType),
		"envelope-record-truncated-length": protowire.AppendVarint(
			protowire.AppendTag(nil, 1, protowire.BytesType), 99,
		),
		"envelope-empty-record": envelope(nil),

		// Record level.
		"record-truncated-length": envelope(protowire.AppendVarint(
			protowire.AppendTag(nil, 4, protowire.BytesType), 99,
		)),
		"record-duplicate-position": envelope(concat(recPosition([]byte("a")), recPosition([]byte("b")))),
		"record-duplicate-key": envelope(concat(
			recKey(dataRaw([]byte("a"))),
			recKey(dataStruct(nil)),
		)),
		"record-duplicate-payload": envelope(concat(
			recPayload(changeBefore(dataRaw([]byte("b")))),
			recPayload(changeAfter(dataRaw([]byte("a")))),
		)),
		"record-duplicate-operation":      envelope(concat(recOperation(1), recOperation(4))),
		"record-unknown-field":            envelope(concat(validRecord, varintField(6, 1))),
		"record-operation-wrong-wiretype": envelope(stringField(2, "create")),
		"record-operation-huge-varint":    envelope(recOperation(0xffffffffffffffff)),
		"record-operation-int32-overflow": envelope(recOperation(1 << 40)),
		"record-position-empty":           envelope(recPosition(nil)),
		"record-key-empty-data":           envelope(recKey(nil)),
		"record-payload-empty-change":     envelope(recPayload(nil)),

		// Metadata.
		"metadata-duplicate-key": envelope(concat(
			recMetadata(concat(entryKey("k"), entryValue([]byte("1")))),
			recMetadata(concat(entryKey("k"), entryValue([]byte("2")))),
		)),
		"metadata-empty-entry":        envelope(recMetadata(nil)),
		"metadata-key-only":           envelope(recMetadata(entryKey("k"))),
		"metadata-value-only":         envelope(recMetadata(entryValue([]byte("v")))),
		"metadata-key-invalid-utf8":   envelope(recMetadata(bytesField(1, []byte{0xff, 0xfe}))),
		"metadata-value-invalid-utf8": envelope(recMetadata(bytesField(2, []byte{0xff, 0xfe}))),
		"metadata-unknown-field-in-entry": envelope(recMetadata(concat(
			entryKey("k"), entryValue([]byte("v")), varintField(3, 1),
		))),
		"metadata-duplicate-field-in-entry": envelope(recMetadata(concat(
			entryKey("a"), entryKey("b"), entryValue([]byte("v")),
		))),
		"metadata-wrong-wiretype": envelope(varintField(3, 1)),

		// Data oneof.
		"data-both-oneof-cases": envelope(recKey(concat(
			dataRaw([]byte("raw")),
			dataStruct(nil),
		))),
		"data-raw-twice":          envelope(recKey(concat(dataRaw([]byte("a")), dataRaw([]byte("b"))))),
		"data-struct-twice":       envelope(recKey(concat(dataStruct(nil), dataStruct(nil)))),
		"data-unknown-field":      envelope(recKey(varintField(3, 1))),
		"data-raw-empty":          envelope(recKey(dataRaw(nil))),
		"data-struct-empty":       envelope(recKey(dataStruct(nil))),
		"data-raw-wrong-wiretype": envelope(recKey(varintField(1, 1))),

		// Struct entries.
		"struct-entry-no-value": envelope(recPayload(changeAfter(dataStruct(
			structEntry(entryKey("f")),
		)))),
		"struct-entry-no-key": envelope(recPayload(changeAfter(dataStruct(
			structEntry(entryValue(valInt64(1))),
		)))),
		"struct-entry-empty": envelope(recPayload(changeAfter(dataStruct(structEntry(nil))))),
		"struct-duplicate-key": envelope(recPayload(changeAfter(dataStruct(concat(
			structEntry(concat(entryKey("f"), entryValue(valInt64(1)))),
			structEntry(concat(entryKey("f"), entryValue(valInt64(2)))),
		))))),
		"struct-duplicate-value-in-entry": envelope(recPayload(changeAfter(dataStruct(
			structEntry(concat(entryKey("f"), entryValue(valInt64(1)), entryValue(valString("x")))),
		)))),
		"struct-key-invalid-utf8": envelope(recPayload(changeAfter(dataStruct(
			structEntry(concat(bytesField(1, []byte{0xff}), entryValue(valInt64(1)))),
		)))),
		"struct-unknown-field": envelope(recPayload(changeAfter(dataStruct(varintField(2, 1))))),

		// Values.
		"value-no-kind": envelope(structuredAfter("f", nil)),
		// Two invalid values in one struct. The reference blames whichever key
		// Go's map iteration reaches first, so this is the case that pins down
		// what error parity can and cannot mean; found by the fuzz target.
		"struct-two-invalid-values": envelope(recPayload(changeAfter(dataStruct(concat(
			structEntry(concat(entryKey("a"), entryValue(nil))),
			structEntry(concat(entryKey("b"), entryValue(nil))),
		))))),
		"value-two-kinds":             envelope(structuredAfter("f", concat(valInt64(1), valString("x")))),
		"value-null-nonzero":          envelope(structuredAfter("f", valNull(7))),
		"value-bool-nonzero":          envelope(structuredAfter("f", valBool(7))),
		"value-bytes-empty":           envelope(structuredAfter("f", valBytes(nil))),
		"value-string-invalid-utf8":   envelope(structuredAfter("f", bytesField(4, []byte{0xff}))),
		"value-decimal-invalid-utf8":  envelope(structuredAfter("f", bytesField(10, []byte{0xff}))),
		"value-decimal-not-a-number":  envelope(structuredAfter("f", valDecimal("not-a-number"))),
		"value-decimal-empty":         envelope(structuredAfter("f", valDecimal(""))),
		"value-double-nan":            envelope(structuredAfter("f", valDouble(0x7ff8000000000000))),
		"value-double-wrong-wiretype": envelope(structuredAfter("f", varintField(3, 1))),
		"value-int64-negative":        envelope(structuredAfter("f", valInt64(0xffffffffffffffff))),
		"value-uint64-max":            envelope(structuredAfter("f", valUint64(0xffffffffffffffff))),
		"value-unknown-field":         envelope(structuredAfter("f", varintField(11, 1))),
		"value-truncated-varint": envelope(structuredAfter("f",
			protowire.AppendTag(nil, 5, protowire.VarintType))),

		// Lists.
		"list-empty":        envelope(structuredAfter("f", valList(nil))),
		"list-item-no-kind": envelope(structuredAfter("f", valList(listItem(nil)))),
		"list-wrong-field":  envelope(structuredAfter("f", valList(varintField(2, 1)))),
		"list-nested-lists": envelope(structuredAfter("f", valList(listItem(valList(listItem(valInt64(1))))))),

		// Nesting deeper than the fast path's limit: protobuf must decide.
		// The deepest cases are well past it, to pin down that the fast path
		// gives up rather than recursing until the stack goes.
		"deep-nesting-struct":      envelope(structuredAfter("f", nestedStructValue(20))),
		"deep-nesting-list":        envelope(structuredAfter("f", deepList(20))),
		"deep-nesting-struct-2000": envelope(structuredAfter("f", nestedStructValue(2000))),
		"deep-nesting-list-2000":   envelope(structuredAfter("f", deepList(2000))),

		// Multiple records where only a later one is broken, which is what
		// pins down the error ordering between the two paths.
		"batch-second-record-broken": envelope(validRecord, protowire.AppendVarint(
			protowire.AppendTag(nil, 4, protowire.BytesType), 99,
		)),
		"batch-conversion-error-then-wire-error": envelope(
			structuredAfter("f", nil), // conversion error: a Value with no kind
			protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.BytesType), 99),
		),
		"batch-wire-error-then-conversion-error": envelope(
			protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.BytesType), 99),
			structuredAfter("f", nil),
		),
		"batch-two-conversion-errors": envelope(
			structuredAfter("a", nil),
			structuredAfter("b", nil),
		),
		"batch-valid-then-conversion-error": envelope(validRecord, structuredAfter("f", nil)),
	}

	return corpus
}

// deepList builds a Value nested depth levels deep through lists.
func deepList(depth int) []byte {
	value := valInt64(1)
	for i := 0; i < depth; i++ {
		value = valList(listItem(value))
	}
	return value
}
