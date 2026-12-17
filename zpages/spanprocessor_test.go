// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package zpages

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func TestSpanProcessorForceFlush(t *testing.T) {
	zsp := NewSpanProcessor()
	assert.NoError(t, zsp.ForceFlush(t.Context()))
	assert.NoError(t, zsp.Shutdown(t.Context()))
	assert.NoError(t, zsp.ForceFlush(t.Context()))
}

func mapLen(m *sync.Map) int {
	count := 0
	m.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

func activeStoreSnapshot(zsp *SpanProcessor) []sdktrace.ReadOnlySpan {
	st := zsp.currentState()
	if st == nil {
		return nil
	}
	return st.activeSpansStore.snapshot()
}

func totalLatencySamples(zsp *SpanProcessor, name string) int {
	total := 0
	for i := range defaultBoundaries.numBuckets() {
		total += len(zsp.spansByLatency(name, i))
	}
	return total
}

func TestSpanProcessorShutdownAcrossTracerProviderShutdown(t *testing.T) {
	zsp := NewSpanProcessor()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	tracer := tp.Tracer("test")
	ctx := t.Context()

	_, completedLatency := tracer.Start(ctx, "mixed")
	completedLatency.End()

	_, completedErr := tracer.Start(ctx, "error-only")
	completedErr.SetStatus(codes.Error, "failed")
	completedErr.End()

	_, activeOnly := tracer.Start(ctx, "active-only")
	_, activeMixed := tracer.Start(ctx, "mixed")

	st := zsp.currentState()
	require.NotNil(t, st)
	require.Len(t, st.activeSpansStore.snapshot(), 2)
	require.Equal(t, 2, mapLen(&st.spanSampleStores))
	require.Len(t, zsp.activeSpans("active-only"), 1)
	require.Len(t, zsp.activeSpans("mixed"), 1)
	require.Equal(t, 1, totalLatencySamples(zsp, "mixed"))
	require.Len(t, zsp.errorSpans("error-only"), 1)

	require.NoError(t, tp.Shutdown(ctx))

	// Both active and completed span state must be detached and cleared on Shutdown.
	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))
	assert.Empty(t, zsp.activeSpans("active-only"))
	assert.Empty(t, zsp.activeSpans("mixed"))
	assert.Zero(t, totalLatencySamples(zsp, "mixed"))
	assert.Empty(t, zsp.errorSpans("error-only"))
	assert.Empty(t, zsp.spansPerMethod())

	// Ending spans that were active across provider shutdown must not
	// resurrect active or completed state.
	activeOnly.End()
	activeMixed.End()

	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))
	assert.Empty(t, zsp.activeSpans("active-only"))
	assert.Empty(t, zsp.activeSpans("mixed"))
	assert.Empty(t, zsp.spansPerMethod())
}

func TestSpanProcessorShutdownIgnoresSubsequentCalls(t *testing.T) {
	zsp := NewSpanProcessor()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test")
	ctx := t.Context()

	_, beforeCompleted := tracer.Start(ctx, "before-shutdown")
	beforeCompleted.End()

	_, beforeActive := tracer.Start(ctx, "active-before-shutdown")
	st := zsp.currentState()
	require.NotNil(t, st)
	require.Len(t, st.activeSpansStore.snapshot(), 1)
	require.Equal(t, 1, mapLen(&st.spanSampleStores))

	// Shut down the SpanProcessor directly while the TracerProvider is still active
	// so subsequent span lifecycle hooks still invoke OnStart and OnEnd on zsp.
	require.NoError(t, zsp.Shutdown(ctx))
	// Subsequent Shutdown calls are no-ops.
	require.NoError(t, zsp.Shutdown(ctx))

	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))
	assert.Empty(t, zsp.activeSpans("active-before-shutdown"))
	assert.Empty(t, zsp.spansPerMethod())

	// Ending the previously active span triggers zsp.OnEnd and must be ignored.
	beforeActive.End()

	// Starting and ending new spans (both new names and prior names) must be ignored.
	_, afterActive := tracer.Start(ctx, "after-shutdown-active")
	defer afterActive.End()

	_, afterCompleted := tracer.Start(ctx, "after-shutdown-completed")
	afterCompleted.End()

	_, afterPriorNameErr := tracer.Start(ctx, "before-shutdown")
	afterPriorNameErr.SetStatus(codes.Error, "post-shutdown error")
	afterPriorNameErr.End()

	assert.Nil(t, zsp.currentState())
	assert.Empty(t, stoppedState.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&stoppedState.spanSampleStores))
	assert.Empty(t, zsp.activeSpans("after-shutdown-active"))
	assert.Empty(t, zsp.errorSpans("before-shutdown"))
	assert.Empty(t, zsp.spansPerMethod())
}

func TestSpanProcessorZeroValue(t *testing.T) {
	var zsp SpanProcessor
	assert.Empty(t, zsp.spansPerMethod())
	assert.Empty(t, zsp.activeSpans("zero"))
	assert.Empty(t, zsp.errorSpans("zero"))

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(&zsp),
	)
	tracer := tp.Tracer("test")
	ctx := t.Context()

	_, doneSpan := tracer.Start(ctx, "zero-done")
	doneSpan.End()
	_, activeSpan := tracer.Start(ctx, "zero-active")

	st := zsp.currentState()
	require.NotNil(t, st)
	assert.Len(t, st.activeSpansStore.snapshot(), 1)
	assert.Equal(t, 1, mapLen(&st.spanSampleStores))

	require.NoError(t, tp.Shutdown(ctx))
	activeSpan.End()
	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))

	// Shutdown before any span on a zero-value SpanProcessor ignores later calls.
	var earlyShutdown SpanProcessor
	require.NoError(t, earlyShutdown.Shutdown(ctx))
	assert.Nil(t, earlyShutdown.currentState())
	tp2 := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(&earlyShutdown),
	)
	_, s := tp2.Tracer("test").Start(ctx, "ignored")
	s.End()
	assert.Nil(t, earlyShutdown.currentState())
	assert.Empty(t, earlyShutdown.spansPerMethod())
	require.NoError(t, tp2.Shutdown(ctx))
}

func TestSpanProcessorShutdownOnUnregister(t *testing.T) {
	zsp := NewSpanProcessor()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test")
	ctx := t.Context()

	_, doneSpan := tracer.Start(ctx, "done")
	doneSpan.End()

	_, activeSpan := tracer.Start(ctx, "in-flight")
	st := zsp.currentState()
	require.NotNil(t, st)
	require.Len(t, st.activeSpansStore.snapshot(), 1)
	require.Equal(t, 1, mapLen(&st.spanSampleStores))

	tp.UnregisterSpanProcessor(zsp)

	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))
	assert.Empty(t, zsp.activeSpans("in-flight"))
	assert.Empty(t, zsp.spansPerMethod())

	activeSpan.End()
	assert.Nil(t, zsp.currentState())
	assert.Empty(t, st.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&st.spanSampleStores))
	assert.Empty(t, zsp.spansPerMethod())
}

func TestSpanProcessorShutdownConcurrentSafe(t *testing.T) {
	zsp := NewSpanProcessor()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	handler := NewTracezHandler(zsp)
	tracer := tp.Tracer("test")
	ctx := t.Context()

	const (
		numProducers = 4
		numReaders   = 2
	)
	activeSpans := make([][]trace.Span, numProducers)
	stop := make(chan struct{})

	var (
		loopsReady   sync.WaitGroup
		postShutdown sync.WaitGroup
		shutdownDone atomic.Bool
		wg           sync.WaitGroup
	)
	loopsReady.Add(numProducers + numReaders)
	postShutdown.Add(numProducers)

	for i := range numProducers {
		name := "concurrent-" + strconv.Itoa(i)
		wg.Go(func() {
			// Populate both completed and un-ended active spans before entering
			// the continuous loop so Shutdown contends with live state.
			for j := range 5 {
				_, active := tracer.Start(ctx, name)
				activeSpans[i] = append(activeSpans[i], active)

				_, done := tracer.Start(ctx, name)
				if j%2 == 0 {
					done.SetStatus(codes.Error, "err")
				}
				done.End()
			}

			signaledLoop := false
			signaledPost := false
			for {
				select {
				case <-stop:
					return
				default:
				}

				_, span := tracer.Start(ctx, name)
				if shutdownDone.Load() && !signaledPost {
					activeSpans[i] = append(activeSpans[i], span)
					_, errSpan := tracer.Start(ctx, name)
					errSpan.SetStatus(codes.Error, "post-shutdown")
					errSpan.End()
					signaledPost = true
					postShutdown.Done()
					continue
				}
				if len(activeSpans[i]) < 15 {
					activeSpans[i] = append(activeSpans[i], span)
				} else {
					span.SetStatus(codes.Error, "err")
					span.End()
				}
				if !signaledLoop {
					signaledLoop = true
					loopsReady.Done()
				}
			}
		})
	}

	urls := []string{
		"/tracez",
		"/tracez?zspanname=concurrent-0&ztype=0",
		"/tracez?zspanname=concurrent-0&ztype=1&zlatencybucket=0",
		"/tracez?zspanname=concurrent-0&ztype=2",
	}
	for range numReaders {
		wg.Go(func() {
			signaledLoop := false
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, urls[j%len(urls)], http.NoBody)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				resp := w.Result()
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				_ = resp.Body.Close()
				if !signaledLoop {
					signaledLoop = true
					loopsReady.Done()
				}
			}
		})
	}

	// Wait until every producer and HTTP reader is actively inside its loop.
	loopsReady.Wait()

	// Run concurrent Shutdown calls while producers and readers are mid-flight.
	var shutdownWG sync.WaitGroup
	for range 2 {
		shutdownWG.Go(func() {
			assert.NoError(t, zsp.Shutdown(ctx))
		})
	}
	shutdownWG.Wait()

	// Guarantee every producer runs post-shutdown OnStart and OnEnd calls
	// before stopping the loops.
	shutdownDone.Store(true)
	postShutdown.Wait()
	close(stop)
	wg.Wait()

	// Verify both active and completed span state were released even though held
	// active spans have not called End() yet, and that no concurrent OnStart or
	// OnEnd leaked entries after Shutdown.
	assert.Nil(t, zsp.currentState())
	assert.Empty(t, stoppedState.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&stoppedState.spanSampleStores))
	assert.Empty(t, zsp.spansPerMethod())
	for i := range numProducers {
		assert.Empty(t, zsp.activeSpans("concurrent-"+strconv.Itoa(i)))
	}

	// Ending held spans after Shutdown must keep state detached and empty.
	for _, spans := range activeSpans {
		for _, span := range spans {
			span.End()
		}
	}
	assert.Nil(t, zsp.currentState())
	assert.Empty(t, stoppedState.activeSpansStore.snapshot())
	assert.Zero(t, mapLen(&stoppedState.spanSampleStores))
}

func BenchmarkSpanProcessorOnStartOnEnd(b *testing.B) {
	newBenchSpan := func(id uint64) *testSpan {
		var spanID trace.SpanID
		binary.BigEndian.PutUint64(spanID[:], id)
		return &testSpan{
			spanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 8, 7, 6, 5, 4, 3, 2, 1},
				SpanID:     spanID,
				TraceFlags: trace.FlagsSampled,
			}),
			name:      "bench-span",
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(10, int64(time.Millisecond)),
			status:    sdktrace.Status{Code: codes.Ok},
		}
	}

	b.Run("Serial", func(b *testing.B) {
		zsp := NewSpanProcessor()
		ts := newBenchSpan(1)
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			zsp.OnStart(ctx, ts)
			zsp.OnEnd(ts)
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		zsp := NewSpanProcessor()
		ctx := b.Context()
		var nextID atomic.Uint64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			ts := newBenchSpan(nextID.Add(1))
			for pb.Next() {
				zsp.OnStart(ctx, ts)
				zsp.OnEnd(ts)
			}
		})
	})
}

func TestSpanProcessor(t *testing.T) {
	zsp := NewSpanProcessor()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)

	const spanName = "testSpan"
	const numSpans = 9

	tracer := tracerProvider.Tracer("test")
	spans := createActiveSpans(tracer, spanName, numSpans)
	// Sort the spans by the address pointer so we can compare.
	sort.Slice(spans, func(i, j int) bool {
		return reflect.ValueOf(spans[i]).Pointer() < reflect.ValueOf(spans[j]).Pointer()
	})
	require.Len(t, spans, numSpans)
	activeSpans := zsp.activeSpans(spanName)
	assert.Len(t, activeSpans, numSpans)
	// Sort the activeSpans by the address pointer so we can compare.
	sort.Slice(activeSpans, func(i, j int) bool {
		return reflect.ValueOf(activeSpans[i]).Pointer() < reflect.ValueOf(activeSpans[j]).Pointer()
	})
	for i := range spans {
		assert.Same(t, spans[i], activeSpans[i])
	}
	// No ended spans so there will be no error, no latency samples.
	assert.Empty(t, zsp.errorSpans(spanName))
	for i := range defaultBoundaries.numBuckets() {
		assert.Empty(t, zsp.spansByLatency(spanName, i))
	}
	spansPM := zsp.spansPerMethod()
	require.Len(t, spansPM, 1)
	assert.Equal(t, numSpans, spansPM[spanName].activeSpans)
	assert.Equal(t, make([]int, defaultBoundaries.numBuckets()), spansPM[spanName].latencySpans)

	// End all Spans, they will end pretty fast, so we can only check that we have at least one in
	// errors and one in latency samples.
	for _, s := range spans {
		s.End()
	}
	// Test that no more active spans.
	assert.Empty(t, zsp.activeSpans(spanName))
	assert.Len(t, zsp.errorSpans(spanName), 1)
	numLatencySamples := 0
	for i := range defaultBoundaries.numBuckets() {
		numLatencySamples += len(zsp.spansByLatency(spanName, i))
	}
	assert.GreaterOrEqual(t, numLatencySamples, 1)
}

func TestSpanProcessorFuzzer(t *testing.T) {
	zsp := NewSpanProcessor()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)

	const numIterations = 200
	const numSpansPerIteration = 90
	const goroutine = 4

	var wg sync.WaitGroup
	wg.Add(goroutine)
	for g := range goroutine {
		go func(n int) {
			defer wg.Done()
			tracer := tracerProvider.Tracer("test" + strconv.Itoa(1+n))
			name := "testSpan" + strconv.Itoa(1+(n%2))
			for range numIterations {
				createEndedSpans(tracer, name, numSpansPerIteration)
			}
		}(g)
	}
	wg.Wait()

	assert.Len(t, zsp.spansPerMethod(), 2)

	assert.Empty(t, zsp.activeSpans("testSpan1"))
	assert.GreaterOrEqual(t, len(zsp.errorSpans("testSpan1")), 1)
	// Count latency samples across all buckets instead of a single bucket to avoid flakes
	numLatencySamples1 := 0
	for i := range defaultBoundaries.numBuckets() {
		numLatencySamples1 += len(zsp.spansByLatency("testSpan1", i))
	}
	assert.GreaterOrEqual(t, numLatencySamples1, 1)

	assert.Empty(t, zsp.activeSpans("testSpan2"))
	assert.GreaterOrEqual(t, len(zsp.errorSpans("testSpan2")), 1)
	// Count latency samples across all buckets instead of a single bucket to avoid flakes
	numLatencySamples2 := 0
	for i := range defaultBoundaries.numBuckets() {
		numLatencySamples2 += len(zsp.spansByLatency("testSpan2", i))
	}
	assert.GreaterOrEqual(t, numLatencySamples2, 1)
}

func TestSpanProcessorNegativeLatency(t *testing.T) {
	zsp := NewSpanProcessor()
	ts := &testSpan{
		spanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 8, 7, 6, 5, 4, 3, 2, 1},
			SpanID:     [8]byte{1, 2, 3, 4, 5, 6, 7, 8},
			TraceFlags: 1,
			Remote:     false,
		}),
		name:      "test",
		startTime: time.Unix(10, 0),
		endTime:   time.Unix(5, 0),
		status: sdktrace.Status{
			Code:        codes.Ok,
			Description: "",
		},
	}
	zsp.OnStart(t.Context(), ts)

	spansPM := zsp.spansPerMethod()
	require.Len(t, spansPM, 1)
	assert.Equal(t, 1, spansPM["test"].activeSpans)

	zsp.OnEnd(ts)

	spansPM = zsp.spansPerMethod()
	require.Len(t, spansPM, 1)
	assert.Equal(t, 1, spansPM["test"].latencySpans[0])
}

func TestSpanProcessorSpansByLatencyWrongIndex(t *testing.T) {
	zsp := NewSpanProcessor()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	tracer := tracerProvider.Tracer("test")
	createEndedSpans(tracer, "test", 6)
	assert.Nil(t, zsp.spansByLatency("test", -1))
	assert.Nil(t, zsp.spansByLatency("test", defaultBoundaries.numBuckets()))
}

func TestSpanProcessorMaxSpanNames(t *testing.T) {
	zsp := NewSpanProcessor()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	tracer := tracerProvider.Tracer("test")

	// Seed a known span name before concurrent overflow so we can assert
	// already-retained names continue receiving both latency and error samples.
	_, seeded := tracer.Start(t.Context(), "seeded-span")
	seeded.SetStatus(codes.Error, "initial-err")
	seeded.End()

	var wg sync.WaitGroup
	const goroutines = 8
	const namesPerGoroutine = (maxSpanNames / goroutines) + 250

	for g := range goroutines {
		wg.Go(func() {
			for i := range namesPerGoroutine {
				name := "span-" + strconv.Itoa(g) + "-" + strconv.Itoa(i)
				_, span := tracer.Start(t.Context(), name)
				span.SetStatus(codes.Error, "err")
				span.End()
			}
		})
	}
	// Also race multiple goroutines on shared new span names to exercise the
	// double-checked lookup under sampleMu.
	for range 4 {
		wg.Go(func() {
			for i := range 50 {
				name := "shared-span-" + strconv.Itoa(i)
				_, span := tracer.Start(t.Context(), name)
				span.End()
			}
		})
	}
	wg.Wait()

	spansPM := zsp.spansPerMethod()
	require.Len(t, spansPM, maxSpanNames)
	assert.Equal(t, int64(maxSpanNames), zsp.currentState().spanNamesCount.Load())

	// Verify an unseen span name after reaching capacity is tracked while active,
	// removed from activeSpansStore on OnEnd, and not added to spanSampleStores.
	_, overflowSpan := tracer.Start(t.Context(), "overflow-span")
	assert.Len(t, zsp.activeSpans("overflow-span"), 1)
	overflowSpan.SetStatus(codes.Error, "err")
	overflowSpan.End()
	assert.Empty(t, zsp.activeSpans("overflow-span"))
	assert.Empty(t, zsp.errorSpans("overflow-span"))
	assert.Len(t, zsp.spansPerMethod(), maxSpanNames)

	// Verify an already-retained span name still records new error and latency
	// samples after reaching capacity.
	prevErrors := len(zsp.errorSpans("seeded-span"))
	require.Equal(t, 1, prevErrors)
	errSpan := &testSpan{
		spanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 8, 7, 6, 5, 4, 3, 2, 1},
			SpanID:     [8]byte{1, 2, 3, 4, 5, 6, 7, 8},
			TraceFlags: 1,
		}),
		name:      "seeded-span",
		startTime: time.Now().Add(time.Minute),
		endTime:   time.Now().Add(2 * time.Minute),
		status:    sdktrace.Status{Code: codes.Error},
	}
	zsp.OnEnd(errSpan)
	assert.Len(t, zsp.errorSpans("seeded-span"), prevErrors+1)

	okSpan := &testSpan{
		spanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    [16]byte{2, 2, 3, 4, 5, 6, 7, 8, 8, 7, 6, 5, 4, 3, 2, 1},
			SpanID:     [8]byte{2, 2, 3, 4, 5, 6, 7, 8},
			TraceFlags: 1,
		}),
		name:      "seeded-span",
		startTime: time.Now().Add(3 * time.Minute),
		endTime:   time.Now().Add(3*time.Minute + time.Millisecond),
		status:    sdktrace.Status{Code: codes.Ok},
	}
	zsp.OnEnd(okSpan)
	latencySamples := 0
	for i := range defaultBoundaries.numBuckets() {
		latencySamples += len(zsp.spansByLatency("seeded-span", i))
	}
	assert.Equal(t, 1, latencySamples)
}

func TestSpanProcessorMaxActiveSpans(t *testing.T) {
	zsp := NewSpanProcessor()
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	tracer := tracerProvider.Tracer("test")

	// Start an initial span that will be evicted once >maxActiveSpans unended
	// spans arrive.
	_, oldestSpan := tracer.Start(t.Context(), "oldest-active")

	var wg sync.WaitGroup
	const goroutines = 8
	const unendedPerGoroutine = (maxActiveSpans / goroutines) + 250

	// Concurrently start more than maxActiveSpans spans that never receive OnEnd
	// (simulating leaked spans such as unknown gRPC methods without an
	// UnknownServiceHandler), alongside concurrent readers.
	for g := range goroutines {
		wg.Go(func() {
			for i := range unendedPerGoroutine {
				name := "leaked-" + strconv.Itoa(g) + "-" + strconv.Itoa(i)
				_, _ = tracer.Start(t.Context(), name)
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			_ = zsp.spansPerMethod()
			_ = zsp.activeSpans("oldest-active")
		}
	})
	wg.Wait()

	assert.LessOrEqual(t, len(activeStoreSnapshot(zsp)), maxActiveSpans)
	assert.LessOrEqual(t, len(zsp.spansPerMethod()), maxActiveSpans)

	// Ending an older span (evicted under overflow) must not corrupt active
	// retention and should still record its sample when spanSampleStores has capacity.
	oldestSpan.SetStatus(codes.Error, "late-end")
	oldestSpan.End()
	assert.LessOrEqual(t, len(activeStoreSnapshot(zsp)), maxActiveSpans)
	assert.Len(t, zsp.errorSpans("oldest-active"), 1)

	// New active spans continue to be tracked (evicting the oldest leaked span
	// in their shard if full) and are removed cleanly on End.
	_, freshSpan := tracer.Start(t.Context(), "fresh-active")
	assert.Len(t, zsp.activeSpans("fresh-active"), 1)
	afterFresh := len(activeStoreSnapshot(zsp))
	assert.LessOrEqual(t, afterFresh, maxActiveSpans)

	freshSpan.End()
	assert.Empty(t, zsp.activeSpans("fresh-active"))
	assert.Len(t, activeStoreSnapshot(zsp), afterFresh-1)

	// Concurrently race overflowing unended spans against short-lived spans that
	// call End and readers to exercise eviction racing with removal.
	var raceWG sync.WaitGroup
	for g := range 4 {
		raceWG.Go(func() {
			for i := range 200 {
				_, s := tracer.Start(t.Context(), "short-lived-"+strconv.Itoa(g)+"-"+strconv.Itoa(i))
				s.End()
			}
		})
		raceWG.Go(func() {
			for i := range 200 {
				_, _ = tracer.Start(t.Context(), "overflow-race-"+strconv.Itoa(g)+"-"+strconv.Itoa(i))
			}
		})
	}
	raceWG.Go(func() {
		for range 20 {
			_ = zsp.spansPerMethod()
		}
	})
	raceWG.Wait()
	assert.LessOrEqual(t, len(activeStoreSnapshot(zsp)), maxActiveSpans)
}

func TestActiveSpanStoreExactBoundaryFIFO(t *testing.T) {
	require.Equal(t, 0, activeSpanShards&(activeSpanShards-1), "activeSpanShards must be a power of two")
	require.Equal(t, maxActiveSpans, activeSpanShards*maxActiveSpansPerShard)

	zsp := NewSpanProcessor()

	// makeShardSpan builds a span guaranteed to map to the given shard index
	// since (tid[0] ^ sid[0] ^ sid[7]) == shard.
	makeShardSpan := func(shard byte, id int, name string) *testSpan {
		var tid [16]byte
		tid[1] = byte(id >> 8)
		tid[2] = byte(id)
		tid[15] = 1
		var sid [8]byte
		sid[1] = byte(id >> 8)
		sid[2] = byte(id)
		sid[7] = shard
		return &testSpan{
			spanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     sid,
				TraceFlags: 1,
			}),
			name:      name,
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(11, 0),
			status:    sdktrace.Status{Code: codes.Error},
		}
	}

	// Fill shard 1 to exact per-shard capacity: zero evictions should occur.
	spans := make([]*testSpan, maxActiveSpansPerShard)
	for i := range maxActiveSpansPerShard {
		spans[i] = makeShardSpan(1, i+1, "s-"+strconv.Itoa(i))
		zsp.OnStart(t.Context(), spans[i])
	}
	snap := activeStoreSnapshot(zsp)
	require.Len(t, snap, maxActiveSpansPerShard)
	assert.Same(t, spans[0], snap[0])
	assert.Same(t, spans[maxActiveSpansPerShard-1], snap[maxActiveSpansPerShard-1])

	// Duplicate OnStart on head at exact capacity refreshes it to tail without evicting.
	refreshedHead := makeShardSpan(1, 1, "s-0-refreshed")
	zsp.OnStart(t.Context(), refreshedHead)
	snap = activeStoreSnapshot(zsp)
	require.Len(t, snap, maxActiveSpansPerShard)
	assert.Same(t, spans[1], snap[0])
	assert.Same(t, refreshedHead, snap[maxActiveSpansPerShard-1])

	// Adding one more distinct span to the shard evicts the new head (spans[1]) while keeping refreshedHead.
	extra := makeShardSpan(1, maxActiveSpansPerShard+1, "extra")
	zsp.OnStart(t.Context(), extra)
	snap = activeStoreSnapshot(zsp)
	require.Len(t, snap, maxActiveSpansPerShard)
	assert.Empty(t, zsp.activeSpans("s-1"))
	assert.Len(t, zsp.activeSpans("s-0-refreshed"), 1)
	assert.Same(t, spans[2], snap[0])
	assert.Same(t, extra, snap[maxActiveSpansPerShard-1])

	// Ending an already-evicted span does not corrupt the shard and still records its sample.
	zsp.OnEnd(spans[1])
	assert.Len(t, activeStoreSnapshot(zsp), maxActiveSpansPerShard)
	assert.Len(t, zsp.errorSpans("s-1"), 1)

	// Fill all remaining shards to exact per-shard capacity and verify total equals maxActiveSpans.
	for shard := range byte(activeSpanShards) {
		if shard == 1 {
			continue
		}
		for i := range maxActiveSpansPerShard {
			zsp.OnStart(t.Context(), makeShardSpan(shard, i+1, "shard-fill"))
		}
	}
	assert.Len(t, activeStoreSnapshot(zsp), maxActiveSpans)

	// Overflowing every shard keeps the total bounded at maxActiveSpans.
	for shard := range byte(activeSpanShards) {
		zsp.OnStart(t.Context(), makeShardSpan(shard, maxActiveSpansPerShard+2, "shard-overflow"))
	}
	assert.Len(t, activeStoreSnapshot(zsp), maxActiveSpans)
}

func BenchmarkSpanProcessorOnStartEndParallel(b *testing.B) {
	zsp := NewSpanProcessor()
	// Pre-seed per-worker sample stores with a future timestamp before timing
	// starts so setup allocations are excluded and timed iterations do not
	// retain pointers to the reused testSpan.
	numWorkers := max(runtime.GOMAXPROCS(0), 1)
	names := make([]string, numWorkers)
	for i := range names {
		names[i] = "bench-span-" + strconv.Itoa(i)
		zsp.OnEnd(&testSpan{
			name:      names[i],
			startTime: time.Unix(100, 0),
			endTime:   time.Unix(100, int64(time.Millisecond)),
			status:    sdktrace.Status{Code: codes.Ok},
		})
	}

	var workerID atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		wid := workerID.Add(1)
		name := names[(wid-1)%uint64(len(names))]
		var tid [16]byte
		binary.LittleEndian.PutUint64(tid[0:8], wid)
		ts := &testSpan{
			name:      name,
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(10, int64(time.Millisecond)),
			status:    sdktrace.Status{Code: codes.Ok},
		}
		var seq uint64
		for pb.Next() {
			seq++
			var sid [8]byte
			binary.LittleEndian.PutUint64(sid[:], seq)
			ts.spanContext = trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     sid,
				TraceFlags: trace.FlagsSampled,
			})
			zsp.OnStart(b.Context(), ts)
			zsp.OnEnd(ts)
		}
	})
}

func TestActiveSpanStoreLifecycleAndZeroValue(t *testing.T) {
	// Zero-value SpanProcessor must work safely without NewSpanProcessor.
	var zsp SpanProcessor
	assert.Empty(t, zsp.spansPerMethod())
	assert.Empty(t, zsp.activeSpans("missing"))

	makeSpan := func(id byte, name string) *testSpan {
		return &testSpan{
			spanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    [16]byte{id, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
				SpanID:     [8]byte{id, 1, 2, 3, 4, 5, 6, 7},
				TraceFlags: 1,
			}),
			name:      name,
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(11, 0),
			status:    sdktrace.Status{Code: codes.Ok},
		}
	}

	// Removing from an empty store is a no-op.
	s0 := makeSpan(0, "never-started")
	zsp.OnEnd(s0)
	assert.Empty(t, activeStoreSnapshot(&zsp))

	// Sole-element insert and remove.
	s1 := makeSpan(1, "s1")
	zsp.OnStart(t.Context(), s1)
	assert.Len(t, zsp.activeSpans("s1"), 1)
	zsp.OnEnd(s1)
	assert.Empty(t, activeStoreSnapshot(&zsp))

	// Head, middle, tail removals and duplicate OnStart refresh.
	s2 := makeSpan(2, "s2")
	s3 := makeSpan(3, "s3")
	s4 := makeSpan(4, "s4")
	zsp.OnStart(t.Context(), s2)
	zsp.OnStart(t.Context(), s3)
	zsp.OnStart(t.Context(), s4)

	// Duplicate OnStart on non-tail moves entry to tail; duplicate on tail is a no-op.
	s2Updated := makeSpan(2, "s2-updated")
	zsp.OnStart(t.Context(), s2Updated)
	zsp.OnStart(t.Context(), s2Updated)
	snap := activeStoreSnapshot(&zsp)
	require.Len(t, snap, 3)
	assert.Same(t, s3, snap[0])
	assert.Same(t, s4, snap[1])
	assert.Same(t, s2Updated, snap[2])

	// Remove middle (s4), head (s3), and tail (s2Updated).
	zsp.OnEnd(s4)
	snap = activeStoreSnapshot(&zsp)
	require.Len(t, snap, 2)
	assert.Same(t, s3, snap[0])
	assert.Same(t, s2Updated, snap[1])

	zsp.OnEnd(s3)
	snap = activeStoreSnapshot(&zsp)
	require.Len(t, snap, 1)
	assert.Same(t, s2Updated, snap[0])

	zsp.OnEnd(s2Updated)
	assert.Empty(t, activeStoreSnapshot(&zsp))

	// Renaming an active span via Span.SetName must still remove cleanly on End.
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(&zsp),
	)
	_, renamed := tp.Tracer("test").Start(t.Context(), "initial-name")
	renamed.SetName("renamed-span")
	assert.Empty(t, zsp.activeSpans("initial-name"))
	assert.Len(t, zsp.activeSpans("renamed-span"), 1)
	renamed.End()
	assert.Empty(t, zsp.activeSpans("renamed-span"))
	assert.Empty(t, activeStoreSnapshot(&zsp))
}

func createEndedSpans(tracer trace.Tracer, spanName string, numSpans int) {
	for i := range numSpans {
		_, span := tracer.Start(context.Background(), spanName)
		span.SetStatus(codes.Code(i%3), "")
		span.End()
	}
}

func createActiveSpans(tracer trace.Tracer, spanName string, numSpans int) []trace.Span {
	spans := make([]trace.Span, 0, numSpans)
	for i := range numSpans {
		_, span := tracer.Start(context.Background(), spanName)
		span.SetStatus(codes.Code(i%3), "")
		spans = append(spans, span)
	}
	return spans
}

func TestSpanProcessorMaxSpanNamesOption(t *testing.T) {
	zsp := NewSpanProcessor(WithMaxSpanNames(2))
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(zsp),
	)
	tracer := tracerProvider.Tracer("test")

	status := zsp.retentionStatus()
	assert.Equal(t, int64(2), status.maxSpanNames)
	assert.False(t, status.spanNamesFull)
	assert.Zero(t, status.notSampled)

	for _, name := range []string{"first-span", "second-span"} {
		_, span := tracer.Start(t.Context(), name)
		span.End()
	}
	status = zsp.retentionStatus()
	assert.True(t, status.spanNamesFull)
	assert.Zero(t, status.notSampled)

	// An unseen span name past the limit is tracked while active, removed on
	// OnEnd, not sampled, and counted as not sampled.
	_, overflowSpan := tracer.Start(t.Context(), "overflow-span")
	assert.Len(t, zsp.activeSpans("overflow-span"), 1)
	overflowSpan.End()
	assert.Empty(t, zsp.activeSpans("overflow-span"))
	assert.Empty(t, totalLatencySamples(zsp, "overflow-span"))
	assert.Len(t, zsp.spansPerMethod(), 2)
	assert.Equal(t, int64(1), zsp.retentionStatus().notSampled)

	// An admitted span name keeps being sampled past the limit. The end time
	// is a minute out so the latency bucket accepts a second sample.
	zsp.OnEnd(&testSpan{
		name:      "first-span",
		startTime: time.Now().Add(time.Minute),
		endTime:   time.Now().Add(time.Minute + time.Millisecond),
		status:    sdktrace.Status{Code: codes.Ok},
	})
	assert.Equal(t, 2, totalLatencySamples(zsp, "first-span"))
	assert.Equal(t, int64(1), zsp.retentionStatus().notSampled)

	// Shutdown releases the configuration and the counters along with the rest
	// of the state.
	require.NoError(t, zsp.Shutdown(t.Context()))
	status = zsp.retentionStatus()
	assert.Zero(t, status.maxSpanNames)
	assert.False(t, status.spanNamesFull)
	assert.Zero(t, status.notSampled)
}

func TestSpanProcessorRetentionStatusEvictedActiveSpans(t *testing.T) {
	zsp := NewSpanProcessor()

	// makeShardSpan builds a span guaranteed to map to shard 1 since
	// (tid[0] ^ sid[0] ^ sid[7]) == 1.
	makeShardSpan := func(id int) *testSpan {
		var tid [16]byte
		tid[1] = byte(id >> 8)
		tid[2] = byte(id)
		tid[15] = 1
		var sid [8]byte
		sid[1] = byte(id >> 8)
		sid[2] = byte(id)
		sid[7] = 1
		return &testSpan{
			spanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     sid,
				TraceFlags: 1,
			}),
			name:      "active-span",
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(11, 0),
		}
	}

	// Filling a shard to exact capacity evicts nothing.
	for i := range maxActiveSpansPerShard {
		zsp.OnStart(t.Context(), makeShardSpan(i+1))
	}
	assert.Zero(t, zsp.retentionStatus().evictedActiveSpans)

	// Every span past the per-shard capacity drops the oldest one.
	for i := range 3 {
		zsp.OnStart(t.Context(), makeShardSpan(maxActiveSpansPerShard+i+1))
	}
	assert.Equal(t, int64(3), zsp.retentionStatus().evictedActiveSpans)

	// Refreshing an active span moves it to the tail without evicting.
	zsp.OnStart(t.Context(), makeShardSpan(maxActiveSpansPerShard+1))
	assert.Equal(t, int64(3), zsp.retentionStatus().evictedActiveSpans)

	require.NoError(t, zsp.Shutdown(t.Context()))
	assert.Zero(t, zsp.retentionStatus().evictedActiveSpans)
}

// BenchmarkSpanProcessorSpanNameAdmission measures OnEnd for span names that
// have no sample store yet, both while the unique span name limit leaves room
// and once it is reached. BenchmarkSpanProcessorOnStartOnEnd covers the path
// for names that are already admitted.
func BenchmarkSpanProcessorSpanNameAdmission(b *testing.B) {
	// generation is the number of names admitted before the processor is
	// replaced, which keeps retained sample stores bounded.
	const generation = 256
	names := make([]string, generation)
	for i := range names {
		names[i] = "bench-span-" + strconv.Itoa(i)
	}
	// The span context is left zero so OnEnd skips active span tracking and
	// only the sampling path is measured.
	newBenchSpan := func(name string) *testSpan {
		return &testSpan{
			name:      name,
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(10, int64(time.Millisecond)),
			status:    sdktrace.Status{Code: codes.Ok},
		}
	}

	b.Run("Admit", func(b *testing.B) {
		zsp := NewSpanProcessor(WithMaxSpanNames(generation))
		ts := newBenchSpan("")
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			if i == generation {
				b.StopTimer()
				zsp = NewSpanProcessor(WithMaxSpanNames(generation))
				i = 0
				b.StartTimer()
			}
			ts.name = names[i]
			zsp.OnEnd(ts)
			i++
		}
	})

	b.Run("Rejected", func(b *testing.B) {
		zsp := NewSpanProcessor(WithMaxSpanNames(1))
		zsp.OnEnd(newBenchSpan(names[0]))
		ts := newBenchSpan("unseen-span")
		b.ReportAllocs()
		for b.Loop() {
			zsp.OnEnd(ts)
		}
	})

	b.Run("AdmitParallel", func(b *testing.B) {
		var sp atomic.Pointer[SpanProcessor]
		sp.Store(NewSpanProcessor(WithMaxSpanNames(generation)))
		var next atomic.Uint64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			ts := newBenchSpan("")
			for pb.Next() {
				id := next.Add(1) - 1
				// Replace the processor once a generation of names has been
				// claimed. Racing workers may admit into either generation,
				// so a few iterations measure an already admitted name.
				if id > 0 && id%generation == 0 {
					sp.Store(NewSpanProcessor(WithMaxSpanNames(generation)))
				}
				ts.name = names[id%generation]
				sp.Load().OnEnd(ts)
			}
		})
	})

	b.Run("RejectedParallel", func(b *testing.B) {
		zsp := NewSpanProcessor(WithMaxSpanNames(1))
		zsp.OnEnd(newBenchSpan(names[0]))
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			ts := newBenchSpan("unseen-span")
			for pb.Next() {
				zsp.OnEnd(ts)
			}
		})
	})
}
