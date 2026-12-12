package handler_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/huy090202/auth-gate/internal/auth/challenge"
	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/auth/factor"
	"github.com/huy090202/auth-gate/internal/auth/handler"
	"github.com/huy090202/auth-gate/internal/auth/service"
	"github.com/huy090202/auth-gate/internal/platform/dynamo"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
	"github.com/huy090202/auth-gate/internal/platform/id"
	"github.com/huy090202/auth-gate/internal/platform/ratelimit"
)

const (
	adminKey  = "admin-secret"
	portalKey = "portal-secret"
)

type env struct {
	verify, admin, portal http.Handler
	clients               *client.Service
	db                    *dynamodb.Client
	table                 string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, table := dynamotest.NewTable(t)
	// A nanosecond owner cache makes a suspension refuse keys on the next call.
	clients := &client.Service{Store: client.NewDynamoStore(db, table), OwnerCacheTTL: time.Nanosecond}
	svc := &service.Service{
		Clients:    clients,
		Factors:    factor.NewDynamoStore(db, table),
		Challenges: challenge.NewDynamoStore(db, table),
	}
	return &env{
		verify:  handler.NewVerify(svc, clients, &ratelimit.Limiter{DB: db, Table: table}),
		admin:   handler.NewAdmin(svc, adminKey),
		portal:  handler.NewPortal(svc, portalKey),
		clients: clients, db: db, table: table,
	}
}

// newClient creates a client and sets its bucket through the clients service.
func (e *env) newClient(t *testing.T, s ratelimit.Settings) (client.Client, string) {
	t.Helper()
	c, raw, err := e.clients.Create(context.Background(), client.CreateInput{Name: "shop", RPID: "example.com", Origins: []string{"https://app.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.clients.Update(context.Background(), c.ID, client.Patch{RateLimit: &s}); err != nil {
		t.Fatal(err)
	}
	return c, raw
}

func do(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	return doTenant(h, method, path, key, "", body)
}

// doTenant is do with an x-tenant-id header, sent when tenant is not empty.
func doTenant(h http.Handler, method, path, key, tenant, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("x-internal-access-key", key)
	}
	if tenant != "" {
		r.Header.Set("x-tenant-id", tenant)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// call hits a cheap verify route that needs no signer.
func (e *env) call(key string) *httptest.ResponseRecorder {
	return do(e.verify, http.MethodGet, "/api/factors/u1", key, "")
}

func TestVerifyAnswers429WithRetryAfter(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, ratelimit.Settings{Burst: 1, PerSecond: 0.5})
	if w := e.call(key); w.Code != http.StatusOK {
		t.Fatalf("first call: %d %s", w.Code, w.Body)
	}
	w := e.call(key)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second call: %d", w.Code)
	}
	if got := w.Body.String(); got != "{\"error\":\"rate_limited\"}\n" {
		t.Fatalf("body %q", got)
	}
	if got := w.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After %q, want 2", got)
	}
}

func TestOneClientBucketDoesNotTouchAnother(t *testing.T) {
	e := newEnv(t)
	_, a := e.newClient(t, ratelimit.Settings{Burst: 1, PerSecond: 0.01})
	_, b := e.newClient(t, ratelimit.Settings{Burst: 1, PerSecond: 0.01})
	e.call(a)
	if w := e.call(a); w.Code != http.StatusTooManyRequests {
		t.Fatalf("a should be limited: %d", w.Code)
	}
	if w := e.call(b); w.Code != http.StatusOK {
		t.Fatalf("b should be untouched: %d", w.Code)
	}
}

func TestUnknownKeyTouchesNoBucket(t *testing.T) {
	e := newEnv(t)
	if w := e.call("ag_unknown"); w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", w.Code)
	}
	out, err := e.db.Scan(context.Background(), &dynamodb.ScanInput{
		TableName:        aws.String(e.table),
		FilterExpression: aws.String("begins_with(pk, :p)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":p": &types.AttributeValueMemberS{Value: "RL#"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Count != 0 {
		t.Fatalf("found %d RL# items", out.Count)
	}
}

func TestAdminRoutesAreNotLimited(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, ratelimit.Settings{Burst: 1, PerSecond: 0.01})
	for i := 0; i < 3; i++ {
		if w := do(e.admin, http.MethodGet, "/api/clients/"+c.ID, adminKey, ""); w.Code != http.StatusOK {
			t.Fatalf("admin GET %d: %d", i, w.Code)
		}
	}
}

func TestPatchRateLimit(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, client.DefaultRateLimit())
	path := "/api/clients/" + c.ID

	w := do(e.admin, http.MethodPatch, path, adminKey, `{"rateLimit":{"burst":5,"perSecond":0}}`)
	if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid_client\"}\n" {
		t.Fatalf("perSecond 0: %d %s", w.Code, w.Body)
	}

	w = do(e.admin, http.MethodPatch, path, adminKey, `{"rateLimit":{"burst":1,"perSecond":0.5}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("valid patch: %d %s", w.Code, w.Body)
	}
	var view struct {
		RateLimit struct {
			Burst     int     `json:"burst"`
			PerSecond float64 `json:"perSecond"`
		} `json:"rateLimit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.RateLimit.Burst != 1 || view.RateLimit.PerSecond != 0.5 {
		t.Fatalf("view %+v", view.RateLimit)
	}

	if w := e.call(key); w.Code != http.StatusOK {
		t.Fatalf("first verify call: %d", w.Code)
	}
	if w := e.call(key); w.Code != http.StatusTooManyRequests {
		t.Fatalf("second verify call should use the new bucket: %d", w.Code)
	}
}

func TestPatchUnknownClient(t *testing.T) {
	e := newEnv(t)
	w := do(e.admin, http.MethodPatch, "/api/clients/01HZZZZZZZZZZZZZZZZZZZZZZZ", adminKey, `{"rateLimit":{"burst":5,"perSecond":1}}`)
	if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"client_not_found\"}\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestPatchEmptyBody(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, client.DefaultRateLimit())
	w := do(e.admin, http.MethodPatch, "/api/clients/"+c.ID, adminKey, `{}`)
	if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid_client\"}\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// A WebAuthn user handle is at most 64 bytes, so a longer subject must be a 400, not a 500.
func TestBeginRegistrationSubjectLength(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, ratelimit.Settings{Burst: 100, PerSecond: 100})
	post := func(n int) *httptest.ResponseRecorder {
		return do(e.verify, http.MethodPost, "/api/webauthn/registrations", key,
			`{"subjectId":"`+strings.Repeat("a", n)+`","displayName":"x"}`)
	}
	if w := post(65); w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"error":"invalid_id"}` {
		t.Fatalf("65 bytes: got %d %s", w.Code, w.Body.String())
	}
	if w := post(64); w.Code != http.StatusCreated {
		t.Fatalf("64 bytes: got %d %s", w.Code, w.Body.String())
	}
}

func fast() ratelimit.Settings { return ratelimit.Settings{Burst: 1000, PerSecond: 1000} }

func (e *env) admin_(method, path, body string) *httptest.ResponseRecorder {
	return do(e.admin, method, path, adminKey, body)
}

type listPage struct {
	Clients []struct {
		ClientID   string  `json:"clientId"`
		Name       string  `json:"name"`
		DisabledAt *string `json:"disabledAt"`
	} `json:"clients"`
	NextCursor *string `json:"nextCursor"`
}

func (e *env) list(t *testing.T, query string) listPage {
	t.Helper()
	w := e.admin_(http.MethodGet, "/api/clients"+query, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var p listPage
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) rotate(t *testing.T, id string) string {
	t.Helper()
	w := e.admin_(http.MethodPost, "/api/clients/"+id+"/keys", "")
	var b struct {
		AccessKey string `json:"accessKey"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.AccessKey == "" {
		t.Fatalf("rotate: %d %s", w.Code, w.Body)
	}
	return b.AccessKey
}

func TestListPagesNewestFirstWithoutKeyMaterial(t *testing.T) {
	e := newEnv(t)
	e.clients.PageSize = 2
	c1, _ := e.newClient(t, fast())
	c2, _ := e.newClient(t, fast())
	c3, _ := e.newClient(t, fast())

	w := e.admin_(http.MethodGet, "/api/clients", "")
	body := strings.ToLower(w.Body.String())
	if strings.Contains(body, "hash") || strings.Contains(body, "accesskey") || strings.Contains(body, "retired") {
		t.Fatalf("list leaks key material: %s", w.Body)
	}
	p := e.list(t, "")
	if len(p.Clients) != 2 || p.Clients[0].ClientID != c3.ID || p.Clients[1].ClientID != c2.ID || p.NextCursor == nil {
		t.Fatalf("page 1: %s", w.Body)
	}
	p = e.list(t, "?cursor="+url.QueryEscape(*p.NextCursor))
	if len(p.Clients) != 1 || p.Clients[0].ClientID != c1.ID || p.NextCursor != nil {
		t.Fatalf("page 2: %+v", p)
	}
}

func TestListBadCursor(t *testing.T) {
	e := newEnv(t)
	for _, cur := range []string{"!!!", base64.RawURLEncoding.EncodeToString([]byte("a#b"))} {
		w := e.admin_(http.MethodGet, "/api/clients?cursor="+url.QueryEscape(cur), "")
		if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid_cursor\"}\n" {
			t.Fatalf("cursor %q: %d %s", cur, w.Code, w.Body)
		}
	}
}

func TestPatchKeepsKeyHashesAndRejectsRPID(t *testing.T) {
	e := newEnv(t)
	c, raw := e.newClient(t, fast())
	path := "/api/clients/" + c.ID
	// An attribute Client does not model: a whole-item rewrite would drop it.
	key := dynamo.Key("C#"+c.ID, "META")
	if _, err := e.db.UpdateItem(context.Background(), &dynamodb.UpdateItemInput{
		TableName: aws.String(e.table), Key: key,
		UpdateExpression:          aws.String("SET probeAttr = :v"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":v": &types.AttributeValueMemberS{Value: "keep"}},
	}); err != nil {
		t.Fatal(err)
	}
	// One patch without a name change (single UpdateItem), one with (transaction).
	for _, body := range []string{`{"tokenTtlSec":60}`, `{"name":"renamed"}`} {
		if w := e.admin_(http.MethodPatch, path, body); w.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", body, w.Code, w.Body)
		}
	}
	for _, body := range []string{`{"rpId":"x.com"}`, `{"rpId":null}`} {
		w := e.admin_(http.MethodPatch, path, body)
		if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid_client\"}\n" {
			t.Fatalf("patch %s: %d %s", body, w.Code, w.Body)
		}
	}
	out, err := e.db.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(e.table), Key: key, ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := out.Item["probeAttr"].(*types.AttributeValueMemberS); !ok || v.Value != "keep" {
		t.Fatalf("patch dropped an attribute it does not own: %v", out.Item["probeAttr"])
	}
	hashes, _ := out.Item["keyHashes"].(*types.AttributeValueMemberSS)
	if hashes == nil || len(hashes.Value) != 1 || hashes.Value[0] != client.HashKey(raw) {
		t.Fatalf("keyHashes %v, want the original hash", out.Item["keyHashes"])
	}
	if w := e.call(raw); w.Code != http.StatusOK {
		t.Fatalf("old key after patch: %d", w.Code)
	}
}

func TestPatchOriginsStillPassSuffixCheck(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	path := "/api/clients/" + c.ID
	for _, body := range []string{`{"origins":["https://other.com"]}`, `{"origins":[]}`} {
		w := e.admin_(http.MethodPatch, path, body)
		if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid_client\"}\n" {
			t.Fatalf("patch %s: %d %s", body, w.Code, w.Body)
		}
	}
	w := e.admin_(http.MethodPatch, path, `{"origins":["https://b.example.com"]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"origins":["https://b.example.com"]`) {
		t.Fatalf("valid origins: %d %s", w.Code, w.Body)
	}
}

func TestPatchNameUpdatesIndex(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	if w := e.admin_(http.MethodPatch, "/api/clients/"+c.ID, `{"name":"renamed"}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if p := e.list(t, ""); len(p.Clients) != 1 || p.Clients[0].Name != "renamed" {
		t.Fatalf("list %+v", p)
	}
}

func TestPatchPinPolicyMergesZeroFields(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	path := "/api/clients/" + c.ID
	pol := func(body string) string {
		t.Helper()
		w := e.admin_(http.MethodPatch, path, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		var v struct {
			PinPolicy json.RawMessage `json:"pinPolicy"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return string(v.PinPolicy)
	}
	if got := pol(`{"pinPolicy":{"length":8}}`); got != `{"length":8,"maxAttempts":5,"lockoutSec":900}` {
		t.Fatalf("got %s", got)
	}
	if got := pol(`{"pinPolicy":{"maxAttempts":3}}`); got != `{"length":8,"maxAttempts":3,"lockoutSec":900}` {
		t.Fatalf("got %s", got)
	}
}

func TestDisabledKeyAnswersSameAsUnknown(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	w := e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/disable", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"disabledAt"`) {
		t.Fatalf("disable: %d %s", w.Code, w.Body)
	}
	got, unknown := e.call(key), e.call("ag_unknown")
	if got.Code != http.StatusUnauthorized || got.Body.String() != unknown.Body.String() {
		t.Fatalf("disabled %d %q, unknown %d %q", got.Code, got.Body, unknown.Code, unknown.Body)
	}
}

func TestEnableRestoresKeys(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/disable", "")
	w := e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/enable", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "disabledAt") {
		t.Fatalf("enable: %d %s", w.Code, w.Body)
	}
	if w := e.call(key); w.Code != http.StatusOK {
		t.Fatalf("key after enable: %d", w.Code)
	}
	if p := e.list(t, ""); len(p.Clients) != 1 || p.Clients[0].DisabledAt != nil {
		t.Fatalf("list %+v", p)
	}
}

func TestDisableTwiceKeepsFirstTime(t *testing.T) {
	e := newEnv(t)
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	now := t0
	e.clients.Now = func() time.Time { return now }
	c, _ := e.newClient(t, fast())
	path := "/api/clients/" + c.ID + "/disable"
	e.admin_(http.MethodPost, path, "")
	now = t0.Add(time.Hour)
	w := e.admin_(http.MethodPost, path, "")
	if !strings.Contains(w.Body.String(), `"disabledAt":"2026-11-06T10:00:00Z"`) {
		t.Fatalf("second disable: %d %s", w.Code, w.Body)
	}
	if p := e.list(t, ""); p.Clients[0].DisabledAt == nil || *p.Clients[0].DisabledAt != "2026-11-06T10:00:00Z" {
		t.Fatalf("list %+v", p)
	}
}

func TestDisableUnknownClient(t *testing.T) {
	e := newEnv(t)
	for _, act := range []string{"disable", "enable"} {
		w := e.admin_(http.MethodPost, "/api/clients/01HZZZZZZZZZZZZZZZZZZZZZZZ/"+act, "")
		if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"client_not_found\"}\n" {
			t.Fatalf("%s: %d %s", act, w.Code, w.Body)
		}
	}
}

func TestRotateDoesNotReEnable(t *testing.T) {
	e := newEnv(t)
	c, old := e.newClient(t, fast())
	e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/disable", "")
	fresh := e.rotate(t, c.ID)
	if w := e.call(fresh); w.Code != http.StatusUnauthorized {
		t.Fatalf("new key of a disabled client: %d", w.Code)
	}
	if w := e.call(old); w.Code != http.StatusUnauthorized {
		t.Fatalf("old key of a disabled client: %d", w.Code)
	}
	if w := e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""); !strings.Contains(w.Body.String(), `"disabledAt"`) {
		t.Fatalf("disabledAt lost: %s", w.Body)
	}
}

func TestTwoClientsAreIsolated(t *testing.T) {
	e := newEnv(t)
	_, a := e.newClient(t, fast())
	_, b := e.newClient(t, fast())
	if w := do(e.verify, http.MethodPost, "/api/factors/pin", b, `{"subjectId":"u1","pin":"493817"}`); w.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", w.Code, w.Body)
	}
	w := do(e.verify, http.MethodPost, "/api/challenges", b, `{"subjectId":"u1","purpose":"login","factor":"pin"}`)
	var ch struct {
		ChallengeID string `json:"challengeId"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &ch) != nil {
		t.Fatalf("challenge: %d %s", w.Code, w.Body)
	}
	if w := e.call(a); w.Body.String() != "{\"pin\":false,\"webauthn\":[],\"recoveryCodesLeft\":0}\n" {
		t.Fatalf("A sees B's factors: %s", w.Body)
	}
	if w := do(e.verify, http.MethodPost, "/api/challenges", a, `{"subjectId":"u1","purpose":"login","factor":"pin"}`); w.Code != http.StatusNotFound {
		t.Fatalf("A opened a PIN challenge on B's subject: %d %s", w.Code, w.Body)
	}
	if w := do(e.verify, http.MethodPost, "/api/challenges/"+ch.ChallengeID+"/verify", a, `{"pin":"493817"}`); w.Code != http.StatusGone {
		t.Fatalf("A verified B's challenge: %d %s", w.Code, w.Body)
	}
}

func TestRevokePreviousKeysEndsGraceAtOnce(t *testing.T) {
	e := newEnv(t)
	c, k1 := e.newClient(t, fast())
	k2 := e.rotate(t, c.ID)
	k3 := e.rotate(t, c.ID)
	for _, k := range []string{k1, k2, k3} {
		if w := e.call(k); w.Code != http.StatusOK {
			t.Fatalf("key within grace: %d", w.Code)
		}
	}
	path := "/api/clients/" + c.ID + "/keys/previous"
	if w := e.admin_(http.MethodDelete, path, ""); w.Code != http.StatusOK || w.Body.String() != "{\"revoked\":2}\n" {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	for _, k := range []string{k1, k2} {
		if w := e.call(k); w.Code != http.StatusUnauthorized {
			t.Fatalf("revoked key: %d", w.Code)
		}
	}
	if w := e.call(k3); w.Code != http.StatusOK {
		t.Fatalf("current key: %d", w.Code)
	}
	if w := e.admin_(http.MethodDelete, path, ""); w.Body.String() != "{\"revoked\":0}\n" {
		t.Fatalf("second revoke: %d %s", w.Code, w.Body)
	}
	if w := e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""); strings.Contains(strings.ToLower(w.Body.String()), "retired") {
		t.Fatalf("view leaks retiredKeys: %s", w.Body)
	}
}

func TestRevokeLeavesDisabledClientDisabled(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	k2 := e.rotate(t, c.ID)
	e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/disable", "")
	if w := e.admin_(http.MethodDelete, "/api/clients/"+c.ID+"/keys/previous", ""); w.Code != http.StatusOK || w.Body.String() != "{\"revoked\":1}\n" {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := e.call(k2); w.Code != http.StatusUnauthorized {
		t.Fatalf("current key of a disabled client: %d", w.Code)
	}
	if w := e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""); !strings.Contains(w.Body.String(), `"disabledAt"`) {
		t.Fatalf("disabledAt lost: %s", w.Body)
	}
}

func TestRevokeUnknownClient(t *testing.T) {
	e := newEnv(t)
	w := e.admin_(http.MethodDelete, "/api/clients/01HZZZZZZZZZZZZZZZZZZZZZZZ/keys/previous", "")
	if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"client_not_found\"}\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestMalformedDisabledAtDeniesKey(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	for _, v := range []types.AttributeValue{
		&types.AttributeValueMemberS{Value: "not a time"},
		&types.AttributeValueMemberN{Value: "1"},
	} {
		if _, err := e.db.UpdateItem(context.Background(), &dynamodb.UpdateItemInput{
			TableName: aws.String(e.table), Key: dynamo.Key("C#"+c.ID, "META"),
			UpdateExpression:          aws.String("SET disabledAt = :v"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":v": v},
		}); err != nil {
			t.Fatal(err)
		}
		if w := e.call(key); w.Code != http.StatusUnauthorized {
			t.Fatalf("disabledAt %v: key answered %d, want 401", v, w.Code)
		}
	}
}

type afterGetStore struct {
	client.Store
	f func()
}

func (s *afterGetStore) GetClient(ctx context.Context, id string) (client.Client, error) {
	c, err := s.Store.GetClient(ctx, id)
	if f := s.f; f != nil && err == nil {
		s.f = nil
		f()
	}
	return c, err
}

func TestRotateConflictAnswers409(t *testing.T) {
	e := newEnv(t)
	seam := &afterGetStore{Store: e.clients.Store}
	e.clients.Store = seam
	c, _ := e.newClient(t, fast())
	seam.f = func() { e.rotate(t, c.ID) }
	w := e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/keys", "")
	if w.Code != http.StatusConflict || w.Body.String() != "{\"error\":\"rotate_conflict\"}\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

const newClientBody = `{"name":"shop","rpId":"example.com","origins":["https://app.example.com"]}`

func (e *env) portal_(method, path, tenant, body string) *httptest.ResponseRecorder {
	return doTenant(e.portal, method, path, portalKey, tenant, body)
}

// portalCreate creates a client as tenant and returns its id and first key.
func (e *env) portalCreate(t *testing.T, tenant string) (string, string) {
	t.Helper()
	w := e.portal_(http.MethodPost, "/api/portal/clients", tenant, newClientBody)
	var b struct {
		ClientID  string `json:"clientId"`
		AccessKey string `json:"accessKey"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.ClientID == "" || b.AccessKey == "" {
		t.Fatalf("portal create: %d %s", w.Code, w.Body)
	}
	return b.ClientID, b.AccessKey
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || w.Body.String() != `{"error":"`+code+`"}`+"\n" {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, status, code)
	}
}

// Why: this is the tenant boundary. A client of another tenant, of an operator
// or a deleted one must look exactly like an unknown id on every portal route,
// and the refused call must change nothing.
func TestPortalIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, b := id.New(), id.New()
	ownA, _ := e.portalCreate(t, a)
	ofB, keyB := e.portalCreate(t, b)
	op, keyOp := e.newClient(t, fast())
	gone, _ := e.portalCreate(t, a)
	if w := e.portal_(http.MethodDelete, "/api/portal/clients/"+gone, a, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete own: %d %s", w.Code, w.Body)
	}
	// A PIN on each live target, so a purge that got through would show.
	for _, k := range []string{keyB, keyOp} {
		if w := do(e.verify, http.MethodPost, "/api/factors/pin", k, `{"subjectId":"u1","pin":"493817"}`); w.Code != http.StatusCreated {
			t.Fatalf("enroll: %d %s", w.Code, w.Body)
		}
	}
	routes := []struct{ method, suffix, body string }{
		{http.MethodGet, "", ""},
		{http.MethodPatch, "", `{"name":"stolen"}`},
		{http.MethodPost, "/disable", ""},
		{http.MethodPost, "/enable", ""},
		{http.MethodPost, "/keys", ""},
		{http.MethodDelete, "/keys/previous", ""},
		{http.MethodDelete, "/subjects/u1", ""},
		{http.MethodDelete, "", ""},
	}
	targets := []struct{ name, id, key string }{
		{"another tenant's client", ofB, keyB},
		{"an operator's client", op.ID, keyOp},
		{"a deleted client", gone, ""},
	}
	for _, tg := range targets {
		before := e.admin_(http.MethodGet, "/api/clients/"+tg.id, "").Body.String()
		stored, _ := e.clients.Store.GetClient(ctx, tg.id)
		for _, rt := range routes {
			w := e.portal_(rt.method, "/api/portal/clients/"+tg.id+rt.suffix, a, rt.body)
			if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"client_not_found\"}\n" {
				t.Errorf("%s: %s %s: %d %s", tg.name, rt.method, rt.suffix, w.Code, w.Body)
			}
		}
		if after := e.admin_(http.MethodGet, "/api/clients/"+tg.id, "").Body.String(); after != before {
			t.Errorf("%s changed:\n%s\n%s", tg.name, before, after)
		}
		now, _ := e.clients.Store.GetClient(ctx, tg.id)
		if strings.Join(now.KeyHashes, ",") != strings.Join(stored.KeyHashes, ",") || len(now.RetiredKeys) != len(stored.RetiredKeys) {
			t.Errorf("%s: keys changed", tg.name)
		}
		if tg.key == "" {
			continue
		}
		if w := e.call(tg.key); w.Code != http.StatusOK || w.Body.String() != "{\"pin\":true,\"webauthn\":[],\"recoveryCodesLeft\":0}\n" {
			t.Errorf("%s: key or PIN lost: %d %s", tg.name, w.Code, w.Body)
		}
	}
	w := e.portal_(http.MethodGet, "/api/portal/clients", a, "")
	var p listPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil || len(p.Clients) != 1 || p.Clients[0].ClientID != ownA {
		t.Fatalf("tenant A's list: %d %s", w.Code, w.Body)
	}
}

// Why: each key opens only its own routes; a leaked portal key must not reach
// the operator's routes, and the admin key must not act as a tenant.
func TestPortalAndAdminKeysDoNotCross(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	wantError(t, doTenant(e.portal, http.MethodGet, "/api/portal/clients", adminKey, id.New(), ""), http.StatusUnauthorized, "unauthorized")
	wantError(t, do(e.admin, http.MethodGet, "/api/clients", portalKey, ""), http.StatusUnauthorized, "unauthorized")
	wantError(t, do(e.admin, http.MethodDelete, "/api/clients/"+c.ID, portalKey, ""), http.StatusUnauthorized, "unauthorized")
	if w := e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""); w.Code != http.StatusOK {
		t.Fatalf("client after a refused delete: %d %s", w.Code, w.Body)
	}
}

func TestPortalCreateForcesRateLimit(t *testing.T) {
	e := newEnv(t)
	tenant := id.New()
	w := e.portal_(http.MethodPost, "/api/portal/clients", tenant,
		`{"name":"shop","rpId":"example.com","origins":["https://app.example.com"],"rateLimit":{"burst":500,"perSecond":500}}`)
	var created struct {
		ClientID string `json:"clientId"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	w = e.admin_(http.MethodGet, "/api/clients/"+created.ClientID, "")
	var view struct {
		Owner     string `json:"owner"`
		RateLimit struct {
			Burst     int     `json:"burst"`
			PerSecond float64 `json:"perSecond"`
		} `json:"rateLimit"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil {
		t.Fatalf("admin get: %d %s", w.Code, w.Body)
	}
	if view.RateLimit.Burst != 20 || view.RateLimit.PerSecond != 10 || view.Owner != tenant {
		t.Fatalf("view %s", w.Body)
	}
	wantError(t, e.portal_(http.MethodPatch, "/api/portal/clients/"+created.ClientID, tenant, `{"rateLimit":{"burst":20,"perSecond":10}}`),
		http.StatusBadRequest, "invalid_client")
}

func TestPortalTenantHeader(t *testing.T) {
	e := newEnv(t)
	for _, tenant := range []string{"", "nope", strings.ToLower(id.New())} {
		wantError(t, e.portal_(http.MethodGet, "/api/portal/clients", tenant, ""), http.StatusBadRequest, "invalid_tenant")
	}
}

type ownerBody struct {
	TenantID    string  `json:"tenantId"`
	ClientCount int     `json:"clientCount"`
	ClientQuota int     `json:"clientQuota"`
	SuspendedAt *string `json:"suspendedAt"`
}

func (e *env) owner(t *testing.T, method, path, body string) ownerBody {
	t.Helper()
	w := e.admin_(method, path, body)
	var o ownerBody
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &o) != nil {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return o
}

func TestPortalQuotaAndSuspension(t *testing.T) {
	e := newEnv(t)
	tenant := id.New()
	var first, key string
	for i := 0; i < 5; i++ {
		c, k := e.portalCreate(t, tenant)
		if i == 0 {
			first, key = c, k
		}
	}
	wantError(t, e.portal_(http.MethodPost, "/api/portal/clients", tenant, newClientBody), http.StatusConflict, "quota_exceeded")

	path := "/api/owners/" + tenant
	if o := e.owner(t, http.MethodPatch, path, `{"clientQuota":6}`); o.TenantID != tenant || o.ClientQuota != 6 || o.ClientCount != 5 {
		t.Fatalf("patch quota: %+v", o)
	}
	e.portalCreate(t, tenant)
	if o := e.owner(t, http.MethodGet, path, ""); o.ClientCount != 6 || o.SuspendedAt != nil {
		t.Fatalf("get owner: %+v", o)
	}

	if w := e.call(key); w.Code != http.StatusOK {
		t.Fatalf("key before suspend: %d %s", w.Code, w.Body)
	}
	if o := e.owner(t, http.MethodPost, path+"/suspend", ""); o.SuspendedAt == nil {
		t.Fatalf("suspend: %+v", o)
	}
	wantError(t, e.portal_(http.MethodPost, "/api/portal/clients", tenant, newClientBody), http.StatusConflict, "tenant_suspended")
	wantError(t, e.portal_(http.MethodPost, "/api/portal/clients/"+first+"/keys", tenant, ""), http.StatusConflict, "tenant_suspended")
	if w := e.portal_(http.MethodGet, "/api/portal/clients/"+first, tenant, ""); w.Code != http.StatusOK {
		t.Fatalf("read while suspended: %d %s", w.Code, w.Body)
	}
	wantError(t, e.call(key), http.StatusUnauthorized, "unauthorized")

	if o := e.owner(t, http.MethodPost, path+"/unsuspend", ""); o.SuspendedAt != nil {
		t.Fatalf("unsuspend: %+v", o)
	}
	if w := e.call(key); w.Code != http.StatusOK {
		t.Fatalf("key after unsuspend: %d %s", w.Code, w.Body)
	}
	wantError(t, e.admin_(http.MethodGet, "/api/owners/nope", ""), http.StatusBadRequest, "invalid_id")
	wantError(t, e.admin_(http.MethodPost, "/api/owners/"+strings.ToLower(tenant)+"/suspend", ""), http.StatusBadRequest, "invalid_id")
}

func TestPortalEnableAfterOperatorDisable(t *testing.T) {
	e := newEnv(t)
	tenant := id.New()
	c, _ := e.portalCreate(t, tenant)
	if w := e.admin_(http.MethodPost, "/api/clients/"+c+"/disable", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"disabledBy":"operator"`) {
		t.Fatalf("admin disable: %d %s", w.Code, w.Body)
	}
	wantError(t, e.portal_(http.MethodPost, "/api/portal/clients/"+c+"/enable", tenant, ""), http.StatusConflict, "disabled_by_operator")
	if w := e.admin_(http.MethodGet, "/api/clients/"+c, ""); !strings.Contains(w.Body.String(), `"disabledAt"`) {
		t.Fatalf("still disabled: %s", w.Body)
	}
}

// Why: an operator's disable is a hold; a tenant must not escape it (or free
// its quota slot) by deleting the client.
func TestPortalDeleteAfterOperatorDisable(t *testing.T) {
	e := newEnv(t)
	tenant := id.New()
	c, _ := e.portalCreate(t, tenant)
	if w := e.admin_(http.MethodPost, "/api/clients/"+c+"/disable", ""); w.Code != http.StatusOK {
		t.Fatalf("admin disable: %d %s", w.Code, w.Body)
	}
	wantError(t, e.portal_(http.MethodDelete, "/api/portal/clients/"+c, tenant, ""), http.StatusConflict, "disabled_by_operator")
	if w := e.admin_(http.MethodGet, "/api/clients/"+c, ""); w.Code != http.StatusOK {
		t.Fatalf("client gone: %d %s", w.Code, w.Body)
	}
	if o, err := e.clients.GetOwner(context.Background(), tenant); err != nil || o.ClientCount != 1 {
		t.Fatalf("owner %+v %v", o, err)
	}
	// The operator's own delete is unchanged.
	if w := e.admin_(http.MethodDelete, "/api/clients/"+c, ""); w.Code != http.StatusNoContent {
		t.Fatalf("operator delete: %d %s", w.Code, w.Body)
	}
}

func TestAdminDeleteClient(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	if w := e.admin_(http.MethodDelete, "/api/clients/"+c.ID, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	wantError(t, e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""), http.StatusNotFound, "client_not_found")
	wantError(t, e.call(key), http.StatusUnauthorized, "unauthorized")
	if p := e.list(t, ""); len(p.Clients) != 0 {
		t.Fatalf("list %+v", p)
	}
	wantError(t, e.admin_(http.MethodDelete, "/api/clients/"+c.ID, ""), http.StatusNotFound, "client_not_found")
}

// Why: operator clients predate tenants; the Console and scripts read these
// views, so the new fields must not appear on them.
func TestLegacyClientViewUnchanged(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	var view map[string]any
	if w := e.admin_(http.MethodGet, "/api/clients/"+c.ID, ""); json.Unmarshal(w.Body.Bytes(), &view) != nil {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	var page struct {
		Clients []map[string]any `json:"clients"`
	}
	if w := e.admin_(http.MethodGet, "/api/clients", ""); json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Clients) != 1 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for _, m := range []map[string]any{view, page.Clients[0]} {
		for _, k := range []string{"owner", "disabledBy"} {
			if _, ok := m[k]; ok {
				t.Errorf("%s present in %v", k, m)
			}
		}
	}
}

// beforeExpireStore runs f once, just before the first ExpireKey.
type beforeExpireStore struct {
	client.Store
	f func()
}

func (s *beforeExpireStore) ExpireKey(ctx context.Context, hash string, at time.Time) error {
	if f := s.f; f != nil {
		s.f = nil
		f()
	}
	return s.Store.ExpireKey(ctx, hash, at)
}

// Why: a delete that lands inside a rotate removes the key items the rotate
// is expiring; the rotate must then answer like a missing client, not 500.
func TestRotateRacingDeleteAnswers404(t *testing.T) {
	e := newEnv(t)
	seam := &beforeExpireStore{Store: e.clients.Store}
	e.clients.Store = seam
	tenant := id.New()
	own, _ := e.portalCreate(t, tenant)
	op, _ := e.newClient(t, fast())
	for _, tc := range []struct {
		id   string
		call func() *httptest.ResponseRecorder
	}{
		{own, func() *httptest.ResponseRecorder {
			return e.portal_(http.MethodPost, "/api/portal/clients/"+own+"/keys", tenant, "")
		}},
		{op.ID, func() *httptest.ResponseRecorder { return e.admin_(http.MethodPost, "/api/clients/"+op.ID+"/keys", "") }},
	} {
		seam.f = func() {
			if err := e.clients.Delete(context.Background(), tc.id); err != nil {
				t.Fatal(err)
			}
		}
		wantError(t, tc.call(), http.StatusNotFound, "client_not_found")
	}
}

// Why: the Console's tenant page lists only that tenant's clients; a leak would show another customer's apps.
func TestAdminListByOwner(t *testing.T) {
	e := newEnv(t)
	a, b := id.New(), id.New()
	want := map[string]bool{}
	for i := 0; i < 2; i++ {
		c, _ := e.portalCreate(t, a)
		want[c] = true
	}
	e.portalCreate(t, b)
	e.newClient(t, fast())

	p := e.list(t, "?owner="+a)
	if len(p.Clients) != 2 {
		t.Fatalf("owner list: %d clients, want 2", len(p.Clients))
	}
	for _, c := range p.Clients {
		if !want[c.ClientID] {
			t.Fatalf("owner list leaked %s", c.ClientID)
		}
	}
	wantError(t, e.admin_(http.MethodGet, "/api/clients?owner=bad", ""), http.StatusBadRequest, "invalid_owner")
}

// Why: a verify body that carries two factors is ambiguous; accepting it by picking one would
// let a caller probe a PIN and a code in one request. It must be refused before any attempt is spent.
func TestVerifyBodyExactlyOne(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, fast())
	w := do(e.verify, http.MethodPost, "/api/challenges/c1/verify", key, `{"pin":"493817","recoveryCode":"AAAAA-AAAAA"}`)
	wantError(t, w, http.StatusBadRequest, "invalid_json")
}

// Why: the routes are the contract integrators code against: the 201 body is the only time the
// codes are shown, and the count in the factors view is how a UI knows to prompt for new ones.
func TestRecoveryRoutes(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, fast())
	left := func() int {
		w := do(e.verify, http.MethodGet, "/api/factors/u1", key, "")
		var v struct {
			RecoveryCodesLeft int `json:"recoveryCodesLeft"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("factors: %d %s", w.Code, w.Body)
		}
		return v.RecoveryCodesLeft
	}
	if n := left(); n != 0 {
		t.Fatalf("before generate: left = %d", n)
	}
	w := do(e.verify, http.MethodPost, "/api/factors/recovery-codes", key, `{"subjectId":"u1"}`)
	var b struct {
		Codes []string `json:"codes"`
		Left  int      `json:"recoveryCodesLeft"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &b) != nil || len(b.Codes) != 10 || b.Left != 10 {
		t.Fatalf("generate: %d %s", w.Code, w.Body)
	}
	format := regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{5}-[0-9A-HJKMNP-TV-Z]{5}$`)
	for _, c := range b.Codes {
		if !format.MatchString(c) {
			t.Fatalf("code %q has the wrong format", c)
		}
	}
	if n := left(); n != 10 {
		t.Fatalf("after generate: left = %d", n)
	}
	if w := do(e.verify, http.MethodDelete, "/api/factors/recovery-codes/u1", key, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if n := left(); n != 0 {
		t.Fatalf("after delete: left = %d", n)
	}
}

// TestVerifyRoleReadsBucketOncePerRequest pins the prefetch: the bucket is read
// once per request, alongside the key and the client. The factors route itself
// makes no GetItem (it is one Query), so key + client + bucket is 3.
func TestVerifyRoleReadsBucketOncePerRequest(t *testing.T) {
	base, table := dynamotest.NewTable(t)
	db, counter := dynamotest.Counting(t, base)
	clients := &client.Service{Store: client.NewDynamoStore(db, table)}
	svc := &service.Service{
		Clients:    clients,
		Factors:    factor.NewDynamoStore(db, table),
		Challenges: challenge.NewDynamoStore(db, table),
	}
	h := handler.NewVerify(svc, clients, &ratelimit.Limiter{DB: db, Table: table})
	c, key, err := clients.Create(context.Background(), client.CreateInput{Name: "shop", RPID: "example.com", Origins: []string{"https://app.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.Owner != "" {
		t.Fatalf("want an operator client, which reads no owner item; owner %q", c.Owner)
	}
	for i := 0; i < 2; i++ { // the first request creates the bucket, the second spends from it
		counter.Reset()
		if w := do(h, http.MethodGet, "/api/factors/u1", key, ""); w.Code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i, w.Code, w.Body)
		}
		if n := counter.Count("GetItem"); n != 3 {
			t.Fatalf("request %d: %d GetItem calls, want 3 (key, client, bucket)", i, n)
		}
	}
}

// TestDisabledClientStill401WithPrefetch: the bucket read starts before the
// client is known to be disabled; the answer must not change, and the read
// must not leave a goroutine behind once it finishes.
func TestDisabledClientStill401WithPrefetch(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	if w := e.admin_(http.MethodPost, "/api/clients/"+c.ID+"/disable", ""); w.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", w.Code, w.Body)
	}
	// Warm the SDK's connection pool, whose idle connections hold goroutines.
	e.call(key)
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		w := e.call(key)
		if w.Code != http.StatusUnauthorized || w.Body.String() != "{\"error\":\"unauthorized\"}\n" {
			t.Fatalf("request %d: %d %q", i, w.Code, w.Body)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines: %d before, %d after 50 requests", before, after)
	}
}

func TestGetOwnersBatch(t *testing.T) {
	db, table := dynamotest.NewTable(t)
	counted, n := dynamotest.Counting(t, db)
	clients := &client.Service{Store: client.NewDynamoStore(counted, table), OwnerCacheTTL: time.Nanosecond}
	h := handler.NewAdmin(&service.Service{Clients: clients}, adminKey)
	a, b, missing := id.New(), id.New(), id.New()
	for i, tid := range []string{a, b} {
		if _, err := clients.SetQuota(context.Background(), tid, 7+i); err != nil {
			t.Fatal(err)
		}
	}
	n.Reset()
	w := do(h, http.MethodGet, "/api/owners?ids="+b+","+missing+","+a, adminKey, "")
	if w.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", w.Code, w.Body)
	}
	var got struct {
		Owners []struct {
			TenantID    string `json:"tenantId"`
			ClientCount int    `json:"clientCount"`
			ClientQuota int    `json:"clientQuota"`
		} `json:"owners"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Owners) != 3 || got.Owners[0].TenantID != b || got.Owners[0].ClientQuota != 8 ||
		got.Owners[1].TenantID != missing || got.Owners[1].ClientQuota != client.DefaultClientQuota || got.Owners[1].ClientCount != 0 ||
		got.Owners[2].TenantID != a || got.Owners[2].ClientQuota != 7 {
		t.Fatalf("owners: %s", w.Body)
	}
	if n.Count("BatchGetItem") != 1 || n.Count("GetItem") != 0 {
		t.Fatalf("calls: BatchGetItem=%d GetItem=%d", n.Count("BatchGetItem"), n.Count("GetItem"))
	}

	many := make([]string, 51)
	for i := range many {
		many[i] = id.New()
	}
	for name, path := range map[string]string{
		"none": "/api/owners", "empty": "/api/owners?ids=", "bad": "/api/owners?ids=nope",
		"51": "/api/owners?ids=" + strings.Join(many, ","), "one bad": "/api/owners?ids=" + a + ",nope",
	} {
		t.Run(name, func(t *testing.T) {
			wantError(t, do(h, http.MethodGet, path, adminKey, ""), http.StatusBadRequest, "invalid_id")
		})
	}
	wantError(t, do(h, http.MethodGet, "/api/owners?ids="+a, "", ""), http.StatusUnauthorized, "unauthorized")
}

// failingSigner stands in for KMS when it throttles a Sign call.
type failingSigner struct{}

func (failingSigner) KeyID() string { return "kid" }
func (failingSigner) Sign(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("operation error KMS: Sign, https response error StatusCode: 400, api error ThrottlingException: Rate exceeded")
}
func (failingSigner) PublicKey(context.Context) (*ecdsa.PublicKey, error) {
	return nil, errors.New("unused")
}

// Why: the KMS throttling alarm counts the text ThrottlingException in verify's log. When a
// signer error becomes a 500 "internal error", the log line must keep that text, or the alarm
// can never fire. The client still gets the opaque body.
func TestInternalErrorLogsThrottling(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, fast())
	svc := &service.Service{
		Clients:    e.clients,
		Factors:    factor.NewDynamoStore(e.db, e.table),
		Challenges: challenge.NewDynamoStore(e.db, e.table),
		Signer:     failingSigner{},
	}
	verify := handler.NewVerify(svc, e.clients, &ratelimit.Limiter{DB: e.db, Table: e.table})
	if w := do(verify, http.MethodPost, "/api/factors/pin", key, `{"subjectId":"u1","pin":"493817"}`); w.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", w.Code, w.Body)
	}
	w := do(verify, http.MethodPost, "/api/challenges", key, `{"subjectId":"u1","purpose":"login","factor":"pin"}`)
	var ch struct {
		ChallengeID string `json:"challengeId"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ch); err != nil || ch.ChallengeID == "" {
		t.Fatalf("challenge: %d %s", w.Code, w.Body)
	}
	buf := captureLog(t)
	w = do(verify, http.MethodPost, "/api/challenges/"+ch.ChallengeID+"/verify", key, `{"pin":"493817"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("verify: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(buf.String(), `"msg":"internal error"`) || !strings.Contains(buf.String(), "ThrottlingException") {
		t.Fatalf("log does not keep the KMS error text: %s", buf)
	}
	if strings.Contains(w.Body.String(), "Throttling") {
		t.Fatalf("the client body leaks the error: %s", w.Body)
	}
}

// relatedOf decodes the relatedOrigins of a client view response.
func relatedOf(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var v struct {
		RelatedOrigins []string `json:"relatedOrigins"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.RelatedOrigins == nil {
		t.Fatalf("view: %d %s", w.Code, w.Body)
	}
	return v.RelatedOrigins
}

// Why: both routes share the decoders; the field must be accepted, returned sorted, and cleared by [].
func TestRelatedOriginsThroughAdminAndPortal(t *testing.T) {
	e := newEnv(t)
	body := `{"name":"shop","rpId":"app.example.com","origins":["https://app.example.com"],"relatedOrigins":["https://z.other.vn","https://a.other.vn"]}`
	want := []string{"https://a.other.vn", "https://z.other.vn"}

	round := func(t *testing.T, path string, call func(method, path, body string) *httptest.ResponseRecorder) {
		t.Helper()
		w := call(http.MethodPost, path, body)
		var b struct {
			ClientID string `json:"clientId"`
		}
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &b) != nil {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		one := path + "/" + b.ClientID
		if got := relatedOf(t, call(http.MethodGet, one, "")); !slices.Equal(got, want) {
			t.Fatalf("get: %v, want %v", got, want)
		}
		if got := relatedOf(t, call(http.MethodPatch, one, `{"name":"n"}`)); !slices.Equal(got, want) {
			t.Fatalf("name patch changed it: %v", got)
		}
		if got := relatedOf(t, call(http.MethodPatch, one, `{"relatedOrigins":[]}`)); len(got) != 0 {
			t.Fatalf("clear: %v", got)
		}
	}
	t.Run("admin", func(t *testing.T) { round(t, "/api/clients", e.admin_) })
	t.Run("portal", func(t *testing.T) {
		tenant := id.New()
		round(t, "/api/portal/clients", func(m, p, b string) *httptest.ResponseRecorder { return e.portal_(m, p, tenant, b) })
	})
}

// Why: the web apps show a message per reason; other invalid_client answers must stay bare.
func TestRelatedOriginsRefusalCarriesReason(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	path := "/api/clients/" + c.ID
	w := e.admin_(http.MethodPatch, path, `{"relatedOrigins":["https://x.app.example.com"]}`)
	if w.Code != http.StatusBadRequest || w.Body.String() != `{"error":"invalid_client","field":"relatedOrigins","reason":"under_rp_id"}`+"\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	wantError(t, e.admin_(http.MethodPatch, path, `{"origins":["https://evil.test"]}`), http.StatusBadRequest, "invalid_client")
}

// Why: callers may rely on the key; a client without the attribute must show [].
func TestClientViewAlwaysHasRelatedOrigins(t *testing.T) {
	e := newEnv(t)
	c, _ := e.newClient(t, fast())
	path := "/api/clients/" + c.ID
	for _, w := range []*httptest.ResponseRecorder{
		e.admin_(http.MethodGet, path, ""),
		e.admin_(http.MethodPatch, path, `{"name":"n"}`),
	} {
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"relatedOrigins":[]`) {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
}
