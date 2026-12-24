package kurrentdb

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/serverfeatures"
	"github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/shared"
	"github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/streams"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestDiscoveryFailureReleasesConcurrentCallers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	config, err := ParseConnectionString("kurrentdb://" + listener.Addr().String() + "?tls=false&maxDiscoverAttempts=1&gossipTimeout=1&discoveryInterval=100")
	require.NoError(t, err)

	for _, timeout := range []time.Duration{0, 250 * time.Millisecond} {
		client, err := NewClient(config)
		require.NoError(t, err)

		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				ctx := context.Background()
				if timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, timeout)
					defer cancel()
				}
				_, err := client.ReadStream(ctx, "repro", ReadStreamOptions{}, 1)
				errs <- err
			}()
		}

		for i := 0; i < 2; i++ {
			select {
			case err := <-errs:
				require.Error(t, err)
				if timeout == 0 {
					require.ErrorContains(t, err, "maximum discovery attempt count reached")
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("caller still blocked (timeout %v)", timeout)
			}
		}

		require.NoError(t, client.Close())
	}
}

func TestCloseReleasesCallerDuringDiscovery(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	config, err := ParseConnectionString("kurrentdb://" + listener.Addr().String() + "?tls=false&maxDiscoverAttempts=10&gossipTimeout=5")
	require.NoError(t, err)

	client, err := NewClient(config)
	require.NoError(t, err)

	errs := make(chan error, 1)
	go func() {
		_, err := client.ReadStream(context.Background(), "repro", ReadStreamOptions{}, 1)
		errs <- err
	}()

	time.Sleep(100 * time.Millisecond)
	require.NoError(t, client.Close())

	select {
	case err := <-errs:
		kurrentErr, _ := FromError(err)
		require.Equal(t, ErrorCodeConnectionClosed, kurrentErr.Code())
	case <-time.After(time.Second):
		t.Fatal("caller still blocked after Close")
	}
}

type fakeNode struct {
	serverfeatures.UnimplementedServerFeaturesServer
	streams.UnimplementedStreamsServer
	featuresErr error
	readErr     error
	readTrailer metadata.MD
	opened      atomic.Int32
	closed      atomic.Int32
}

func (n *fakeNode) GetSupportedMethods(context.Context, *shared.Empty) (*serverfeatures.SupportedMethods, error) {
	return &serverfeatures.SupportedMethods{EventStoreServerVersion: "26.0.0"}, n.featuresErr
}

func (n *fakeNode) Read(_ *streams.ReadReq, stream streams.Streams_ReadServer) error {
	stream.SetTrailer(n.readTrailer)
	return n.readErr
}

func (n *fakeNode) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (n *fakeNode) HandleRPC(context.Context, stats.RPCStats)                         {}
func (n *fakeNode) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (n *fakeNode) HandleConn(_ context.Context, event stats.ConnStats) {
	switch event.(type) {
	case *stats.ConnBegin:
		n.opened.Add(1)
	case *stats.ConnEnd:
		n.closed.Add(1)
	}
}

func (n *fakeNode) start(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer(grpc.StatsHandler(n))
	serverfeatures.RegisterServerFeaturesServer(server, n)
	streams.RegisterStreamsServer(server, n)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	return listener.Addr().String()
}

func TestReconnectClosesAbandonedConnections(t *testing.T) {
	const reads = 3
	unavailable := status.Error(codes.Unavailable, "not ready")

	leader := &fakeNode{featuresErr: unavailable}
	host, port, err := net.SplitHostPort(leader.start(t))
	require.NoError(t, err)

	follower := &fakeNode{
		readErr:     status.Error(codes.NotFound, "not leader"),
		readTrailer: metadata.Pairs("exception", "not-leader", "leader-endpoint-host", host, "leader-endpoint-port", port),
	}
	busy := &fakeNode{readErr: unavailable}

	tests := []struct {
		name    string
		address string
		watched *fakeNode
	}{
		{"suggested leader fails the feature lookup", follower.start(t), leader},
		{"node is unavailable", busy.start(t), busy},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ParseConnectionString("kurrentdb://" + tt.address + "?tls=false")
			require.NoError(t, err)

			client, err := NewClient(config)
			require.NoError(t, err)
			defer client.Close()

			for i := 0; i < reads; i++ {
				stream, err := client.ReadStream(context.Background(), "repro", ReadStreamOptions{}, 1)
				require.NoError(t, err)
				_, err = stream.Recv()
				require.Error(t, err)
				stream.Close()
			}

			// Returns only once the last reconnect has been handled.
			_, err = client.GetServerVersion()
			require.NoError(t, err)
			require.GreaterOrEqual(t, tt.watched.opened.Load(), int32(reads))

			require.NoError(t, client.Close())
			require.Eventually(t, func() bool {
				return tt.watched.closed.Load() == tt.watched.opened.Load()
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}
