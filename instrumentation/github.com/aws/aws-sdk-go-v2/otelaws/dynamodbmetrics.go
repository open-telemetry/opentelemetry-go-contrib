// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelaws

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	v2Middleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go/middleware"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/semconv/v1.43.0/dbconv"
)

// NewDynamoDBMetricRecorder creates the db.client.operation.duration
// instrument with meter and returns the MetricRecorder recording the duration
// of DynamoDB operations to it. It records nothing for operations of other
// services, and only records operations of the middlewares appended by
// AppendMiddlewares.
//
// If the instrument fails to be created, the error is reported to the global
// error handler and the returned MetricRecorder records to a no-op instrument.
func NewDynamoDBMetricRecorder(meter metric.Meter) MetricRecorder {
	duration, err := dbconv.NewClientOperationDuration(
		meter,
		metric.WithExplicitBucketBoundaries(0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10),
	)
	if err != nil {
		otel.Handle(err)
	}

	return func(ctx context.Context, in middleware.InitializeInput, _ middleware.InitializeOutput, opErr error) {
		if v2Middleware.GetServiceID(ctx) != dynamodb.ServiceID {
			return
		}
		elapsed, ok := OperationDuration(ctx)
		if !ok {
			return
		}

		attrs := make([]attribute.KeyValue, 0, 3)
		if operation := v2Middleware.GetOperationName(ctx); operation != "" {
			attrs = append(attrs, duration.AttrOperationName(operation))
		}
		if table := dynamoDBCollectionName(in.Parameters); table != "" {
			attrs = append(attrs, duration.AttrCollectionName(table))
		}
		if opErr != nil {
			attrs = append(attrs, errorTypeAttr(opErr))
		}

		duration.Record(ctx, elapsed.Seconds(), dbconv.SystemNameAWSDynamoDB, attrs...)
	}
}

func dynamoDBCollectionName(params any) string {
	switch v := params.(type) {
	case *dynamodb.GetItemInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.PutItemInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.UpdateItemInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.DeleteItemInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.QueryInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.ScanInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.CreateTableInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.DeleteTableInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.DescribeTableInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.UpdateTableInput:
		if v != nil {
			return aws.ToString(v.TableName)
		}
	case *dynamodb.BatchGetItemInput:
		if v != nil {
			return singleTableNameKey(v.RequestItems)
		}
	case *dynamodb.BatchWriteItemInput:
		if v != nil {
			return singleTableNameKey(v.RequestItems)
		}
	}
	return ""
}

func singleTableNameKey[V any](m map[string]V) string {
	if len(m) != 1 {
		return ""
	}
	for k := range m {
		return k
	}
	return ""
}
