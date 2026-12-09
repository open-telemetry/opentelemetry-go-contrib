// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc/metadata"
)

// incomingSupplier reads incoming metadata keys of ctx without copying it.
type incomingSupplier struct {
	ctx context.Context
}

// outgoingSupplier collects the keys set by a propagator so they can generally be
// appended to the outgoing metadata of ctx without copying it.
type outgoingSupplier struct {
	ctx context.Context
	// kv holds the pairs to append. buf fits traceparent and tracestate.
	kv  []string
	buf [4]string
	// md is a full copy of the outgoing metadata, used once a key that is
	// already in ctx must be replaced. kv is unused from then on.
	md metadata.MD
}

func newOutgoingSupplier(ctx context.Context) *outgoingSupplier {
	s := &outgoingSupplier{ctx: ctx}
	s.kv = s.buf[:0]
	return s
}

// assert that the suppliers implement the TextMapCarrier interface.
var (
	_ propagation.TextMapCarrier = incomingSupplier{}
	_ propagation.TextMapCarrier = (*outgoingSupplier)(nil)
)

func (s incomingSupplier) Get(key string) string {
	values := metadata.ValueFromIncomingContext(s.ctx, key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// Set is a no-op: the supplier is only used to extract.
func (incomingSupplier) Set(string, string) {}

// Keys performs a map copy due to how FromIncomingContext behaves.
func (s incomingSupplier) Keys() []string {
	md, _ := metadata.FromIncomingContext(s.ctx)
	return mdKeys(md)
}

func (s *outgoingSupplier) Get(key string) string {
	if s.md != nil {
		values := s.md.Get(key)
		if len(values) == 0 {
			return ""
		}
		return values[0]
	}
	// lower case to match against kv
	key = strings.ToLower(key)
	for i := 0; i < len(s.kv); i += 2 {
		if s.kv[i] == key {
			return s.kv[i+1]
		}
	}
	values := metadata.ValueFromOutgoingContext(s.ctx, key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (s *outgoingSupplier) Set(key, value string) {
	if s.md != nil {
		s.md.Set(key, value)
		return
	}
	key = strings.ToLower(key)
	for i := 0; i < len(s.kv); i += 2 {
		if s.kv[i] == key {
			s.kv[i+1] = value
			return
		}
	}
	if len(metadata.ValueFromOutgoingContext(s.ctx, key)) > 0 {
		// Appending would add a value instead of replacing it.
		s.copyMD()
		s.md.Set(key, value)
		return
	}
	s.kv = append(s.kv, key, value)
}

// Like incomingSupplier.Keys it copies the metadata, but here the copy is kept:
// Keys switches s to md mode, with the pending pairs from kv applied.
func (s *outgoingSupplier) Keys() []string {
	if s.md == nil {
		s.copyMD()
	}
	return mdKeys(s.md)
}

// copyMD switches s to a full copy of the outgoing metadata of ctx, with the
// pending pairs applied.
func (s *outgoingSupplier) copyMD() {
	md, ok := metadata.FromOutgoingContext(s.ctx)
	if !ok {
		md = metadata.MD{}
	}
	for i := 0; i < len(s.kv); i += 2 {
		md.Set(s.kv[i], s.kv[i+1])
	}
	s.md, s.kv = md, nil
}

func mdKeys(md metadata.MD) []string {
	out := make([]string, 0, len(md))
	for key := range md {
		out = append(out, key)
	}
	return out
}

func inject(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	s := newOutgoingSupplier(ctx)
	propagators.Inject(ctx, s)
	switch {
	case s.md != nil:
		return metadata.NewOutgoingContext(ctx, s.md)
	case len(s.kv) > 0:
		return metadata.AppendToOutgoingContext(ctx, s.kv...)
	default:
		return ctx
	}
}

func extract(ctx context.Context, propagators propagation.TextMapPropagator) context.Context {
	return propagators.Extract(ctx, incomingSupplier{ctx: ctx})
}
