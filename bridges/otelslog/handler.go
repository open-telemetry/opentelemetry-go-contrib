// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package otelslog provides [Handler], an [slog.Handler] implementation, that
// can be used to bridge between the [log/slog] API and [OpenTelemetry].
//
// # Record Conversion
//
// The [slog.Record] are converted to OpenTelemetry [log.Record] in the following
// way:
//
//   - Time is set as the Timestamp.
//   - Message is set as the Body using an [attribute.StringValue].
//   - Level is transformed and set as the Severity. The SeverityText is also
//     set.
//   - PC is dropped.
//   - Attr are transformed and set as the Attributes.
//
// The Level is transformed by using the static offset to the OpenTelemetry
// Severity types. For example:
//
//   - [slog.LevelDebug] is transformed to [log.SeverityDebug]
//   - [slog.LevelInfo] is transformed to [log.SeverityInfo]
//   - [slog.LevelWarn] is transformed to [log.SeverityWarn]
//   - [slog.LevelError] is transformed to [log.SeverityError]
//
// Attribute values are transformed based on their [slog.Kind]:
//
//   - [slog.KindAny] values are transformed based on their type or
//     into a string value encoded using [fmt.Sprintf] if there is no matching type.
//   - [slog.KindBool] are transformed to [attribute.BoolValue] directly.
//   - [slog.KindDuration] are transformed to [attribute.Int64Value] as nanoseconds.
//   - [slog.KindFloat64] are transformed to [attribute.Float64Value] directly.
//   - [slog.KindInt64] are transformed to [attribute.Int64Value] directly.
//   - [slog.KindString] are transformed to [attribute.StringValue] directly.
//   - [slog.KindTime] are transformed to [attribute.Int64Value] as nanoseconds since
//     the Unix epoch.
//   - [slog.KindUint64] are transformed to [attribute.Int64Value] when they fit
//     in int64, otherwise to [attribute.Float64Value].
//   - [slog.KindGroup] are transformed to [attribute.MapValue] using appropriate
//     transforms for each group value.
//   - [slog.KindLogValuer] the value is resolved and then transformed.
//
// [OpenTelemetry]: https://opentelemetry.io/docs/concepts/signals/logs/
package otelslog

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"slices"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// NewLogger returns a new [slog.Logger] backed by a new [Handler]. See
// [NewHandler] for details on how the backing Handler is created.
func NewLogger(name string, options ...Option) *slog.Logger {
	return slog.New(NewHandler(name, options...))
}

type config struct {
	provider   log.LoggerProvider
	version    string
	schemaURL  string
	attributes []attribute.KeyValue
	source     bool
}

func newConfig(options []Option) config {
	var c config
	for _, opt := range options {
		c = opt.apply(c)
	}

	if c.provider == nil {
		c.provider = otel.GetLoggerProvider()
	}

	return c
}

func (c config) logger(name string) log.Logger {
	var opts []log.LoggerOption
	if c.version != "" {
		opts = append(opts, log.WithInstrumentationVersion(c.version))
	}
	if c.schemaURL != "" {
		opts = append(opts, log.WithSchemaURL(c.schemaURL))
	}
	if c.attributes != nil {
		opts = append(opts, log.WithInstrumentationAttributes(c.attributes...))
	}
	return c.provider.Logger(name, opts...)
}

// Option configures a [Handler].
type Option interface {
	apply(config) config
}

type optFunc func(config) config

func (f optFunc) apply(c config) config { return f(c) }

// WithVersion returns an [Option] that configures the version of the
// [log.Logger] used by a [Handler]. The version should be the version of the
// package that is being logged.
func WithVersion(version string) Option {
	return optFunc(func(c config) config {
		c.version = version
		return c
	})
}

// WithSchemaURL returns an [Option] that configures the semantic convention
// schema URL of the [log.Logger] used by a [Handler]. The schemaURL should be
// the schema URL for the semantic conventions used in log records.
func WithSchemaURL(schemaURL string) Option {
	return optFunc(func(c config) config {
		c.schemaURL = schemaURL
		return c
	})
}

// WithAttributes returns an [Option] that configures the instrumentation scope
// attributes of the [log.Logger] used by a [Handler].
func WithAttributes(attributes ...attribute.KeyValue) Option {
	return optFunc(func(c config) config {
		c.attributes = attributes
		return c
	})
}

// WithLoggerProvider returns an [Option] that configures [log.LoggerProvider]
// used by a [Handler] to create its [log.Logger].
//
// By default if this Option is not provided, the Handler will use the global
// LoggerProvider.
func WithLoggerProvider(provider log.LoggerProvider) Option {
	return optFunc(func(c config) config {
		c.provider = provider
		return c
	})
}

// WithSource returns an [Option] that configures the [Handler] to include
// the source location of the log record in log attributes.
func WithSource(source bool) Option {
	return optFunc(func(c config) config {
		c.source = source
		return c
	})
}

// Handler is an [slog.Handler] that sends all logging records it receives to
// OpenTelemetry. See package documentation for how conversions are made.
type Handler struct {
	// Ensure forward compatibility by explicitly making this not comparable.
	noCmp [0]func() //nolint:unused  // This is indeed used.

	attrs  *kvBuffer
	group  *group
	logger log.Logger

	source bool
}

// Compile-time check *Handler implements slog.Handler.
var _ slog.Handler = (*Handler)(nil)

// NewHandler returns a new [Handler] to be used as an [slog.Handler].
//
// If [WithLoggerProvider] is not provided, the returned Handler will use the
// global LoggerProvider.
//
// The provided name needs to uniquely identify the code being logged. This is
// most commonly the package name of the code. If name is empty, the
// [log.Logger] implementation may override this value with a default.
func NewHandler(name string, options ...Option) *Handler {
	cfg := newConfig(options)
	return &Handler{
		logger: cfg.logger(name),
		source: cfg.source,
	}
}

// Handle handles the passed record.
func (h *Handler) Handle(ctx context.Context, record slog.Record) error {
	h.logger.Emit(ctx, h.convertRecord(record))
	return nil
}

func (h *Handler) convertRecord(r slog.Record) log.Record {
	var record log.Record
	record.SetTimestamp(r.Time)
	record.SetBody(attribute.StringValue(r.Message))

	const sevOffset = slog.Level(log.SeverityDebug) - slog.LevelDebug
	record.SetSeverity(log.Severity(r.Level + sevOffset))
	record.SetSeverityText(r.Level.String())

	if h.source {
		fs := runtime.CallersFrames([]uintptr{r.PC})
		f, _ := fs.Next()
		if f.PC != 0 {
			record.AddAttributes(
				attribute.String(string(semconv.CodeFilePathKey), f.File),
				attribute.String(string(semconv.CodeFunctionNameKey), f.Function),
				attribute.Int(string(semconv.CodeLineNumberKey), f.Line),
			)
		}
	}

	if h.attrs != nil && h.attrs.err != nil {
		record.SetErr(h.attrs.err)
	}
	if h.attrs.Len() > 0 {
		record.AddAttributes(h.attrs.KeyValues()...)
	}

	n := r.NumAttrs()
	if h.group != nil {
		if err := h.group.Err(); err != nil {
			record.SetErr(err)
		}

		if n > 0 {
			var stack [recordAttrsBufferSize]attribute.KeyValue
			kvs, err := appendRecordAttrs(stack[:0], n, &r)
			if err != nil {
				record.SetErr(err)
			}
			if len(kvs) > 0 {
				record.AddAttributes(h.group.KeyValue(kvs...))
			} else {
				// A Handler should not output groups if there are no attributes.
				g := h.group.NextNonEmpty()
				if g != nil {
					record.AddAttributes(g.KeyValue())
				}
			}
		} else {
			// A Handler should not output groups if there are no attributes.
			g := h.group.NextNonEmpty()
			if g != nil {
				record.AddAttributes(g.KeyValue())
			}
		}
	} else if n > 0 {
		var stack [recordAttrsBufferSize]attribute.KeyValue
		kvs, err := appendRecordAttrs(stack[:0], n, &r)
		if err != nil {
			record.SetErr(err)
		}
		record.AddAttributes(kvs...)
	}

	return record
}

// Enabled returns true if the Handler is enabled to log for the provided
// context and Level. Otherwise, false is returned if it is not enabled.
func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool {
	const sevOffset = slog.Level(log.SeverityDebug) - slog.LevelDebug
	param := log.EnabledParameters{Severity: log.Severity(l + sevOffset)}
	return h.logger.Enabled(ctx, param)
}

// WithAttrs returns a new [slog.Handler] based on h that will log using the
// passed attrs.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h2 := *h
	if h2.group != nil {
		h2.group = h2.group.Clone()
		h2.group.AddAttrs(attrs)
	} else {
		if h2.attrs == nil {
			h2.attrs = newKVBuffer(len(attrs))
		} else {
			h2.attrs = h2.attrs.Clone()
		}
		h2.attrs.AddAttrs(attrs)
	}
	return &h2
}

// WithGroup returns a new [slog.Handler] based on h that will log all messages
// and attributes within a group of the provided name. If name is empty,
// WithGroup returns h.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	h2 := *h
	h2.group = &group{name: name, next: h2.group}
	return &h2
}

// group represents a group received from slog.
type group struct {
	// name is the name of the group.
	name string
	// attrs are the attributes associated with the group.
	attrs *kvBuffer
	// next points to the next group that holds this group.
	//
	// Groups are represented as map value types in OpenTelemetry. This means
	// that for an slog group hierarchy like the following ...
	//
	//   WithGroup("G").WithGroup("H").WithGroup("I")
	//
	// the corresponding OpenTelemetry log value types will have the following
	// hierarchy ...
	//
	//   KeyValue{
	//     Key: "G",
	//     Value: []KeyValue{{
	//       Key: "H",
	//       Value: []KeyValue{{
	//         Key: "I",
	//         Value: []KeyValue{},
	//       }},
	//     }},
	//   }
	//
	// When attributes are recorded (i.e. Info("msg", "key", "value") or
	// WithAttrs("key", "value")) they need to be added to the "leaf" group. In
	// the above example, that would be group "I":
	//
	//   KeyValue{
	//     Key: "G",
	//     Value: []KeyValue{{
	//       Key: "H",
	//       Value: []KeyValue{{
	//         Key: "I",
	//         Value: []KeyValue{
	//           String("key", "value"),
	//         },
	//       }},
	//     }},
	//   }
	//
	// Therefore, groups are structured as a linked-list with the "leaf" node
	// being the head of the list. Following the above example, the group data
	// representation would be ...
	//
	//   *group{"I", next: *group{"H", next: *group{"G"}}}
	next *group
}

// Err returns the error to use from g's linked-list (including g itself). If
// no error is found, nil is returned.
func (g *group) Err() error {
	for g != nil {
		if g.attrs != nil && g.attrs.err != nil {
			return g.attrs.err
		}
		g = g.next
	}
	return nil
}

// NextNonEmpty returns the next group within g's linked-list that has
// attributes (including g itself). If no group is found, nil is returned.
func (g *group) NextNonEmpty() *group {
	if g == nil || g.attrs.Len() > 0 {
		return g
	}
	return g.next.NextNonEmpty()
}

// KeyValue returns group g containing kvs as an [attribute.KeyValue]. The value of
// the returned KeyValue will be of type [attribute.MAP].
//
// The passed kvs are rendered in the returned value, but are not added to the
// group.
//
// This does not check g. It is the callers responsibility to ensure g is
// non-empty or kvs is non-empty so as to return a valid group representation
// (according to slog).
func (g *group) KeyValue(kvs ...attribute.KeyValue) attribute.KeyValue {
	// Assumes checking of group g already performed (i.e. non-empty).
	out := attribute.Map(g.name, g.attrs.KeyValues(kvs...)...)
	g = g.next
	for g != nil {
		// A Handler should not output groups if there are no attributes.
		if g.attrs.Len() > 0 {
			out = attribute.Map(g.name, g.attrs.KeyValues(out)...)
		}
		g = g.next
	}
	return out
}

// Clone returns a copy of g.
func (g *group) Clone() *group {
	if g == nil {
		return nil
	}
	g2 := *g
	g2.attrs = g2.attrs.Clone()
	return &g2
}

// AddAttrs add attrs to g.
func (g *group) AddAttrs(attrs []slog.Attr) {
	if g.attrs == nil {
		g.attrs = newKVBuffer(len(attrs))
	}
	g.attrs.AddAttrs(attrs)
}

type kvBuffer struct {
	data []attribute.KeyValue
	err  error
}

func newKVBuffer(n int) *kvBuffer {
	return &kvBuffer{data: make([]attribute.KeyValue, 0, n)}
}

// recordAttrsBufferSize is the number of record attributes convertRecord can
// convert without allocating.
//
// attribute.KeyValue is 64 bytes, so the stack array costs 1 KiB of stack per
// convertRecord call. At 16, BenchmarkHandlerHandleAttrs shows the converted
// attributes no longer allocate for the 1, 5 and 10 attribute cases, with and
// without a group. Records with more than 16 attributes fall back to the heap
// and perform as before (the 20 and 40 attribute cases). Re-run that benchmark
// when changing this value.
const recordAttrsBufferSize = 16

// appendRecordAttrs converts the n attributes of r into stack, or into a new
// slice if n exceeds cap(stack). It returns the converted attributes and the
// last error-valued attribute of r, if any.
//
// Callers back stack with an array on their own stack. This is only safe
// because the converted attributes are copied by [log.Record.AddAttributes]
// and [attribute.Map], so the result is not referenced after convertRecord
// returns.
func appendRecordAttrs(stack []attribute.KeyValue, n int, r *slog.Record) ([]attribute.KeyValue, error) {
	dst := stack[:0]
	if n > cap(stack) {
		dst = make([]attribute.KeyValue, 0, n)
	}
	var err error
	r.Attrs(func(a slog.Attr) bool {
		dst = appendAttr(dst, a, &err)
		return true
	})
	return dst, err
}

// Len returns the number of [attribute.KeyValue] held by b.
func (b *kvBuffer) Len() int {
	if b == nil {
		return 0
	}
	return len(b.data)
}

// Clone returns a copy of b.
func (b *kvBuffer) Clone() *kvBuffer {
	if b == nil {
		return nil
	}
	return &kvBuffer{data: slices.Clone(b.data), err: b.err}
}

// KeyValues returns kvs appended to the [attribute.KeyValue] held by b. The
// returned slice never shares spare capacity with b's backing array, so
// appending to it (including a concurrent KeyValues call on the same shared
// buffer) cannot corrupt b or a slice returned by a previous call.
func (b *kvBuffer) KeyValues(kvs ...attribute.KeyValue) []attribute.KeyValue {
	if b == nil {
		return kvs
	}
	// Clip forces append to allocate a new backing array rather than writing
	// kvs into b.data's spare capacity, which is shared across concurrent
	// Handle calls.
	return append(slices.Clip(b.data), kvs...)
}

// AddAttrs adds attrs to b.
func (b *kvBuffer) AddAttrs(attrs []slog.Attr) {
	// Collect into a local and assign b.data once at the end, so b.data is
	// never left half-updated if appendAttr panics partway through. Do not
	// inline this into b.data.
	data := slices.Grow(b.data, len(attrs))
	for _, a := range attrs {
		data = appendAttr(data, a, &b.err)
	}
	b.data = data
}

// appendAttr appends the conversion of attr to data and returns the result.
//
// If errp is not nil, an error-valued attr is stored in *errp instead of being
// appended. If attr is a group with an empty key, its values are flattened. If
// attr is empty, it is dropped.
//
// appendAttr is a function rather than a kvBuffer method, and convert does
// not call kvBuffer methods, so that data can be backed by a stack-allocated
// array.
func appendAttr(data []attribute.KeyValue, attr slog.Attr, errp *error) []attribute.KeyValue { //nolint:gocritic // errp is an optional out-parameter.
	if errp != nil && attr.Value.Kind() == slog.KindAny {
		if err, ok := attr.Value.Any().(error); ok {
			*errp = err
			return data
		}
	}

	if attr.Key == "" {
		// A LogValuer can resolve to a group or to nothing, so resolve before
		// applying the empty-key rules below. Named LogValuer attributes are
		// resolved in convert.
		attr.Value = attr.Value.Resolve()

		if attr.Value.Kind() == slog.KindGroup {
			// A Handler should inline the Attrs of a group with an empty key.
			for _, a := range attr.Value.Group() {
				data = appendAttr(data, a, errp)
			}
			return data
		}

		if attr.Value.Any() == nil {
			// A Handler should ignore an empty Attr.
			return data
		}
	}
	return append(data, attribute.KeyValue{
		Key:   attribute.Key(attr.Key),
		Value: convert(attr.Value),
	})
}

func convert(v slog.Value) attribute.Value {
	switch v.Kind() {
	case slog.KindAny:
		return convertValue(v.Any())
	case slog.KindBool:
		return attribute.BoolValue(v.Bool())
	case slog.KindDuration:
		return attribute.Int64Value(v.Duration().Nanoseconds())
	case slog.KindFloat64:
		return attribute.Float64Value(v.Float64())
	case slog.KindInt64:
		return attribute.Int64Value(v.Int64())
	case slog.KindString:
		return attribute.StringValue(v.String())
	case slog.KindTime:
		return attribute.Int64Value(v.Time().UnixNano())
	case slog.KindUint64:
		const maxInt64 = ^uint64(0) >> 1
		u := v.Uint64()
		if u > maxInt64 {
			return attribute.Float64Value(float64(u))
		}
		return attribute.Int64Value(int64(u))
	case slog.KindGroup:
		g := v.Group()
		kvs := make([]attribute.KeyValue, 0, len(g))
		for _, a := range g {
			// Keep error-valued attributes: a group maps to an attribute.MAP
			// that has no dedicated error slot like a record does, so a
			// promoted error would be silently dropped.
			// A nil errp keeps error-valued attributes in kvs.
			kvs = appendAttr(kvs, a, nil)
		}
		return attribute.MapValue(kvs...)
	case slog.KindLogValuer:
		return convert(v.Resolve())
	default:
		// Try to handle this as gracefully as possible.
		//
		// Don't panic here. The goal here is to have developers find this
		// first if a new slog.Kind is added. A test on the new kind will find
		// this malformed attribute as well as a panic. However, it is
		// preferable to have user's open issue asking why their attributes
		// have a "unhandled: " prefix than say that their code is panicking.
		return attribute.StringValue(fmt.Sprintf("unhandled: (%s) %+v", v.Kind(), v.Any()))
	}
}
