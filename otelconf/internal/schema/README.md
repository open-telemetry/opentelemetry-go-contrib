# Experimental configuration schema

`opentelemetry_configuration.json` is copied without modification from the
OpenTelemetry Configuration **v1.0.0-rc.3** release, commit
`b380ba667374fa75193e77a75cea715bc3f22974`:

<https://github.com/open-telemetry/opentelemetry-configuration/blob/b380ba667374fa75193e77a75cea715bc3f22974/opentelemetry_configuration.json>

This is the same artifact used to generate `otelconf/x/generated_config.go`.
Regenerate both through the repository root target:

```sh
make genjsonschema
```

The schema is embedded and compiled once. External schema loading is disabled.
Validation follows the upstream constraints and extension boundaries; no field
renaming, migration history, or closed-root overlay is applied.

The schema must stay aligned with the model. Do not replace it with a newer
release without updating generation and reviewing the model/API changes.
