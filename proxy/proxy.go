// Copyright 2021 Michal Witkowski. All Rights Reserved.
// See LICENSE for licensing terms.

package proxy

import (
	"context"

	"github.com/fullstorydev/grpchan"
	"github.com/fullstorydev/grpchan/inprocgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"go.linka.cloud/grpc-toolkit/service"
)

// InProcessBackend marks a connection as in-process for New, WithDefault, or
// a director passed to RegisterServiceDescs. Apply it after adding client
// interceptors, and only if all streams use the in-process transport.
// For transparent custom routing, use
// TransparentInProcessHandler with a director.
func InProcessBackend(cc grpc.ClientConnInterface) grpc.ClientConnInterface {
	return inProcessBackend{cc}
}

type inProcessBackend struct {
	grpc.ClientConnInterface
}

func isInProcessBackend(conn grpc.ClientConnInterface) bool {
	cc := conn
	for {
		if u, ok := any(cc).(grpchan.WrappedClientConn); ok {
			cc = u.Unwrap()
			continue
		}
		switch cc.(type) {
		case inProcessBackend, *inprocgrpc.Channel:
			return true
		default:
			return false
		}
	}
}

// New sets up a simple proxy that forwards all requests to dst.
func New(dst grpc.ClientConnInterface, opts ...service.Option) (service.Service, error) {
	opts = append(opts, WithDefault(dst))
	// Set up the proxy server and then serve from it like in step one.
	return service.New(opts...)
}

// WithDefault configures a catch-all handler with a DefaultDirector.
// Direct in-process channels and connections marked with InProcessBackend use
// the typed in-process handler.
func WithDefault(cc grpc.ClientConnInterface) service.Option {
	handler := TransparentHandler
	if isInProcessBackend(cc) {
		handler = TransparentInProcessHandler
	}
	return service.WithGRPCServerOpts(grpc.UnknownServiceHandler(handler(DefaultDirector(cc))))
}

// DefaultDirector returns a very simple forwarding StreamDirector that forwards all
// calls.
func DefaultDirector(cc grpc.ClientConnInterface) StreamDirector {
	return func(ctx context.Context, fullMethodName string) (context.Context, grpc.ClientConnInterface, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		ctx = metadata.NewOutgoingContext(ctx, md.Copy())
		return ctx, cc, nil
	}
}

func With(director StreamDirector) service.Option {
	return service.WithGRPCServerOpts(grpc.UnknownServiceHandler(TransparentHandler(director)))
}
