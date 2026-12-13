// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelaws

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/stretchr/testify/assert"
)

func TestDynamoDBCollectionName(t *testing.T) {
	table := aws.String("table1")
	tests := []struct {
		name   string
		params any
		want   string
	}{
		{name: "GetItem", params: &dynamodb.GetItemInput{TableName: table}, want: "table1"},
		{name: "PutItem", params: &dynamodb.PutItemInput{TableName: table}, want: "table1"},
		{name: "UpdateItem", params: &dynamodb.UpdateItemInput{TableName: table}, want: "table1"},
		{name: "DeleteItem", params: &dynamodb.DeleteItemInput{TableName: table}, want: "table1"},
		{name: "Query", params: &dynamodb.QueryInput{TableName: table}, want: "table1"},
		{name: "Scan", params: &dynamodb.ScanInput{TableName: table}, want: "table1"},
		{name: "CreateTable", params: &dynamodb.CreateTableInput{TableName: table}, want: "table1"},
		{name: "DeleteTable", params: &dynamodb.DeleteTableInput{TableName: table}, want: "table1"},
		{name: "DescribeTable", params: &dynamodb.DescribeTableInput{TableName: table}, want: "table1"},
		{name: "UpdateTable", params: &dynamodb.UpdateTableInput{TableName: table}, want: "table1"},
		{name: "nil table name", params: &dynamodb.GetItemInput{}, want: ""},
		{
			name: "BatchGetItem single table",
			params: &dynamodb.BatchGetItemInput{RequestItems: map[string]dtypes.KeysAndAttributes{
				"table1": {},
			}},
			want: "table1",
		},
		{
			name: "BatchGetItem multiple tables",
			params: &dynamodb.BatchGetItemInput{RequestItems: map[string]dtypes.KeysAndAttributes{
				"table1": {},
				"table2": {},
			}},
			want: "",
		},
		{name: "BatchGetItem no table", params: &dynamodb.BatchGetItemInput{}, want: ""},
		{
			name: "BatchWriteItem single table",
			params: &dynamodb.BatchWriteItemInput{RequestItems: map[string][]dtypes.WriteRequest{
				"table1": {},
			}},
			want: "table1",
		},
		{
			name: "BatchWriteItem multiple tables",
			params: &dynamodb.BatchWriteItemInput{RequestItems: map[string][]dtypes.WriteRequest{
				"table1": {},
				"table2": {},
			}},
			want: "",
		},
		{name: "BatchWriteItem no table", params: &dynamodb.BatchWriteItemInput{}, want: ""},
		{name: "ListTables", params: &dynamodb.ListTablesInput{ExclusiveStartTableName: table}, want: ""},
		{name: "nil params", params: nil, want: ""},
		{name: "typed nil params", params: (*dynamodb.GetItemInput)(nil), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dynamoDBCollectionName(tt.params))
		})
	}
}
