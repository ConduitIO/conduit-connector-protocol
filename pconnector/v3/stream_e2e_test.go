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
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit-connector-protocol/pconnector/v3/client"
	"github.com/conduitio/conduit-connector-protocol/pconnector/v3/server"
	connectorv3 "github.com/conduitio/conduit-connector-protocol/proto/connector/v3"
	"github.com/matryer/is"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// These tests drive the record-carrying run streams over a real gRPC
// connection, because the protowire decoder is reached through the gRPC codec
// (RecvMsg on a fromproto.RecordsReceiver) and not by any direct call. A
// decoder that is right in isolation but wrong in the plumbing — aliasing the
// codec's buffer, or clobbering the previous batch on reuse — would pass every
// unit test in this package and corrupt records in production.
//
// Two batches are always sent, never one: the receiver is reused across Recv
// calls, so the first batch has to survive the second.

const e2eTimeout = 30 * time.Second

// secondBatch is a batch distinct from representativeRecords, used as the
// second message on a stream.
func secondBatch() []opencdc.Record {
	return []opencdc.Record{
		{
			Position:  opencdc.Position("second-batch-1"),
			Operation: opencdc.OperationUpdate,
			Metadata:  opencdc.Metadata{"batch": "2"},
			Key:       opencdc.StructuredData{"id": uint64(2)},
			Payload: opencdc.Change{
				Before: opencdc.RawData("before"),
				After:  opencdc.StructuredData{"items": []any{int64(9), "nine", []byte{0x09}}},
			},
		},
		{
			Operation: opencdc.OperationDelete,
			Key:       opencdc.RawData("gone"),
		},
	}
}

// TestSourceRunStreamEndToEnd proves a source plugin's records cross a real
// gRPC stream and arrive intact at the engine side, through the AppendV2
// encoder on Send and the protowire decoder on Recv.
func TestSourceRunStreamEndToEnd(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), e2eTimeout)
	defer cancel()

	batches := [][]opencdc.Record{representativeRecords(), secondBatch()}
	plugin := &fakeSourcePlugin{batches: batches, done: make(chan struct{})}

	conn := serveSource(t, plugin)
	sourceClient := client.NewSourcePluginClient(conn)

	stream := sourceClient.NewStream()
	is.NoErr(sourceClient.Run(ctx, stream))

	// Receive both batches before inspecting either, so a receiver that reused
	// its record slice would show up as the first batch changing under us.
	got := make([][]opencdc.Record, 0, len(batches))
	for range batches {
		resp, err := stream.Client().Recv()
		is.NoErr(err)
		got = append(got, resp.Records)
	}

	for i := range batches {
		if diff := diffRecords(batches[i], got[i]); diff != "" {
			t.Fatalf("batch %d did not survive the stream: %s", i, diff)
		}
	}

	// Let the plugin's Run return.
	is.NoErr(stream.Client().Send(pconnector.SourceRunRequest{
		AckPositions: []opencdc.Position{opencdc.Position("ack")},
	}))
	select {
	case <-plugin.done:
	case <-ctx.Done():
		t.Fatal("plugin Run did not return")
	}
}

// TestDestinationRunStreamEndToEnd is the destination-side twin: the engine
// sends records to a destination plugin, and the plugin must see them intact.
func TestDestinationRunStreamEndToEnd(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), e2eTimeout)
	defer cancel()

	batches := [][]opencdc.Record{representativeRecords(), secondBatch()}
	plugin := &fakeDestinationPlugin{
		want:     len(batches),
		received: make(chan [][]opencdc.Record, 1),
	}

	conn := serveDestination(t, plugin)
	destClient := client.NewDestinationPluginClient(conn)

	stream := destClient.NewStream()
	is.NoErr(destClient.Run(ctx, stream))

	for _, batch := range batches {
		is.NoErr(stream.Client().Send(pconnector.DestinationRunRequest{Records: batch}))
	}

	var got [][]opencdc.Record
	select {
	case got = <-plugin.received:
	case <-ctx.Done():
		t.Fatal("destination plugin did not receive both batches")
	}

	for i := range batches {
		if diff := diffRecords(batches[i], got[i]); diff != "" {
			t.Fatalf("batch %d did not survive the stream: %s", i, diff)
		}
	}
}

// -- fakes and plumbing -------------------------------------------------------

// fakeSourcePlugin sends a fixed set of batches and then waits for one request
// before returning. The embedded interface is nil: the test only drives Run, so
// any other call is a bug and panics rather than passing silently.
type fakeSourcePlugin struct {
	pconnector.SourcePlugin

	batches [][]opencdc.Record
	done    chan struct{}
}

func (p *fakeSourcePlugin) Run(_ context.Context, stream pconnector.SourceRunStream) error {
	defer close(p.done)

	srv := stream.Server()
	for _, batch := range p.batches {
		if err := srv.Send(pconnector.SourceRunResponse{Records: batch}); err != nil {
			return err
		}
	}
	_, err := srv.Recv()
	return err
}

// fakeDestinationPlugin collects the batches it receives and publishes them
// once it has want of them.
type fakeDestinationPlugin struct {
	pconnector.DestinationPlugin

	want     int
	received chan [][]opencdc.Record
}

func (p *fakeDestinationPlugin) Run(_ context.Context, stream pconnector.DestinationRunStream) error {
	srv := stream.Server()

	batches := make([][]opencdc.Record, 0, p.want)
	for i := 0; i < p.want; i++ {
		req, err := srv.Recv()
		if err != nil {
			return err
		}
		batches = append(batches, req.Records)
	}
	// Published only after every batch is in, so a decoder that reused its
	// record slice across Recv calls would be caught by the comparison.
	p.received <- batches

	// Ack nothing in particular; the test does not read the acks.
	return srv.Send(pconnector.DestinationRunResponse{})
}

func serveSource(t *testing.T, impl pconnector.SourcePlugin) *grpc.ClientConn {
	t.Helper()
	return serve(t, func(srv *grpc.Server) {
		connectorv3.RegisterSourcePluginServer(srv, server.NewSourcePluginServer(impl))
	})
}

func serveDestination(t *testing.T, impl pconnector.DestinationPlugin) *grpc.ClientConn {
	t.Helper()
	return serve(t, func(srv *grpc.Server) {
		connectorv3.RegisterDestinationPluginServer(srv, server.NewDestinationPluginServer(impl))
	})
}

// serve starts a gRPC server on an in-memory listener and returns a connected
// client. bufconn keeps the test hermetic — no ports, no sockets — while still
// running the real codec, which is the part under test.
func serve(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer()
	register(srv)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	t.Cleanup(func() {
		_ = conn.Close()
		srv.Stop()
		if err := <-serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve: %v", err)
		}
		_ = lis.Close()
	})

	return conn
}
