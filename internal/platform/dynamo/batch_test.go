package dynamo_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/huy090202/auth-gate/internal/platform/dynamo"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
)

// putItems writes n items and returns their keys.
func putItems(t *testing.T, c *dynamodb.Client, table string, n int) []map[string]types.AttributeValue {
	t.Helper()
	keys := make([]map[string]types.AttributeValue, 0, n)
	for i := range n {
		k := dynamo.Key("P", fmt.Sprintf("%04d", i))
		item := map[string]types.AttributeValue{"v": &types.AttributeValueMemberS{Value: "x"}}
		for name, val := range k {
			item[name] = val
		}
		if _, err := c.PutItem(context.Background(), &dynamodb.PutItemInput{TableName: aws.String(table), Item: item}); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// withFault adds a Deserialize middleware that may rewrite each BatchGetItem result.
func withFault(base *dynamodb.Client, fn func(out *dynamodb.BatchGetItemOutput)) *dynamodb.Client {
	opts := base.Options()
	opts.APIOptions = append(append([]func(*middleware.Stack) error{}, opts.APIOptions...), func(s *middleware.Stack) error {
		return s.Deserialize.Add(middleware.DeserializeMiddlewareFunc("authgate.fault",
			func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
				out, md, err := next.HandleDeserialize(ctx, in)
				if res, ok := out.Result.(*dynamodb.BatchGetItemOutput); ok && err == nil {
					fn(res)
				}
				return out, md, err
			}), middleware.Before)
	})
	return dynamodb.New(opts)
}

func TestBatchGetReadsMoreThanOneChunk(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	keys := putItems(t, base, table, 250)
	c, n := dynamotest.Counting(t, base)

	ask := append([]map[string]types.AttributeValue{}, keys...)
	for i := range 10 {
		ask = append(ask, dynamo.Key("MISSING", fmt.Sprintf("%d", i)))
	}
	ask = append(ask, keys[:5]...)

	items, err := dynamo.BatchGet(context.Background(), c, table, ask, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 250 {
		t.Fatalf("got %d items, want 250", len(items))
	}
	if got := n.Count("BatchGetItem"); got != 3 {
		t.Fatalf("BatchGetItem calls = %d, want 3", got)
	}
}

func TestBatchGetRetriesUnprocessedKeys(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	keys := putItems(t, base, table, 20)
	var first atomic.Bool
	faulty := withFault(base, func(out *dynamodb.BatchGetItemOutput) {
		if !first.CompareAndSwap(false, true) {
			return
		}
		got := out.Responses[table]
		half := len(got) / 2
		un := types.KeysAndAttributes{ConsistentRead: aws.Bool(true)}
		for _, it := range got[half:] {
			un.Keys = append(un.Keys, map[string]types.AttributeValue{"pk": it["pk"], "sk": it["sk"]})
		}
		out.Responses[table] = got[:half]
		out.UnprocessedKeys = map[string]types.KeysAndAttributes{table: un}
	})
	c, n := dynamotest.Counting(t, faulty)

	items, err := dynamo.BatchGet(context.Background(), c, table, keys, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 20 {
		t.Fatalf("got %d items, want 20", len(items))
	}
	if got := n.Count("BatchGetItem"); got != 2 {
		t.Fatalf("BatchGetItem calls = %d, want 2", got)
	}
}

func TestBatchGetGivesUpAfterRetries(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	keys := putItems(t, base, table, 5)
	faulty := withFault(base, func(out *dynamodb.BatchGetItemOutput) {
		out.Responses = nil
		out.UnprocessedKeys = map[string]types.KeysAndAttributes{table: {Keys: keys, ConsistentRead: aws.Bool(true)}}
	})
	c, n := dynamotest.Counting(t, faulty)

	_, err := dynamo.BatchGet(context.Background(), c, table, keys, "")
	if err == nil || !strings.Contains(err.Error(), "unprocessed") {
		t.Fatalf("err = %v, want an error mentioning unprocessed", err)
	}
	if got := n.Count("BatchGetItem"); got != 9 {
		t.Fatalf("BatchGetItem calls = %d, want 9", got)
	}
}

func TestBatchGetEmpty(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	c, n := dynamotest.Counting(t, base)
	items, err := dynamo.BatchGet(context.Background(), c, table, nil, "")
	if err != nil || items != nil {
		t.Fatalf("items=%v err=%v, want nil, nil", items, err)
	}
	if n.Total() != 0 {
		t.Fatalf("calls = %d, want 0", n.Total())
	}
}
