// Copyright 2017 Michal Witkowski. All Rights Reserved.
// See LICENSE for licensing terms.

package proxy

import (
	"context"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/emptypb"
)

var (
	clientStreamDescForProxying = &grpc.StreamDesc{
		ServerStreams: true,
		ClientStreams: true,
	}
)

// RegisterService sets up a proxy handler for a particular gRPC service and method.
// The behaviour is the same as if you were registering a handler method, e.g. from a generated pb.go file.
func RegisterService(server grpc.ServiceRegistrar, director StreamDirector, serviceName string, methodNames ...string) {
	streamer := newHandler(director)
	fakeDesc := &grpc.ServiceDesc{
		ServiceName: serviceName,
		HandlerType: (*any)(nil),
	}
	for _, m := range methodNames {
		streamDesc := grpc.StreamDesc{
			StreamName:    m,
			Handler:       streamer.streamHandler,
			ServerStreams: true,
			ClientStreams: true,
		}
		fakeDesc.Streams = append(fakeDesc.Streams, streamDesc)
	}
	server.RegisterService(fakeDesc, streamer)
}

// RegisterServiceDescs registers unary RPCs as unary handlers and
// preserves the streaming flags for all other RPCs. Unary interceptors run for
// unary calls. It uses linked protobuf message types when available, including
// for in-process channels. Keep the linked descriptors up to date with the backend.
func RegisterServiceDescs(server grpc.ServiceRegistrar, director StreamDirector, descs ...grpc.ServiceDesc) {
	handler := newHandler(director)
	for _, desc := range descs {
		fakeDesc := &grpc.ServiceDesc{
			ServiceName: desc.ServiceName,
			HandlerType: (*any)(nil),
		}
		for _, method := range desc.Methods {
			methodDesc := grpc.MethodDesc{
				MethodName: method.MethodName,
				Handler:    handler.forMethod(desc.ServiceName, method.MethodName).methodHandler,
			}
			fakeDesc.Methods = append(fakeDesc.Methods, methodDesc)
		}
		for _, stream := range desc.Streams {
			streamDesc := grpc.StreamDesc{
				StreamName:    stream.StreamName,
				Handler:       handler.forMethod(desc.ServiceName, stream.StreamName).streamHandler,
				ServerStreams: stream.ServerStreams,
				ClientStreams: stream.ClientStreams,
			}
			fakeDesc.Streams = append(fakeDesc.Streams, streamDesc)
		}
		server.RegisterService(fakeDesc, handler)
	}
}

// TransparentHandler returns a handler that attempts to proxy all requests that are not registered in the server.
// The indented use here is as a transparent proxy, where the server doesn't know about the services implemented by the
// backends. It should be used as a `grpc.UnknownServiceHandler`.
func TransparentHandler(director StreamDirector) grpc.StreamHandler {
	streamer := newHandler(director)
	return streamer.streamHandler
}

type handler struct {
	director     StreamDirector
	requestType  protoreflect.MessageType
	responseType protoreflect.MessageType
}

func newHandler(director StreamDirector) *handler {
	empty := (&emptypb.Empty{}).ProtoReflect().Type()
	return &handler{director: director, requestType: empty, responseType: empty}
}

func (s *handler) forMethod(service, method string) *handler {
	d, _ := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service + "." + method))
	md, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return s
	}
	request, err := protoregistry.GlobalTypes.FindMessageByName(md.Input().FullName())
	if err != nil {
		return s
	}
	response, err := protoregistry.GlobalTypes.FindMessageByName(md.Output().FullName())
	if err != nil {
		return s
	}
	return &handler{director: s.director, requestType: request, responseType: response}
}

func (s *handler) methodHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	fullMethodName, ok := grpc.Method(ctx)
	if !ok {
		return nil, status.Error(codes.Internal, "fullMethodName not found in context")
	}
	req := s.requestType.New().Interface()
	if err := dec(req); err != nil {
		return nil, err
	}
	handler := func(ctx context.Context, req any) (any, error) {
		outgoingCtx, backendConn, err := s.director(ctx, fullMethodName)
		if err != nil {
			return nil, err
		}

		resp := s.responseType.New().Interface()
		var header, trailer metadata.MD
		err = backendConn.Invoke(outgoingCtx, fullMethodName, req, resp, grpc.Header(&header), grpc.Trailer(&trailer))
		// Forward metadata on both success and failure. Keep the backend status
		// if the downstream transport rejects the metadata.
		_ = grpc.SetHeader(ctx, header)
		_ = grpc.SetTrailer(ctx, trailer)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	if interceptor == nil {
		return handler(ctx, req)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: fullMethodName,
	}
	return interceptor(ctx, req, info, handler)
}

func (s *handler) streamHandler(srv any, serverStream grpc.ServerStream) error {
	// little bit of gRPC internals never hurt anyone
	fullMethodName, ok := grpc.MethodFromServerStream(serverStream)
	if !ok {
		return status.Errorf(codes.Internal, "lowLevelServerStream not exists in context")
	}
	// We require that the director's returned context inherits from the serverStream.Context().
	outgoingCtx, backendConn, err := s.director(serverStream.Context(), fullMethodName)
	if err != nil {
		return err
	}

	clientCtx, clientCancel := context.WithCancel(outgoingCtx)
	defer clientCancel()
	// TODO(mwitkow): Add a `forwarded` header to metadata, https://en.wikipedia.org/wiki/X-Forwarded-For.
	clientStream, err := backendConn.NewStream(clientCtx, clientStreamDescForProxying, fullMethodName)
	if err != nil {
		return err
	}
	// Explicitly *do not close* s2cErrChan and c2sErrChan, otherwise the select below will not terminate.
	// Channels do not have to be closed, it is just a control flow mechanism, see
	// https://groups.google.com/forum/#!msg/golang-nuts/pZwdYRGxCIk/qpbHxRRPJdUJ
	s2cErrChan := s.forwardServerToClient(serverStream, clientStream, s.requestType.New().Interface())
	c2sErrChan := s.forwardClientToServer(clientStream, serverStream, s.responseType.New().Interface())
	// We don't know which side is going to stop sending first, so we need a select between the two.
	for range 2 {
		select {
		case s2cErr := <-s2cErrChan:
			if s2cErr == io.EOF {
				// this is the happy case where the sender has encountered io.EOF, and won't be sending anymore./
				// the clientStream>serverStream may continue pumping though.
				clientStream.CloseSend()
			} else {
				// however, we may have gotten a receive error (stream disconnected, a read error etc) in which case we need
				// to cancel the clientStream to the backend, let all of its goroutines be freed up by the CancelFunc and
				// exit with an error to the stack
				clientCancel()
				return status.Errorf(codes.Internal, "failed proxying s2c: %v", s2cErr)
			}
		case c2sErr := <-c2sErrChan:
			// This happens when the clientStream has nothing else to offer (io.EOF), returned a gRPC error. In those two
			// cases we may have received Trailers as part of the call. In case of other errors (stream closed) the trailers
			// will be nil.
			serverStream.SetTrailer(clientStream.Trailer())
			// c2sErr will contain RPC error from client code. If not io.EOF return the RPC error as server stream error.
			if c2sErr != io.EOF {
				return c2sErr
			}
			return nil
		}
	}
	return status.Errorf(codes.Internal, "gRPC proxying should never reach this stage.")
}

func (s *handler) forwardClientToServer(src grpc.ClientStream, dst grpc.ServerStream, msg proto.Message) chan error {
	ret := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			if err := src.RecvMsg(msg); err != nil {
				ret <- err // this can be io.EOF which is happy case
				break
			}
			if i == 0 {
				// This is a bit of a hack, but client to server headers are only readable after first client msg is
				// received but must be written to server stream before the first msg is flushed.
				// This is the only place to do it nicely.
				md, err := src.Header()
				if err != nil {
					ret <- err
					break
				}
				if err := dst.SendHeader(md); err != nil {
					ret <- err
					break
				}
			}
			if err := dst.SendMsg(msg); err != nil {
				ret <- err
				break
			}
		}
	}()
	return ret
}

func (s *handler) forwardServerToClient(src grpc.ServerStream, dst grpc.ClientStream, msg proto.Message) chan error {
	ret := make(chan error, 1)
	go func() {
		for {
			if err := src.RecvMsg(msg); err != nil {
				ret <- err // this can be io.EOF which is happy case
				break
			}
			if err := dst.SendMsg(msg); err != nil {
				ret <- err
				break
			}
		}
	}()
	return ret
}
