// Copyright 2017 Michal Witkowski. All Rights Reserved.
// See LICENSE for licensing terms.

package proxy

import (
	"context"
	"io"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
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

// TransparentHandler returns a grpc.UnknownServiceHandler for unregistered RPCs.
// Use TransparentInProcessHandler for in-process channels.
func TransparentHandler(director StreamDirector) grpc.StreamHandler {
	streamer := newHandler(director)
	return streamer.streamHandler
}

// TransparentInProcessHandler returns a grpc.UnknownServiceHandler for in-process
// backends. It resolves and caches each linked protobuf method on first use.
func TransparentInProcessHandler(director StreamDirector) grpc.StreamHandler {
	var methods sync.Map
	return func(_ any, stream grpc.ServerStream) error {
		method, ok := grpc.MethodFromServerStream(stream)
		if !ok {
			return status.Error(codes.Internal, "RPC method missing from stream context")
		}
		outgoingCtx, backend, err := director(stream.Context(), method)
		if err != nil {
			return err
		}
		forward, ok := methods.Load(method)
		if !ok {
			prepared, err := prepareInProcessMethod(method)
			if err != nil {
				return err
			}
			forward, _ = methods.LoadOrStore(method, prepared)
		}
		return forward.(inProcessMethod)(outgoingCtx, backend, stream)
	}
}

type inProcessMethod func(context.Context, grpc.ClientConnInterface, grpc.ServerStream) error

func prepareInProcessMethod(method string) (inProcessMethod, error) {
	path, hasPrefix := strings.CutPrefix(method, "/")
	service, name, hasMethod := strings.Cut(path, "/")
	if !hasPrefix || !hasMethod || strings.ContainsAny(name, "./") {
		return nil, status.Errorf(codes.Unimplemented, "invalid RPC method %q", method)
	}
	d, _ := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service + "." + name))
	descriptor, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, status.Errorf(codes.Unimplemented, "no protobuf descriptor for %s", method)
	}
	types, err := lookupMethodTypes(descriptor)
	if err != nil {
		return nil, err
	}
	if !descriptor.IsStreamingClient() && !descriptor.IsStreamingServer() {
		return func(ctx context.Context, backend grpc.ClientConnInterface, stream grpc.ServerStream) error {
			req := types.request.New().Interface()
			if err := stream.RecvMsg(req); err != nil {
				return err
			}
			resp := types.response.New().Interface()
			if err := invokeUnary(stream.Context(), ctx, backend, method, req, resp); err != nil {
				return err
			}
			return stream.SendMsg(resp)
		}, nil
	}
	desc := &grpc.StreamDesc{
		StreamName:    name,
		ClientStreams: descriptor.IsStreamingClient(),
		ServerStreams: descriptor.IsStreamingServer(),
	}
	return func(ctx context.Context, backend grpc.ClientConnInterface, stream grpc.ServerStream) error {
		return forwardStream(ctx, backend, stream, method, desc, types, transparentInProcessForwarding)
	}, nil
}

type handler struct {
	director       StreamDirector
	requestType    protoreflect.MessageType
	responseType   protoreflect.MessageType
	hasMethodTypes bool
}

type streamForwarding int

const (
	receiveFirstForwarding streamForwarding = iota
	registeredInProcessForwarding
	transparentInProcessForwarding
)

func newHandler(director StreamDirector) *handler {
	empty := (&emptypb.Empty{}).ProtoReflect().Type()
	return &handler{director: director, requestType: empty, responseType: empty}
}

type methodTypes struct {
	request  protoreflect.MessageType
	response protoreflect.MessageType
}

func lookupMethodTypes(md protoreflect.MethodDescriptor) (methodTypes, error) {
	request, err := protoregistry.GlobalTypes.FindMessageByName(md.Input().FullName())
	if err != nil {
		return methodTypes{}, status.Errorf(codes.FailedPrecondition, "protobuf request type %s is unavailable for %s", md.Input().FullName(), md.FullName())
	}
	response, err := protoregistry.GlobalTypes.FindMessageByName(md.Output().FullName())
	if err != nil {
		return methodTypes{}, status.Errorf(codes.FailedPrecondition, "protobuf response type %s is unavailable for %s", md.Output().FullName(), md.FullName())
	}
	return methodTypes{request: request, response: response}, nil
}

func (s *handler) forMethod(service, method string) *handler {
	d, _ := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service + "." + method))
	md, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return s
	}
	types, err := lookupMethodTypes(md)
	if err != nil {
		return s
	}
	return &handler{
		director:       s.director,
		requestType:    types.request,
		responseType:   types.response,
		hasMethodTypes: true,
	}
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
		if err := invokeUnary(ctx, outgoingCtx, backendConn, fullMethodName, req, resp); err != nil {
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

func invokeUnary(ctx, outgoingCtx context.Context, backend grpc.ClientConnInterface, method string, req, resp any) error {
	var header, trailer metadata.MD
	err := backend.Invoke(outgoingCtx, method, req, resp, grpc.Header(&header), grpc.Trailer(&trailer))
	// Forward metadata on both success and failure, preserving the backend status.
	_ = grpc.SetHeader(ctx, header)
	_ = grpc.SetTrailer(ctx, trailer)
	return err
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

	forwarding := receiveFirstForwarding
	if s.hasMethodTypes && isInProcessBackend(backendConn) {
		forwarding = registeredInProcessForwarding
	}
	return forwardStream(outgoingCtx, backendConn, serverStream, fullMethodName, clientStreamDescForProxying,
		methodTypes{request: s.requestType, response: s.responseType}, forwarding)
}

func forwardStream(outgoingCtx context.Context, backendConn grpc.ClientConnInterface, serverStream grpc.ServerStream,
	fullMethodName string, desc *grpc.StreamDesc, types methodTypes, forwarding streamForwarding,
) error {
	clientCtx, clientCancel := context.WithCancel(outgoingCtx)
	defer clientCancel()
	// TODO(mwitkow): Add a `forwarded` header to metadata, https://en.wikipedia.org/wiki/X-Forwarded-For.
	clientStream, err := backendConn.NewStream(clientCtx, desc, fullMethodName)
	if err != nil {
		return err
	}
	// Explicitly *do not close* s2cErrChan and c2sErrChan, otherwise the select below will not terminate.
	// Channels do not have to be closed, it is just a control flow mechanism, see
	// https://groups.google.com/forum/#!msg/golang-nuts/pZwdYRGxCIk/qpbHxRRPJdUJ
	inProcess := forwarding != receiveFirstForwarding
	s2cErrChan := forwardServerToClient(serverStream, clientStream, types.request, inProcess)
	c2sErrChan := forwardClientToServer(clientStream, serverStream, types.response, forwarding)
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
				if inProcess && clientCtx.Err() != nil {
					return status.FromContextError(clientCtx.Err()).Err()
				}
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

func forwardClientToServer(src grpc.ClientStream, dst grpc.ServerStream, messageType protoreflect.MessageType, forwarding streamForwarding) chan error {
	ret := make(chan error, 1)
	go func() {
		var header metadata.MD
		var headerErr error
		inProcess := forwarding != receiveFirstForwarding
		if inProcess {
			// In-process streams without headers peek at the next response in Header.
			// Read headers before RecvMsg so the first response can be forwarded immediately.
			header, headerErr = src.Header()
		}
		if forwarding == transparentInProcessForwarding {
			if headerErr != nil {
				ret <- headerErr
				return
			}
			if len(header) > 0 {
				if err := dst.SendHeader(header); err != nil {
					ret <- err
					return
				}
			}
		}
		msg := messageType.New().Interface()
		for first := true; ; first = false {
			if err := src.RecvMsg(msg); err != nil {
				ret <- err // this can be io.EOF which is happy case
				break
			}
			if first && forwarding != transparentInProcessForwarding {
				// Wait for a response before committing the downstream attempt.
				if !inProcess {
					header, headerErr = src.Header()
				}
				if headerErr != nil {
					ret <- headerErr
					break
				}
				if err := dst.SendHeader(header); err != nil {
					ret <- err
					break
				}
			}
			if err := dst.SendMsg(msg); err != nil {
				ret <- err
				break
			}
			if inProcess {
				// The transport or interceptors may retain the sent message.
				msg = messageType.New().Interface()
			}
		}
	}()
	return ret
}

func forwardServerToClient(src grpc.ServerStream, dst grpc.ClientStream, messageType protoreflect.MessageType, inProcess bool) chan error {
	ret := make(chan error, 1)
	go func() {
		msg := messageType.New().Interface()
		for {
			if err := src.RecvMsg(msg); err != nil {
				ret <- err // this can be io.EOF which is happy case
				break
			}
			if err := dst.SendMsg(msg); err != nil {
				ret <- err
				break
			}
			if inProcess {
				msg = messageType.New().Interface()
			}
		}
	}()
	return ret
}
