package factor

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// SetBeforeReplaceTx installs a hook that runs between the reads and the transaction of a replace.
func SetBeforeReplaceTx(s Store, f func()) { s.(*dynamoStore).beforeReplaceTx = f }

// HasRecoveryCode reads RC#<hash> without consuming it.
func HasRecoveryCode(t *testing.T, s Store, clientID, subjectID, hash string) bool {
	t.Helper()
	d := s.(*dynamoStore)
	out, err := d.c.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(d.table), Key: rcKey(clientID, subjectID, hash), ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	return out.Item != nil
}
