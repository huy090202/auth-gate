package factor_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/huy090202/auth-gate/internal/auth/factor"
	"github.com/huy090202/auth-gate/internal/auth/pin"
	"github.com/huy090202/auth-gate/internal/platform/dynamo"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
)

func TestPINLockoutAfterMaxAttempts(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	rec := pin.Record{Hash: []byte("h"), Salt: []byte("s"), Params: pin.Params{Memory: 64, Time: 1, Threads: 1}}
	if err := s.PutPIN(ctx, "c1", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPIN(ctx, "c1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Record.Params != rec.Params {
		t.Fatalf("params = %+v, want %+v", got.Record.Params, rec.Params)
	}

	now := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= 4; i++ {
		n, locked, err := s.RecordPINFailure(ctx, "c1", "u1", 5, 15*time.Minute, now)
		if err != nil || n != i || locked != nil {
			t.Fatalf("failure %d: n=%d locked=%v err=%v", i, n, locked, err)
		}
	}
	n, locked, err := s.RecordPINFailure(ctx, "c1", "u1", 5, 15*time.Minute, now)
	if err != nil || n != 5 || locked == nil || !locked.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("5th failure: n=%d locked=%v err=%v", n, locked, err)
	}
	got, err = s.GetPIN(ctx, "c1", "u1")
	if err != nil || got.FailedCount != 0 || got.LockedUntil == nil {
		t.Fatalf("after lock: %+v err=%v", got, err)
	}
	if err := s.ResetPINFailures(ctx, "c1", "u1"); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetPIN(ctx, "c1", "u1")
	if err != nil || got.LockedUntil != nil || got.FailedCount != 0 {
		t.Fatalf("after reset: %+v err=%v", got, err)
	}
}

func TestPurgeSubjectRemovesPINAndCredentials(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	rec := pin.Record{Hash: []byte("h"), Salt: []byte("s"), Params: pin.Params{Memory: 64, Time: 1, Threads: 1}}
	if err := s.PutPIN(ctx, "c1", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"cred-a", "cred-b"} {
		cred := factor.Credential{ID: id, PublicKey: []byte("pk"), Transports: []string{"usb"}, CreatedAt: time.Now()}
		if err := s.PutCredential(ctx, "c1", "u1", cred); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PurgeSubject(ctx, "c1", "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetPIN(ctx, "c1", "u1"); !errors.Is(err, factor.ErrNotFound) {
		t.Fatalf("GetPIN err = %v, want ErrNotFound", err)
	}
	creds, err := s.ListCredentials(ctx, "c1", "u1")
	if err != nil || creds == nil || len(creds) != 0 {
		t.Fatalf("creds = %#v err=%v", creds, err)
	}
}

// PruneDeleted is an operator tool that deletes real data: a dry run must delete
// nothing, and -apply must touch only the factors of soft-deleted clients.
func TestPruneDeletedTouchesOnlyDeletedClients(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	rec := pin.Record{Hash: []byte("h"), Salt: []byte("s"), Params: pin.Params{Memory: 64, Time: 1, Threads: 1}}
	// 30 subjects for the deleted client: more than one 25-item batch.
	for i := range 30 {
		if err := s.PutPIN(ctx, "gone", fmt.Sprintf("u%d", i), factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	cred := factor.Credential{ID: "cred-a", PublicKey: []byte("pk"), Transports: []string{"usb"}, CreatedAt: time.Now()}
	if err := s.PutCredential(ctx, "gone", "u0", cred); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPIN(ctx, "live", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPIN(ctx, "unknown", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for id, attrs := range map[string]map[string]types.AttributeValue{
		"gone": {"deletedAt": &types.AttributeValueMemberS{Value: "2026-11-22T00:00:00Z"}},
		"live": {},
	} {
		item := dynamo.Key("C#"+id, "META")
		maps.Copy(item, attrs)
		if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(table), Item: item}); err != nil {
			t.Fatal(err)
		}
	}
	count := func(clientID string) int {
		t.Helper()
		n := 0
		p := dynamodb.NewScanPaginator(c, &dynamodb.ScanInput{
			TableName:                 aws.String(table),
			FilterExpression:          aws.String("begins_with(pk, :p)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":p": &types.AttributeValueMemberS{Value: "S#" + clientID + "#"}},
			ConsistentRead:            aws.Bool(true),
		})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			n += len(page.Items)
		}
		return n
	}

	got, err := factor.PruneDeleted(ctx, c, table, false)
	if err != nil || len(got) != 1 || got["gone"] != 31 {
		t.Fatalf("dry run = %v err=%v, want only gone:31", got, err)
	}
	if count("gone") != 31 {
		t.Fatalf("dry run deleted items: %d left", count("gone"))
	}
	got, err = factor.PruneDeleted(ctx, c, table, true)
	if err != nil || len(got) != 1 || got["gone"] != 31 {
		t.Fatalf("apply = %v err=%v, want only gone:31", got, err)
	}
	if n := count("gone"); n != 0 {
		t.Fatalf("apply left %d items of the deleted client", n)
	}
	if count("live") != 1 || count("unknown") != 1 {
		t.Fatal("apply touched a live client or one without a META item")
	}
	if got, err = factor.PruneDeleted(ctx, c, table, true); err != nil || len(got) != 0 {
		t.Fatalf("rerun = %v err=%v, want empty", got, err)
	}
}

func hashes(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%02d", prefix, i)
	}
	return out
}

// Why: a recovery code is single use; if a second use succeeded, one leaked code would be a
// permanent second factor.
func TestUseRecoveryCodeOnce(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		got, err := s.UseRecoveryCode(ctx, "c1", "u1", "a03")
		if err != nil || got != want {
			t.Fatalf("use %d = %v err=%v, want %v", i, got, err, want)
		}
	}
	if st, err := s.RecoveryState(ctx, "c1", "u1"); err != nil || st.Left != 9 {
		t.Fatalf("state = %+v err=%v, want Left 9", st, err)
	}
}

// Why: two requests with the same stolen code must not both pass; the conditional delete is the
// only guard.
func TestUseRecoveryCodeRace(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	var wins, errs atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.UseRecoveryCode(ctx, "c1", "u1", "a00")
			if err != nil {
				errs.Add(1)
			} else if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || errs.Load() != 0 {
		t.Fatalf("wins=%d errs=%d, want 1 and 0", wins.Load(), errs.Load())
	}
}

// Why: two racing regenerations must not leave 20 live codes or a mixed set. Whether a conflict
// happens is timing; the invariants (10 codes, all from one submitted set) are not.
func TestReplaceRecoveryCodesRace(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	for round := range 15 {
		subject := fmt.Sprintf("u%d", round)
		if round%2 == 1 { // odd rounds race on an existing set, even rounds on the very first replace
			if err := s.ReplaceRecoveryCodes(ctx, "c1", subject, hashes("z", 10)); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, prefix := range []string{"a", "b"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = s.ReplaceRecoveryCodes(ctx, "c1", subject, hashes(prefix, 10))
			}()
		}
		close(start)
		wg.Wait()
		ok := 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, factor.ErrConflict):
			default:
				t.Fatalf("round %d: unexpected error %v", round, err)
			}
		}
		if ok < 1 {
			t.Fatalf("round %d: no replace succeeded: %v", round, errs)
		}
		if st, err := s.RecoveryState(ctx, "c1", subject); err != nil || st.Left != 10 {
			t.Fatalf("round %d: state = %+v err=%v, want Left 10", round, st, err)
		}
		inA, inB := 0, 0
		for i, h := range hashes("a", 10) {
			if factor.HasRecoveryCode(t, s, "c1", subject, h) {
				inA++
			}
			if factor.HasRecoveryCode(t, s, "c1", subject, hashes("b", 10)[i]) {
				inB++
			}
		}
		if (inA != 10 || inB != 0) && (inA != 0 || inB != 10) {
			t.Fatalf("round %d: mixed set, %d of A and %d of B live", round, inA, inB)
		}
	}
}

// Why: regenerating is how a leaked set is revoked; an old code that still worked would defeat it.
func TestReplaceInvalidatesOld(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	old, fresh := hashes("a", 10), hashes("b", 10)
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecordRecoveryFailure(ctx, "c1", "u1", 5, time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", fresh); err != nil {
		t.Fatal(err)
	}
	for _, h := range old {
		if ok, err := s.UseRecoveryCode(ctx, "c1", "u1", h); err != nil || ok {
			t.Fatalf("old %s = %v err=%v, want false", h, ok, err)
		}
	}
	if st, err := s.RecoveryState(ctx, "c1", "u1"); err != nil || st.Left != 10 || st.FailedCount != 0 {
		t.Fatalf("state = %+v err=%v, want Left 10 and no failures", st, err)
	}
	if ok, err := s.UseRecoveryCode(ctx, "c1", "u1", fresh[0]); err != nil || !ok {
		t.Fatalf("new code = %v err=%v, want true", ok, err)
	}
}

// Why: if code failures touched the PIN counter (or the reverse), a wrong code could lock the
// subject out of its PIN, or an attacker's PIN guesses could burn the recovery path.
func TestRecoveryFailuresSeparateFromPIN(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	rec := pin.Record{Hash: []byte("h"), Salt: []byte("s"), Params: pin.Params{Memory: 64, Time: 1, Threads: 1}}
	if err := s.PutPIN(ctx, "c1", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= 2; i++ {
		n, locked, err := s.RecordRecoveryFailure(ctx, "c1", "u1", 3, time.Hour, now)
		if err != nil || n != i || locked != nil {
			t.Fatalf("failure %d: n=%d locked=%v err=%v", i, n, locked, err)
		}
	}
	n, locked, err := s.RecordRecoveryFailure(ctx, "c1", "u1", 3, time.Hour, now)
	if err != nil || n != 3 || locked == nil || !locked.Equal(now.Add(time.Hour)) {
		t.Fatalf("3rd failure: n=%d locked=%v err=%v", n, locked, err)
	}
	st, err := s.RecoveryState(ctx, "c1", "u1")
	if err != nil || st.FailedCount != 0 || st.LockedUntil == nil || st.Left != 10 {
		t.Fatalf("locked state = %+v err=%v", st, err)
	}
	p, err := s.GetPIN(ctx, "c1", "u1")
	if err != nil || p.FailedCount != 0 || p.LockedUntil != nil {
		t.Fatalf("pin touched: %+v err=%v", p, err)
	}
	if _, _, err := s.RecordPINFailure(ctx, "c1", "u1", 5, time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if st, _ = s.RecoveryState(ctx, "c1", "u1"); st.FailedCount != 0 || st.LockedUntil == nil {
		t.Fatalf("pin failure changed the code counter: %+v", st)
	}
	if err := s.ResetRecoveryFailures(ctx, "c1", "u1"); err != nil {
		t.Fatal(err)
	}
	if st, _ = s.RecoveryState(ctx, "c1", "u1"); st.LockedUntil != nil || st.FailedCount != 0 {
		t.Fatalf("after reset: %+v", st)
	}
}

// Why: absent RCMETA must not break the failure counter or its reset, and Delete must be
// idempotent; the service calls these on subjects of any state.
func TestRecoveryEdgesWithoutMeta(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	if err := s.ResetRecoveryFailures(ctx, "c1", "u1"); err != nil {
		t.Fatalf("reset without meta: %v", err)
	}
	if n, _, err := s.RecordRecoveryFailure(ctx, "c1", "u1", 5, time.Hour, time.Now()); err != nil || n != 1 {
		t.Fatalf("failure without meta: n=%d err=%v", n, err)
	}
	if err := s.DeleteRecoveryCodes(ctx, "c1", "u1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRecoveryCodes(ctx, "c1", "u1"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if st, err := s.RecoveryState(ctx, "c1", "u1"); err != nil || st != (factor.RecoveryState{}) {
		t.Fatalf("state = %+v err=%v, want zero", st, err)
	}
}

// Why: purging a subject is the erasure path; codes left behind would survive it.
func TestPurgeRemovesRecoveryCodes(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecordRecoveryFailure(ctx, "c1", "u1", 5, time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeSubject(ctx, "c1", "u1"); err != nil {
		t.Fatal(err)
	}
	if st, err := s.RecoveryState(ctx, "c1", "u1"); err != nil || st != (factor.RecoveryState{}) {
		t.Fatalf("state = %+v err=%v, want zero", st, err)
	}
}

// Why: two racing regenerations must never leave 20 live codes or a mixed set. The hook makes
// the loser deterministic: B commits between A's reads and A's transaction.
func TestReplaceRecoveryCodesConflict(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	setA, setB := hashes("a", 10), hashes("b", 10)
	factor.SetBeforeReplaceTx(s, func() {
		factor.SetBeforeReplaceTx(s, nil)
		if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", setB); err != nil {
			t.Errorf("inner replace: %v", err)
		}
	})
	if err := s.ReplaceRecoveryCodes(ctx, "c1", "u1", setA); !errors.Is(err, factor.ErrConflict) {
		t.Fatalf("outer replace err = %v, want ErrConflict", err)
	}
	if st, err := s.RecoveryState(ctx, "c1", "u1"); err != nil || st.Left != 10 {
		t.Fatalf("state = %+v err=%v, want Left 10", st, err)
	}
	for _, h := range setA {
		if ok, err := s.UseRecoveryCode(ctx, "c1", "u1", h); err != nil || ok {
			t.Fatalf("A hash %s = %v err=%v, want false", h, ok, err)
		}
	}
	for _, h := range setB {
		if ok, err := s.UseRecoveryCode(ctx, "c1", "u1", h); err != nil || !ok {
			t.Fatalf("B hash %s = %v err=%v, want true", h, ok, err)
		}
	}
}

// Why: ListFactors sits on a hot path; the partition must be read with one Query, and the sort key
// split must not mistake RCMETA for a code or a used code for a left one.
func TestSubjectReadsWholePartitionInOneQuery(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	ctx := context.Background()
	setup := factor.NewDynamoStore(base, table)
	rec := pin.Record{Hash: []byte("h"), Salt: []byte("s"), Params: pin.Params{Memory: 64, Time: 1, Threads: 1}}
	if err := setup.PutPIN(ctx, "c1", "u1", factor.PIN{Record: rec, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"cred-a", "cred-b"} {
		if err := setup.PutCredential(ctx, "c1", "u1", factor.Credential{ID: id, PublicKey: []byte("k"), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := setup.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	if ok, err := setup.UseRecoveryCode(ctx, "c1", "u1", "a03"); err != nil || !ok {
		t.Fatalf("use = %v err=%v", ok, err)
	}
	if _, _, err := setup.RecordRecoveryFailure(ctx, "c1", "u1", 5, time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}

	counting, counter := dynamotest.Counting(t, base)
	got, err := factor.NewDynamoStore(counting, table).Subject(ctx, "c1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasPIN || len(got.Credentials) != 2 || got.Recovery.Left != 9 || got.Recovery.FailedCount != 1 {
		t.Fatalf("subject = %+v", got)
	}
	if n := counter.Total(); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
}

// Why: an unknown subject is the normal first call; Credentials must not be nil so callers
// can range and encode it as [].
func TestSubjectEmpty(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	got, err := factor.NewDynamoStore(c, table).Subject(context.Background(), "c1", "nobody")
	if err != nil {
		t.Fatal(err)
	}
	if got.HasPIN || got.Credentials == nil || len(got.Credentials) != 0 || got.Recovery.Left != 0 {
		t.Fatalf("subject = %+v", got)
	}
}

// Why: the recovery path reads state on every verify; counting and the lock must come from one
// Query, not a count plus a GetItem.
func TestRecoveryStateOneQuery(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	ctx := context.Background()
	setup := factor.NewDynamoStore(base, table)
	if err := setup.ReplaceRecoveryCodes(ctx, "c1", "u1", hashes("a", 10)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, locked, err := setup.RecordRecoveryFailure(ctx, "c1", "u1", 1, time.Hour, now); err != nil || locked == nil {
		t.Fatalf("lock: %v %v", locked, err)
	}
	counting, counter := dynamotest.Counting(t, base)
	st, err := factor.NewDynamoStore(counting, table).RecoveryState(ctx, "c1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Left != 10 || st.LockedUntil == nil || !st.LockedUntil.Equal(now.Add(time.Hour)) {
		t.Fatalf("state = %+v", st)
	}
	if counter.Count("Query") != 1 || counter.Count("GetItem") != 0 {
		t.Fatalf("Query=%d GetItem=%d, want 1 and 0", counter.Count("Query"), counter.Count("GetItem"))
	}
}

// Why: verifies run their bookkeeping alongside Complete, so a caller that lost the race on
// the challenge can write after the winner. The stored sign count must never go down, or
// clone detection weakens; a stale write is not an error. An authenticator without a counter
// reports 0 and always writes.
func TestUpdateCredentialUseMonotonic(t *testing.T) {
	c, table := dynamotest.NewTable(t)
	s := factor.NewDynamoStore(c, table)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	cred := factor.Credential{ID: "cred-a", PublicKey: []byte("pk"), SignCount: 5, CreatedAt: now}
	if err := s.PutCredential(ctx, "c1", "u1", cred); err != nil {
		t.Fatal(err)
	}
	stored := func(want uint32) {
		t.Helper()
		got, err := s.GetCredential(ctx, "c1", "u1", "cred-a")
		if err != nil {
			t.Fatal(err)
		}
		if got.SignCount != want {
			t.Fatalf("signCount = %d, want %d", got.SignCount, want)
		}
	}
	if err := s.UpdateCredentialUse(ctx, "c1", "u1", "cred-a", 4, false, now); err != nil {
		t.Fatalf("lower count: err = %v, want nil", err)
	}
	stored(5)
	if err := s.UpdateCredentialUse(ctx, "c1", "u1", "cred-a", 7, false, now); err != nil {
		t.Fatal(err)
	}
	stored(7)
	if err := s.UpdateCredentialUse(ctx, "c1", "u1", "cred-a", 0, false, now); err != nil {
		t.Fatalf("zero count: err = %v, want nil", err)
	}
	stored(0)
	if err := s.UpdateCredentialUse(ctx, "c1", "u1", "cred-a", 0, false, now); err != nil {
		t.Fatalf("zero count again: err = %v, want nil", err)
	}
	if err := s.UpdateCredentialUse(ctx, "c1", "u1", "missing", 3, false, now); !errors.Is(err, factor.ErrNotFound) {
		t.Fatalf("missing credential: err = %v, want ErrNotFound", err)
	}
}
