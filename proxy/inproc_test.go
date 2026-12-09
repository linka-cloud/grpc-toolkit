package proxy_test

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullstorydev/grpchan"
	"github.com/fullstorydev/grpchan/inprocgrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	interop "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"go.linka.cloud/grpc-toolkit/proxy"
	pb "go.linka.cloud/grpc-toolkit/proxy/testservice"
)

func TestTransparentInProcessBackend(t *testing.T) {
	canceled := make(chan error, 1)
	backend := (&inprocgrpc.Channel{}).
		WithServerUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			value := metadata.ValueFromIncomingContext(ctx, "backend-client")
			if err := grpc.SetHeader(ctx, metadata.MD{"backend-unary": value}); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}).
		WithServerStreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			ctx := stream.Context()
			if len(metadata.ValueFromIncomingContext(ctx, "wait-for-cancel")) != 0 {
				if _, ok := ctx.Deadline(); !ok {
					return status.Error(codes.Internal, "backend context has no deadline")
				}
				if err := stream.SendHeader(metadata.Pairs("ready", "true")); err != nil {
					return err
				}
				<-ctx.Done()
				canceled <- ctx.Err()
				return ctx.Err()
			}
			if len(metadata.ValueFromIncomingContext(ctx, "reject-stream")) != 0 {
				stream.SetTrailer(metadata.Pairs("rejected", "true"))
				return status.Error(codes.PermissionDenied, "stream rejected")
			}
			return next(srv, stream)
		})
	pb.RegisterTestServiceServer(backend, &assertingService{t: t})
	interop.RegisterTestServiceServer(backend, &streamingInputService{})
	wrapped := grpchan.InterceptClientConn(backend,
		func(ctx context.Context, method string, req, resp any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx = metadata.AppendToOutgoingContext(ctx, "backend-client", "intercepted")
			return invoke(ctx, method, req, resp, conn, opts...)
		},
		func(ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			wantClient := method != pb.TestService_PingList_FullMethodName
			wantServer := method != interop.TestService_StreamingInputCall_FullMethodName
			if desc.ClientStreams != wantClient || desc.ServerStreams != wantServer {
				return nil, status.Errorf(codes.Internal, "wrong streaming flags for %s", method)
			}
			return streamer(ctx, desc, conn, method, opts...)
		},
	)
	inProcessHandler := proxy.TransparentInProcessHandler(proxy.DefaultDirector(wrapped))

	networkServer := grpc.NewServer()
	pb.RegisterTestServiceServer(networkServer, &assertingService{t: t})
	networkHandler := proxy.TransparentHandler(proxy.DefaultDirector(proxyTestConn(t, networkServer.Serve, networkServer.Stop)))
	forward := func(srv any, stream grpc.ServerStream) error {
		if len(metadata.ValueFromIncomingContext(stream.Context(), "network-backend")) != 0 {
			return networkHandler(srv, stream)
		}
		return inProcessHandler(srv, stream)
	}
	frontend := grpc.NewServer(
		grpc.UnknownServiceHandler(forward),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			if err := stream.SetHeader(metadata.Pairs("frontend-stream", "true")); err != nil {
				return err
			}
			return next(srv, stream)
		}),
	)
	conn := proxyTestConn(t, frontend.Serve, frontend.Stop)
	client := pb.NewTestServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	t.Run("unary and mixed routing", func(t *testing.T) {
		var header, trailer metadata.MD
		req := &pb.PingRequest{Value: "hello"}
		resp, err := client.Ping(ctx, req, grpc.Header(&header), grpc.Trailer(&trailer))
		require.NoError(t, err)
		require.Equal(t, req.Value, resp.Value)
		require.EqualValues(t, 42, resp.Counter)
		require.Equal(t, []string{"true"}, header.Get("frontend-stream"))
		require.Equal(t, []string{"intercepted"}, header.Get("backend-unary"))
		require.Equal(t, []string{"I like turtles."}, header.Get(serverHeaderMdKey))
		require.Equal(t, []string{"I like ending turtles."}, trailer.Get(serverTrailerMdKey))

		_, err = client.PingError(ctx, req, grpc.Header(&header), grpc.Trailer(&trailer))
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Equal(t, "Userspace error.", status.Convert(err).Message())
		require.Equal(t, []string{"I like turtles."}, header.Get(serverHeaderMdKey))
		require.Equal(t, []string{"I like ending turtles."}, trailer.Get(serverTrailerMdKey))

		networkCtx := metadata.AppendToOutgoingContext(ctx, "network-backend", "true")
		resp, err = client.Ping(networkCtx, req, grpc.Header(&header))
		require.NoError(t, err)
		require.Equal(t, req.Value, resp.Value)
		require.Empty(t, header.Get("backend-unary"))
	})

	t.Run("server streaming", func(t *testing.T) {
		stream, err := client.PingList(ctx, &pb.PingRequest{Value: "list"})
		require.NoError(t, err)
		for i := range countListResponses {
			resp, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, "list", resp.Value)
			require.EqualValues(t, i, resp.Counter)
		}
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, []string{"I like ending turtles."}, stream.Trailer().Get(serverTrailerMdKey))
	})

	t.Run("client streaming", func(t *testing.T) {
		stream, err := interop.NewTestServiceClient(conn).StreamingInputCall(ctx)
		require.NoError(t, err)
		for _, data := range []string{"first", "second"} {
			require.NoError(t, stream.Send(&interop.StreamingInputCallRequest{Payload: &interop.Payload{Body: []byte(data)}}))
		}
		resp, err := stream.CloseAndRecv()
		require.NoError(t, err)
		require.EqualValues(t, len("firstsecond"), resp.AggregatedPayloadSize)
	})

	t.Run("bidirectional early headers and half-close", func(t *testing.T) {
		stream, err := client.PingStream(ctx)
		require.NoError(t, err)
		header, err := stream.Header()
		require.NoError(t, err)
		require.Equal(t, []string{"I like turtles."}, header.Get(serverHeaderMdKey))
		require.NoError(t, stream.Send(&pb.PingRequest{Value: "bidi"}))
		resp, err := stream.Recv()
		require.NoError(t, err)
		require.Equal(t, "bidi", resp.Value)
		require.NoError(t, stream.CloseSend())
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
	})

	t.Run("stream error before any response", func(t *testing.T) {
		stream, err := client.PingStream(metadata.AppendToOutgoingContext(ctx, "reject-stream", "true"))
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Equal(t, []string{"true"}, stream.Trailer().Get("rejected"))
	})

	t.Run("stream cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx, "wait-for-cancel", "true"))
		defer cancel()
		stream, err := client.PingStream(ctx)
		require.NoError(t, err)
		header, err := stream.Header()
		require.NoError(t, err)
		require.Equal(t, []string{"true"}, header.Get("ready"))
		cancel()
		_, err = stream.Recv()
		require.Equal(t, codes.Canceled, status.Code(err))
		select {
		case err := <-canceled:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("backend did not observe cancellation")
		}
	})

	t.Run("unknown method", func(t *testing.T) {
		err := conn.Invoke(ctx, "/mwitkow.testproto.TestService/Unknown", &pb.PingRequest{}, &pb.PingResponse{})
		require.Equal(t, codes.Unimplemented, status.Code(err))
	})
}

func TestNewProxyWithInProcessBackend(t *testing.T) {
	backend := &inprocgrpc.Channel{}
	pb.RegisterTestServiceServer(backend, &assertingService{t: t})
	frontend, err := proxy.New(proxy.InProcessBackend(backend))
	require.NoError(t, err)
	conn := proxyTestConn(t, frontend.Serve, func() { _ = frontend.Stop() })
	client := pb.NewTestServiceClient(conn)
	for range 8 {
		t.Run("first call", func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := client.Ping(ctx, &pb.PingRequest{Value: "hello"})
			require.NoError(t, err)
			require.Equal(t, "hello", resp.Value)
		})
	}
}

func TestInProcessBackendForwardsFirstServerStreamResponse(t *testing.T) {
	for _, name := range []string{
		"new direct", "new direct with wire cloning", "new marked",
		"transparent", "registered", "registered with marked interceptor", "registered with marked wrapper",
	} {
		t.Run(name, func(t *testing.T) {
			next := make(chan struct{})
			backend := &inprocgrpc.Channel{}
			if name == "new direct with wire cloning" {
				backend = backend.WithCloner(inprocgrpc.CopyFunc(func(out, in any) error {
					wire, err := proto.Marshal(in.(proto.Message))
					if err != nil {
						return err
					}
					return proto.Unmarshal(wire, out.(proto.Message))
				}))
			}
			pb.RegisterTestServiceServer(backend, &headerlessStreamService{next: next})
			var connToBackend grpc.ClientConnInterface = backend
			switch name {
			case "registered with marked interceptor":
				connToBackend = proxy.InProcessBackend(grpchan.InterceptClientConn(backend, nil,
					func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
						return streamer(ctx, desc, cc, method, opts...)
					}))
			case "new marked", "registered with marked wrapper":
				connToBackend = proxy.InProcessBackend(struct{ grpc.ClientConnInterface }{backend})
			}
			director := proxy.DefaultDirector(connToBackend)
			var conn *grpc.ClientConn
			switch name {
			case "new direct", "new direct with wire cloning", "new marked":
				frontend, err := proxy.New(connToBackend)
				require.NoError(t, err)
				conn = proxyTestConn(t, frontend.Serve, func() { _ = frontend.Stop() })
			case "transparent":
				frontend := grpc.NewServer(grpc.UnknownServiceHandler(proxy.TransparentInProcessHandler(director)))
				conn = proxyTestConn(t, frontend.Serve, frontend.Stop)
			default:
				frontend := grpc.NewServer()
				proxy.RegisterServiceDescs(frontend, director, pb.TestService_ServiceDesc)
				conn = proxyTestConn(t, frontend.Serve, frontend.Stop)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stream, err := pb.NewTestServiceClient(conn).PingList(ctx, &pb.PingRequest{})
			require.NoError(t, err)
			first, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, "first", first.GetValue())

			close(next)
			second, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, "second", second.GetValue())
			_, err = stream.Recv()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestRegisteredStreamRetriesBeforeFirstResponse(t *testing.T) {
	var attempts atomic.Int32
	backend := grpc.NewServer(grpc.StreamInterceptor(func(_ any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		var req pb.PingRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		if attempts.Add(1) == 1 {
			if err := stream.SendHeader(metadata.Pairs("backend-attempt", "first")); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "retry the stream")
		}
		if err := stream.SendHeader(metadata.Pairs("backend-attempt", "second")); err != nil {
			return err
		}
		return stream.SendMsg(&pb.PingResponse{Value: req.GetValue()})
	}))
	pb.RegisterTestServiceServer(backend, &assertingService{t: t})
	frontend := grpc.NewServer()
	proxy.RegisterServiceDescs(frontend, proxy.DefaultDirector(proxyTestConn(t, backend.Serve, backend.Stop)), pb.TestService_ServiceDesc)

	const retryConfig = `{
		"methodConfig": [{
			"name": [{"service": "mwitkow.testproto.TestService", "method": "PingList"}],
			"retryPolicy": {
				"maxAttempts": 2,
				"initialBackoff": "0.01s",
				"maxBackoff": "0.01s",
				"backoffMultiplier": 1,
				"retryableStatusCodes": ["UNAVAILABLE"]
			}
		}]
	}`
	conn := proxyTestConn(t, frontend.Serve, frontend.Stop, grpc.WithDefaultServiceConfig(retryConfig))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := pb.NewTestServiceClient(conn).PingList(ctx, &pb.PingRequest{Value: "retried"})
	require.NoError(t, err)
	resp, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "retried", resp.GetValue())
	header, err := stream.Header()
	require.NoError(t, err)
	require.Equal(t, []string{"second"}, header.Get("backend-attempt"))
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.EqualValues(t, 2, attempts.Load())
}

func TestRegisteredStreamPreservesBackendRetryDeadline(t *testing.T) {
	var attempts atomic.Int32
	backend := grpc.NewServer(grpc.StreamInterceptor(func(_ any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		if err := stream.RecvMsg(&pb.PingRequest{}); err != nil {
			return err
		}
		attempts.Add(1)
		stream.SetTrailer(metadata.Pairs("grpc-retry-pushback-ms", "10000"))
		return status.Error(codes.Unavailable, "retry the stream")
	}))
	pb.RegisterTestServiceServer(backend, &assertingService{t: t})
	const retryConfig = `{
		"methodConfig": [{
			"name": [{"service": "mwitkow.testproto.TestService", "method": "PingList"}],
			"timeout": "0.5s",
			"retryPolicy": {
				"maxAttempts": 2,
				"initialBackoff": "0.01s",
				"maxBackoff": "0.01s",
				"backoffMultiplier": 1,
				"retryableStatusCodes": ["UNAVAILABLE"]
			}
		}]
	}`
	upstream := proxyTestConn(t, backend.Serve, backend.Stop, grpc.WithDefaultServiceConfig(retryConfig))
	routed := grpchan.InterceptClientConn(&inprocgrpc.Channel{}, nil,
		func(ctx context.Context, desc *grpc.StreamDesc, _ *grpc.ClientConn, method string, _ grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return upstream.NewStream(ctx, desc, method, opts...)
		})
	for _, test := range []struct {
		name string
		conn grpc.ClientConnInterface
	}{
		{name: "direct network", conn: upstream},
		{name: "interceptor routes to network", conn: routed},
	} {
		t.Run(test.name, func(t *testing.T) {
			previousAttempts := attempts.Load()
			frontend := grpc.NewServer()
			proxy.RegisterServiceDescs(frontend, proxy.DefaultDirector(test.conn), pb.TestService_ServiceDesc)
			conn := proxyTestConn(t, frontend.Serve, frontend.Stop)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stream, err := pb.NewTestServiceClient(conn).PingList(ctx, &pb.PingRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, codes.DeadlineExceeded, status.Code(err), "%v", err)
			require.Equal(t, previousAttempts+1, attempts.Load())
		})
	}
}

type headerlessStreamService struct {
	pb.UnimplementedTestServiceServer
	next <-chan struct{}
}

func (s *headerlessStreamService) PingList(_ *pb.PingRequest, stream pb.TestService_PingListServer) error {
	if err := stream.Send(&pb.PingResponse{Value: "first"}); err != nil {
		return err
	}
	select {
	case <-stream.Context().Done():
		return stream.Context().Err()
	case <-s.next:
		return stream.Send(&pb.PingResponse{Value: "second"})
	}
}

type streamingInputService struct {
	interop.UnimplementedTestServiceServer
}

func (*streamingInputService) StreamingInputCall(stream grpc.ClientStreamingServer[interop.StreamingInputCallRequest, interop.StreamingInputCallResponse]) error {
	var size int32
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(&interop.StreamingInputCallResponse{AggregatedPayloadSize: size})
		}
		if err != nil {
			return err
		}
		size += int32(len(req.GetPayload().GetBody()))
	}
}

func proxyTestConn(t *testing.T, serve func(net.Listener) error, stop func(), opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	go func() { _ = serve(listener) }()
	t.Cleanup(stop)
	opts = append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	}, opts...)
	conn, err := grpc.NewClient("passthrough:///proxy-test", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
