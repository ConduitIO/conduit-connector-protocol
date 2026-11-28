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
	"errors"
	"fmt"

	"github.com/conduitio/conduit-commons/opencdc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/runtime/protoiface"
)

// RecordsReceiver is the Recv-side twin of toproto.RawMessage: a proto.Message
// that a gRPC stream's RecvMsg decodes a v3 record envelope into, straight into
// []opencdc.Record, without building the generated opencdc.v2 message tree.
//
// The gRPC proto codec unmarshals with proto.Unmarshal and frees the receive
// buffer as soon as that returns (grpc/encoding/proto/proto.go), so the decode
// has to happen inside the Unmarshal call and every byte it keeps has to be
// copied. Both hold here; see the ownership note in unmarshal.go.
//
// A RecordsReceiver is reusable: each RecvMsg resets it and decodes into a
// fresh record slice, so the slice handed out by a previous Recv is never
// written again. It is not safe for concurrent use, which matches gRPC's rule
// that one stream has one receiving goroutine.
type RecordsReceiver struct {
	// fallback is the reference decoder for this envelope's message type, used
	// for any bytes the fast path will not vouch for.
	fallback envelopeFallback
	kind     string
	records  []opencdc.Record

	// err holds an opencdc conversion error. Conversion errors used to be
	// raised by fromproto after RecvMsg returned, so they must not travel out
	// of Unmarshal, where gRPC would wrap them in an Internal status error.
	// Wire-format errors are returned from Unmarshal, exactly as they were
	// when the codec itself produced them.
	err error
}

// NewSourceRunResponseReceiver returns a receiver for the Source_Run_Response
// stream, to be passed to grpc.ClientStream.RecvMsg.
func NewSourceRunResponseReceiver() *RecordsReceiver {
	return &RecordsReceiver{fallback: sourceRunResponseFallback, kind: "connector.v3.Source.Run.Response"}
}

// NewDestinationRunRequestReceiver returns a receiver for the
// Destination_Run_Request stream, to be passed to grpc.ServerStream.RecvMsg.
func NewDestinationRunRequestReceiver() *RecordsReceiver {
	return &RecordsReceiver{fallback: destinationRunRequestFallback, kind: "connector.v3.Destination.Run.Request"}
}

// Records returns the records decoded by the last RecvMsg. The caller owns
// them; they do not alias the gRPC receive buffer and are not touched by a
// later RecvMsg on the same receiver.
func (r *RecordsReceiver) Records() []opencdc.Record { return r.records }

// Err returns the opencdc conversion error from the last RecvMsg, if any. A
// wire-format error is reported by RecvMsg itself and never lands here.
func (r *RecordsReceiver) Err() error { return r.err }

// Reset implements proto.Message. proto.Unmarshal calls it before decoding, so
// it must drop the previous result without touching the slice already handed to
// a caller.
func (r *RecordsReceiver) Reset() {
	r.records = nil
	r.err = nil
}

// String implements proto.Message.
func (r *RecordsReceiver) String() string {
	return fmt.Sprintf("%s receiver (%d records)", r.kind, len(r.records))
}

// ProtoReflect implements proto.Message.
func (r *RecordsReceiver) ProtoReflect() protoreflect.Message {
	return &recordsReceiverReflect{r: r}
}

// recordsReceiverReflect is the minimal protoreflect.Message needed to
// unmarshal into a RecordsReceiver. It embeds the protoreflect.Message
// interface so the methods proto.Unmarshal never reaches need no
// implementation; only the three it does reach are overridden. Any other method
// panics, which is intended: a receiver is only ever unmarshaled into. The same
// shape as toproto.rawMessageReflect on the send side.
type recordsReceiverReflect struct {
	protoreflect.Message
	r *RecordsReceiver
}

func (p *recordsReceiverReflect) IsValid() bool { return true }

// Interface is called by proto.Reset at the top of proto.Unmarshal.
func (p *recordsReceiverReflect) Interface() protoreflect.ProtoMessage { return p.r }

func (p *recordsReceiverReflect) ProtoMethods() *protoiface.Methods { return &recordsReceiverMethods }

// recordsReceiverMethods is the proto fast path shared by every
// RecordsReceiver. It reports the message as initialized so proto.Unmarshal
// skips its required-field check, which would otherwise reflect over a message
// that cannot be reflected over; proto3 has no required fields, so there is
// nothing to check.
var recordsReceiverMethods = protoiface.Methods{
	Unmarshal: func(in protoiface.UnmarshalInput) (protoiface.UnmarshalOutput, error) {
		out := protoiface.UnmarshalOutput{Flags: protoiface.UnmarshalInitialized}

		r := receiverOf(in.Message)
		records, err := recordsFromBytes(in.Buf, r.fallback)
		if err != nil {
			var we *wireError
			if errors.As(err, &we) {
				return out, we.err
			}
			r.err = err
			return out, nil
		}
		r.records = records
		return out, nil
	},
}

func receiverOf(m protoreflect.Message) *RecordsReceiver {
	return m.(*recordsReceiverReflect).r //nolint:forcetypeassert // ProtoReflect always returns *recordsReceiverReflect
}
