package dynamotest

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go/middleware"
)

// Counter counts DynamoDB calls by operation name. It is safe for concurrent use.
type Counter struct {
	mu  sync.Mutex
	ops map[string]int
}

// Count returns how many calls of op (for example "GetItem") were made.
func (c *Counter) Count(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ops[op]
}

// Total returns the number of calls of every operation.
func (c *Counter) Total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.ops {
		n += v
	}
	return n
}

// Reset sets every count to zero.
func (c *Counter) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops = map[string]int{}
}

func (c *Counter) add(op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops[op]++
}

// Counting returns a client that talks to the same endpoint as base and counts
// each call by operation name. A call is counted once, however often the SDK
// retries it.
func Counting(t *testing.T, base *dynamodb.Client) (*dynamodb.Client, *Counter) {
	t.Helper()
	c := &Counter{ops: map[string]int{}}
	opts := base.Options()
	opts.APIOptions = append(append([]func(*middleware.Stack) error{}, opts.APIOptions...), func(s *middleware.Stack) error {
		return s.Initialize.Add(middleware.InitializeMiddlewareFunc("authgate.count",
			func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				c.add(middleware.GetOperationName(ctx))
				return next.HandleInitialize(ctx, in)
			}), middleware.After)
	})
	return dynamodb.New(opts), c
}
