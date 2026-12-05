// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Copyright 2017, OpenCensus Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package zpages

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var _ sdktrace.SpanProcessor = (*SpanProcessor)(nil)

// perMethodSummary is a summary of the spans stored for a single span name.
type perMethodSummary struct {
	activeSpans  int
	latencySpans []int
	errorSpans   int
}

type spanState struct {
	// Cannot keep track of the active Spans per name because the Span interface,
	// allows the name to be changed, and that will leak memory.
	activeSpansStore sync.Map
	spanSampleStores sync.Map

	// admitMu serializes the admission of new span names into
	// spanSampleStores so concurrent OnEnd calls with the same new name share
	// a single entry instead of claiming one slot each.
	admitMu sync.Mutex
	// numSpanNames is the number of entries in spanSampleStores. It is only
	// written while holding admitMu.
	numSpanNames atomic.Int64
	// notSampled is the number of ended spans that were not sampled because
	// the span name limit was reached.
	notSampled atomic.Int64
}

// stoppedState is a sentinel stored in SpanProcessor.state after Shutdown.
var stoppedState = new(spanState)

// SpanProcessor is an sdktrace.SpanProcessor implementation that exposes zpages functionality for opentelemetry-go.
//
// It tracks all active spans, and stores samples of spans based on latency for non errored spans,
// and samples for errored spans.
//
// Samples are stored for a limited number of distinct span names, 2000 by default. See
// [WithMaxSpanNames] for the behavior once that limit is reached.
type SpanProcessor struct {
	state atomic.Pointer[spanState]

	// maxSpanNames is the number of distinct span names samples are stored
	// for. A value of zero or less, as in a zero-value SpanProcessor, means
	// defaultMaxSpanNames.
	maxSpanNames int64
}

// NewSpanProcessor returns a new SpanProcessor configured with opts.
func NewSpanProcessor(opts ...SpanProcessorOption) *SpanProcessor {
	cfg := newConfig(opts...)
	sp := &SpanProcessor{maxSpanNames: cfg.maxSpanNames}
	sp.state.Store(&spanState{})
	return sp
}

// spanNameLimit returns the number of distinct span names samples are stored
// for.
func (ssm *SpanProcessor) spanNameLimit() int64 {
	if ssm.maxSpanNames <= 0 {
		return defaultMaxSpanNames
	}
	return ssm.maxSpanNames
}

// loadState returns the active spanState, initializing one lazily for a
// zero-value SpanProcessor. It returns nil after Shutdown.
func (ssm *SpanProcessor) loadState() *spanState {
	st := ssm.state.Load()
	if st == nil {
		fresh := &spanState{}
		if ssm.state.CompareAndSwap(nil, fresh) {
			return fresh
		}
		st = ssm.state.Load()
	}
	if st == stoppedState {
		return nil
	}
	return st
}

// currentState returns the active spanState without initializing one.
// It returns nil for an uninitialized zero-value SpanProcessor or after Shutdown.
func (ssm *SpanProcessor) currentState() *spanState {
	st := ssm.state.Load()
	if st == nil || st == stoppedState {
		return nil
	}
	return st
}

// OnStart adds span as active and reports it with zpages.
// Calls after Shutdown are ignored.
func (ssm *SpanProcessor) OnStart(_ context.Context, span sdktrace.ReadWriteSpan) {
	st := ssm.loadState()
	if st == nil {
		return
	}
	sc := span.SpanContext()
	if sc.IsValid() {
		st.activeSpansStore.Store(spanKey(sc), span)
	}
}

// OnEnd removes span from active spans and records it as a completed sample.
// Calls after Shutdown are ignored.
func (ssm *SpanProcessor) OnEnd(span sdktrace.ReadOnlySpan) {
	st := ssm.loadState()
	if st == nil {
		return
	}
	sc := span.SpanContext()
	if sc.IsValid() {
		st.activeSpansStore.Delete(spanKey(sc))
	}

	name := span.Name()
	value, ok := st.spanSampleStores.Load(name)
	if !ok {
		value, ok = ssm.admit(st, name)
		if !ok {
			return
		}
	}
	value.(*sampleStore).sampleSpan(span)
}

// admit returns the sampleStore of name, creating it if samples are stored for
// fewer span names than the limit allows.
//
// It reports false, and counts the span as not sampled, if the limit has been
// reached and name has no sampleStore. Rejecting takes no lock. Admission is
// serialized and the store of name is looked up again while holding admitMu,
// so concurrent calls with the same new name consume a single slot.
func (ssm *SpanProcessor) admit(st *spanState, name string) (any, bool) {
	// numSpanNames only grows, and is incremented after the store it counts,
	// so once it reaches the limit nothing can be admitted again and the
	// rejection needs no lock. name itself may have been admitted since OnEnd
	// looked it up, so re-read it before rejecting.
	if st.numSpanNames.Load() >= ssm.spanNameLimit() {
		if value, ok := st.spanSampleStores.Load(name); ok {
			return value, true
		}
		st.notSampled.Add(1)
		return nil, false
	}

	st.admitMu.Lock()
	defer st.admitMu.Unlock()

	if value, ok := st.spanSampleStores.Load(name); ok {
		return value, true
	}
	if st.numSpanNames.Load() >= ssm.spanNameLimit() {
		st.notSampled.Add(1)
		return nil, false
	}
	value := newSampleStore(defaultBucketCapacity, defaultBucketCapacity)
	st.spanSampleStores.Store(name, value)
	st.numSpanNames.Add(1)
	return value, true
}

// Shutdown stops processing span lifecycle events and releases all stored
// active and completed span state.
//
// Calls to OnStart and OnEnd after Shutdown are ignored. Subsequent calls to
// Shutdown are no-ops.
func (ssm *SpanProcessor) Shutdown(context.Context) error {
	prev := ssm.state.Swap(stoppedState)
	if prev != nil && prev != stoppedState {
		prev.activeSpansStore.Clear()
		prev.spanSampleStores.Clear()
	}
	return nil
}

// ForceFlush does nothing.
func (*SpanProcessor) ForceFlush(context.Context) error {
	// Do nothing
	return nil
}

// spanStoreForName returns the sampleStore for the given name.
//
// It returns nil if it doesn't exist.
func (ssm *SpanProcessor) spanStoreForName(name string) *sampleStore {
	st := ssm.currentState()
	if st == nil {
		return nil
	}
	if value, ok := st.spanSampleStores.Load(name); ok {
		return value.(*sampleStore)
	}
	return nil
}

// spansPerMethod returns a summary of what spans are being stored for each span name.
func (ssm *SpanProcessor) spansPerMethod() map[string]*perMethodSummary {
	out := make(map[string]*perMethodSummary)
	st := ssm.currentState()
	if st == nil {
		return out
	}
	st.spanSampleStores.Range(func(name, s any) bool {
		out[name.(string)] = s.(*sampleStore).perMethodSummary()
		return true
	})
	st.activeSpansStore.Range(func(_, sp any) bool {
		span := sp.(sdktrace.ReadOnlySpan)
		if pms, ok := out[span.Name()]; ok {
			pms.activeSpans++
			return true
		}
		out[span.Name()] = &perMethodSummary{
			activeSpans:  1,
			latencySpans: make([]int, defaultBoundaries.numBuckets()),
		}
		return true
	})
	return out
}

// maxSpanNamesReached reports whether samples are stored for the maximum
// number of span names, together with the number of ended spans that were not
// sampled because of it.
func (ssm *SpanProcessor) maxSpanNamesReached() (bool, int64) {
	st := ssm.currentState()
	if st == nil {
		return false, 0
	}
	return st.numSpanNames.Load() >= ssm.spanNameLimit(), st.notSampled.Load()
}

// activeSpans returns the active spans for the given name.
func (ssm *SpanProcessor) activeSpans(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	st := ssm.currentState()
	if st == nil {
		return out
	}
	st.activeSpansStore.Range(func(_, sp any) bool {
		span := sp.(sdktrace.ReadOnlySpan)
		if span.Name() == name {
			out = append(out, span)
		}
		return true
	})
	return out
}

// errorSpans returns a sample of error spans.
func (ssm *SpanProcessor) errorSpans(name string) []sdktrace.ReadOnlySpan {
	s := ssm.spanStoreForName(name)
	if s == nil {
		return nil
	}
	return s.errorSpans()
}

// spansByLatency returns a sample of successful spans.
//
// latencyBucketIndex selects the latency bucket to return.
func (ssm *SpanProcessor) spansByLatency(name string, latencyBucketIndex int) []sdktrace.ReadOnlySpan {
	s := ssm.spanStoreForName(name)
	if s == nil {
		return nil
	}
	return s.spansByLatency(latencyBucketIndex)
}

// sampleStore stores samples of spans for a particular span name.
//
// It contains sample of spans for error requests (status code is codes.Error);
// and a sample of spans for successful requests, bucketed by latency.
type sampleStore struct {
	sync.Mutex // protects everything below.
	latency    []*bucket
	errors     *bucket
}

// newSampleStore creates a sampleStore.
func newSampleStore(latencyBucketSize, errorBucketSize uint) *sampleStore {
	s := &sampleStore{
		latency: make([]*bucket, defaultBoundaries.numBuckets()),
		errors:  newBucket(errorBucketSize),
	}
	for i := range s.latency {
		s.latency[i] = newBucket(latencyBucketSize)
	}
	return s
}

func (ss *sampleStore) perMethodSummary() *perMethodSummary {
	ss.Lock()
	defer ss.Unlock()
	p := &perMethodSummary{}
	p.errorSpans = ss.errors.len()
	for _, b := range ss.latency {
		p.latencySpans = append(p.latencySpans, b.len())
	}
	return p
}

func (ss *sampleStore) spansByLatency(latencyBucketIndex int) []sdktrace.ReadOnlySpan {
	ss.Lock()
	defer ss.Unlock()
	if latencyBucketIndex < 0 || latencyBucketIndex >= len(ss.latency) {
		return nil
	}
	return ss.latency[latencyBucketIndex].spans()
}

func (ss *sampleStore) errorSpans() []sdktrace.ReadOnlySpan {
	ss.Lock()
	defer ss.Unlock()
	return ss.errors.spans()
}

// sampleSpan adds a span to the corresponding latency or error bucket.
func (ss *sampleStore) sampleSpan(span sdktrace.ReadOnlySpan) {
	code := span.Status().Code

	ss.Lock()
	defer ss.Unlock()
	if code == codes.Error {
		ss.errors.add(span)
		return
	}

	// In case of time skew or wrong time, sample as 0 latency.
	latency := max(span.EndTime().Sub(span.StartTime()), 0)
	ss.latency[defaultBoundaries.getBucketIndex(latency)].add(span)
}

func spanKey(sc trace.SpanContext) [24]byte {
	var sk [24]byte
	tid := sc.TraceID()
	copy(sk[0:16], tid[:])
	sid := sc.SpanID()
	copy(sk[16:24], sid[:])
	return sk
}
