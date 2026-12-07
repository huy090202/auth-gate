package dynamo

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	batchChunk      = 100
	batchRetries    = 8
	batchBackoff    = 25 * time.Millisecond
	batchBackoffMax = time.Second
)

// BatchGet reads the items for keys with consistent reads. Duplicate keys are
// read once and keys that match no item are skipped. It sends chunks of 100 keys
// and retries UnprocessedKeys up to 8 times with jittered, doubling backoff
// starting at 25 ms, then returns an error. An empty projection reads whole
// items. The order of the result is unspecified.
func BatchGet(ctx context.Context, c *dynamodb.Client, table string, keys []map[string]types.AttributeValue, projection string) ([]map[string]types.AttributeValue, error) {
	uniq := dedupe(keys)
	var out []map[string]types.AttributeValue
	for start := 0; start < len(uniq); start += batchChunk {
		end := min(start+batchChunk, len(uniq))
		items, err := batchChunkGet(ctx, c, table, uniq[start:end], projection)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func batchChunkGet(ctx context.Context, c *dynamodb.Client, table string, keys []map[string]types.AttributeValue, projection string) ([]map[string]types.AttributeValue, error) {
	ka := types.KeysAndAttributes{Keys: keys, ConsistentRead: aws.Bool(true)}
	if projection != "" {
		ka.ProjectionExpression = aws.String(projection)
	}
	request := map[string]types.KeysAndAttributes{table: ka}
	var out []map[string]types.AttributeValue
	delay := batchBackoff
	for attempt := 0; ; attempt++ {
		res, err := c.BatchGetItem(ctx, &dynamodb.BatchGetItemInput{RequestItems: request})
		if err != nil {
			return nil, fmt.Errorf("dynamo batch get: %w", err)
		}
		out = append(out, res.Responses[table]...)
		if len(res.UnprocessedKeys[table].Keys) == 0 {
			return out, nil
		}
		if attempt == batchRetries {
			return nil, fmt.Errorf("dynamo batch get: unprocessed keys remain after %d retries", batchRetries)
		}
		request = map[string]types.KeysAndAttributes{table: res.UnprocessedKeys[table]}
		// Jitter between half and the full delay.
		wait := delay/2 + time.Duration(rand.Int64N(int64(delay/2)+1)) //nolint:gosec // G404: backoff jitter, not a security value
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("dynamo batch get: %w", ctx.Err())
		case <-time.After(wait):
		}
		delay = min(delay*2, batchBackoffMax)
	}
}

// dedupe drops repeated keys, keeping the first occurrence of each.
func dedupe(keys []map[string]types.AttributeValue) []map[string]types.AttributeValue {
	seen := make(map[string]struct{}, len(keys))
	out := make([]map[string]types.AttributeValue, 0, len(keys))
	for _, k := range keys {
		id := keyID(k)
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, k)
	}
	return out
}

// keyID is a canonical string for a key, whatever its attribute names.
func keyID(k map[string]types.AttributeValue) string {
	names := make([]string, 0, len(k))
	for n := range k {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		switch v := k[n].(type) {
		case *types.AttributeValueMemberS:
			fmt.Fprintf(&b, "%q=S%q;", n, v.Value)
		case *types.AttributeValueMemberN:
			fmt.Fprintf(&b, "%q=N%q;", n, v.Value)
		case *types.AttributeValueMemberB:
			fmt.Fprintf(&b, "%q=B%x;", n, v.Value)
		default:
			fmt.Fprintf(&b, "%q=%T%v;", n, v, v)
		}
	}
	return b.String()
}
