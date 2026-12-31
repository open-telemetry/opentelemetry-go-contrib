// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/metric"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/semconv"
)

type connState uint8

const (
	connStatePending connState = iota
	connStateActive
	connStateIdle
	connStateWithdrawn // counted socket temporarily borrowed by a filtered request
	connStateClosed
)

type connProtocolPolicy uint8

const (
	connProtocolUnknown connProtocolPolicy = iota
	connProtocolHTTP1
	connProtocolUnencryptedHTTP2
)

type leaseKind uint8

const (
	leaseNone leaseKind = iota
	leaseActive
	leaseFiltered
)

type connProtocol struct {
	version string
	isHTTP2 bool
}

type releaseMode uint8

const (
	releaseKeepActive releaseMode = iota
	releaseAllowIdle
)

type connAttrKey struct {
	host    string
	port    int
	hasPort bool
	scheme  string
	proto   string
}

func newConnAttrKey(snap semconv.OpenConnectionsSnapshot, proto string) connAttrKey {
	return connAttrKey{
		host:    snap.Host,
		port:    snap.Port,
		hasPort: snap.HasPort,
		scheme:  strings.ToLower(snap.Scheme),
		proto:   proto,
	}
}

type connAttrSpec struct {
	snap  semconv.OpenConnectionsSnapshot
	proto string
	key   connAttrKey
}

type connMetricDelta struct {
	incr int64
	opt  metric.AddOption
}

type dialTargetKey struct{}

type dialMeta struct {
	tracker      *openConnectionsTracker
	snap         semconv.OpenConnectionsSnapshot
	policy       connProtocolPolicy
	establish    bool
	privateTrace *httptrace.ClientTrace
	publicTrace  *httptrace.ClientTrace
}

type isolatedTraceContext struct {
	context.Context
	privateTrace *httptrace.ClientTrace
	publicTrace  *httptrace.ClientTrace
}

func (c isolatedTraceContext) Value(key any) any {
	if _, ok := key.(dialTargetKey); ok {
		return (*dialMeta)(nil)
	}
	v := c.Context.Value(key)
	if c.privateTrace != nil {
		if tr, ok := v.(*httptrace.ClientTrace); ok && tr == c.privateTrace {
			return c.publicTrace
		}
	}
	return v
}

func isolateDialContext(ctx context.Context) context.Context {
	if meta, ok := ctx.Value(dialTargetKey{}).(*dialMeta); ok && meta != nil {
		return isolatedTraceContext{
			Context:      ctx,
			privateTrace: meta.privateTrace,
			publicTrace:  meta.publicTrace,
		}
	}
	return ctx
}

type openConnectionsTracker struct {
	semconv          semconv.HTTPClient
	origRT           http.RoundTripper
	hasProxy         bool
	poolIdleOnDial   bool
	onlyUnencrypted2 bool
}

func newOpenConnectionsTracker(sc semconv.HTTPClient, orig *http.Transport) *openConnectionsTracker {
	return &openConnectionsTracker{
		semconv: sc,
		origRT:  orig,
	}
}

func (oct *openConnectionsTracker) add(ctx context.Context, incr int64, opt metric.AddOption) {
	oct.semconv.AddOpenConnections(ctx, incr, opt)
}

func (oct *openConnectionsTracker) protocolPolicy(scheme string) connProtocolPolicy {
	if strings.EqualFold(scheme, "http") {
		if oct.onlyUnencrypted2 {
			return connProtocolUnencryptedHTTP2
		}
		return connProtocolHTTP1
	}
	if strings.EqualFold(scheme, "https") {
		return connProtocolHTTP1
	}
	return connProtocolUnknown
}

func (oct *openConnectionsTracker) shouldEstablishOnDial(r *http.Request) bool {
	if !oct.poolIdleOnDial || oct.hasProxy || r == nil || r.URL == nil {
		return false
	}
	return strings.EqualFold(r.URL.Scheme, "http")
}

func isHTTPOrHTTPS(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	return strings.EqualFold(r.URL.Scheme, "http") || strings.EqualFold(r.URL.Scheme, "https")
}

// wrapTransport clones base and wraps DialContext (falling back to Dial when
// set) so connections opened through the standard dial path are tracked until
// Close returns. The original transport's hooks are left untouched. On the
// clone, successful ordinary dials (DialContext and legacy Dial) are wrapped
// in a tracked connection, while custom DialTLS/DialTLSContext connections and
// all callback and dial errors are returned unwrapped (and custom TLS
// connections remain uncounted). Context-taking callbacks isolate internal dial
// metadata and private traces from nested calls. base.Clone initializes base's
// lazy HTTP/2 defaults on first call. Returns nil when connection tracking must
// be skipped to preserve base transport semantics.
func (oct *openConnectionsTracker) wrapTransport(base *http.Transport) *http.Transport {
	cloned := base.Clone()

	// On Go 1.27+, base.Clone runs base.onceSetNextProtoDefaults, which can
	// install a stub TLSNextProto["h2"] entry when explicit Protocols enables
	// HTTP/2 or unencrypted HTTP/2 alongside a non-nil TLSNextProto map.
	// Cloning copies that entry, causing the clone to skip HTTP/2 setup and
	// fail on the stub RoundTripper. Conservatively fall back to the original
	// transport without connection tracking so stub entries and genuine custom
	// "h2" handlers both remain untouched.
	if cloned.Protocols != nil && (cloned.Protocols.HTTP2() || cloned.Protocols.UnencryptedHTTP2()) {
		if _, hasH2 := cloned.TLSNextProto["h2"]; hasH2 {
			return nil
		}
	}

	// Preserve automatic HTTP/2 when base had neither explicit Protocols nor
	// TLSNextProto and relied on Go's default HTTP/2 initialization. base.Clone
	// already ran base.nextProtoOnce.Do(base.onceSetNextProtoDefaults).
	if cloned.Protocols == nil && cloned.TLSNextProto == nil && !cloned.ForceAttemptHTTP2 && base.TLSNextProto["h2"] != nil {
		cloned.ForceAttemptHTTP2 = true
	}

	oct.hasProxy = cloned.Proxy != nil
	oct.poolIdleOnDial = !cloned.DisableKeepAlives && cloned.MaxIdleConnsPerHost >= 0
	oct.onlyUnencrypted2 = cloned.Protocols != nil && cloned.Protocols.UnencryptedHTTP2() && !cloned.Protocols.HTTP1()

	if origProxy := cloned.Proxy; origProxy != nil {
		cloned.Proxy = func(req *http.Request) (*url.URL, error) {
			if req != nil {
				if iso := isolateDialContext(req.Context()); iso != req.Context() {
					req = req.WithContext(iso)
				}
			}
			return origProxy(req)
		}
	}
	if origGetProxyConnectHeader := cloned.GetProxyConnectHeader; origGetProxyConnectHeader != nil {
		cloned.GetProxyConnectHeader = func(ctx context.Context, proxyURL *url.URL, target string) (http.Header, error) {
			return origGetProxyConnectHeader(isolateDialContext(ctx), proxyURL, target)
		}
	}
	if origOnProxyConnectResponse := cloned.OnProxyConnectResponse; origOnProxyConnectResponse != nil {
		cloned.OnProxyConnectResponse = func(ctx context.Context, proxyURL *url.URL, connectReq *http.Request, connectRes *http.Response) error {
			return origOnProxyConnectResponse(isolateDialContext(ctx), proxyURL, connectReq, connectRes)
		}
	}
	if origDialTLSContext := cloned.DialTLSContext; origDialTLSContext != nil {
		cloned.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return origDialTLSContext(isolateDialContext(ctx), network, addr)
		}
	}

	origDialContext := cloned.DialContext
	origDial := cloned.Dial //nolint:staticcheck // preserve deprecated custom Dial when set on base
	var defaultDialer net.Dialer
	cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, _ := ctx.Value(dialTargetKey{}).(*dialMeta)
		dialCtx := isolateDialContext(ctx)
		var (
			conn net.Conn
			err  error
		)
		switch {
		case origDialContext != nil:
			conn, err = origDialContext(dialCtx, network, addr)
		case origDial != nil:
			conn, err = origDial(network, addr)
		default:
			conn, err = defaultDialer.DialContext(dialCtx, network, addr)
		}
		if err != nil || conn == nil {
			return conn, err
		}
		tc := newTrackedConn(conn, oct)
		if target != nil && target.tracker == oct && target.establish {
			tc.onDialEstablished(target.snap, protocolForConn(conn, target.policy))
		}
		return tc, nil
	}

	return cloned
}

type trackedConn struct {
	net.Conn
	tracker *openConnectionsTracker

	closeOnce sync.Once
	closeErr  error

	mu               sync.Mutex
	state            connState
	inFlight         int
	filteredInFlight int
	isHTTP2          bool
	noIdle           bool

	hasAttrs    bool
	attrKey     connAttrKey
	activeOpt   metric.AddOption
	idleOpt     metric.AddOption
	pendingAttr *connAttrSpec

	publishing bool
	pubQueue   []connMetricDelta
}

func newTrackedConn(conn net.Conn, tracker *openConnectionsTracker) *trackedConn {
	return &trackedConn{
		Conn:    conn,
		tracker: tracker,
	}
}

// NetConn exposes the wrapped connection so callers like net/http can inspect
// the underlying transport connection while unwrapTrackedConn still finds this
// wrapper first.
func (tc *trackedConn) NetConn() net.Conn {
	return tc.Conn
}

func (tc *trackedConn) enqueueLocked(deltas ...connMetricDelta) bool {
	tc.pubQueue = append(tc.pubQueue, deltas...)
	if tc.publishing {
		return false
	}
	tc.publishing = true
	return true
}

func (tc *trackedConn) drainPubQueue() {
	for i := 0; ; i++ {
		tc.mu.Lock()
		if i == len(tc.pubQueue) {
			tc.pubQueue = tc.pubQueue[:0]
			tc.publishing = false
			tc.mu.Unlock()
			return
		}
		// Reclaim consumed slots even if producers keep the queue nonempty.
		// Move at most one pending delta per consumed delta on average.
		if i >= len(tc.pubQueue)-i {
			n := copy(tc.pubQueue, tc.pubQueue[i:])
			clear(tc.pubQueue[n:])
			tc.pubQueue = tc.pubQueue[:n]
			i = 0
		}
		d := tc.pubQueue[i]
		tc.pubQueue[i] = connMetricDelta{}
		tc.mu.Unlock()
		tc.tracker.add(context.Background(), d.incr, d.opt)
	}
}

func (tc *trackedConn) onDialEstablished(snap semconv.OpenConnectionsSnapshot, proto connProtocol) {
	tc.mu.Lock()
	if tc.state != connStatePending {
		tc.mu.Unlock()
		return
	}
	activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(snap, proto.version)
	if !ok {
		tc.mu.Unlock()
		return
	}
	tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
	tc.attrKey = newConnAttrKey(snap, proto.version)
	tc.hasAttrs = true
	tc.isHTTP2 = proto.isHTTP2
	tc.state = connStateIdle
	drain := tc.enqueueLocked(connMetricDelta{incr: 1, opt: idleOpt})
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) onGotConn(snap semconv.OpenConnectionsSnapshot, proto connProtocol) leaseKind {
	tc.mu.Lock()
	if tc.state == connStateClosed {
		tc.mu.Unlock()
		return leaseNone
	}
	specKey := newConnAttrKey(snap, proto.version)
	var drain bool
	kind := leaseActive

	switch tc.state {
	case connStatePending:
		activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(snap, proto.version)
		if !ok {
			if proto.isHTTP2 {
				tc.isHTTP2 = true
				tc.filteredInFlight++
				tc.mu.Unlock()
				return leaseFiltered
			}
			tc.mu.Unlock()
			return leaseNone
		}
		tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
		tc.attrKey = specKey
		tc.hasAttrs = true
		tc.isHTTP2 = proto.isHTTP2
		tc.inFlight++
		tc.state = connStateActive
		drain = tc.enqueueLocked(connMetricDelta{incr: 1, opt: activeOpt})

	case connStateIdle:
		if specKey != tc.attrKey {
			activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(snap, proto.version)
			if !ok {
				// Avoid publishing a partial series; withdraw the existing idle
				// point until this request releases the socket.
				oldIdle := tc.idleOpt
				tc.filteredInFlight++
				tc.state = connStateWithdrawn
				kind = leaseFiltered
				drain = tc.enqueueLocked(connMetricDelta{incr: -1, opt: oldIdle})
			} else {
				oldIdle := tc.idleOpt
				tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
				tc.attrKey = specKey
				tc.isHTTP2 = proto.isHTTP2
				tc.pendingAttr = nil
				tc.inFlight++
				tc.state = connStateActive
				drain = tc.enqueueLocked(
					connMetricDelta{incr: -1, opt: oldIdle},
					connMetricDelta{incr: 1, opt: activeOpt},
				)
			}
		} else {
			tc.inFlight++
			tc.state = connStateActive
			drain = tc.enqueueLocked(
				connMetricDelta{incr: -1, opt: tc.idleOpt},
				connMetricDelta{incr: 1, opt: tc.activeOpt},
			)
		}

	case connStateWithdrawn:
		if tc.inFlight == 0 && specKey != tc.attrKey {
			activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(snap, proto.version)
			if !ok {
				tc.filteredInFlight++
				tc.mu.Unlock()
				return leaseFiltered
			}
			tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
			tc.attrKey = specKey
			tc.isHTTP2 = proto.isHTTP2
			tc.pendingAttr = nil
		}
		tc.inFlight++
		tc.state = connStateActive
		drain = tc.enqueueLocked(connMetricDelta{incr: 1, opt: tc.activeOpt})

	case connStateActive:
		if specKey != tc.attrKey && !snap.Valid() {
			tc.filteredInFlight++
			tc.mu.Unlock()
			return leaseFiltered
		}
		if !tc.isHTTP2 && specKey != tc.attrKey {
			tc.pendingAttr = &connAttrSpec{snap: snap, proto: proto.version, key: specKey}
		}
		tc.inFlight++
	}
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
	return kind
}

func (tc *trackedConn) onFilteredGotConn(proto connProtocol) bool {
	tc.mu.Lock()
	if tc.state == connStateClosed {
		tc.mu.Unlock()
		return false
	}
	if tc.state == connStatePending {
		if !proto.isHTTP2 {
			tc.mu.Unlock()
			return false
		}
		tc.isHTTP2 = true
		tc.filteredInFlight++
		tc.mu.Unlock()
		return true
	}
	tc.filteredInFlight++
	var drain bool
	if tc.state == connStateIdle {
		tc.state = connStateWithdrawn
		drain = tc.enqueueLocked(connMetricDelta{incr: -1, opt: tc.idleOpt})
	}
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
	return true
}

func (tc *trackedConn) releaseActiveLocked(mode releaseMode) bool {
	if tc.inFlight > 0 {
		tc.inFlight--
	}
	if tc.state != connStateActive {
		return false
	}
	if tc.inFlight > 0 {
		if tc.pendingAttr != nil && !tc.isHTTP2 {
			spec := tc.pendingAttr
			tc.pendingAttr = nil
			if activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(spec.snap, spec.proto); ok {
				oldActive := tc.activeOpt
				tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
				tc.attrKey = spec.key
				return tc.enqueueLocked(
					connMetricDelta{incr: -1, opt: oldActive},
					connMetricDelta{incr: 1, opt: activeOpt},
				)
			}
		}
		return false
	}
	if mode != releaseAllowIdle || tc.noIdle {
		return false
	}
	if tc.pendingAttr != nil && !tc.isHTTP2 {
		spec := tc.pendingAttr
		tc.pendingAttr = nil
		if activeOpt, idleOpt, ok := tc.tracker.semconv.OpenConnectionsOptions(spec.snap, spec.proto); ok {
			oldActive := tc.activeOpt
			tc.activeOpt, tc.idleOpt = activeOpt, idleOpt
			tc.attrKey = spec.key
			if tc.filteredInFlight > 0 {
				tc.state = connStateWithdrawn
				return tc.enqueueLocked(connMetricDelta{incr: -1, opt: oldActive})
			}
			tc.state = connStateIdle
			return tc.enqueueLocked(
				connMetricDelta{incr: -1, opt: oldActive},
				connMetricDelta{incr: 1, opt: idleOpt},
			)
		}
	}
	if tc.filteredInFlight > 0 {
		tc.state = connStateWithdrawn
		return tc.enqueueLocked(connMetricDelta{incr: -1, opt: tc.activeOpt})
	}
	tc.state = connStateIdle
	return tc.enqueueLocked(
		connMetricDelta{incr: -1, opt: tc.activeOpt},
		connMetricDelta{incr: 1, opt: tc.idleOpt},
	)
}

func (tc *trackedConn) releaseFilteredLocked(mode releaseMode) bool {
	if tc.filteredInFlight > 0 {
		tc.filteredInFlight--
	}
	if mode != releaseAllowIdle || tc.noIdle {
		return false
	}
	if tc.state == connStateWithdrawn && tc.inFlight == 0 && tc.filteredInFlight == 0 {
		tc.state = connStateIdle
		return tc.enqueueLocked(connMetricDelta{incr: 1, opt: tc.idleOpt})
	}
	return false
}

func (tc *trackedConn) onPutIdleConn(err error) {
	tc.mu.Lock()
	if err != nil {
		// The connection will not enter the idle pool. net/http closes it next,
		// and Close emits the decrement for the active connection.
		tc.noIdle = true
		tc.mu.Unlock()
		return
	}
	if tc.isHTTP2 {
		tc.mu.Unlock()
		return
	}
	drain := tc.releaseActiveLocked(releaseAllowIdle)
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) onFilteredPutIdleConn(err error) {
	tc.mu.Lock()
	if err != nil {
		tc.noIdle = true
		tc.releaseFilteredLocked(releaseKeepActive)
		tc.mu.Unlock()
		return
	}
	drain := tc.releaseFilteredLocked(releaseAllowIdle)
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) onH2StreamDone() {
	tc.mu.Lock()
	if !tc.isHTTP2 {
		tc.mu.Unlock()
		return
	}
	drain := tc.releaseActiveLocked(releaseAllowIdle)
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) onFilteredH2StreamDone() {
	tc.mu.Lock()
	if !tc.isHTTP2 {
		tc.mu.Unlock()
		return
	}
	drain := tc.releaseFilteredLocked(releaseAllowIdle)
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) onSupersededHTTP1() {
	tc.mu.Lock()
	if tc.isHTTP2 || tc.inFlight <= 1 {
		tc.mu.Unlock()
		return
	}
	drain := tc.releaseActiveLocked(releaseKeepActive)
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
}

func (tc *trackedConn) Close() error {
	tc.mu.Lock()
	prev := tc.state
	tc.state = connStateClosed
	tc.inFlight = 0
	tc.filteredInFlight = 0
	tc.pendingAttr = nil
	var drain bool
	switch prev {
	case connStateActive:
		drain = tc.enqueueLocked(connMetricDelta{incr: -1, opt: tc.activeOpt})
	case connStateIdle:
		drain = tc.enqueueLocked(connMetricDelta{incr: -1, opt: tc.idleOpt})
	}
	tc.mu.Unlock()

	if drain {
		tc.drainPubQueue()
	}
	tc.closeOnce.Do(func() {
		tc.closeErr = tc.Conn.Close()
	})
	return tc.closeErr
}

type connLease struct {
	tc       *trackedConn
	kind     leaseKind
	isHTTP2  bool
	released bool
}

type reqConnState struct {
	tracker *openConnectionsTracker
	snap    semconv.OpenConnectionsSnapshot
	policy  connProtocolPolicy

	mu      sync.Mutex
	sealed  bool
	current *connLease
}

func newReqConnState(tracker *openConnectionsTracker, snap semconv.OpenConnectionsSnapshot, policy connProtocolPolicy) *reqConnState {
	return &reqConnState{
		tracker: tracker,
		snap:    snap,
		policy:  policy,
	}
}

func (rs *reqConnState) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			rs.mu.Lock()
			if rs.sealed {
				rs.mu.Unlock()
				return
			}
			rs.mu.Unlock()

			tc, policy := unwrapTrackedConn(info.Conn, rs.policy)
			if tc != nil && tc.tracker != rs.tracker {
				return
			}

			var next *connLease
			if tc != nil {
				proto := protocolForConn(info.Conn, policy)
				if kind := tc.onGotConn(rs.snap, proto); kind != leaseNone {
					next = &connLease{tc: tc, kind: kind, isHTTP2: proto.isHTTP2}
				}
			}

			rs.mu.Lock()
			if rs.sealed {
				rs.mu.Unlock()
				if next != nil {
					releaseLease(next)
				}
				return
			}
			superseded := rs.current
			if superseded != nil && superseded.released {
				superseded = nil
			} else if superseded != nil {
				superseded.released = true
			}
			rs.current = next
			rs.mu.Unlock()

			if superseded != nil {
				switch {
				case superseded.isHTTP2:
					releaseLease(superseded)
				case superseded.kind == leaseFiltered:
					superseded.tc.onFilteredPutIdleConn(nil)
				default:
					superseded.tc.onSupersededHTTP1()
				}
			}
		},
		PutIdleConn: func(err error) {
			rs.mu.Lock()
			lease := rs.current
			if lease == nil || lease.isHTTP2 || lease.released {
				rs.mu.Unlock()
				return
			}
			lease.released = true
			rs.current = nil
			rs.mu.Unlock()

			if lease.kind == leaseFiltered {
				lease.tc.onFilteredPutIdleConn(err)
			} else {
				lease.tc.onPutIdleConn(err)
			}
		},
	}
}

func (rs *reqConnState) sealAcquire() {
	rs.mu.Lock()
	rs.sealed = true
	rs.mu.Unlock()
}

func (rs *reqConnState) hasH2() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.current != nil && rs.current.isHTTP2 && !rs.current.released
}

func (rs *reqConnState) releaseH2() {
	rs.mu.Lock()
	lease := rs.current
	if lease == nil || !lease.isHTTP2 || lease.released {
		rs.mu.Unlock()
		return
	}
	lease.released = true
	rs.current = nil
	rs.mu.Unlock()

	releaseLease(lease)
}

func releaseLease(lease *connLease) {
	if lease.kind == leaseFiltered {
		lease.tc.onFilteredH2StreamDone()
	} else {
		lease.tc.onH2StreamDone()
	}
}

type filteredConnState struct {
	tracker *openConnectionsTracker
	policy  connProtocolPolicy

	mu      sync.Mutex
	sealed  bool
	current *connLease
}

func newFilteredConnState(tracker *openConnectionsTracker, policy connProtocolPolicy) *filteredConnState {
	return &filteredConnState{
		tracker: tracker,
		policy:  policy,
	}
}

func (fs *filteredConnState) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			fs.mu.Lock()
			if fs.sealed {
				fs.mu.Unlock()
				return
			}
			fs.mu.Unlock()

			tc, policy := unwrapTrackedConn(info.Conn, fs.policy)
			if tc != nil && tc.tracker != fs.tracker {
				return
			}

			var next *connLease
			if tc != nil {
				proto := protocolForConn(info.Conn, policy)
				if tc.onFilteredGotConn(proto) {
					next = &connLease{tc: tc, kind: leaseFiltered, isHTTP2: proto.isHTTP2}
				}
			}

			fs.mu.Lock()
			if fs.sealed {
				fs.mu.Unlock()
				if next != nil {
					releaseLease(next)
				}
				return
			}
			superseded := fs.current
			if superseded != nil && superseded.released {
				superseded = nil
			} else if superseded != nil {
				superseded.released = true
			}
			fs.current = next
			fs.mu.Unlock()

			if superseded != nil && superseded.isHTTP2 {
				superseded.tc.onFilteredH2StreamDone()
			}
		},
		PutIdleConn: func(err error) {
			fs.mu.Lock()
			lease := fs.current
			if lease == nil || lease.isHTTP2 || lease.released {
				fs.mu.Unlock()
				return
			}
			lease.released = true
			fs.current = nil
			fs.mu.Unlock()

			lease.tc.onFilteredPutIdleConn(err)
		},
	}
}

func (fs *filteredConnState) sealAcquire() {
	fs.mu.Lock()
	fs.sealed = true
	fs.mu.Unlock()
}

func (fs *filteredConnState) hasH2() bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.current != nil && fs.current.isHTTP2 && !fs.current.released
}

func (fs *filteredConnState) releaseH2() {
	fs.mu.Lock()
	lease := fs.current
	if lease == nil || !lease.isHTTP2 || lease.released {
		fs.mu.Unlock()
		return
	}
	lease.released = true
	fs.current = nil
	fs.mu.Unlock()

	lease.tc.onFilteredH2StreamDone()
}

// An HTTP/2 response can end while the transport is still writing the request.
// WroteRequest includes buffered data and trailers, unlike EOF on Request.Body.
type requestWrite struct {
	mu     sync.Mutex
	done   bool
	onDone func()
}

func trackRequestWrite(r *http.Request, trace *httptrace.ClientTrace) *requestWrite {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	w := &requestWrite{}
	gotConn := trace.GotConn
	trace.GotConn = func(info httptrace.GotConnInfo) {
		// A retry on another connection starts a new write.
		w.mu.Lock()
		w.done = false
		w.mu.Unlock()
		gotConn(info)
	}
	trace.WroteRequest = func(httptrace.WroteRequestInfo) {
		w.mu.Lock()
		w.done = true
		f := w.onDone
		w.onDone = nil
		w.mu.Unlock()
		if f != nil {
			f()
		}
	}
	return w
}

// Cancellation ends the stream regardless of which direction finished first.
func (w *requestWrite) responseDone(ctx context.Context, release func()) func() {
	finish := releaseOnCancel(ctx, release)
	if w == nil {
		return finish
	}
	return func() {
		w.mu.Lock()
		done := w.done
		if !done {
			w.onDone = finish
		}
		w.mu.Unlock()
		if done {
			finish()
		}
	}
}

// release is idempotent, so cancellation may race with a terminal read or Close.
func releaseOnCancel(ctx context.Context, release func()) func() {
	stop := context.AfterFunc(ctx, release)
	return func() {
		stop()
		release()
	}
}

type filteredResponseBody struct {
	body    io.ReadCloser
	release func()
}

func (fb *filteredResponseBody) Read(p []byte) (int, error) {
	n, err := fb.body.Read(p)
	if err != nil {
		fb.release()
	}
	return n, err
}

func (fb *filteredResponseBody) Close() error {
	fb.release()
	return fb.body.Close()
}

func unwrapTrackedConn(c net.Conn, policy connProtocolPolicy) (*trackedConn, connProtocolPolicy) {
	for c != nil {
		if t, ok := c.(*trackedConn); ok {
			return t, policy
		}
		if u, ok := c.(interface{ UnencryptedNetConn() net.Conn }); ok {
			next := u.UnencryptedNetConn()
			if next == c {
				break
			}
			policy = connProtocolUnencryptedHTTP2
			c = next
			continue
		}
		if u, ok := c.(interface{ NetConn() net.Conn }); ok {
			next := u.NetConn()
			if next == c {
				break
			}
			c = next
			continue
		}
		break
	}
	return nil, connProtocolUnknown
}

func protocolForConn(c net.Conn, policy connProtocolPolicy) connProtocol {
	if cs, ok := c.(interface{ ConnectionState() tls.ConnectionState }); ok {
		switch cs.ConnectionState().NegotiatedProtocol {
		case "h2":
			return connProtocol{version: "2", isHTTP2: true}
		case "h3":
			return connProtocol{version: "3"}
		case "http/1.1", "":
			return connProtocol{version: "1.1"}
		case "http/1.0":
			return connProtocol{version: "1.0"}
		default:
			return connProtocol{}
		}
	}
	switch policy {
	case connProtocolUnencryptedHTTP2:
		return connProtocol{version: "2", isHTTP2: true}
	case connProtocolHTTP1:
		return connProtocol{version: "1.1"}
	default:
		return connProtocol{}
	}
}
