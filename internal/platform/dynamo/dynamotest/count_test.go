package dynamotest_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/huy090202/auth-gate/internal/platform/dynamo"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
)

func TestCountingCountsByOperation(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	c, n := dynamotest.Counting(t, base)
	ctx := context.Background()

	if _, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(table), Key: dynamo.Key("a", "b")}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := c.Query(ctx, &dynamodb.QueryInput{
			TableName:                 aws.String(table),
			KeyConditionExpression:    aws.String("pk = :p"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":p": &types.AttributeValueMemberS{Value: "a"}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n.Count("GetItem") != 1 || n.Count("Query") != 2 || n.Total() != 3 {
		t.Fatalf("GetItem=%d Query=%d Total=%d, want 1, 2, 3", n.Count("GetItem"), n.Count("Query"), n.Total())
	}
	n.Reset()
	if n.Total() != 0 {
		t.Fatalf("Total after Reset = %d, want 0", n.Total())
	}
}
