// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelaws

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// DynamoDBAttributeBuilder sets DynamoDB specific attributes depending on the DynamoDB operation being performed.
func DynamoDBAttributeBuilder(_ context.Context, in middleware.InitializeInput, _ middleware.InitializeOutput) []attribute.KeyValue {
	dynamodbAttributes := []attribute.KeyValue{semconv.DBSystemNameAWSDynamoDB}

	if in.Parameters == nil {
		return dynamodbAttributes
	}

	// Guard against typed nil pointers (e.g., (*dynamodb.GetItemInput)(nil)).
	if rv := reflect.ValueOf(in.Parameters); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return dynamodbAttributes
	}

	switch v := in.Parameters.(type) {
	case *dynamodb.GetItemInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "GetItem")

		if v.ConsistentRead != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBConsistentRead(*v.ConsistentRead))
		}

		if v.ProjectionExpression != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBProjection(*v.ProjectionExpression))
		}

	case *dynamodb.BatchGetItemInput:
		// Map iteration order is random, so sort to keep the attribute stable
		// across identical requests.
		tableNames := slices.Sorted(maps.Keys(v.RequestItems))
		dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBTableNames(tableNames...), semconv.DBOperationName("BatchGetItem"))

	case *dynamodb.BatchWriteItemInput:
		// Map iteration order is random, so sort to keep the attribute stable
		// across identical requests.
		tableNames := slices.Sorted(maps.Keys(v.RequestItems))
		dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBTableNames(tableNames...), semconv.DBOperationName("BatchWriteItem"))

	case *dynamodb.CreateTableInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "CreateTable")

		if v.GlobalSecondaryIndexes != nil {
			idx := make([]string, 0, len(v.GlobalSecondaryIndexes))
			for _, gsi := range v.GlobalSecondaryIndexes {
				i, _ := json.Marshal(gsi)
				idx = append(idx, string(i))
			}
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBGlobalSecondaryIndexes(idx...))
		}

		if v.LocalSecondaryIndexes != nil {
			idx := make([]string, 0, len(v.LocalSecondaryIndexes))
			for _, lsi := range v.LocalSecondaryIndexes {
				i, _ := json.Marshal(lsi)
				idx = append(idx, string(i))
			}
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBLocalSecondaryIndexes(idx...))
		}

		dynamodbAttributes = appendProvisionedThroughput(dynamodbAttributes, v.ProvisionedThroughput)

	case *dynamodb.DeleteItemInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "DeleteItem")

	case *dynamodb.DeleteTableInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "DeleteTable")

	case *dynamodb.DescribeTableInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "DescribeTable")

	case *dynamodb.ListTablesInput:
		dynamodbAttributes = append(dynamodbAttributes, semconv.DBOperationName("ListTables"))
		if v.ExclusiveStartTableName != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBExclusiveStartTable(*v.ExclusiveStartTableName))
		}

		if v.Limit != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBLimit(int(*v.Limit)))
		}

	case *dynamodb.PutItemInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "PutItem")

	case *dynamodb.QueryInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "Query")

		if v.ConsistentRead != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBConsistentRead(*v.ConsistentRead))
		}

		if v.IndexName != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBIndexName(*v.IndexName))
		}

		if v.Limit != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBLimit(int(*v.Limit)))
		}

		if v.ScanIndexForward != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBScanForward(*v.ScanIndexForward))
		}

		if v.ProjectionExpression != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBProjection(*v.ProjectionExpression))
		}

		if v.Select != "" {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBSelect(string(v.Select)))
		}

	case *dynamodb.ScanInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "Scan")

		if v.ConsistentRead != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBConsistentRead(*v.ConsistentRead))
		}

		if v.IndexName != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBIndexName(*v.IndexName))
		}

		if v.Limit != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBLimit(int(*v.Limit)))
		}

		if v.ProjectionExpression != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBProjection(*v.ProjectionExpression))
		}

		if v.Select != "" {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBSelect(string(v.Select)))
		}

		if v.Segment != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBSegment(int(*v.Segment)))
		}

		if v.TotalSegments != nil {
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBTotalSegments(int(*v.TotalSegments)))
		}

	case *dynamodb.UpdateItemInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "UpdateItem")

	case *dynamodb.UpdateTableInput:
		dynamodbAttributes = appendDynamoDBOperation(dynamodbAttributes, v.TableName, "UpdateTable")

		if v.AttributeDefinitions != nil {
			def := make([]string, 0, len(v.AttributeDefinitions))
			for _, ad := range v.AttributeDefinitions {
				d, _ := json.Marshal(ad)
				def = append(def, string(d))
			}
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBAttributeDefinitions(def...))
		}

		if v.GlobalSecondaryIndexUpdates != nil {
			idx := make([]string, 0, len(v.GlobalSecondaryIndexUpdates))
			for _, gsiu := range v.GlobalSecondaryIndexUpdates {
				i, _ := json.Marshal(gsiu)
				idx = append(idx, string(i))
			}
			dynamodbAttributes = append(dynamodbAttributes, semconv.AWSDynamoDBGlobalSecondaryIndexUpdates(idx...))
		}

		dynamodbAttributes = appendProvisionedThroughput(dynamodbAttributes, v.ProvisionedThroughput)
	}

	return dynamodbAttributes
}

func appendDynamoDBOperation(attrs []attribute.KeyValue, tableName *string, operation string) []attribute.KeyValue {
	if tableName != nil {
		return append(attrs, semconv.AWSDynamoDBTableNames(*tableName), semconv.DBOperationName(operation))
	}
	return append(attrs, semconv.DBOperationName(operation))
}

func appendProvisionedThroughput(attrs []attribute.KeyValue, pt *dtypes.ProvisionedThroughput) []attribute.KeyValue {
	if pt == nil {
		return attrs
	}
	if pt.ReadCapacityUnits != nil {
		attrs = append(attrs, semconv.AWSDynamoDBProvisionedReadCapacity(float64(*pt.ReadCapacityUnits)))
	}
	if pt.WriteCapacityUnits != nil {
		attrs = append(attrs, semconv.AWSDynamoDBProvisionedWriteCapacity(float64(*pt.WriteCapacityUnits)))
	}
	return attrs
}
