// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Copyright (c) 2021 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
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

package jaegerremote

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	jaeger_api_v2 "github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/x"
	oteltrace "go.opentelemetry.io/otel/trace"

	"go.opentelemetry.io/contrib/samplers/jaegerremote/internal/testutils"
)

func TestRemotelyControlledSampler_updateConcurrentSafe(*testing.T) {
	initSampler := newProbabilisticSampler(0.123, false, false)
	fetcher := &testSamplingStrategyFetcher{response: []byte("probabilistic")}
	parser := new(testSamplingStrategyParser)
	sampler := New(
		"test",
		WithMaxOperations(42),
		WithOperationNameLateBinding(true),
		WithInitialSampler(initSampler),
		WithSamplingServerURL("my url"),
		WithSamplingRefreshInterval(time.Millisecond),
		WithSamplingStrategyFetcher(fetcher),
		withSamplingStrategyParser(parser),
	)

	defer sampler.Close()

	s := makeSamplingParameters(1, "test")

	var wg sync.WaitGroup

	wg.Go(func() {
		sampler.UpdateSampler()
	})

	wg.Go(func() {
		sampler.ShouldSample(s)
	})

	wg.Wait()
}

type testSamplingStrategyFetcher struct {
	response []byte
}

func (c *testSamplingStrategyFetcher) Fetch(string) ([]byte, error) {
	return c.response, nil
}

type testSamplingStrategyParser struct{}

func (*testSamplingStrategyParser) Parse(response []byte) (any, error) {
	strategy := new(jaeger_api_v2.SamplingStrategyResponse)

	switch string(response) {
	case "probabilistic":
		strategy.StrategyType = jaeger_api_v2.SamplingStrategyType_PROBABILISTIC
		strategy.ProbabilisticSampling = &jaeger_api_v2.ProbabilisticSamplingStrategy{
			SamplingRate: 0.85,
		}
		return strategy, nil
	case "rateLimiting":
		strategy.StrategyType = jaeger_api_v2.SamplingStrategyType_RATE_LIMITING
		strategy.RateLimitingSampling = &jaeger_api_v2.RateLimitingSamplingStrategy{
			MaxTracesPerSecond: 100,
		}
		return strategy, nil
	}

	return nil, errors.New("unknown strategy test request")
}

func TestRemoteSamplerOptions(t *testing.T) {
	initSampler := newProbabilisticSampler(0.123, false, false)
	fetcher := new(fakeSamplingFetcher)
	parser := new(samplingStrategyParserImpl)
	logger := testr.New(t)
	sampler := New(
		"test",
		WithMaxOperations(42),
		WithOperationNameLateBinding(true),
		WithInitialSampler(initSampler),
		WithSamplingServerURL("my url"),
		WithSamplingRefreshInterval(42*time.Second),
		WithSamplingStrategyFetcher(fetcher),
		withSamplingStrategyParser(parser),
		WithLogger(logger),
		WithAttributesDisabled(),
		WithProbabilitySampling(true),
	)
	defer sampler.Close()
	assert.Equal(t, 42, sampler.posParams.MaxOperations)
	assert.True(t, sampler.posParams.OperationNameLateBinding)
	assert.Same(t, initSampler, sampler.sampler)
	assert.Equal(t, "my url", sampler.samplingServerURL)
	assert.Equal(t, 42*time.Second, sampler.samplingRefreshInterval)
	assert.Same(t, fetcher, sampler.samplingFetcher)
	assert.Same(t, parser, sampler.samplingParser)
	assert.EqualValues(t, &perOperationSamplerUpdater{MaxOperations: 42, OperationNameLateBinding: true, attributesDisabled: true, probabilitySampling: true}, sampler.updaters[0])
	assert.EqualValues(t, &probabilisticSamplerUpdater{attributesDisabled: true, probabilitySampling: true}, sampler.updaters[1])
	assert.Equal(t, logger, sampler.logger)
	assert.True(t, sampler.attributesDisabled)
}

func TestRemoteSamplerOptionsDefaults(t *testing.T) {
	options := newConfig()
	sampler, ok := options.sampler.(*probabilisticSampler)
	assert.True(t, ok)
	assert.Equal(t, 0.001, sampler.samplingRate)
	assert.False(t, options.probabilitySampling)
	assert.Equal(t, trace.TraceIDRatioBased(0.001).Description(), sampler.Description())

	assert.NotEmpty(t, options.samplingServerURL)
	assert.NotZero(t, options.samplingRefreshInterval)
}

func TestRemoteSamplerNonPositiveRefreshInterval(t *testing.T) {
	// time.NewTicker panics for a non-positive interval, so the sampler
	// must never be configured with one.
	for _, d := range []time.Duration{0, -time.Second} {
		cfg := newConfig(WithSamplingRefreshInterval(d))
		assert.Equal(t, defaultSamplingRefreshInterval, cfg.samplingRefreshInterval, "option %v", d)
	}

	// A non-positive value must be ignored, not overwrite an earlier valid one.
	for _, d := range []time.Duration{0, -time.Second} {
		cfg := newConfig(WithSamplingRefreshInterval(5*time.Second), WithSamplingRefreshInterval(d))
		assert.Equal(t, 5*time.Second, cfg.samplingRefreshInterval, "option %v", d)
	}

	for _, v := range []string{"0", "-5"} {
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "pollingIntervalMs="+v)

		_, errs := getEnvOptions()
		require.Len(t, errs, 1, "pollingIntervalMs=%s", v)
		assert.ErrorContains(t, errs[0], "pollingIntervalMs must be positive")

		cfg := newConfig()
		assert.Equal(t, defaultSamplingRefreshInterval, cfg.samplingRefreshInterval, "pollingIntervalMs=%s", v)
	}
}

func initAgent(t *testing.T) (*testutils.MockAgent, *Sampler) {
	agent, err := testutils.StartMockAgent()
	require.NoError(t, err)

	initialSampler := newProbabilisticSampler(0.001, false, false)
	sampler := New(
		"client app",
		WithSamplingServerURL("http://"+agent.SamplingServerAddr()),
		WithMaxOperations(testDefaultMaxOperations),
		WithInitialSampler(initialSampler),
		WithSamplingRefreshInterval(time.Minute),
	)
	sampler.Close() // stop timer-based updates, we want to call them manually

	return agent, sampler
}

func makeSamplingParameters(id uint64, operationName string) trace.SamplingParameters {
	var traceID oteltrace.TraceID
	binary.BigEndian.PutUint64(traceID[8:], id)

	return trace.SamplingParameters{
		TraceID: traceID,
		Name:    operationName,
	}
}

func TestRemotelyControlledSampler(t *testing.T) {
	agent, remoteSampler := initAgent(t)
	defer agent.Close()

	defaultSampler := newProbabilisticSampler(0.001, false, false)
	remoteSampler.setSampler(defaultSampler)

	agent.AddSamplingStrategy("client app",
		getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, testDefaultSamplingProbability))
	remoteSampler.UpdateSampler()
	s1, ok := remoteSampler.sampler.(*probabilisticSampler)
	assert.True(t, ok)
	assert.Equal(t, testDefaultSamplingProbability, s1.samplingRate, "Sampler should have been updated")

	result := remoteSampler.ShouldSample(makeSamplingParameters(testMaxID+10, testOperationName))
	assert.Equal(t, trace.Drop, result.Decision)
	result = remoteSampler.ShouldSample(makeSamplingParameters(testMaxID-10, testOperationName))
	assert.Equal(t, trace.RecordAndSample, result.Decision)

	remoteSampler.setSampler(defaultSampler)

	// Use a distinct startup strategy so the later assertion cannot be satisfied
	// by pollControllerWithTicker's immediate update before the ticker fires.
	agent.AddSamplingStrategy("client app",
		getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_RATE_LIMITING, 1))
	c := make(chan time.Time)
	ticker := &time.Ticker{C: c}
	// reset closed so the next call to Close() correctly stops the polling goroutine
	remoteSampler.closed.Store(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		remoteSampler.pollControllerWithTicker(ticker)
	}()

	// Wait for the immediate startup update before changing the strategy and
	// forcing a tick. This makes the final assertion prove the ticker path ran.
	assert.EventuallyWithT(t, func(collect *assert.CollectT) {
		remoteSampler.RLock()
		defer remoteSampler.RUnlock()
		_, ok := remoteSampler.sampler.(*rateLimitingSampler)
		assert.True(collect, ok, "sampler should have been updated on startup")
	}, time.Second, 10*time.Millisecond)

	agent.AddSamplingStrategy("client app",
		getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, testDefaultSamplingProbability))
	c <- time.Now() // force update based on timer
	remoteSampler.Close()
	<-done

	s2, ok := remoteSampler.sampler.(*probabilisticSampler)
	assert.True(t, ok)
	assert.Equal(t, testDefaultSamplingProbability, s2.samplingRate, "Sampler should have been updated from timer")
}

func TestRemotelyControlledSampler_updateSampler(t *testing.T) {
	tests := []struct {
		probabilities              map[string]float64
		defaultProbability         float64
		expectedDefaultProbability float64
	}{
		{
			probabilities:              map[string]float64{testOperationName: 1.1},
			defaultProbability:         testDefaultSamplingProbability,
			expectedDefaultProbability: testDefaultSamplingProbability,
		},
		{
			probabilities:              map[string]float64{testOperationName: testDefaultSamplingProbability},
			defaultProbability:         testDefaultSamplingProbability,
			expectedDefaultProbability: testDefaultSamplingProbability,
		},
		{
			probabilities: map[string]float64{
				testOperationName:          testDefaultSamplingProbability,
				testFirstTimeOperationName: testDefaultSamplingProbability,
			},
			defaultProbability:         testDefaultSamplingProbability,
			expectedDefaultProbability: testDefaultSamplingProbability,
		},
		{
			probabilities:              map[string]float64{"new op": 1.1},
			defaultProbability:         testDefaultSamplingProbability,
			expectedDefaultProbability: testDefaultSamplingProbability,
		},
		{
			probabilities:              map[string]float64{"new op": 1.1},
			defaultProbability:         1.1,
			expectedDefaultProbability: 1.0,
		},
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("test_%d", i), func(t *testing.T) {
			agent, sampler := initAgent(t)
			defer agent.Close()

			initSampler, ok := sampler.sampler.(*probabilisticSampler)
			assert.True(t, ok)

			res := &jaeger_api_v2.SamplingStrategyResponse{
				StrategyType: jaeger_api_v2.SamplingStrategyType_PROBABILISTIC,
				OperationSampling: &jaeger_api_v2.PerOperationSamplingStrategies{
					DefaultSamplingProbability:       test.defaultProbability,
					DefaultLowerBoundTracesPerSecond: 0.001,
				},
			}
			for opName, prob := range test.probabilities {
				res.OperationSampling.PerOperationStrategies = append(
					res.OperationSampling.PerOperationStrategies,
					&jaeger_api_v2.OperationSamplingStrategy{
						Operation: opName,
						ProbabilisticSampling: &jaeger_api_v2.ProbabilisticSamplingStrategy{
							SamplingRate: prob,
						},
					},
				)
			}

			agent.AddSamplingStrategy("client app", res)
			sampler.UpdateSampler()

			s, ok := sampler.sampler.(*perOperationSampler)
			assert.True(t, ok)
			assert.NotEqual(t, initSampler, sampler.sampler, "Sampler should have been updated")
			assert.Equal(t, test.expectedDefaultProbability, s.defaultSampler.SamplingRate())

			// First call is always sampled
			result := sampler.ShouldSample(makeSamplingParameters(testMaxID+10, testOperationName))
			assert.Equal(t, trace.RecordAndSample, result.Decision)

			result = sampler.ShouldSample(makeSamplingParameters(testMaxID-10, testOperationName))
			assert.Equal(t, trace.RecordAndSample, result.Decision)
		})
	}
}

func TestRemotelyControlledSampler_ImmediatelyUpdateOnStartup(t *testing.T) {
	initSampler := newProbabilisticSampler(0.123, false, false)
	fetcher := &testSamplingStrategyFetcher{response: []byte("rateLimiting")}
	parser := new(testSamplingStrategyParser)
	sampler := New(
		"test",
		WithMaxOperations(42),
		WithOperationNameLateBinding(true),
		WithInitialSampler(initSampler),
		WithSamplingServerURL("my url"),
		WithSamplingRefreshInterval(10*time.Minute),
		WithSamplingStrategyFetcher(fetcher),
		withSamplingStrategyParser(parser),
	)
	t.Cleanup(sampler.Close)
	assert.EventuallyWithT(t, func(collect *assert.CollectT) {
		sampler.RLock()
		defer sampler.RUnlock()
		s, ok := sampler.sampler.(*rateLimitingSampler)
		if assert.True(collect, ok, "sampler is not a rateLimitingSampler") {
			assert.Equal(collect, float64(100), s.maxTracesPerSecond, "unexpected maxTracesPerSecond")
		}
	}, 1*time.Second, 10*time.Millisecond)
}

func TestRemotelyControlledSampler_multiStrategyResponse(t *testing.T) {
	agent, sampler := initAgent(t)
	defer agent.Close()
	initSampler, ok := sampler.sampler.(*probabilisticSampler)
	assert.True(t, ok)

	defaultSampingRate := 1.0
	testUnusedOpName := "unused_op"
	testUnusedOpSamplingRate := 0.0

	res := &jaeger_api_v2.SamplingStrategyResponse{
		StrategyType:          jaeger_api_v2.SamplingStrategyType_PROBABILISTIC,
		ProbabilisticSampling: &jaeger_api_v2.ProbabilisticSamplingStrategy{SamplingRate: defaultSampingRate},
		OperationSampling: &jaeger_api_v2.PerOperationSamplingStrategies{
			DefaultSamplingProbability:       defaultSampingRate,
			DefaultLowerBoundTracesPerSecond: 0.001,
			PerOperationStrategies: []*jaeger_api_v2.OperationSamplingStrategy{
				{
					Operation: testUnusedOpName,
					ProbabilisticSampling: &jaeger_api_v2.ProbabilisticSamplingStrategy{
						SamplingRate: testUnusedOpSamplingRate,
					},
				},
			},
		},
	}

	agent.AddSamplingStrategy("client app", res)
	sampler.UpdateSampler()
	s, ok := sampler.sampler.(*perOperationSampler)
	assert.True(t, ok)
	assert.NotEqual(t, initSampler, sampler.sampler, "Sampler should have been updated")
	assert.Equal(t, defaultSampingRate, s.defaultSampler.SamplingRate())

	result := sampler.ShouldSample(makeSamplingParameters(testMaxID-10, testUnusedOpName))
	assert.Equal(t, trace.RecordAndSample, result.Decision) // first call always pass
	result = sampler.ShouldSample(makeSamplingParameters(testMaxID, testUnusedOpName))
	assert.Equal(t, trace.Drop, result.Decision)
}

func TestSamplerQueryError(t *testing.T) {
	agent, sampler := initAgent(t)
	defer agent.Close()

	// override the actual handler
	sampler.samplingFetcher = &fakeSamplingFetcher{}

	initSampler, ok := sampler.sampler.(*probabilisticSampler)
	assert.True(t, ok)

	sampler.Close() // stop timer-based updates, we want to call them manually

	sampler.UpdateSampler()
	assert.Equal(t, initSampler, sampler.sampler, "Sampler should not have been updated due to query error")
}

type fakeSamplingFetcher struct{}

func (*fakeSamplingFetcher) Fetch(string) ([]byte, error) {
	return nil, errors.New("query error")
}

func TestRemotelyControlledSampler_updateSamplerFromAdaptiveSampler(t *testing.T) {
	agent, remoteSampler := initAgent(t)
	defer agent.Close()
	remoteSampler.Close() // close the second time (initAgent already called Close)

	strategies := &jaeger_api_v2.PerOperationSamplingStrategies{
		DefaultSamplingProbability:       testDefaultSamplingProbability,
		DefaultLowerBoundTracesPerSecond: 1.0,
	}
	adaptiveSampler := newPerOperationSampler(perOperationSamplerParams{
		MaxOperations: testDefaultMaxOperations,
		Strategies:    strategies,
	}, false, false)

	// Overwrite the sampler with an adaptive sampler
	remoteSampler.setSampler(adaptiveSampler)

	agent.AddSamplingStrategy("client app",
		getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, 0.5))
	remoteSampler.UpdateSampler()

	// Sampler should have been updated to probabilistic
	_, ok := remoteSampler.sampler.(*probabilisticSampler)
	require.True(t, ok)

	// Overwrite the sampler with an adaptive sampler
	remoteSampler.setSampler(adaptiveSampler)

	agent.AddSamplingStrategy("client app",
		getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_RATE_LIMITING, 1))
	remoteSampler.UpdateSampler()

	// Sampler should have been updated to ratelimiting
	_, ok = remoteSampler.sampler.(*rateLimitingSampler)
	require.True(t, ok)

	// Overwrite the sampler with an adaptive sampler
	remoteSampler.setSampler(adaptiveSampler)

	// Update existing adaptive sampler
	agent.AddSamplingStrategy("client app", &jaeger_api_v2.SamplingStrategyResponse{OperationSampling: strategies})
	remoteSampler.UpdateSampler()
}

func TestRemotelyControlledSampler_updateRateLimitingOrProbabilisticSampler(t *testing.T) {
	probabilisticSampler := newProbabilisticSampler(0.002, false, false)
	otherProbabilisticSampler := newProbabilisticSampler(0.003, false, false)
	maxProbabilisticSampler := newProbabilisticSampler(1.0, false, false)

	rateLimitingSampler := newRateLimitingSampler(2, false)
	otherRateLimitingSampler := newRateLimitingSampler(3, false)

	testCases := []struct {
		res                  *jaeger_api_v2.SamplingStrategyResponse
		initSampler          trace.Sampler
		expectedSampler      trace.Sampler
		shouldErr            bool
		referenceEquivalence bool
		caption              string
	}{
		{
			res:                  getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, 1.5),
			initSampler:          probabilisticSampler,
			expectedSampler:      maxProbabilisticSampler,
			shouldErr:            true,
			referenceEquivalence: false,
			caption:              "invalid probabilistic strategy",
		},
		{
			res:                  getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, 0.002),
			initSampler:          probabilisticSampler,
			expectedSampler:      probabilisticSampler,
			shouldErr:            false,
			referenceEquivalence: true,
			caption:              "unchanged probabilistic strategy",
		},
		{
			res:                  getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_PROBABILISTIC, 0.003),
			initSampler:          probabilisticSampler,
			expectedSampler:      otherProbabilisticSampler,
			shouldErr:            false,
			referenceEquivalence: false,
			caption:              "valid probabilistic strategy",
		},
		{
			res:                  getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_RATE_LIMITING, 2),
			initSampler:          rateLimitingSampler,
			expectedSampler:      rateLimitingSampler,
			shouldErr:            false,
			referenceEquivalence: true,
			caption:              "unchanged rate limiting strategy",
		},
		{
			res:                  getSamplingStrategyResponse(jaeger_api_v2.SamplingStrategyType_RATE_LIMITING, 3),
			initSampler:          rateLimitingSampler,
			expectedSampler:      otherRateLimitingSampler,
			shouldErr:            false,
			referenceEquivalence: false,
			caption:              "valid rate limiting strategy",
		},
		{
			res:                  &jaeger_api_v2.SamplingStrategyResponse{},
			initSampler:          rateLimitingSampler,
			expectedSampler:      rateLimitingSampler,
			shouldErr:            true,
			referenceEquivalence: true,
			caption:              "invalid strategy",
		},
	}

	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			remoteSampler := New(
				"test",
				WithInitialSampler(testCase.initSampler),
			)
			defer remoteSampler.Close()
			err := remoteSampler.updateSamplerViaUpdaters(testCase.res)
			if testCase.shouldErr {
				require.Error(t, err)
				return
			}
			if testCase.referenceEquivalence {
				assert.Equal(t, testCase.expectedSampler, remoteSampler.sampler)
			} else {
				type comparableSampler interface {
					Equal(other trace.Sampler) bool
				}
				es, esOk := testCase.expectedSampler.(comparableSampler)
				require.True(t, esOk, "expected sampler %+v must implement Equal()", testCase.expectedSampler)
				assert.True(t, es.Equal(remoteSampler.sampler),
					"sampler.Equal: want=%+v, have=%+v", testCase.expectedSampler, remoteSampler.sampler)
			}
		})
	}
}

func getSamplingStrategyResponse(strategyType jaeger_api_v2.SamplingStrategyType, value float64) *jaeger_api_v2.SamplingStrategyResponse {
	if strategyType == jaeger_api_v2.SamplingStrategyType_PROBABILISTIC {
		return &jaeger_api_v2.SamplingStrategyResponse{
			StrategyType: jaeger_api_v2.SamplingStrategyType_PROBABILISTIC,
			ProbabilisticSampling: &jaeger_api_v2.ProbabilisticSamplingStrategy{
				SamplingRate: value,
			},
		}
	}
	if strategyType == jaeger_api_v2.SamplingStrategyType_RATE_LIMITING {
		return &jaeger_api_v2.SamplingStrategyResponse{
			StrategyType: jaeger_api_v2.SamplingStrategyType_RATE_LIMITING,
			RateLimitingSampling: &jaeger_api_v2.RateLimitingSamplingStrategy{
				MaxTracesPerSecond: int32(value),
			},
		}
	}
	return nil
}

func TestSamplerUpdatersProbabilitySampling(t *testing.T) {
	probabilistic := &jaeger_api_v2.SamplingStrategyResponse{
		ProbabilisticSampling: &jaeger_api_v2.ProbabilisticSamplingStrategy{SamplingRate: 0.25},
	}
	perOperation := &jaeger_api_v2.SamplingStrategyResponse{
		OperationSampling: &jaeger_api_v2.PerOperationSamplingStrategies{DefaultSamplingProbability: 0.25},
	}

	for _, tc := range []struct {
		probabilitySampling bool
		want                string
	}{
		{probabilitySampling: false, want: "TraceIDRatioBased"},
		{probabilitySampling: true, want: "ProbabilitySampler"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			s, err := (&probabilisticSamplerUpdater{probabilitySampling: tc.probabilitySampling}).Update(nil, probabilistic)
			require.NoError(t, err)
			require.IsType(t, &probabilisticSampler{}, s)
			assert.True(t, strings.HasPrefix(s.Description(), tc.want), s.Description())

			s, err = (&perOperationSamplerUpdater{probabilitySampling: tc.probabilitySampling}).Update(nil, perOperation)
			require.NoError(t, err)
			require.IsType(t, &perOperationSampler{}, s)
			defaultSampler := s.(*perOperationSampler).defaultSampler
			assert.True(t, strings.HasPrefix(defaultSampler.Description(), tc.want), defaultSampler.Description())
		})
	}
}

func TestSamplingStrategyParserImpl(t *testing.T) {
	assertProbabilistic := func(t *testing.T, s *jaeger_api_v2.SamplingStrategyResponse) {
		require.NotNil(t, s.GetProbabilisticSampling(), "output: %+v", s)
		require.Equal(t, 0.42, s.GetProbabilisticSampling().GetSamplingRate(), "output: %+v", s)
	}
	assertRateLimiting := func(t *testing.T, s *jaeger_api_v2.SamplingStrategyResponse) {
		require.NotNil(t, s.GetRateLimitingSampling(), "output: %+v", s)
		require.EqualValues(t, 42, s.GetRateLimitingSampling().GetMaxTracesPerSecond(), "output: %+v", s)
	}
	tests := []struct {
		name   string
		json   string
		assert func(t *testing.T, s *jaeger_api_v2.SamplingStrategyResponse)
	}{
		{
			name:   "official JSON probabilistic",
			json:   `{"strategyType":"PROBABILISTIC","probabilisticSampling":{"samplingRate":0.42}}`,
			assert: assertProbabilistic,
		},
		{
			name:   "official JSON rate limiting",
			json:   `{"strategyType":"RATE_LIMITING","rateLimitingSampling":{"maxTracesPerSecond":42}}`,
			assert: assertRateLimiting,
		},
		{
			name:   "legacy JSON probabilistic",
			json:   `{"strategyType":0,"probabilisticSampling":{"samplingRate":0.42}}`,
			assert: assertProbabilistic,
		},
		{
			name:   "legacy JSON rate limiting",
			json:   `{"strategyType":1,"rateLimitingSampling":{"maxTracesPerSecond":42}}`,
			assert: assertRateLimiting,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			val, err := new(samplingStrategyParserImpl).Parse([]byte(test.json))
			require.NoError(t, err)
			s := val.(*jaeger_api_v2.SamplingStrategyResponse)
			test.assert(t, s)
		})
	}
}

func TestSamplingStrategyParserImpl_Error(t *testing.T) {
	json := `{"strategyType":"foo_bar","probabilisticSampling":{"samplingRate":0.42}}`
	val, err := new(samplingStrategyParserImpl).Parse([]byte(json))
	require.Error(t, err, "output: %+v", val)
	require.Contains(t, err.Error(), `unknown value "foo_bar"`)
}

func TestDefaultSamplingStrategyFetcher_Timeout(t *testing.T) {
	fetcher := newHTTPSamplingStrategyFetcher("")
	assert.Equal(t, defaultRemoteSamplingTimeout, fetcher.httpClient.Timeout)
}

func TestHTTPSamplingStrategyFetcherPreservesQuery(t *testing.T) {
	var got *url.URL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	fetcher := newHTTPSamplingStrategyFetcher(srv.URL + "/sampling?cluster=east")
	_, err := fetcher.Fetch("client app")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "client app", got.Query().Get("service"))
	assert.Equal(t, "east", got.Query().Get("cluster"))

	cases := []struct {
		name    string
		raw     string
		service string
		query   url.Values
		frag    string
	}{
		{
			name:    "empty query",
			raw:     "http://localhost:5778/sampling?",
			service: "svc",
			query:   url.Values{"service": {"svc"}},
		},
		{
			name:    "fragment",
			raw:     "http://localhost:5778/sampling#fragment",
			service: "svc",
			query:   url.Values{"service": {"svc"}},
			frag:    "fragment",
		},
		{
			name:    "repeated values",
			raw:     "http://localhost:5778/sampling?cluster=east&cluster=west",
			service: "svc",
			query:   url.Values{"cluster": {"east", "west"}, "service": {"svc"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, err := samplingStrategyURL(tc.raw, tc.service)
			require.NoError(t, err)
			parsed, err := url.Parse(gotURL)
			require.NoError(t, err)
			assert.Equal(t, tc.query, parsed.Query())
			assert.Equal(t, tc.frag, parsed.Fragment)
		})
	}
}

func TestDefaultSamplingStrategyFetcher_ResponseBodySizeLimit(t *testing.T) {
	// Override the limit to 1 byte so any multi-byte response body exceeds it.
	orig := maxResponseBodySize
	maxResponseBodySize = 1
	t.Cleanup(func() { maxResponseBodySize = orig })

	// largeBody is larger than the 1-byte limit.
	largeBody := []byte("xx")

	tests := []struct {
		name        string
		status      int
		contentType string
	}{
		{
			name:        "success response body too large",
			status:      http.StatusOK,
			contentType: "application/json",
		},
		{
			name:        "error response body too large",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write(largeBody)
			}))
			t.Cleanup(srv.Close)

			fetcher := newHTTPSamplingStrategyFetcher(srv.URL)
			_, err := fetcher.Fetch("client app")
			assert.ErrorContains(t, err, "response body too large: exceeded 1 bytes")
			assert.Equal(t, 1, calls)
		})
	}
}

func TestHTTPSamplingStrategyFetcherErrorResponseBody(t *testing.T) {
	for _, body := range []string{"boom", "café"} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)

			fetcher := newHTTPSamplingStrategyFetcher(srv.URL)
			_, err := fetcher.Fetch("client app")
			assert.EqualError(t, err, "status code: 500, body: "+body)
		})
	}
}

func TestEnvVarSettingForNewTracer(t *testing.T) {
	type testConfig struct {
		samplingServerURL       string
		samplingRefreshInterval time.Duration
	}

	tests := []struct {
		otelTraceSamplerArgs string
		expErrs              []string
		codeOptions          []Option
		expConfig            testConfig
	}{
		{
			otelTraceSamplerArgs: "endpoint=http://localhost:14250,pollingIntervalMs=5000,initialSamplingRate=0.25",
			expErrs:              []string{},
		},
		{
			otelTraceSamplerArgs: "endpointlocalhost:14250,pollingIntervalMs=5x000,initialSamplingRate=0.xyz25,invalidKey=invalidValue",
			expErrs: []string{
				"argument endpointlocalhost:14250 is not of type '<key>=<value>'",
				"pollingIntervalMs parsing failed",
				"initialSamplingRate parsing failed",
				"invalid argument invalidKey in OTEL_TRACE_SAMPLER_ARG",
			},
		},
		{
			// Make sure we don't override values provided in code
			otelTraceSamplerArgs: "endpoint=http://localhost:14250,pollingIntervalMs=5000,initialSamplingRate=0.25",
			expErrs:              []string{},
			codeOptions: []Option{
				WithSamplingServerURL("http://localhost:5778"),
			},
			expConfig: testConfig{
				samplingServerURL:       "http://localhost:5778",
				samplingRefreshInterval: time.Millisecond * 5000,
			},
		},
	}

	for _, test := range tests {
		t.Run("", func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", test.otelTraceSamplerArgs)

			_, errs := getEnvOptions()
			require.Len(t, errs, len(test.expErrs))

			for i := range errs {
				require.ErrorContains(t, errs[i], test.expErrs[i])
			}

			if test.codeOptions != nil {
				cfg := newConfig(test.codeOptions...)
				require.Equal(t, test.expConfig.samplingServerURL, cfg.samplingServerURL)
				require.Equal(t, test.expConfig.samplingRefreshInterval, cfg.samplingRefreshInterval)
			}
		})
	}

	t.Run("initial sampling rate honors probability sampling", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "initialSamplingRate=0.25")

		cfg := newConfig()
		require.IsType(t, &probabilisticSampler{}, cfg.sampler)
		assert.NotEmpty(t, cfg.sampler.(*probabilisticSampler).attributes)
		assert.Equal(t, trace.TraceIDRatioBased(0.25).Description(), cfg.sampler.Description())
		assert.Equal(t, x.ProbabilitySampler(0.25).Description(), newConfig(WithProbabilitySampling(true)).sampler.Description())

		initSampler := newProbabilisticSampler(0.5, false, false)
		assert.Same(t, initSampler, newConfig(WithInitialSampler(initSampler)).sampler, "code options override the env")
	})

	t.Run("No-op when env var not set or empty", func(t *testing.T) {
		for _, test := range []struct {
			desc     string
			envSetup func()
		}{
			{
				"env var empty",
				func() { t.Setenv("OTEL_TRACES_SAMPLER_ARG", "") },
			},
			{
				"env var unset",
				func() {
					// t.Setenv to restore this environment variable at the end of the test
					t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")
					// unset it during the test
					require.NoError(t, os.Unsetenv("OTEL_TRACES_SAMPLER_ARG"))
				},
			},
		} {
			t.Run(test.desc, func(t *testing.T) {
				test.envSetup()
				opts, errs := getEnvOptions()

				require.Empty(t, errs)
				require.Empty(t, opts)
			})
		}
	})

	t.Run("endpoint with a query", func(t *testing.T) {
		const endpoint = "http://localhost:14250/sampling?cluster=east&zone=a"
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "endpoint="+endpoint+",pollingIntervalMs=5000")

		_, errs := getEnvOptions()
		require.Empty(t, errs)

		cfg := newConfig()
		assert.Equal(t, endpoint, cfg.samplingServerURL)
		assert.Equal(t, 5*time.Second, cfg.samplingRefreshInterval)
	})

	t.Run("polling interval overflow uses default", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "pollingIntervalMs=18446744073710")
		_, errs := getEnvOptions()
		require.NotEmpty(t, errs)
		assert.ErrorContains(t, errs[0], "pollingIntervalMs")

		cfg := newConfig()

		assert.Equal(t, defaultSamplingRefreshInterval, cfg.samplingRefreshInterval)
	})

	t.Run("maximum valid polling interval", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "pollingIntervalMs=9223372036854")

		cfg := newConfig()

		assert.Equal(t, time.Duration(9223372036854)*time.Millisecond, cfg.samplingRefreshInterval)
	})

	t.Run("explicit option overrides overflowing environment value", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "pollingIntervalMs=18446744073710")

		cfg := newConfig(WithSamplingRefreshInterval(5 * time.Second))

		assert.Equal(t, 5*time.Second, cfg.samplingRefreshInterval)
	})
}
