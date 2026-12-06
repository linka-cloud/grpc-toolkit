// Copyright 2017 Michal Witkowski. All Rights Reserved.
// See LICENSE for licensing terms.

package proxy_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/fullstorydev/grpchan/inprocgrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"go.linka.cloud/grpc-toolkit/proxy"
	pb "go.linka.cloud/grpc-toolkit/proxy/testservice"
	"go.linka.cloud/grpc-toolkit/service"
)

const (
	pingDefaultValue   = "I like kittens."
	clientMdKey        = "test-client-header"
	serverHeaderMdKey  = "test-client-header"
	serverTrailerMdKey = "test-client-trailer"

	rejectingMdKey            = "test-reject-rpc-if-in-context"
	rejectViaInterceptorMdKey = "test-reject-rpc-via-interceptor"

	countListResponses = 20
)

// asserting service is implemented on the server side and serves as a handler for stuff
type assertingService struct {
	t *testing.T
	pb.UnsafeTestServiceServer
}

var _ pb.TestServiceServer = (*assertingService)(nil)

func (s *assertingService) PingEmpty(ctx context.Context, _ *emptypb.Empty) (*pb.PingResponse, error) {
	// Check that this call has client's metadata.
	md, ok := metadata.FromIncomingContext(ctx)
	assert.True(s.t, ok, "PingEmpty call must have metadata in context")
	_, ok = md[clientMdKey]
	assert.True(s.t, ok, "PingEmpty call must have clients's custom headers in metadata")
	return &pb.PingResponse{Value: pingDefaultValue, Counter: 42}, nil
}

func (s *assertingService) Ping(ctx context.Context, ping *pb.PingRequest) (*pb.PingResponse, error) {
	// Send user trailers and headers.
	grpc.SendHeader(ctx, metadata.Pairs(serverHeaderMdKey, "I like turtles."))
	grpc.SetTrailer(ctx, metadata.Pairs(serverTrailerMdKey, "I like ending turtles."))
	return &pb.PingResponse{Value: ping.Value, Counter: 42}, nil
}

func (s *assertingService) PingError(ctx context.Context, ping *pb.PingRequest) (*emptypb.Empty, error) {
	grpc.SendHeader(ctx, metadata.Pairs(serverHeaderMdKey, "I like turtles."))
	grpc.SetTrailer(ctx, metadata.Pairs(serverTrailerMdKey, "I like ending turtles."))
	return nil, status.Errorf(codes.FailedPrecondition, "Userspace error.")
}

func (s *assertingService) PingList(ping *pb.PingRequest, stream pb.TestService_PingListServer) error {
	// Send user trailers and headers.
	stream.SendHeader(metadata.Pairs(serverHeaderMdKey, "I like turtles."))
	for i := range countListResponses {
		stream.Send(&pb.PingResponse{Value: ping.Value, Counter: int32(i)})
	}
	stream.SetTrailer(metadata.Pairs(serverTrailerMdKey, "I like ending turtles."))
	return nil
}

func (s *assertingService) PingStream(stream pb.TestService_PingStreamServer) error {
	stream.SendHeader(metadata.Pairs(serverHeaderMdKey, "I like turtles."))
	counter := int32(0)
	for {
		ping, err := stream.Recv()
		if err == io.EOF {
			break
		} else if err != nil {
			require.NoError(s.t, err, "can't fail reading stream")
			return err
		}
		pong := &pb.PingResponse{Value: ping.Value, Counter: counter}
		if err := stream.Send(pong); err != nil {
			require.NoError(s.t, err, "can't fail sending back a pong")
		}
		counter += 1
	}
	stream.SetTrailer(metadata.Pairs(serverTrailerMdKey, "I like ending turtles."))
	return nil
}

// ProxyHappySuite tests the "happy" path of handling: that everything works in absence of connection issues.
type ProxyHappySuite struct {
	suite.Suite

	inprocBackend    bool
	inprocFrontend   bool
	serverListener   net.Listener
	server           service.Service
	proxyListener    net.Listener
	proxy            service.Service
	serverClientConn *grpc.ClientConn

	client     *grpc.ClientConn
	testClient pb.TestServiceClient
}

func (s *ProxyHappySuite) TestPingEmptyCarriesClientMetadata() {
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(clientMdKey, "true"))
	out, err := s.testClient.PingEmpty(ctx, &emptypb.Empty{})
	require.NoError(s.T(), err, "PingEmpty should succeed without errors")
	want := &pb.PingResponse{Value: pingDefaultValue, Counter: 42}
	require.True(s.T(), proto.Equal(want, out))
}

func (s *ProxyHappySuite) TestPingEmpty_StressTest() {
	for range 50 {
		s.TestPingEmptyCarriesClientMetadata()
	}
}

func (s *ProxyHappySuite) TestPingCarriesServerHeadersAndTrailers() {
	headerMd := make(metadata.MD)
	trailerMd := make(metadata.MD)
	// This is an awkward calling convention... but meh.
	out, err := s.testClient.Ping(context.Background(), &pb.PingRequest{Value: "foo"}, grpc.Header(&headerMd), grpc.Trailer(&trailerMd))
	want := &pb.PingResponse{Value: "foo", Counter: 42}
	require.NoError(s.T(), err, "Ping should succeed without errors")
	require.True(s.T(), proto.Equal(want, out))
	assert.Equal(s.T(), []string{"I like turtles."}, headerMd.Get(serverHeaderMdKey))
	assert.Equal(s.T(), []string{"I like ending turtles."}, trailerMd.Get(serverTrailerMdKey))
}

func (s *ProxyHappySuite) TestPingErrorPropagatesAppError() {
	var header, trailer metadata.MD
	_, err := s.testClient.PingError(context.Background(), &pb.PingRequest{Value: "foo"}, grpc.Header(&header), grpc.Trailer(&trailer))
	require.Error(s.T(), err, "PingError should never succeed")
	assert.Equal(s.T(), codes.FailedPrecondition, status.Code(err))
	assert.Equal(s.T(), "Userspace error.", status.Convert(err).Message())
	assert.Equal(s.T(), []string{"I like turtles."}, header.Get(serverHeaderMdKey))
	assert.Equal(s.T(), []string{"I like ending turtles."}, trailer.Get(serverTrailerMdKey))
}

func (s *ProxyHappySuite) TestDirectorErrorIsPropagated() {
	// See SetupSuite where the StreamDirector has a special case.
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(rejectingMdKey, "true"))
	_, err := s.testClient.Ping(ctx, &pb.PingRequest{Value: "foo"})
	require.Error(s.T(), err, "Director should reject this RPC")
	assert.Equal(s.T(), codes.PermissionDenied, status.Code(err))
	assert.Equal(s.T(), "testing rejection", status.Convert(err).Message())
}

func (s *ProxyHappySuite) TestDirectorReceivesUnaryInterceptorContext() {
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(rejectViaInterceptorMdKey, "true"))
	_, err := s.testClient.Ping(ctx, &pb.PingRequest{Value: "foo"})
	require.Error(s.T(), err)
	assert.Equal(s.T(), codes.PermissionDenied, status.Code(err))
	assert.Equal(s.T(), "testing rejection", status.Convert(err).Message())
}

func (s *ProxyHappySuite) TestPingStream_FullDuplexWorks() {
	stream, err := s.testClient.PingStream(context.Background())
	require.NoError(s.T(), err, "PingStream request should be successful.")

	for i := range countListResponses {
		ping := &pb.PingRequest{Value: fmt.Sprintf("foo:%d", i)}
		require.NoError(s.T(), stream.Send(ping), "sending to PingStream must not fail")
		resp, err := stream.Recv()
		require.NoError(s.T(), err, "receiving from PingStream must not fail")
		if i == 0 {
			// Check that the header arrives before all entries.
			headerMd, err := stream.Header()
			require.NoError(s.T(), err, "PingStream headers should not error.")
			assert.Contains(s.T(), headerMd, serverHeaderMdKey, "PingStream response headers user contain metadata")
		}
		assert.Equal(s.T(), ping.Value, resp.Value)
		assert.EqualValues(s.T(), i, resp.Counter, "ping roundtrip must succeed with the correct id")
	}
	require.NoError(s.T(), stream.CloseSend(), "no error on close send")
	_, err = stream.Recv()
	require.Equal(s.T(), io.EOF, err, "stream should close with io.EOF, meaining OK")
	// Check that the trailer headers are here.
	trailerMd := stream.Trailer()
	assert.Len(s.T(), trailerMd, 1, "PingList trailer headers user contain metadata")
}

func (s *ProxyHappySuite) TestPingStream_StressTest() {
	for range 50 {
		s.TestPingStream_FullDuplexWorks()
	}
}

func (s *ProxyHappySuite) TestPingList() {
	stream, err := s.testClient.PingList(s.T().Context(), &pb.PingRequest{Value: "list"})
	require.NoError(s.T(), err)
	for i := range countListResponses {
		resp, err := stream.Recv()
		require.NoError(s.T(), err)
		assert.Equal(s.T(), "list", resp.Value)
		assert.EqualValues(s.T(), i, resp.Counter)
	}
	_, err = stream.Recv()
	require.ErrorIs(s.T(), err, io.EOF)
	header, err := stream.Header()
	require.NoError(s.T(), err)
	assert.Equal(s.T(), []string{"I like turtles."}, header.Get(serverHeaderMdKey))
	assert.Equal(s.T(), []string{"I like ending turtles."}, stream.Trailer().Get(serverTrailerMdKey))
}

func (s *ProxyHappySuite) SetupSuite() {
	var backend grpc.ClientConnInterface
	director := func(ctx context.Context, fullName string) (context.Context, grpc.ClientConnInterface, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if len(md.Get(rejectingMdKey)) > 0 {
			return ctx, nil, status.Errorf(codes.PermissionDenied, "testing rejection")
		}
		return proxy.DefaultDirector(backend)(ctx, fullName)
	}
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if len(md.Get(rejectViaInterceptorMdKey)) > 0 {
			md.Set(rejectingMdKey, "true")
			ctx = metadata.NewIncomingContext(ctx, md)
		}
		return next(ctx, req)
	}
	impl := &assertingService{t: s.T()}
	if s.inprocBackend {
		channel := &inprocgrpc.Channel{}
		pb.RegisterTestServiceServer(channel, impl)
		backend = channel
	} else {
		backend = s.startNetworkBackend(impl)
	}

	if s.inprocFrontend {
		frontend := (&inprocgrpc.Channel{}).WithServerUnaryInterceptor(interceptor)
		proxy.RegisterServiceDescs(frontend, director, pb.TestService_ServiceDesc)
		s.testClient = pb.NewTestServiceClient(frontend)
		return
	}

	var err error

	proxyListener := bufconn.Listen(1 << 20)
	s.proxyListener = proxyListener
	s.proxy, err = service.New(
		service.WithUnaryServerInterceptor(interceptor),
		service.WithGRPCServerOpts(
			//lint:ignore SA1019 regression test
			grpc.CustomCodec(proxy.Codec()),
			grpc.UnknownServiceHandler(proxy.TransparentHandler(director)),
		),
	)
	require.NoError(s.T(), err, "must not error on proxy creation")

	proxy.RegisterServiceDescs(s.proxy, director, pb.TestService_ServiceDesc)

	s.T().Logf("starting grpc.Proxy at: %v", s.proxyListener.Addr().String())
	go func() {
		s.proxy.Serve(s.proxyListener)
	}()

	s.client, err = grpc.NewClient("passthrough:///proxy",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return proxyListener.DialContext(ctx)
		}),
	)
	require.NoError(s.T(), err, "must not error on deferred client Dial")
	s.testClient = pb.NewTestServiceClient(s.client)
}

func (s *ProxyHappySuite) startNetworkBackend(impl pb.TestServiceServer) *grpc.ClientConn {
	serverListener := bufconn.Listen(1 << 20)
	s.serverListener = serverListener

	var err error
	s.server, err = service.New()
	require.NoError(s.T(), err, "must not error on server creation")
	pb.RegisterTestServiceServer(s.server, impl)

	s.serverClientConn, err = grpc.NewClient("passthrough:///backend",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return serverListener.DialContext(ctx)
		}),
		//lint:ignore SA1019 regression test
		grpc.WithCodec(proxy.Codec()),
	)
	require.NoError(s.T(), err, "must not error on deferred client Dial")

	s.T().Logf("starting grpc.Server at: %v", serverListener.Addr().String())
	go s.server.Serve(serverListener)
	return s.serverClientConn
}

func (s *ProxyHappySuite) TearDownSuite() {
	if s.client != nil {
		s.client.Close()
	}
	if s.serverClientConn != nil {
		s.serverClientConn.Close()
	}
	// Close all transports so the logs don't get spammy.
	time.Sleep(10 * time.Millisecond)
	if s.proxy != nil {
		s.proxy.Stop()
		s.proxyListener.Close()
	}
	if s.server != nil {
		s.server.Stop()
	}
	if s.serverListener != nil {
		s.serverListener.Close()
	}
}

func TestProxyHappySuite(t *testing.T) {
	suite.Run(t, &ProxyHappySuite{})
}

func TestInProcessProxyHappySuite(t *testing.T) {
	t.Run("grpc_frontend", func(t *testing.T) {
		suite.Run(t, &ProxyHappySuite{inprocBackend: true})
	})
	t.Run("inproc_frontend", func(t *testing.T) {
		suite.Run(t, &ProxyHappySuite{inprocBackend: true, inprocFrontend: true})
	})
}

func TestRegisterServiceDescsPreservesAuthorization(t *testing.T) {
	server := grpc.NewServer(grpc.StreamInterceptor(func(_ any, _ grpc.ServerStream, info *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		assert.Equal(t, pb.TestService_PingList_FullMethodName, info.FullMethod)
		assert.False(t, info.IsClientStream)
		assert.True(t, info.IsServerStream)
		return status.Error(codes.PermissionDenied, "rejected by stream interceptor")
	}), grpc.UnaryInterceptor(func(_ context.Context, _ any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (resp any, err error) {
		assert.Equal(t, pb.TestService_Ping_FullMethodName, info.FullMethod)
		return nil, status.Error(codes.PermissionDenied, "rejected by unary interceptor")
	}))
	director := func(context.Context, string) (context.Context, grpc.ClientConnInterface, error) {
		return nil, nil, status.Error(codes.Internal, "director called before authorization")
	}
	proxy.RegisterServiceDescs(server, director, pb.TestService_ServiceDesc)

	client := pb.NewTestServiceClient(dialProxyTestServer(t, server))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := client.PingList(ctx, &pb.PingRequest{Value: "blocked"})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, "rejected by stream interceptor", status.Convert(err).Message())

	_, err = client.Ping(ctx, &pb.PingRequest{Value: "blocked"})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, "rejected by unary interceptor", status.Convert(err).Message())
}

func dialProxyTestServer(t *testing.T, server *grpc.Server) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	t.Cleanup(func() {
		server.Stop()
		listener.Close()
	})
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///proxy-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}
