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

package fromproto

import (
	"encoding/json"
	"errors"
	"math"
	"unicode/utf8"

	"github.com/conduitio/conduit-commons/opencdc"
	opencdcv2 "github.com/conduitio/conduit-commons/proto/opencdc/v2"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	connectorv3 "github.com/conduitio/conduit-connector-protocol/proto/connector/v3"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// This file is the decode twin of toproto/marshal.go. The emit path writes the
// opencdc.v2 wire format straight from a Go record with Record.AppendV2; this
// path reads it straight back into a Go record, so neither direction builds the
// generated opencdc.v2 message tree. Building that tree is the entire cost of
// the old receive path: protobuf allocates a Record, a Change, two Data, a
// Struct, a map[string]*Value and a Value plus its oneof wrapper per field,
// and FromProtoV2 then throws all of it away after stealing the references
// (conduit-commons/opencdc/proto_v2.go).
//
// The wire format is unchanged. This is an implementation gap, not a protocol
// gap: the message still carries a single `repeated opencdc.v2.Record` field 1
// and these bytes are the bytes the generated code produces and accepts.
//
// # Fidelity
//
// A hand-rolled decoder on an untrusted wire is where malformed input turns
// into a panic or, worse, a silently different record. The decoder here is
// therefore deliberately narrow: it decodes only the canonical shape the
// encoder emits — every field at most once (metadata and struct entries at most
// once per key), wire types matching the schema, exactly one kind set on every
// Value, valid UTF-8 in every string — and the moment it sees anything else it
// abandons that record and hands its bytes to proto.Unmarshal +
// Record.FromProtoV2, which is the reference implementation. So every
// non-canonical input (duplicate fields that protobuf merges or overwrites,
// wire-type mismatches that protobuf files under unknown fields, unknown field
// numbers, truncation, deep nesting) produces the reference path's result and
// the reference path's error, by construction rather than by reimplementation.
//
// Unknown fields: protobuf keeps them in the message's unknownFields and
// FromProtoV2 then drops them, because a Go record has nowhere to put them.
// Falling back on an unknown field number reproduces exactly that, including
// protobuf's validation of the skipped bytes.
//
// # Ownership
//
// Every byte the decoder keeps is copied. protobuf's own decoder copies bytes
// fields too (`append(emptyBuf[:], v...)` in internal/impl/codec_gen.go), and
// the gRPC codec frees the receive buffer as soon as Unmarshal returns
// (grpc/encoding/proto/proto.go), so a decoder that aliased the input would
// hand the engine records whose payloads change under it. See
// TestRecordsFromBytesCopiesInput.

// Field numbers of the opencdc.v2 messages, from
// conduit-commons/proto/opencdc/v2/opencdc.proto. They are part of the wire
// contract: changing one is a breaking protocol change.
const (
	// Source_Run_Response and Destination_Run_Request both carry exactly one
	// field: repeated opencdc.v2.Record records = 1.
	fieldEnvelopeRecords = 1

	fieldRecordPosition  = 1
	fieldRecordOperation = 2
	fieldRecordMetadata  = 3
	fieldRecordKey       = 4
	fieldRecordPayload   = 5

	fieldChangeBefore = 1
	fieldChangeAfter  = 2

	fieldDataRawData        = 1
	fieldDataStructuredData = 2

	fieldStructFields = 1
	fieldListItems    = 1

	fieldMapEntryKey   = 1
	fieldMapEntryValue = 2

	fieldValueNull    = 1
	fieldValueBool    = 2
	fieldValueDouble  = 3
	fieldValueString  = 4
	fieldValueInt64   = 5
	fieldValueUint64  = 6
	fieldValueBytes   = 7
	fieldValueList    = 8
	fieldValueStruct  = 9
	fieldValueDecimal = 10
)

// maxFastDepth bounds the nesting the fast path decodes before deferring to
// protobuf. It serves two purposes: it keeps the decoder's own recursion
// shallow, so no crafted message can exhaust the stack, and it is far stricter
// than protobuf's recursion limit (protowire.DefaultRecursionLimit, 10000), so
// a message the fast path refuses on depth is still decoded — or rejected — by
// protobuf rather than by us, and the two paths cannot disagree about where the
// limit is.
//
// Two levels are spent per level of structured-value nesting (the Struct and
// the Value inside it), so this allows ~15 levels of nested maps or lists on
// top of the record, change and data messages. Records carrying CDC rows or
// JSON documents nest a handful of levels; anything deeper still decodes, just
// on the protobuf path.
const maxFastDepth = 32

// errFallback is the only error the fast-path decoders return. It never reaches
// a caller of this package: it means "this record is not the canonical shape,
// decode it with protobuf instead". Keeping it a single opaque sentinel is what
// makes the fidelity argument above hold — the fast path never invents an error
// message of its own.
var errFallback = errors.New("record is not in canonical wire form")

// emptyBytes mirrors protobuf's emptyBuf: a bytes field with explicit presence
// that is present but empty decodes to a non-nil zero-length slice, not to nil.
// RawData and the bytes value kind carry that distinction into the Go record,
// so the decoder has to reproduce it or the two paths disagree.
var emptyBytes = make([]byte, 0)

// wireError marks a protobuf wire-format parse error, as opposed to an
// opencdc conversion error. The two travel differently on the Recv path: a
// wire error has always come out of the gRPC codec (and so reaches the caller
// as a gRPC status error), while a conversion error has always come out of
// fromproto after RecvMsg returned. recordsReceiver keeps that split; see
// recv.go.
type wireError struct{ err error }

func (e *wireError) Error() string { return e.err.Error() }
func (e *wireError) Unwrap() error { return e.err }

// SourceRunResponseFromBytes decodes the wire encoding of a v3
// Source_Run_Response into Go records without building the generated
// opencdc.v2 message tree.
//
// The result is identical to
// fromproto.SourceRunResponse(proto.Unmarshal(b, &Source_Run_Response{})) for
// every input, valid or malformed, including the error: inputs the fast path
// does not recognise are decoded by that reference path instead. Malformed
// bytes always produce an error, never a panic and never a partial record.
//
// The returned records own their bytes; b may be reused as soon as the call
// returns.
func SourceRunResponseFromBytes(b []byte) (pconnector.SourceRunResponse, error) {
	records, err := recordsFromBytes(b, sourceRunResponseFallback)
	if err != nil {
		return pconnector.SourceRunResponse{}, unwrapWireError(err)
	}
	return pconnector.SourceRunResponse{Records: records}, nil
}

// DestinationRunRequestFromBytes decodes the wire encoding of a v3
// Destination_Run_Request into Go records. See SourceRunResponseFromBytes: the
// two messages carry the same single repeated-record field, so the two
// decoders differ only in which message type the reference path falls back to.
func DestinationRunRequestFromBytes(b []byte) (pconnector.DestinationRunRequest, error) {
	records, err := recordsFromBytes(b, destinationRunRequestFallback)
	if err != nil {
		return pconnector.DestinationRunRequest{}, unwrapWireError(err)
	}
	return pconnector.DestinationRunRequest{Records: records}, nil
}

// unwrapWireError strips the wireError marker, so callers of the exported
// decoders see exactly the error the reference path produces.
func unwrapWireError(err error) error {
	var we *wireError
	if errors.As(err, &we) {
		return we.err
	}
	return err
}

// envelopeFallback decodes a whole envelope with the generated message type and
// the stock conversion. It is the reference implementation, used whenever the
// fast path cannot vouch for the bytes.
type envelopeFallback func(b []byte) ([]opencdc.Record, error)

func sourceRunResponseFallback(b []byte) ([]opencdc.Record, error) {
	var msg connectorv3.Source_Run_Response
	if err := proto.Unmarshal(b, &msg); err != nil {
		return nil, &wireError{err: err}
	}
	resp, err := SourceRunResponse(&msg)
	if err != nil {
		return nil, err
	}
	return resp.Records, nil
}

func destinationRunRequestFallback(b []byte) ([]opencdc.Record, error) {
	var msg connectorv3.Destination_Run_Request
	if err := proto.Unmarshal(b, &msg); err != nil {
		return nil, &wireError{err: err}
	}
	req, err := DestinationRunRequest(&msg)
	if err != nil {
		return nil, err
	}
	return req.Records, nil
}

// recordsFromBytes decodes the repeated-record envelope.
//
// Error ordering matches the reference path, which parses the entire envelope
// before converting any record: a wire-format error anywhere in the envelope
// outranks a conversion error in an earlier record. That is why a conversion
// error is held and only returned once every record's bytes have been read,
// and why a wire error restarts the whole envelope on the reference path
// instead of being reported from here.
func recordsFromBytes(b []byte, fallback envelopeFallback) ([]opencdc.Record, error) {
	n := countRecords(b)
	if n < 0 {
		// Not a plain sequence of field-1 records (an unknown field, a
		// wire-type mismatch, truncation): protobuf decides.
		return fallback(b)
	}

	// Always a non-nil slice, even when empty: the reference path builds it
	// with make([]opencdc.Record, len(in.Records)).
	records := make([]opencdc.Record, 0, n)
	var convErr error

	for rest := b; len(rest) > 0; {
		// countRecords already proved the tag and the length prefix parse and
		// that the tag is (fieldEnvelopeRecords, BytesType).
		_, _, tagLen := protowire.ConsumeTag(rest)
		rest = rest[tagLen:]
		body, bodyLen := protowire.ConsumeBytes(rest)
		rest = rest[bodyLen:]

		var rec opencdc.Record
		if err := recordFromWire(&rec, body, 0); err != nil {
			rec = opencdc.Record{} // the failed attempt may have populated fields

			var protoRec opencdcv2.Record
			if err := proto.Unmarshal(body, &protoRec); err != nil {
				// A wire-format error outranks any conversion error found so
				// far, and the reference path is what must report it.
				return fallback(b)
			}
			if err := rec.FromProtoV2(&protoRec); err != nil {
				if convErr == nil {
					convErr = err
				}
				rec = opencdc.Record{}
			}
		}
		records = append(records, rec)
	}

	if convErr != nil {
		return nil, convErr
	}
	return records, nil
}

// countRecords returns the number of field-1 length-delimited records in b, or
// -1 if b is anything other than a plain sequence of them. It reads only tags
// and length prefixes, so it is a cheap pre-pass that lets the record slice be
// allocated once.
func countRecords(b []byte) int {
	count := 0
	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 || num != fieldEnvelopeRecords || wtyp != protowire.BytesType {
			return -1
		}
		b = b[n:]
		_, n = protowire.ConsumeBytes(b)
		if n < 0 {
			return -1
		}
		b = b[n:]
		count++
	}
	return count
}

// recordFromWire decodes one opencdc.v2.Record body into rec. It mirrors
// Record.FromProtoV2 field for field, including the details that are easy to
// get wrong: an absent position stays nil while a present empty one becomes a
// non-nil empty slice, metadata is only allocated when an entry arrives, the
// operation enum is truncated to int32 the way protobuf truncates it, and a key
// or payload whose message carries no oneof case decodes to nil.
func recordFromWire(rec *opencdc.Record, b []byte, depth int) error {
	if depth >= maxFastDepth {
		return errFallback
	}

	// seen guards the singular fields against a second occurrence, which
	// protobuf would overwrite (scalars) or merge (messages). Metadata is
	// repeated on the wire, one occurrence per map entry, so it is not guarded
	// here; duplicate metadata keys are caught in metadataEntryFromWire.
	var seen uint8

	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		if num > fieldRecordPayload {
			return errFallback // unknown field: protobuf retains it, we defer
		}
		if num != fieldRecordMetadata {
			mask := uint8(1) << num // num is 1..5 here, so the mask fits
			if seen&mask != 0 {
				return errFallback
			}
			seen |= mask
		}

		n, err := recordFieldFromWire(rec, num, wtyp, b, depth)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// recordFieldFromWire decodes one field of a record into rec, returning the
// number of bytes consumed from b.
//
//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
func recordFieldFromWire(rec *opencdc.Record, num protowire.Number, wtyp protowire.Type, b []byte, depth int) (int, error) {
	switch num {
	case fieldRecordPosition:
		v, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return 0, errFallback
		}
		// Position is a proto3 implicit-presence bytes field, so protobuf
		// decodes it with the NoZero coder (append(([]byte)(nil), v...)): a
		// present-but-empty position comes back nil, not as an empty slice. A
		// oneof bytes field (raw_data, the bytes value kind) does the
		// opposite. The differential fuzz caught this difference; it is not
		// cosmetic, because an empty position and no position are different
		// things to a connector.
		rec.Position = copyBytesNoZero(v)
		return n, nil

	case fieldRecordOperation:
		v, n := consumeVarintField(b, wtyp)
		if n < 0 {
			return 0, errFallback
		}
		// protobuf decodes an enum field into an int32 and truncates
		// (internal/impl: coderEnum == coderInt32), then FromProtoV2 casts it
		// to opencdc.Operation without validating it.
		rec.Operation = opencdc.Operation(int32(v)) //nolint:gosec // deliberate: protobuf truncates an enum varint to int32
		return n, nil

	case fieldRecordMetadata:
		entry, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return 0, errFallback
		}
		if rec.Metadata == nil {
			// Left nil when no entry arrives: FromProtoV2 assigns the protobuf
			// map, which is nil for an absent field.
			rec.Metadata = make(opencdc.Metadata)
		}
		return n, metadataEntryFromWire(rec.Metadata, entry)

	case fieldRecordKey:
		body, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return 0, errFallback
		}
		key, err := dataFromWire(body, depth+1)
		if err != nil {
			return 0, err
		}
		rec.Key = key
		return n, nil

	case fieldRecordPayload:
		body, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return 0, errFallback
		}
		return n, changeFromWire(&rec.Payload, body, depth+1)

	default:
		// Unreachable: recordFromWire rejects any other field number.
		return 0, errFallback
	}
}

// metadataEntryFromWire decodes one map<string, string> entry into m. An absent
// key or value is the zero string, as protobuf's map coder leaves it; a
// duplicate key is not decoded here because protobuf's last-write-wins is the
// reference path's job.
func metadataEntryFromWire(m opencdc.Metadata, b []byte) error {
	var key, value string
	var seenKey, seenValue bool

	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		v, n := consumeStringField(b, wtyp)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
		switch num {
		case fieldMapEntryKey:
			if seenKey {
				return errFallback
			}
			seenKey, key = true, string(v)
		case fieldMapEntryValue:
			if seenValue {
				return errFallback
			}
			seenValue, value = true, string(v)
		default:
			return errFallback
		}
	}

	if _, ok := m[key]; ok {
		return errFallback
	}
	m[key] = value
	return nil
}

// changeFromWire decodes an opencdc.v2.Change body into c.
func changeFromWire(c *opencdc.Change, b []byte, depth int) error {
	if depth >= maxFastDepth {
		return errFallback
	}

	var seenBefore, seenAfter bool
	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		body, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
		switch num {
		case fieldChangeBefore:
			if seenBefore {
				return errFallback
			}
			seenBefore = true
			d, err := dataFromWire(body, depth+1)
			if err != nil {
				return err
			}
			c.Before = d
		case fieldChangeAfter:
			if seenAfter {
				return errFallback
			}
			seenAfter = true
			d, err := dataFromWire(body, depth+1)
			if err != nil {
				return err
			}
			c.After = d
		default:
			return errFallback
		}
	}
	return nil
}

// dataFromWire decodes an opencdc.v2.Data body. A Data message with no oneof
// case set decodes to a nil Data, which is what dataFromProtoV2 returns for it
// — not an error. An empty structured_data decodes to a non-nil empty
// StructuredData, because structFromProtoV2 always builds the map.
func dataFromWire(b []byte, depth int) (opencdc.Data, error) {
	if depth >= maxFastDepth {
		return nil, errFallback
	}

	var out opencdc.Data
	var seen bool

	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		if num != fieldDataRawData && num != fieldDataStructuredData {
			return nil, errFallback
		}
		if seen {
			// A second oneof case, or the same one twice: protobuf replaces or
			// merges depending on the pair. Not our call to make.
			return nil, errFallback
		}
		seen = true

		v, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		if num == fieldDataRawData {
			out = opencdc.RawData(copyBytes(v))
			continue
		}
		m, err := structFromWire(v, depth+1)
		if err != nil {
			return nil, err
		}
		out = opencdc.StructuredData(m)
	}
	return out, nil
}

// structFromWire decodes an opencdc.v2.Struct body into a Go map. The map is
// always non-nil, matching structFromProtoV2.
func structFromWire(b []byte, depth int) (map[string]any, error) {
	if depth >= maxFastDepth {
		return nil, errFallback
	}

	out := make(map[string]any)
	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		if num != fieldStructFields {
			return nil, errFallback
		}
		entry, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		if err := structEntryFromWire(out, entry, depth); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// structEntryFromWire decodes one map<string, Value> entry into m. Unlike a
// metadata entry, the value must be present: protobuf allocates an empty Value
// for a missing one and valueFromProtoV2 rejects a Value with no kind, so an
// entry without a value is a conversion error the reference path must report.
func structEntryFromWire(m map[string]any, b []byte, depth int) error {
	var key string
	var value any
	var seenKey, seenValue bool

	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errFallback
		}
		b = b[n:]

		//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
		switch num {
		case fieldMapEntryKey:
			if seenKey {
				return errFallback
			}
			v, n := consumeStringField(b, wtyp)
			if n < 0 {
				return errFallback
			}
			seenKey, key = true, string(v)
			b = b[n:]

		case fieldMapEntryValue:
			if seenValue {
				return errFallback
			}
			body, n := consumeBytesField(b, wtyp)
			if n < 0 {
				return errFallback
			}
			v, err := valueFromWire(body, depth+1)
			if err != nil {
				return err
			}
			seenValue, value = true, v
			b = b[n:]

		default:
			return errFallback
		}
	}

	if !seenValue {
		return errFallback
	}
	if _, ok := m[key]; ok {
		return errFallback
	}
	m[key] = value
	return nil
}

// listFromWire decodes an opencdc.v2.List body. The slice is always non-nil,
// matching listFromProtoV2.
func listFromWire(b []byte, depth int) ([]any, error) {
	if depth >= maxFastDepth {
		return nil, errFallback
	}

	out := make([]any, 0, 4)
	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		if num != fieldListItems {
			return nil, errFallback
		}
		item, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]

		v, err := valueFromWire(item, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// valueFromWire decodes an opencdc.v2.Value body into the Go value
// valueFromProtoV2 produces for it, keeping the type exactly: int64 for the
// int64 kind, uint64 for the uint64 kind, []byte for the bytes kind,
// json.Number for the decimal kind, float64 (NaN and ±Inf included) for the
// double kind, and nil for the null kind.
//
// A Value with no kind set is a conversion error on the reference path
// (valueFromProtoV2 rejects a nil Kind), and a Value with two kinds set is a
// protobuf oneof overwrite; both defer.
func valueFromWire(b []byte, depth int) (any, error) {
	if depth >= maxFastDepth {
		return nil, errFallback
	}

	var out any
	var seen bool

	for len(b) > 0 {
		num, wtyp, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errFallback
		}
		b = b[n:]
		if seen {
			return nil, errFallback
		}

		v, n, err := valueKindFromWire(num, wtyp, b, depth)
		if err != nil {
			return nil, err
		}
		b = b[n:]
		out, seen = v, true
	}

	if !seen {
		return nil, errFallback
	}
	return out, nil
}

// valueKindFromWire decodes the single kind field of a Value, returning the Go
// value and the number of bytes consumed from b. The two container kinds are
// handled here and the scalar kinds in valueScalarFromWire.
//
//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
func valueKindFromWire(num protowire.Number, wtyp protowire.Type, b []byte, depth int) (any, int, error) {
	switch num {
	case fieldValueList:
		body, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, 0, errFallback
		}
		l, err := listFromWire(body, depth+1)
		if err != nil {
			return nil, 0, err
		}
		return l, n, nil

	case fieldValueStruct:
		body, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, 0, errFallback
		}
		st, err := structFromWire(body, depth+1)
		if err != nil {
			return nil, 0, err
		}
		return st, n, nil

	default:
		return valueScalarFromWire(num, wtyp, b)
	}
}

// valueScalarFromWire decodes the scalar kind fields of a Value, grouped by
// wire type. It mirrors valueFromProtoV2: the Go type is kept exactly, so an
// int64 stays an int64, a uint64 stays a uint64, bytes stay bytes and a decimal
// comes back as a json.Number holding the literal as written — never parsed
// through a float64.
//
//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
func valueScalarFromWire(num protowire.Number, wtyp protowire.Type, b []byte) (any, int, error) {
	switch num {
	case fieldValueNull, fieldValueBool, fieldValueInt64, fieldValueUint64:
		v, n := consumeVarintField(b, wtyp)
		if n < 0 {
			return nil, 0, errFallback
		}
		return varintKindValue(num, v), n, nil

	case fieldValueDouble:
		if wtyp != protowire.Fixed64Type {
			return nil, 0, errFallback
		}
		v, n := protowire.ConsumeFixed64(b)
		if n < 0 {
			return nil, 0, errFallback
		}
		// NaN and ±Inf are carried as ordinary doubles by the v3 format, so
		// they come back as float64 rather than as the strings structpb
		// produced for them.
		return math.Float64frombits(v), n, nil

	case fieldValueString, fieldValueDecimal:
		v, n := consumeStringField(b, wtyp)
		if n < 0 {
			return nil, 0, errFallback
		}
		if num == fieldValueString {
			return string(v), n, nil
		}
		return json.Number(string(v)), n, nil

	case fieldValueBytes:
		v, n := consumeBytesField(b, wtyp)
		if n < 0 {
			return nil, 0, errFallback
		}
		return copyBytes(v), n, nil

	default:
		return nil, 0, errFallback
	}
}

// varintKindValue maps a decoded varint to the Go value of its Value kind. The
// null kind is nil whatever the varint holds: protobuf stores an out-of-range
// NullValue as-is and valueFromProtoV2 ignores the value.
//
//nolint:exhaustive // the cases are opencdc.v2 field numbers, not protowire's own constants
func varintKindValue(num protowire.Number, v uint64) any {
	switch num {
	case fieldValueNull:
		return nil
	case fieldValueBool:
		return v != 0
	case fieldValueInt64:
		return int64(v) //nolint:gosec // protobuf encodes int64 as its two's-complement uint64
	default: // fieldValueUint64
		return v
	}
}

// consumeBytesField reads a length-delimited field value, rejecting any other
// wire type. protobuf treats a wire-type mismatch as an unknown field rather
// than an error, so a mismatch here means "defer", not "malformed".
func consumeBytesField(b []byte, wtyp protowire.Type) ([]byte, int) {
	if wtyp != protowire.BytesType {
		return nil, -1
	}
	return protowire.ConsumeBytes(b)
}

// consumeStringField reads a length-delimited field value and enforces the
// UTF-8 validity that protobuf enforces on proto3 string fields
// (consumeStringValidateUTF8 in internal/impl/codec_gen.go). Invalid UTF-8 is
// a hard protobuf error, so refusing it here keeps the two paths in step.
func consumeStringField(b []byte, wtyp protowire.Type) ([]byte, int) {
	v, n := consumeBytesField(b, wtyp)
	if n < 0 {
		return nil, -1
	}
	if !utf8.Valid(v) {
		return nil, -1
	}
	return v, n
}

// consumeVarintField reads a varint field value, rejecting any other wire type.
func consumeVarintField(b []byte, wtyp protowire.Type) (uint64, int) {
	if wtyp != protowire.VarintType {
		return 0, -1
	}
	return protowire.ConsumeVarint(b)
}

// copyBytes returns a copy of v that does not alias the receive buffer, for a
// bytes field with explicit presence (a oneof member). An empty value becomes a
// shared non-nil zero-length slice, which is what protobuf's coderBytes
// produces; it has zero capacity, so nothing can be written through it.
func copyBytes(v []byte) []byte {
	if len(v) == 0 {
		return emptyBytes
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out
}

// copyBytesNoZero is copyBytes for a proto3 implicit-presence bytes field,
// which protobuf decodes with the NoZero coder: an empty value becomes nil.
func copyBytesNoZero(v []byte) []byte {
	if len(v) == 0 {
		return nil
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out
}
