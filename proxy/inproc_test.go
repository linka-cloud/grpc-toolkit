package proxy_test

import (
	"context"
	"io"
	"net"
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

func proxyTestConn(t *testing.T, serve func(net.Listener) error, stop func()) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	go func() { _ = serve(listener) }()
	t.Cleanup(stop)
	conn, err := grpc.NewClient("passthrough:///proxy-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
