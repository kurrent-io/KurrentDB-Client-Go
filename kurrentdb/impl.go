package kurrentdb

import (
	"context"
	"crypto/tls"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	gossipApi "github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/gossip"
	server_features "github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/serverfeatures"
	"github.com/kurrent-io/KurrentDB-Client-Go/protos/kurrentdb/protocols/v1/shared"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type grpcClient struct {
	channel           chan msg
	done              chan struct{}
	closeErr          error
	once              *sync.Once
	logger            *logger
	perRPCCredentials credentials.PerRPCCredentials
}

func (client *grpcClient) closedError() error {
	err := client.closeErr
	if err == nil {
		err = fmt.Errorf("connection is closed")
	}

	return &Error{
		code: ErrorCodeConnectionClosed,
		err:  err,
	}
}

func contextError(ctx context.Context) error {
	return &Error{
		code: errToCode(status.FromContextError(ctx.Err()).Err()),
		err:  ctx.Err(),
	}
}

func (client *grpcClient) handleError(handle *connectionHandle, trailers metadata.MD, err error) error {
	if client.isClosed() {
		return client.closedError()
	}

	if richErr := getDetail(err); richErr != nil {
		return richErr
	}

	values := trailers.Get("exception")

	if values != nil && values[0] == "not-leader" {
		hostValues := trailers.Get("leader-endpoint-host")
		portValues := trailers.Get("leader-endpoint-port")

		if hostValues != nil && portValues != nil {
			host := hostValues[0]
			port, err := strconv.Atoi(portValues[0])

			if err == nil {
				endpoint := EndPoint{
					Host: host,
					Port: uint16(port),
				}

				msg := reconnect{
					correlation: handle.Id(),
					endpoint:    &endpoint,
				}

				if err := client.send(context.Background(), msg); err != nil {
					return err
				}

				client.logger.error("not leader exception, reconnecting to %v", endpoint)
				return &Error{code: ErrorCodeNotLeader}
			}
		}
	}

	if values != nil && values[0] == "stream-deleted" {
		streamName := trailers.Get("stream-name")[0]
		return &Error{code: ErrorCodeStreamDeleted, err: fmt.Errorf("stream '%s' is deleted", streamName)}
	}

	client.logger.error("unexpected exception: %v", err)

	code := errToCode(err)
	if code == ErrorUnavailable {
		_ = client.send(context.Background(), reconnect{
			correlation: handle.Id(),
		})
	}

	return &Error{code: code, err: err}
}

func (client *grpcClient) send(ctx context.Context, m msg) error {
	select {
	case client.channel <- m:
		return nil
	case <-client.done:
		return client.closedError()
	case <-ctx.Done():
		return contextError(ctx)
	}
}

func (client *grpcClient) getConnectionHandle(ctx context.Context) (*connectionHandle, error) {
	if client.isClosed() {
		return nil, client.closedError()
	}

	msg := newGetConnectionMsg()
	if err := client.send(ctx, msg); err != nil {
		return nil, err
	}

	select {
	case resp := <-msg.channel:
		return &resp, resp.err
	case <-client.done:
		return nil, client.closedError()
	case <-ctx.Done():
		return nil, contextError(ctx)
	}
}

func (client *grpcClient) close() {
	client.closeWith(nil)
}

func (client *grpcClient) closeWith(err error) {
	client.once.Do(func() {
		client.closeErr = err
		close(client.done)
	})
}

func (client *grpcClient) isClosed() bool {
	select {
	case <-client.done:
		return true
	default:
		return false
	}
}

type getConnection struct {
	channel chan connectionHandle
}

func (msg getConnection) isMsg() {}

func newGetConnectionMsg() getConnection {
	return getConnection{
		channel: make(chan connectionHandle, 1),
	}
}

type connectionState struct {
	correlation uuid.UUID
	connection  *trackedConn
	serverInfo  *serverInfo
	config      Configuration
	lastError   error
}

func newConnectionState(config Configuration) connectionState {
	return connectionState{
		correlation: uuid.Nil,
		connection:  nil,
		config:      config,
		lastError:   nil,
	}
}

type msg interface {
	isMsg()
}

type connectionHandle struct {
	id         uuid.UUID
	connection *trackedConn
	serverInfo *serverInfo
	err        error
}

func (handle *connectionHandle) Id() uuid.UUID {
	return handle.id
}

func (handle *connectionHandle) Connection() *trackedConn {
	return handle.connection
}

func (handle *connectionHandle) SupportsFeature(feature int) bool {
	if handle.serverInfo != nil {
		return handle.serverInfo.featureFlags&feature != 0
	}

	return false
}

func (handle *connectionHandle) GetServerVersion() (*ServerVersion, error) {
	if handle.Id() == uuid.Nil {
		return nil, &Error{
			code: ErrorCodeConnectionClosed,
			err:  fmt.Errorf("connection is closed"),
		}
	}

	if handle.serverInfo == nil {
		// old server without support for server features api
		return &ServerVersion{}, nil
	}

	return &handle.serverInfo.version, nil
}

func newErroredConnectionHandle(err error) connectionHandle {
	return connectionHandle{
		id:  uuid.Nil,
		err: err,
	}
}

func newConnectionHandle(id uuid.UUID, serverInfo *serverInfo, connection *trackedConn) connectionHandle {
	return connectionHandle{
		id:         id,
		connection: connection,
		serverInfo: serverInfo,
	}
}

// trackedConn counts its running calls, so that drain knows when it can close it.
type trackedConn struct {
	*grpc.ClientConn
	running atomic.Int64
}

func (conn *trackedConn) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) error {
	conn.running.Add(1)
	defer conn.running.Add(-1)

	return conn.ClientConn.Invoke(ctx, method, args, reply, opts...)
}

func (conn *trackedConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	conn.running.Add(1)
	// gRPC runs the callback twice when the context is already done.
	finish := sync.OnceFunc(func() { conn.running.Add(-1) })
	opts = append(opts, grpc.OnFinish(func(error) { finish() }))

	return conn.ClientConn.NewStream(ctx, desc, method, opts...)
}

// drain closes a replaced connection once its running calls have finished, or when the client is closed.
func (client *grpcClient) drain(conn *trackedConn) {
	defer conn.Close()

	// Waiting before the first check lets a call that already picked this connection start on it.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if conn.running.Load() == 0 {
				return
			}
		case <-client.done:
			return
		}
	}
}

func connectionStateMachine(config Configuration, client *grpcClient) {
	state := newConnectionState(config)
	logger := client.logger

	defer func() {
		if state.connection != nil {
			err := state.connection.Close()

			if err != nil {
				logger.warn("error when closing gRPC connection. %v", err)
			}
		}
	}()

	for {
		var msg msg

		select {
		case msg = <-client.channel:
		case <-client.done:
			return
		}

		switch evt := msg.(type) {
		case getConnection:
			{
				// Means we need to create a grpc connection.
				if state.correlation == uuid.Nil {
					conn, serverInfo, err := discoverNode(state.config, logger)

					if err != nil {
						state.lastError = err
						resp := newErroredConnectionHandle(err)
						evt.channel <- resp
						close(evt.channel)
						client.closeWith(err)
						return
					}

					old := state.connection
					if old != nil && old.Target() == conn.Target() && old.GetState() == connectivity.Ready {
						// The same address can lead to different servers, so the features must come from the kept connection.
						if oldInfo, err := getSupportedMethods(context.Background(), &state.config, old); err == nil {
							_ = conn.Close()
							conn, serverInfo, old = old, oldInfo, nil
						}
					}

					if old != nil {
						go client.drain(old)
					}

					state.correlation = uuid.New()
					state.connection = conn
					state.serverInfo = serverInfo

					resp := newConnectionHandle(state.correlation, serverInfo, conn)
					evt.channel <- resp
					close(evt.channel)
				} else {
					handle := connectionHandle{
						id:         state.correlation,
						connection: state.connection,
						serverInfo: state.serverInfo,
						err:        nil,
					}

					evt.channel <- handle
					close(evt.channel)
				}
			}
		case reconnect:
			if evt.correlation == state.correlation {
				if evt.endpoint == nil {
					// Means that in the next iteration cycle, the discovery process will start.
					state.correlation = uuid.Nil
					logger.info("starting a new discovery process")
					continue
				}

				if state.connection != nil {
					go client.drain(state.connection)
					state.connection = nil
				}

				logger.info("Connecting to leader node %s ...", evt.endpoint.String())
				conn, err := createGrpcConnection(&state.config, evt.endpoint.String())

				if err != nil {
					logger.error("exception when connecting to suggested node %s", evt.endpoint.String())
					state.correlation = uuid.Nil
					continue
				}

				serverInfo, err := getSupportedMethods(context.Background(), &state.config, conn)
				if err != nil {
					_ = conn.Close()
					logger.error("exception when fetching server features from suggested node %s: %v", evt.endpoint.String(), err)
					state.correlation = uuid.Nil
					continue
				}

				state.correlation = uuid.New()
				state.connection = conn
				state.serverInfo = serverInfo

				logger.info("successfully connected to leader node %s", evt.endpoint.String())
			}
		}
	}
}

type reconnect struct {
	correlation uuid.UUID
	endpoint    *EndPoint
}

func (msg reconnect) isMsg() {}

const maxInboundMessageLength = 17 * 1_024 * 1_024 // 17 MiB

func createGrpcConnection(conf *Configuration, address string) (*trackedConn, error) {
	var opts []grpc.DialOption
	var transport credentials.TransportCredentials

	if conf.DisableTLS {
		transport = insecure.NewCredentials()
	} else {
		tlsConfig := &tls.Config{
			InsecureSkipVerify: conf.SkipCertificateVerification,
			RootCAs:            conf.RootCAs,
		}

		if conf.UserCertFile != "" && conf.UserKeyFile != "" {
			cert, err := tls.LoadX509KeyPair(conf.UserCertFile, conf.UserKeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load user certificate: %w", err)
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}

		transport = credentials.NewTLS(tlsConfig)
	}

	opts = append(opts, grpc.WithTransportCredentials(transport))
	opts = append(opts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxInboundMessageLength)))
	if conf.KeepAliveInterval >= 0 {
		opts = append(opts, grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                conf.KeepAliveInterval,
			Timeout:             conf.KeepAliveTimeout,
			PermitWithoutStream: true,
		}))
	}

	conn, err := grpc.NewClient(address, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize connection to %s. Reason: %w", address, err)
	}

	return &trackedConn{ClientConn: conn}, nil
}

const (
	featureNothing                                = 0
	featureBatchAppend                            = 1
	featurePersistentSubscriptionList             = 2
	featurePersistentSubscriptionReplay           = 4
	featurePersistentSubscriptionRestartSubsystem = 8
	featurePersistentSubscriptionGetInfo          = 16
	featurePersistentSubscriptionToAll            = 32
	featureMultiStreamAppend                      = 64
	featureAppendRecords                          = 128
	featurePersistentSubscriptionManagement       = featurePersistentSubscriptionList | featurePersistentSubscriptionGetInfo | featurePersistentSubscriptionRestartSubsystem | featurePersistentSubscriptionReplay
)

type serverInfo struct {
	version      ServerVersion
	featureFlags int
}

func getSupportedMethods(ctx context.Context, conf *Configuration, conn *trackedConn) (*serverInfo, error) {
	client := server_features.NewServerFeaturesClient(conn)
	newCtx, cancel := context.WithTimeout(ctx, time.Duration(conf.GossipTimeout)*time.Second)
	defer cancel()
	methods, err := client.GetSupportedMethods(newCtx, &shared.Empty{})

	s, ok := status.FromError(err)

	if !ok || (s != nil && s.Code() != codes.OK) {
		if s.Code() == codes.Unimplemented || s.Code() == codes.NotFound {
			return nil, nil
		}

		return nil, err
	}

	info := serverInfo{
		version:      ServerVersion{},
		featureFlags: featureNothing,
	}

	for idx, value := range strings.Split(methods.EventStoreServerVersion, ".") {
		if idx > 2 {
			break
		}

		if hyphenIdx := strings.Index(value, "-"); hyphenIdx != -1 {
			value = value[:hyphenIdx]
		}

		num, err := strconv.Atoi(value)

		if err != nil {
			return nil, fmt.Errorf("invalid KurrentDB server version format: %w", err)
		}

		switch idx {
		case 0:
			info.version.Major = num
		case 1:
			info.version.Minor = num
		default:
			info.version.Patch = num
		}
	}

	for _, method := range methods.Methods {
		switch method.ServiceName {
		case "event_store.client.streams.streams":
			if method.MethodName == "batchappend" {
				info.featureFlags |= featureBatchAppend
			}
		case "event_store.client.persistent_subscriptions.persistentsubscriptions":
			switch method.MethodName {
			case "create":
				for _, feat := range method.Features {
					if feat == "all" {
						info.featureFlags |= featurePersistentSubscriptionToAll
					}
				}
			case "getinfo":
				info.featureFlags |= featurePersistentSubscriptionGetInfo
			case "replayparked":
				info.featureFlags |= featurePersistentSubscriptionReplay
			case "list":
				info.featureFlags |= featurePersistentSubscriptionList
			case "restartsubsystem":
				info.featureFlags |= featurePersistentSubscriptionRestartSubsystem
			default:
			}
		default:
			if method.MethodName == "appendsession" {
				info.featureFlags |= featureMultiStreamAppend
			}
			if method.MethodName == "appendrecords" {
				info.featureFlags |= featureAppendRecords
			}
		}
	}

	return &info, nil
}

// authPerRPCCredentials attaches an "Authorization" header to every RPC. The
// header is resolved per call so refresh-aware credential providers rotate
// tokens transparently across reconnects.
type authPerRPCCredentials struct {
	resolve func(ctx context.Context) (string, error)
}

var _ credentials.PerRPCCredentials = authPerRPCCredentials{}

func (c authPerRPCCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	header, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}

	if header == "" {
		return nil, nil
	}

	return map[string]string{"Authorization": header}, nil
}

func (authPerRPCCredentials) RequireTransportSecurity() bool {
	return true
}

// staticAuthPerRPCCredentials sends the same credentials on every RPC.
func staticAuthPerRPCCredentials(creds *Credentials) authPerRPCCredentials {
	header := creds.authorizationHeader()
	return authPerRPCCredentials{resolve: func(context.Context) (string, error) {
		return header, nil
	}}
}

// providerAuthPerRPCCredentials resolves credentials from the provider on each
// RPC, so refresh-aware token sources rotate transparently.
func providerAuthPerRPCCredentials(provider CredentialsProvider) authPerRPCCredentials {
	return authPerRPCCredentials{resolve: func(ctx context.Context) (string, error) {
		creds, err := provider(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to resolve credentials: %w", err)
		}

		// A provider returning nil credentials sends the request
		// unauthenticated; authorizationHeader is nil-safe and returns "".
		return creds.authorizationHeader(), nil
	}}
}

func allowedNodeState() []gossipApi.MemberInfo_VNodeState {
	return []gossipApi.MemberInfo_VNodeState{
		gossipApi.MemberInfo_Follower,
		gossipApi.MemberInfo_Leader,
		gossipApi.MemberInfo_ReadOnlyLeaderless,
		gossipApi.MemberInfo_PreReadOnlyReplica,
		gossipApi.MemberInfo_ReadOnlyReplica,
	}
}

func discoverNode(conf Configuration, logger *logger) (*trackedConn, *serverInfo, error) {
	var serverInfo *serverInfo = nil
	var lastErr error
	var candidates []string

	attempt := 0
	// We still need to keep tracking that state until 20.10 end of life, as GossipOnSingleNode is still present in that
	// version.
	clusterMode := false

	if conf.DnsDiscover {
		clusterMode = true
		candidates = append(candidates, conf.Address)
	} else if len(conf.GossipSeeds) > 0 {
		clusterMode = true
		for _, seed := range conf.GossipSeeds {
			candidates = append(candidates, seed.String())
		}
	} else {
		candidates = append(candidates, conf.Address)
	}

	if clusterMode {
		shuffleCandidates(candidates)
	}

	for attempt < conf.MaxDiscoverAttempts {
		attempt += 1
		logger.info("discovery attempt %v/%v", attempt, conf.MaxDiscoverAttempts)
		for _, candidate := range candidates {
			logger.debug("trying candidate '%s'...", candidate)
			connection, err := createGrpcConnection(&conf, candidate)
			if err != nil {
				logger.warn("error when creating a grpc connection for candidate %s: %v", candidate, err)
				lastErr = err
				continue
			}

			if clusterMode {
				client := gossipApi.NewGossipClient(connection)
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(conf.GossipTimeout)*time.Second)
				info, err := client.Read(ctx, &shared.Empty{})

				s, ok := status.FromError(err)
				if !ok || (s != nil && s.Code() != codes.OK) {
					logger.warn("error when reading gossip from candidate %s: %v", candidate, err)
					lastErr = err
					cancel()
					_ = connection.Close()
					connection = nil
					continue
				}

				cancel()
				info.Members = shuffleMembers(info.Members)
				selected, err := pickBestCandidate(info, conf.NodePreference)

				if err != nil {
					logger.warn("error when picking best candidate out of %s gossip response: %v", candidate, err)
					lastErr = err
					_ = connection.Close()
					connection = nil
					continue
				}

				selectedAddress := fmt.Sprintf("%s:%d", selected.GetHttpEndPoint().GetAddress(), selected.GetHttpEndPoint().GetPort())
				logger.info("best candidate found. %s (%s)", selectedAddress, selected.State.String())
				if candidate != selectedAddress {
					candidate = selectedAddress
					_ = connection.Close()
					connection, err = createGrpcConnection(&conf, selectedAddress)

					if err != nil {
						logger.warn("error when creating gRPC connection for the selected candidate '%s': %v", selectedAddress, err)
						lastErr = err
						_ = connection.Close()
						connection = nil
						continue
					}
				}
			}

			logger.debug("attempting node supported features retrieval on '%s'...", candidate)
			serverInfo, err = getSupportedMethods(context.Background(), &conf, connection)
			if err != nil {
				logger.warn("error when reading server features from the best candidate '%s': %v", candidate, err)
				lastErr = err
				_ = connection.Close()
				connection = nil
				continue
			}

			if serverInfo != nil {
				logger.debug("retrieved supported features on node '%s' successfully", candidate)
			} else {
				logger.debug("selected node '%s' doesn't support a supported features endpoint", candidate)
			}

			return connection, serverInfo, nil
		}

		time.Sleep(time.Duration(conf.DiscoveryInterval) * time.Millisecond)
	}

	return nil, nil, &Error{
		code: errToCode(lastErr),
		err:  fmt.Errorf("maximum discovery attempt count reached: %v. Last Error: %w", conf.MaxDiscoverAttempts, lastErr),
	}
}

// In that case, `err` is always != nil
func errToCode(err error) ErrorCode {
	var code ErrorCode
	switch status.Code(err) {
	case codes.Unauthenticated:
		code = ErrorCodeUnauthenticated
	case codes.Unimplemented:
		code = ErrorCodeUnsupportedFeature
	case codes.NotFound:
		code = ErrorCodeResourceNotFound
	case codes.PermissionDenied:
		code = ErrorCodeAccessDenied
	case codes.DeadlineExceeded:
		code = ErrorCodeDeadlineExceeded
	case codes.AlreadyExists:
		code = ErrorCodeResourceAlreadyExists
	case codes.Aborted:
		code = ErrorAborted
	case codes.Unavailable:
		code = ErrorUnavailable
	default:
		code = ErrorCodeUnknown
	}

	return code
}

func shuffleCandidates(src []string) []string {
	rand.Shuffle(len(src), func(i, j int) {
		src[i], src[j] = src[j], src[i]
	})

	return src
}

func shuffleMembers(src []*gossipApi.MemberInfo) []*gossipApi.MemberInfo {
	rand.Shuffle(len(src), func(i, j int) {
		src[i], src[j] = src[j], src[i]
	})

	return src
}

func sortByState(members []*gossipApi.MemberInfo, nodeState gossipApi.MemberInfo_VNodeState) []*gossipApi.MemberInfo {
	sorted := make([]*gossipApi.MemberInfo, 0)
	for _, member := range members {
		if member.State == nodeState {
			sorted = append(sorted, member)
		}
	}
	for _, member := range members {
		if member.State != nodeState {
			sorted = append(sorted, member)
		}
	}
	return sorted
}

func pickBestCandidate(response *gossipApi.ClusterInfo, nodePreference NodePreference) (*gossipApi.MemberInfo, error) {
	if len(response.Members) == 0 {
		return nil, fmt.Errorf("there are no members to determine the best candidate from")
	}
	allowedMembers := make([]*gossipApi.MemberInfo, 0)
	for _, member := range response.Members {
		for _, allowedState := range allowedNodeState() {
			if member.State == allowedState && member.GetIsAlive() {
				allowedMembers = append(allowedMembers, member)
			}
		}
	}
	if len(allowedMembers) == 0 {
		return nil, fmt.Errorf("no nodes are eligable to be a candidate")
	}
	switch nodePreference {
	case NodePreferenceLeader:
		{
			allowedMembers = sortByState(allowedMembers, gossipApi.MemberInfo_Leader)
		}
	case NodePreferenceFollower:
		{
			allowedMembers = sortByState(allowedMembers, gossipApi.MemberInfo_Follower)
		}
	case NodePreferenceReadOnlyReplica:
		{
			allowedMembers = sortByState(allowedMembers, gossipApi.MemberInfo_ReadOnlyReplica)
			allowedMembers = sortByState(allowedMembers, gossipApi.MemberInfo_PreReadOnlyReplica)
			allowedMembers = sortByState(allowedMembers, gossipApi.MemberInfo_ReadOnlyLeaderless)
		}
	}
	return allowedMembers[0], nil
}
