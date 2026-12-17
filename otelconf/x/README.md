# OpenTelemetry experimental declarative configuration

[![Go Reference](https://pkg.go.dev/badge/go.opentelemetry.io/contrib/otelconf/x.svg)](https://pkg.go.dev/go.opentelemetry.io/contrib/otelconf/x)

Provides the experimental OpenTelemetry declarative configuration SDK.

## Opt-in schema validation

`ParseYAMLStrict` validates a single configuration document before decoding it
into the experimental model:

```go
cfg, err := otelconfx.ParseYAMLStrict(data)
if err != nil {
    return err
}
// Use cfg with WithOpenTelemetryConfiguration, or inspect the model directly.
```

It uses an embedded copy of the **v1.0.0-rc.3** schema, the same input used by
`make genjsonschema` for the current model. Parsing performs no schema downloads.
The `file_format` value does not select a different schema or enable newer model
fields. In particular, `known_methods` from v1.2.0 is reported as an unrecognized
field until the experimental model and its schema are updated together.

Validation follows the schema's extension boundaries: unknown HTTP options are
rejected, while custom library options under `go` and permitted custom component
names remain valid. The upstream schema also permits additional root properties;
strict parsing does not impose a separate closed-root policy.

The existing `ParseYAML` behavior is unchanged. Strict parsing additionally
enforces schema constraints and scalar types. For example, quote `file_format`
as a string; an empty list is invalid when the schema requires at least one item.
Values that cannot be represented in JSON, such as non-string mapping keys and
non-finite numbers, are rejected.

Environment substitution uses the same provider as `ParseYAML`. Schema errors
report JSON Pointer paths and locations in the substituted document without
including rejected values. Alias locations use the anchor definition; missing
and merge-derived properties may use the enclosing mapping. Syntax, environment,
and model-decoding errors retain their existing handling.

This API does not construct an SDK. It does not, however, separate the parser's
package dependencies from SDK builders; that extraction is separate work.
