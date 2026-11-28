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
	"fmt"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit-connector-protocol/pconnector/v3/fromproto"
	"github.com/conduitio/conduit-connector-protocol/pconnector/v3/toproto"
	connectorv3 "github.com/conduitio/conduit-connector-protocol/proto/connector/v3"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/matryer/is"
	"google.golang.org/protobuf/proto"
)

// -- reference decoders -------------------------------------------------------

// referenceSourceDecode is the decode path the protowire decoder replaces:
// protobuf unmarshals a full opencdc.v2 message tree and fromproto converts it.
// It is the oracle for every test and for the differential fuzz target.
func referenceSourceDecode(data []byte) ([]opencdc.Record, error) {
	var msg connectorv3.Source_Run_Response
	if err := proto.Unmarshal(data, &msg); err != nil {
		return nil, err
	}
	resp, err := fromproto.SourceRunResponse(&msg)
	if err != nil {
		return nil, err
	}
	return resp.Records, nil
}

// referenceDestinationDecode is referenceSourceDecode's destination twin.
func referenceDestinationDecode(data []byte) ([]opencdc.Record, error) {
	var msg connectorv3.Destination_Run_Request
	if err := proto.Unmarshal(data, &msg); err != nil {
		return nil, err
	}
	req, err := fromproto.DestinationRunRequest(&msg)
	if err != nil {
		return nil, err
	}
	return req.Records, nil
}

func fastSourceDecode(data []byte) ([]opencdc.Record, error) {
	resp, err := fromproto.SourceRunResponseFromBytes(data)
	return resp.Records, err
}

func fastDestinationDecode(data []byte) ([]opencdc.Record, error) {
	req, err := fromproto.DestinationRunRequestFromBytes(data)
	return req.Records, err
}

// recordCmpOpts is used only by the one test that compares whole records with
// go-cmp, to cover opencdc.Record's unexported serializer field.
// AllowUnexported rather than IgnoreUnexported, so the field is compared
// instead of becoming a blind spot: neither decode path sets it, and the test
// should fail if one starts to. EquateNaNs because the lossless record carries
// NaN, which is not equal to itself.
func recordCmpOpts() cmp.Options {
	return cmp.Options{cmpopts.EquateNaNs(), cmp.AllowUnexported(opencdc.Record{})}
}

// assertDecodeParity requires the fast decoder and the reference decoder to
// agree on the same input: the same records, or the same error.
//
// Errors are compared by message, not just by presence. The fast path never
// invents an error of its own — every error it reports comes from protobuf or
// from Record.FromProtoV2 on the same bytes — so the messages must be equal,
// and the ordering between a wire-format error and a conversion error in an
// earlier record must match too (see the batch-* corpus cases).
//
// The one part of the message that is not compared is which struct field the
// reference blames when several of them are invalid, because the reference
// itself does not decide it: structFromProtoV2 ranges over a Go map, so the
// key it reports is whichever one the runtime's randomised iteration order
// reaches first. The differential fuzz target found this. See
// normalizeConvError.
func assertDecodeParity(t *testing.T, data []byte, fast, reference func([]byte) ([]opencdc.Record, error)) {
	t.Helper()

	wantRecords, wantErr := reference(data)
	gotRecords, gotErr := fast(data)

	switch {
	case wantErr != nil && gotErr == nil:
		t.Fatalf("reference failed but decoder succeeded\nreference error: %v\ndecoded %d records", wantErr, len(gotRecords))
	case wantErr == nil && gotErr != nil:
		t.Fatalf("decoder failed but reference succeeded\ndecoder error: %v\nreference decoded %d records", gotErr, len(wantRecords))
	case wantErr != nil && gotErr != nil:
		if normalizeConvError(wantErr) != normalizeConvError(gotErr) {
			t.Fatalf("errors differ\nreference: %v\ndecoder:   %v", wantErr, gotErr)
		}
		return
	}

	if diff := diffRecords(wantRecords, gotRecords); diff != "" {
		t.Fatalf("records differ (reference vs decoder): %s", diff)
	}
}

// structFieldErrPrefix is the prefix structFromProtoV2 puts on an error from a
// struct field. Everything from here on depends on Go's map iteration order.
const structFieldErrPrefix = "error converting field [key "

// normalizeConvError drops the part of a conversion-error message that the
// reference path does not determine.
//
// structFromProtoV2 ranges over the proto Struct's Fields map, so when more
// than one field of a struct is invalid, the key it names — and the rest of the
// path below it — is whichever field Go's randomised map iteration reaches
// first. Two runs of the reference on the same bytes can disagree with each
// other, so requiring the fast path to match it exactly would be requiring it
// to match a coin flip.
//
// What is still compared exactly: the deterministic prefix (which record, and
// the key/payload/before/after chain down to the first struct), and the
// terminal error. The terminal error is the part that says what was actually
// wrong, and under a struct field it is always opencdc.ErrInvalidProtoDataType.
func normalizeConvError(err error) string {
	msg := err.Error()
	i := strings.Index(msg, structFieldErrPrefix)
	if i < 0 {
		return msg
	}
	terminal := msg
	if j := strings.LastIndex(msg, ": "); j >= 0 {
		terminal = msg[j+2:]
	}
	return msg[:i] + "error converting field <unordered>: " + terminal
}

// TestRepresentativeRecordsParityIncludingUnexported compares whole records
// with go-cmp, which sees the unexported fields diffRecords cannot. It runs on
// the fixed representative corpus only: go-cmp's cost grows exponentially with
// nesting depth, so it cannot be the fuzz target's comparator.
func TestRepresentativeRecordsParityIncludingUnexported(t *testing.T) {
	is := is.New(t)

	data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: representativeRecords(),
	})
	is.NoErr(err)

	want, err := referenceSourceDecode(data)
	is.NoErr(err)
	got, err := fastSourceDecode(data)
	is.NoErr(err)

	if diff := cmp.Diff(want, got, recordCmpOpts()); diff != "" {
		t.Fatalf("records differ (-reference +decoder):\n%s", diff)
	}
}

// -- parity on valid input ----------------------------------------------------

// TestSourceRunResponseFromBytesParity proves the protowire decoder produces
// exactly the records the unmarshal + fromproto path produces, for every
// representative record on its own and for a multi-record batch.
func TestSourceRunResponseFromBytesParity(t *testing.T) {
	is := is.New(t)

	for i, rec := range representativeRecords() {
		data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
			Records: []opencdc.Record{rec},
		})
		is.NoErr(err)

		t.Run(fmt.Sprintf("record-%d", i), func(t *testing.T) {
			assertDecodeParity(t, data, fastSourceDecode, referenceSourceDecode)
		})
	}

	batch, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: representativeRecords(),
	})
	is.NoErr(err)
	assertDecodeParity(t, batch, fastSourceDecode, referenceSourceDecode)
}

// TestDestinationRunRequestFromBytesParity is the destination-side twin.
func TestDestinationRunRequestFromBytesParity(t *testing.T) {
	is := is.New(t)

	data, err := toproto.DestinationRunRequestBytes(nil, pconnector.DestinationRunRequest{
		Records: representativeRecords(),
	})
	is.NoErr(err)
	assertDecodeParity(t, data, fastDestinationDecode, referenceDestinationDecode)
}

// TestFromBytesRoundTrip closes the loop with the encoder: encode with the
// AppendV2 fast path, decode with the protowire fast path, and the lossless
// value kinds must still be intact. The two hand-rolled paths could agree with
// each other and both be wrong, so this asserts the values, not just parity.
func TestFromBytesRoundTrip(t *testing.T) {
	is := is.New(t)

	data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: []opencdc.Record{lossyRecord()},
	})
	is.NoErr(err)

	resp, err := fromproto.SourceRunResponseFromBytes(data)
	is.NoErr(err)
	is.Equal(1, len(resp.Records))

	assertLosslessAfter(t, resp.Records[0].Payload.After)

	if diff := diffRecords([]opencdc.Record{lossyRecord()}, resp.Records); diff != "" {
		t.Fatalf("record did not survive the round trip: %s", diff)
	}
}

// TestFromBytesEmptyEnvelope proves an empty envelope decodes to a non-nil
// empty record slice, the way the reference path's make([]opencdc.Record, 0)
// does. A connector that distinguishes nil from empty must not be able to tell
// the paths apart.
func TestFromBytesEmptyEnvelope(t *testing.T) {
	for _, data := range [][]byte{nil, {}} {
		assertDecodeParity(t, data, fastSourceDecode, referenceSourceDecode)

		resp, err := fromproto.SourceRunResponseFromBytes(data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Records == nil {
			t.Fatal("records slice must be non-nil for an empty envelope")
		}
		if len(resp.Records) != 0 {
			t.Fatalf("expected no records, got %d", len(resp.Records))
		}
	}
}

// TestRecordsFromBytesCopiesInput proves the decoder does not alias the input
// buffer. The gRPC codec frees the receive buffer as soon as Unmarshal returns,
// so an aliasing decoder would hand the engine records whose position, raw data
// and byte values change under it — silent corruption, invariant 6.
func TestRecordsFromBytesCopiesInput(t *testing.T) {
	is := is.New(t)

	rec := opencdc.Record{
		Position:  opencdc.Position("position-bytes"),
		Operation: opencdc.OperationCreate,
		Metadata:  opencdc.Metadata{"meta-key": "meta-value"},
		Key:       opencdc.RawData("raw-key-bytes"),
		Payload: opencdc.Change{
			After: opencdc.StructuredData{
				"str":   "string-value",
				"bytes": []byte("byte-value"),
				"dec":   lossyStructuredData()["decimal"],
			},
		},
	}

	data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: []opencdc.Record{rec},
	})
	is.NoErr(err)

	resp, err := fromproto.SourceRunResponseFromBytes(data)
	is.NoErr(err)

	// Scribble over the whole wire buffer, as a reused gRPC buffer would.
	for i := range data {
		data[i] = 0xff
	}

	if diff := diffRecords([]opencdc.Record{rec}, resp.Records); diff != "" {
		t.Fatalf("decoded record aliases the input buffer: %s", diff)
	}
}

// -- parity on malformed and non-canonical input ------------------------------

// TestFromBytesMalformedParity walks the hand-written malformed and
// non-canonical corpus: every case must give the same answer as the reference,
// whether that answer is a record or an error. These are the shapes a
// hand-rolled decoder gets wrong — duplicate fields protobuf merges, wire-type
// mismatches protobuf files under unknown fields, a Value with no kind or two,
// invalid UTF-8, truncation.
func TestFromBytesMalformedParity(t *testing.T) {
	for name, data := range malformedCorpus(t) {
		t.Run(name, func(t *testing.T) {
			assertDecodeParity(t, data, fastSourceDecode, referenceSourceDecode)
			assertDecodeParity(t, data, fastDestinationDecode, referenceDestinationDecode)
		})
	}
}

// TestFromBytesMalformedNeverSilent proves that none of the clearly malformed
// cases is accepted silently: each one must produce an error on both paths. A
// decoder that returned a plausible-looking record for broken bytes would be a
// data-integrity bug, not a performance one.
func TestFromBytesMalformedNeverSilent(t *testing.T) {
	corpus := malformedCorpus(t)
	for _, name := range []string{
		"record-truncated-length",
		"value-no-kind",
		"struct-entry-no-value",
		"metadata-value-invalid-utf8",
		"envelope-trailing-garbage",
	} {
		data, ok := corpus[name]
		if !ok {
			t.Fatalf("corpus case %q missing", name)
		}
		t.Run(name, func(t *testing.T) {
			if _, err := fromproto.SourceRunResponseFromBytes(data); err == nil {
				t.Fatal("expected an error, got none")
			}
			if _, err := referenceSourceDecode(data); err == nil {
				t.Fatal("reference accepted the input; the corpus case is wrong, not the decoder")
			}
		})
	}
}

// -- fuzz ---------------------------------------------------------------------

// FuzzSourceRunResponseFromBytes is the differential fuzz target: for the same
// bytes, the protowire decoder and the unmarshal + fromproto reference must
// return identical records or identical errors. It is the gate on a hand-rolled
// decoder of untrusted input — malformed bytes must never panic, never be
// accepted silently, and never decode to a different record than protobuf would
// produce.
//
// The seed corpus is the representative records (via the encoder), plus the
// hand-written malformed and non-canonical corpus, plus truncations and
// single-byte corruptions of a valid batch.
func FuzzSourceRunResponseFromBytes(f *testing.F) {
	addFuzzSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		assertDecodeParity(t, data, fastSourceDecode, referenceSourceDecode)
	})
}

// FuzzDestinationRunRequestFromBytes is the destination-side differential fuzz
// target. The two decoders share the record decoder but not the message type
// they fall back to, so both directions are fuzzed.
func FuzzDestinationRunRequestFromBytes(f *testing.F) {
	addFuzzSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		assertDecodeParity(t, data, fastDestinationDecode, referenceDestinationDecode)
	})
}

func addFuzzSeeds(f *testing.F) {
	f.Helper()

	f.Add([]byte(nil))
	f.Add([]byte{})

	// One seed per representative record, and one for the whole batch.
	for _, rec := range representativeRecords() {
		data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
			Records: []opencdc.Record{rec},
		})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}

	batch, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: representativeRecords(),
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(batch)

	// Truncations: every length prefix and every tag boundary in the batch is a
	// chance to read past the end of the buffer.
	for n := 1; n < len(batch); n += 7 {
		f.Add(batch[:n])
	}

	// Single-byte corruptions, which flip wire types, field numbers and lengths.
	for i := 0; i < len(batch); i += 11 {
		corrupt := append([]byte(nil), batch...)
		corrupt[i] ^= 0xff
		f.Add(corrupt)
	}

	for _, data := range malformedCorpus(f) {
		f.Add(data)
	}
}

// -- benchmarks ---------------------------------------------------------------

// recordsSink keeps benchmark results alive.
var recordsSink []opencdc.Record

// BenchmarkSourceRunResponseFromBytes reports the protowire decode cost: the
// "after" number.
func BenchmarkSourceRunResponseFromBytes(b *testing.B) {
	data := benchData(b)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := fromproto.SourceRunResponseFromBytes(data)
		if err != nil {
			b.Fatal(err)
		}
		recordsSink = resp.Records
	}
}

// BenchmarkSourceRunResponseUnmarshalFromProto is the "before": protobuf builds
// the opencdc.v2 message tree and fromproto converts it.
func BenchmarkSourceRunResponseUnmarshalFromProto(b *testing.B) {
	data := benchData(b)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var msg connectorv3.Source_Run_Response
		if err := proto.Unmarshal(data, &msg); err != nil {
			b.Fatal(err)
		}
		resp, err := fromproto.SourceRunResponse(&msg)
		if err != nil {
			b.Fatal(err)
		}
		recordsSink = resp.Records
	}
}

// BenchmarkDestinationRunRequestFromBytes and its reference twin cover the
// other record-carrying receive path, which a standalone pipeline pays on top
// of the source one.
func BenchmarkDestinationRunRequestFromBytes(b *testing.B) {
	data := benchDataDestination(b)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req, err := fromproto.DestinationRunRequestFromBytes(data)
		if err != nil {
			b.Fatal(err)
		}
		recordsSink = req.Records
	}
}

func BenchmarkDestinationRunRequestUnmarshalFromProto(b *testing.B) {
	data := benchDataDestination(b)

	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var msg connectorv3.Destination_Run_Request
		if err := proto.Unmarshal(data, &msg); err != nil {
			b.Fatal(err)
		}
		req, err := fromproto.DestinationRunRequest(&msg)
		if err != nil {
			b.Fatal(err)
		}
		recordsSink = req.Records
	}
}

func benchData(b *testing.B) []byte {
	b.Helper()
	data, err := toproto.SourceRunResponseBytes(nil, pconnector.SourceRunResponse{
		Records: []opencdc.Record{lossyRecord()},
	})
	if err != nil {
		b.Fatal(err)
	}
	return data
}

func benchDataDestination(b *testing.B) []byte {
	b.Helper()
	data, err := toproto.DestinationRunRequestBytes(nil, pconnector.DestinationRunRequest{
		Records: []opencdc.Record{lossyRecord()},
	})
	if err != nil {
		b.Fatal(err)
	}
	return data
}
