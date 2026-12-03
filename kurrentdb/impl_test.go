package kurrentdb

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// downConfig is a client's configuration of a server that isn't there: a
// port nothing listens on, found no node at the first try.
func downConfig(t *testing.T) Configuration {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	config, err := ParseConnectionString("kurrentdb://" + address + "?tls=false&maxDiscoverAttempts=1")
	require.NoError(t, err)

	return *config
}

// A client that found no node isn't closed for it: the next call looks again,
// the server may be up by then.
func TestAClientThatFoundNoNodeLooksAgain(t *testing.T) {
	client := newGrpcClient(downConfig(t))
	defer client.close()

	for range 2 {
		_, err := client.getConnectionHandle(context.Background())

		var kdbErr *Error
		require.True(t, errors.As(err, &kdbErr), "the client's error, not %v", err)
		require.NotEqual(t, ErrorCodeConnectionClosed, kdbErr.Code(), "not closed: it looks again")
	}
}

// Calls in flight while the client looks for a node in vain, then closes,
// all end: those waiting for the answer and those waiting to ask alike.
func TestCallsInFlightAsTheClientClosesAllEnd(t *testing.T) {
	client := newGrpcClient(downConfig(t))

	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, _ = client.getConnectionHandle(context.Background())
		}()
	}

	time.Sleep(50 * time.Millisecond)
	client.close()

	ended := make(chan struct{})
	go func() { wg.Wait(); close(ended) }()

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("calls in flight hang after close")
	}
}

// Getting a connection ends with its context, though the client looks for a
// node a while longer: the caller and one waiting behind it alike.
func TestGettingAConnectionEndsWithItsContext(t *testing.T) {
	config := downConfig(t)
	config.MaxDiscoverAttempts = 10 // a second of looking, at 100 ms a try

	client := newGrpcClient(config)
	defer client.close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup

	for range 2 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			start := time.Now()
			_, err := client.getConnectionHandle(ctx)

			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Less(t, time.Since(start), 500*time.Millisecond)
		}()
	}

	wg.Wait()
}

// A client closed while it looks for a node stops looking at once: its state
// machine ends, not after the attempts left and the waits between them, and
// the call waiting is told the client closed.
func TestAClientClosedWhileLookingStopsLooking(t *testing.T) {
	config := downConfig(t)
	config.MaxDiscoverAttempts = 10
	config.DiscoveryInterval = 10_000 // ten seconds between tries: closing must not wait them out

	client := &grpcClient{
		channel: make(chan msg),
		done:    make(chan struct{}),
		once:    new(sync.Once),
		logger:  &logger{callback: NoopLogging()},
	}
	ended := make(chan struct{})

	go func() {
		defer close(ended)
		connectionStateMachine(config, client)
	}()

	ask := newGetConnectionMsg()
	client.channel <- ask // it looks: the first try fails, then it waits, or sees the close at once
	client.close()

	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the state machine still looks for a node after its client closed")
	}

	var kdbErr *Error
	require.True(t, errors.As((<-ask.channel).err, &kdbErr), "the client's error")
	assert.Equal(t, ErrorCodeConnectionClosed, kdbErr.Code())
}

// A host that takes connections and never answers: a call to it ends only at
// its timeout.
func blackHole(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	return listener.Addr().String()
}

// A discovery started after the client closed tries no seed: it ends at once,
// not after a gossip timeout per seed.
func TestADiscoveryOfAClosedClientTriesNoSeed(t *testing.T) {
	config, err := ParseConnectionString("kurrentdb://" + blackHole(t) + "," + blackHole(t) +
		"?tls=false&maxDiscoverAttempts=1&gossipTimeout=2")
	require.NoError(t, err)

	done := make(chan struct{})
	close(done)

	start := time.Now()
	_, _, err = discoverNode(*config, done, &logger{callback: NoopLogging()})

	var kdbErr *Error
	require.ErrorAs(t, err, &kdbErr)
	assert.Equal(t, ErrorCodeConnectionClosed, kdbErr.Code())
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

// A request for a connection taken after the client closed is told the client
// closed: its discovery tries no seed.
func TestARequestTakenAfterCloseTriesNoSeed(t *testing.T) {
	config, err := ParseConnectionString("kurrentdb://" + blackHole(t) + "?tls=false&maxDiscoverAttempts=1&gossipTimeout=2")
	require.NoError(t, err)

	for range 20 { // the state machine's select picks at random between the request and the close
		client := &grpcClient{
			channel: make(chan msg, 1),
			done:    make(chan struct{}),
			once:    new(sync.Once),
			logger:  &logger{callback: NoopLogging()},
		}
		ask := newGetConnectionMsg()
		client.channel <- ask // waiting before the close, as a caller blocked on send would be
		client.close()

		start := time.Now()
		connectionStateMachine(*config, client)

		select {
		case resp := <-ask.channel:
			var kdbErr *Error
			require.ErrorAs(t, resp.err, &kdbErr)
			assert.Equal(t, ErrorCodeConnectionClosed, kdbErr.Code())
		default: // it saw the close first and never took the request
		}

		require.Less(t, time.Since(start), 500*time.Millisecond, "a discovery ran after the close")
	}
}
