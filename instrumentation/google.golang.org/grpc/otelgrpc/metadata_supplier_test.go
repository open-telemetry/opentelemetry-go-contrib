// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

// carrierFunc is a TextMapPropagator that calls itself with the carrier.
type carrierFunc func(propagation.TextMapCarrier)

func (f carrierFunc) Inject(_ context.Context, c propagation.TextMapCarrier) { f(c) }

func (f carrierFunc) Extract(ctx context.Context, c propagation.TextMapCarrier) context.Context {
	f(c)
	return ctx
}

func (carrierFunc) Fields() []string { return nil }

func TestIncomingSupplier(t *testing.T) {
	ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{
		"k1":         {"v1", "v2"},
		"Mixed-Case": {"v3"},
	})

	extract(ctx, carrierFunc(func(c propagation.TextMapCarrier) {
		assert.Equal(t, "v1", c.Get("k1"))
		assert.Equal(t, "v1", c.Get("K1"))
		assert.Equal(t, "v3", c.Get("mixed-case"))
		assert.Empty(t, c.Get("missing"))
		assert.ElementsMatch(t, []string{"k1", "mixed-case"}, c.Keys())

		c.Set("k2", "v2")
		assert.Empty(t, c.Get("k2"))
	}))

	md, ok := metadata.FromIncomingContext(ctx)
	require.True(t, ok)
	assert.Equal(t, metadata.MD{"k1": {"v1", "v2"}, "mixed-case": {"v3"}}, md)
}

func TestIncomingSupplierNoMetadata(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"missing": t.Context(),
		"empty":   metadata.NewIncomingContext(t.Context(), metadata.MD{}),
	} {
		t.Run(name, func(t *testing.T) {
			extract(ctx, carrierFunc(func(c propagation.TextMapCarrier) {
				assert.Empty(t, c.Get("k1"))
				assert.Empty(t, c.Keys())
			}))
		})
	}
}

func TestOutgoingSupplier(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name  string
		ctx   context.Context
		set   func(*testing.T, propagation.TextMapCarrier)
		want  metadata.MD
		empty bool
	}{
		{
			name:  "nothing set",
			ctx:   ctx,
			set:   func(*testing.T, propagation.TextMapCarrier) {},
			empty: true,
		},
		{
			name: "missing metadata",
			ctx:  ctx,
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				assert.Empty(t, c.Get("k1"))
				c.Set("k1", "v1")
				assert.Equal(t, "v1", c.Get("k1"))
			},
			want: metadata.MD{"k1": {"v1"}},
		},
		{
			name: "missing metadata keys",
			ctx:  ctx,
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
				assert.ElementsMatch(t, []string{"k1"}, c.Keys())
			},
			want: metadata.MD{"k1": {"v1"}},
		},
		{
			name: "existing metadata",
			ctx:  metadata.AppendToOutgoingContext(ctx, "a", "1", "a", "2"),
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				assert.Equal(t, "1", c.Get("a"))
				c.Set("k1", "v1")
			},
			want: metadata.MD{"a": {"1", "2"}, "k1": {"v1"}},
		},
		{
			name: "existing key",
			ctx: metadata.AppendToOutgoingContext(
				metadata.NewOutgoingContext(ctx, metadata.Pairs("a", "1", "k1", "old")),
				"k1", "older",
			),
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
				assert.Equal(t, "v1", c.Get("k1"))
				assert.Empty(t, c.Get("missing"))
				c.Set("k2", "v2")
			},
			want: metadata.MD{"a": {"1"}, "k1": {"v1"}, "k2": {"v2"}},
		},
		{
			name: "existing key after new key",
			ctx:  metadata.AppendToOutgoingContext(ctx, "k1", "old"),
			set: func(_ *testing.T, c propagation.TextMapCarrier) {
				c.Set("k2", "v2")
				c.Set("k1", "v1")
			},
			want: metadata.MD{"k1": {"v1"}, "k2": {"v2"}},
		},
		{
			name: "existing mixed-case key",
			ctx:  metadata.NewOutgoingContext(ctx, metadata.MD{"K1": {"old"}}),
			set: func(_ *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
			},
			want: metadata.MD{"k1": {"v1"}},
		},
		{
			name: "mixed-case key",
			ctx:  ctx,
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				c.Set("Mixed-Case", "v1")
				assert.Equal(t, "v1", c.Get("MIXED-CASE"))
			},
			want: metadata.MD{"mixed-case": {"v1"}},
		},
		{
			name: "same key set twice",
			ctx:  ctx,
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
				c.Set("K1", "v2")
				assert.Equal(t, "v2", c.Get("k1"))
			},
			want: metadata.MD{"k1": {"v2"}},
		},
		{
			name: "many keys",
			ctx:  ctx,
			set: func(_ *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
				c.Set("k2", "v2")
				c.Set("k3", "v3")
			},
			want: metadata.MD{"k1": {"v1"}, "k2": {"v2"}, "k3": {"v3"}},
		},
		{
			name: "keys",
			ctx:  metadata.AppendToOutgoingContext(ctx, "a", "1"),
			set: func(t *testing.T, c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
				assert.ElementsMatch(t, []string{"a", "k1"}, c.Keys())
				c.Set("k1", "v2")
				c.Set("k2", "v2")
				assert.ElementsMatch(t, []string{"a", "k1", "k2"}, c.Keys())
			},
			want: metadata.MD{"a": {"1"}, "k1": {"v2"}, "k2": {"v2"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, hadMD := metadata.FromOutgoingContext(tt.ctx)

			got := inject(tt.ctx, carrierFunc(func(c propagation.TextMapCarrier) {
				tt.set(t, c)
			}))

			md, ok := metadata.FromOutgoingContext(got)
			if tt.empty {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tt.want, md)

			// The parent context must not be modified.
			after, _ := metadata.FromOutgoingContext(tt.ctx)
			if hadMD {
				assert.Equal(t, before, after)
			} else {
				assert.Nil(t, after)
			}
		})
	}
}

func TestInjectExtractReplacesTraceparent(t *testing.T) {
	prop := propagation.TraceContext{}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01},
		SpanID:     trace.SpanID{0x02},
		TraceFlags: trace.FlagsSampled,
	})

	ctx := trace.ContextWithSpanContext(t.Context(), sc)
	ctx = metadata.AppendToOutgoingContext(ctx,
		"traceparent", "00-ffffffffffffffffffffffffffffffff-ffffffffffffffff-01",
	)
	ctx = inject(ctx, prop)

	md, ok := metadata.FromOutgoingContext(ctx)
	require.True(t, ok)
	require.Len(t, md.Get("traceparent"), 1)

	got := trace.SpanContextFromContext(extract(metadata.NewIncomingContext(t.Context(), md), prop))
	assert.True(t, got.Equal(sc.WithRemote(true)), "got %v", got)
}

// TestOutgoingSupplierTransitions covers the states of outgoingSupplier: kv
// mode, where pairs are buffered for AppendToOutgoingContext, and md mode,
// where a full copy of the outgoing metadata is used and kv is unused.
func TestOutgoingSupplierTransitions(t *testing.T) {
	t.Run("starts in kv mode", func(t *testing.T) {
		s := newOutgoingSupplier(t.Context())
		assert.Nil(t, s.md)
		assert.Empty(t, s.kv)
	})

	t.Run("kv to md via Keys", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "a", "1")
		s := newOutgoingSupplier(ctx)

		s.Set("k1", "v1")
		require.Nil(t, s.md)
		require.Equal(t, []string{"k1", "v1"}, s.kv)

		assert.ElementsMatch(t, []string{"a", "k1"}, s.Keys())
		require.NotNil(t, s.md)
		assert.Nil(t, s.kv, "kv must be unused once md is set")
		assert.Equal(t, metadata.MD{"a": {"1"}, "k1": {"v1"}}, s.md)

		// Further calls only use md.
		s.Set("k1", "v2")
		s.Set("k2", "v3")
		assert.Nil(t, s.kv)
		assert.Equal(t, "v2", s.Get("k1"))
		assert.Equal(t, "1", s.Get("a"))
		assert.ElementsMatch(t, []string{"a", "k1", "k2"}, s.Keys())

		got, ok := metadata.FromOutgoingContext(inject(ctx, carrierFunc(func(c propagation.TextMapCarrier) {
			c.Set("k1", "v1")
			c.Keys()
			c.Set("k1", "v2")
			c.Set("k2", "v3")
		})))
		require.True(t, ok)
		assert.Equal(t, metadata.MD{"a": {"1"}, "k1": {"v2"}, "k2": {"v3"}}, got)
	})

	t.Run("Keys without pending pairs", func(t *testing.T) {
		s := newOutgoingSupplier(t.Context())
		assert.Empty(t, s.Keys())
		require.NotNil(t, s.md)
		assert.Nil(t, s.kv)

		s.Set("k1", "v1")
		assert.Nil(t, s.kv)
		assert.Equal(t, metadata.MD{"k1": {"v1"}}, s.md)
	})

	t.Run("kv to md via Set of a key already in the context", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "a", "1", "k1", "old", "k1", "older")
		s := newOutgoingSupplier(ctx)

		s.Set("k2", "v2")
		require.Nil(t, s.md)
		require.Equal(t, []string{"k2", "v2"}, s.kv)

		s.Set("K1", "v1")
		require.NotNil(t, s.md)
		assert.Nil(t, s.kv, "kv must be unused once md is set")
		assert.Equal(t, metadata.MD{"a": {"1"}, "k1": {"v1"}, "k2": {"v2"}}, s.md)

		// Further calls only use md.
		s.Set("k3", "v3")
		assert.Nil(t, s.kv)
		assert.Equal(t, "v3", s.Get("k3"))
		assert.Equal(t, "v1", s.Get("k1"))

		// The parent context is untouched.
		parent, _ := metadata.FromOutgoingContext(ctx)
		assert.Equal(t, metadata.MD{"a": {"1"}, "k1": {"old", "older"}}, parent)
	})

	t.Run("repeated Set of the same key stays in kv mode", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "a", "1")
		s := newOutgoingSupplier(ctx)

		s.Set("k1", "v1")
		s.Set("k1", "v2")
		s.Set("K1", "v3")
		assert.Nil(t, s.md)
		assert.Equal(t, []string{"k1", "v3"}, s.kv, "the pair must be replaced, not appended")
		assert.Equal(t, "v3", s.Get("k1"))

		got, ok := metadata.FromOutgoingContext(inject(ctx, carrierFunc(func(c propagation.TextMapCarrier) {
			c.Set("k1", "v1")
			c.Set("k1", "v2")
			c.Set("K1", "v3")
		})))
		require.True(t, ok)
		assert.Equal(t, metadata.MD{"a": {"1"}, "k1": {"v3"}}, got)
	})
}

// TestOutgoingSupplierGetAfterSet checks that a propagator that reads back
// what it wrote sees the new value in both kv and md mode.
func TestOutgoingSupplierGetAfterSet(t *testing.T) {
	tests := []struct {
		name   string
		ctx    context.Context
		set    func(propagation.TextMapCarrier)
		wantMD bool
		want   metadata.MD
	}{
		{
			name: "kv mode",
			ctx:  metadata.AppendToOutgoingContext(t.Context(), "a", "1"),
			set: func(c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
			},
			want: metadata.MD{"a": {"1"}, "k1": {"v1"}},
		},
		{
			name: "md mode via existing key",
			ctx:  metadata.AppendToOutgoingContext(t.Context(), "a", "1", "k1", "old"),
			set: func(c propagation.TextMapCarrier) {
				c.Set("k1", "v1")
			},
			wantMD: true,
			want:   metadata.MD{"a": {"1"}, "k1": {"v1"}},
		},
		{
			name: "md mode via Keys",
			ctx:  metadata.AppendToOutgoingContext(t.Context(), "a", "1"),
			set: func(c propagation.TextMapCarrier) {
				c.Keys()
				c.Set("k1", "v1")
			},
			wantMD: true,
			want:   metadata.MD{"a": {"1"}, "k1": {"v1"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newOutgoingSupplier(tt.ctx)
			tt.set(s)
			assert.Equal(t, tt.wantMD, s.md != nil)

			assert.Equal(t, "v1", s.Get("k1"))
			assert.Equal(t, "v1", s.Get("K1"), "Get must be case-insensitive")
			assert.Equal(t, "1", s.Get("a"), "keys from the context must still be visible")
			assert.Empty(t, s.Get("missing"))

			// Same check through inject with a propagator that reads back.
			var got string
			ctx := inject(tt.ctx, carrierFunc(func(c propagation.TextMapCarrier) {
				tt.set(c)
				got = c.Get("k1")
			}))
			assert.Equal(t, "v1", got)

			md, ok := metadata.FromOutgoingContext(ctx)
			require.True(t, ok)
			assert.Equal(t, tt.want, md)
		})
	}
}
