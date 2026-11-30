module go.opentelemetry.io/contrib/otelconf

go 1.26.0

require (
	github.com/go-logr/logr v1.4.4
	github.com/go-viper/mapstructure/v2 v2.5.0
	github.com/prometheus/client_golang v1.25.0
	github.com/prometheus/otlptranslator v1.0.0
	github.com/stretchr/testify v1.12.1
	go.opentelemetry.io/contrib/detectors/aws/ec2/v2 v2.6.0
	go.opentelemetry.io/contrib/detectors/aws/ecs v1.47.0
	go.opentelemetry.io/contrib/detectors/aws/eks v1.47.0
	go.opentelemetry.io/contrib/detectors/aws/lambda v0.72.0
	go.opentelemetry.io/contrib/detectors/azure/azurevm v0.19.0
	go.opentelemetry.io/contrib/detectors/gcp v1.47.0
	go.opentelemetry.io/contrib/propagators/autoprop v0.72.0
	go.opentelemetry.io/otel v1.47.1-0.20261123090150-69dad8df23be
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc v0.23.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp v0.23.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/prometheus v0.69.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/stdout/stdoutlog v0.23.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/stdout/stdoutmetric v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/exporters/stdout/stdouttrace v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/log v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/metric v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/sdk v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/sdk/log v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/sdk/log/logtest v0.23.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/sdk/metric v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/otel/trace v1.47.1-0.20261119094326-34915e1fc1ec
	go.opentelemetry.io/proto/otlp v1.11.1
	go.yaml.in/yaml/v3 v3.0.5
	golang.org/x/exp v0.0.0-20261128033645-f63ec7c7eed0
	google.golang.org/grpc v1.85.0
)

require (
	cloud.google.com/go/compute/metadata v0.10.0 // indirect
	github.com/aws/aws-sdk-go-v2 v1.48.2 // indirect
	github.com/aws/aws-sdk-go-v2/config v1.33.23 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.21.5 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.11 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.14 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.14 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.14 // indirect
	github.com/aws/aws-sdk-go-v2/service/ec2 v1.351.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.27 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.14 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.14.2 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.39.7 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.44.7 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.53.2 // indirect
	github.com/aws/smithy-go v1.28.11 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/brunoscheufler/aws-ecs-metadata-go v0.0.0-20221221133751-67e37ae746cd // indirect
	github.com/cenkalti/backoff/v7 v7.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/fxamacker/cbor/v2 v2.10.0 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.34.0 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.3-0.20250322232337-35a7c28c31ee // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/contrib/propagators/aws v1.47.0 // indirect
	go.opentelemetry.io/contrib/propagators/b3 v1.47.0 // indirect
	go.opentelemetry.io/contrib/propagators/jaeger v1.47.0 // indirect
	go.opentelemetry.io/contrib/propagators/ot v1.47.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.47.1-0.20261119094326-34915e1fc1ec // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.yaml.in/yaml/v2 v2.4.5 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/term v0.48.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20261123191846-1e707ab9fbc2 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261123191846-1e707ab9fbc2 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
	k8s.io/apimachinery v0.37.3 // indirect
	k8s.io/client-go v0.37.3 // indirect
	k8s.io/klog/v2 v2.140.0 // indirect
	k8s.io/kube-openapi v0.0.0-20260821135717-be32def86098 // indirect
	k8s.io/utils v0.0.0-20261023123148-ca04ba58ecab // indirect
	sigs.k8s.io/json v0.0.0-20260909141634-11ed52e25bc5 // indirect
	sigs.k8s.io/randfill v1.0.0 // indirect
	sigs.k8s.io/structured-merge-diff/v6 v6.4.2 // indirect
	sigs.k8s.io/yaml v1.6.0 // indirect
)

replace go.opentelemetry.io/contrib/propagators/b3 => ../propagators/b3

replace go.opentelemetry.io/contrib/propagators/aws => ../propagators/aws

replace go.opentelemetry.io/contrib/propagators/autoprop => ../propagators/autoprop

replace go.opentelemetry.io/contrib/propagators/ot => ../propagators/ot

replace go.opentelemetry.io/contrib/propagators/jaeger => ../propagators/jaeger

replace go.opentelemetry.io/contrib/detectors/aws/ec2/v2 => ../detectors/aws/ec2/v2

replace go.opentelemetry.io/contrib/detectors/aws/ecs => ../detectors/aws/ecs

replace go.opentelemetry.io/contrib/detectors/aws/eks => ../detectors/aws/eks

replace go.opentelemetry.io/contrib/detectors/azure/azurevm => ../detectors/azure/azurevm

replace go.opentelemetry.io/contrib/detectors/gcp => ../detectors/gcp

replace go.opentelemetry.io/contrib/detectors/aws/lambda => ../detectors/aws/lambda
