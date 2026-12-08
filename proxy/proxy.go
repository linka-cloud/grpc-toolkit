// Copyright 2021 Michal Witkowski. All Rights Reserved.
// See LICENSE for licensing terms.

package proxy

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"go.linka.cloud/grpc-toolkit/service"
)

// InProcessBackend selects typed forwarding when passed to New or WithDefault.
// Wrap the connection after adding any client interceptors. For custom routing,
// use TransparentInProcessHandler with a director.
func InProcessBackend(cc grpc.ClientConnInterface) grpc.ClientConnInterface {
	return inProcessBackend{cc}
}

type inProcessBackend struct {
	grpc.ClientConnInterface
}

// New sets up a simple proxy that forwards all requests to dst.
func New(dst grpc.ClientConnInterface, opts ...service.Option) (service.Service, error) {
	opts = append(opts, WithDefault(dst))
	// Set up the proxy server and then serve from it like in step one.
	return service.New(opts...)
}

// WithDefault returns a grpc.UnknownServiceHandler with a DefaultDirector.
func WithDefault(cc grpc.ClientConnInterface) service.Option {
	handler := TransparentHandler
	if backend, ok := cc.(inProcessBackend); ok {
		handler = TransparentInProcessHandler
		cc = backend.ClientConnInterface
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
