package console_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huy090202/auth-gate/internal/console"
	"github.com/huy090202/auth-gate/internal/console/consoletest"
	"github.com/huy090202/auth-gate/internal/platform/authgate"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
	"github.com/huy090202/auth-gate/internal/platform/id"
)

// Why: the operator must see both halves separately, or a half-done suspension looks finished.
func TestTenantPageCombinesBothSides(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	if _, err := h.AuthGate.SuspendOwner(context.Background(), tid); err != nil {
		t.Fatal(err)
	}
	r := b.Do("GET", "/api/tenants/"+tid, nil)
	want(t, r, 200, "")
	var page struct {
		Tenant struct {
			Name        string `json:"name"`
			SuspendedAt string `json:"suspendedAt"`
		} `json:"tenant"`
		Owner struct {
			SuspendedAt *string `json:"suspendedAt"`
			ClientQuota int     `json:"clientQuota"`
		} `json:"owner"`
		Clients json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(r.Body, &page); err != nil {
		t.Fatal(err)
	}
	if page.Tenant.Name != "Acme" || page.Tenant.SuspendedAt != "" {
		t.Fatalf("the Portal half: %s", r.Body)
	}
	if page.Owner.SuspendedAt == nil || page.Owner.ClientQuota == 0 || len(page.Clients) == 0 {
		t.Fatalf("the AuthGate half: %s", r.Body)
	}
	// The tenants list is enriched from the same owner view.
	r = b.Do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	if !strings.Contains(string(r.Body), `"clientCount":0`) || !strings.Contains(string(r.Body), `"clientQuota":`) {
		t.Fatalf("counts missing: %s", r.Body)
	}
}

// Why: the Console's tenant and user pages are for signed-in admins only; the Portal's operator key must not be reachable without a session.
func TestOperatorRoutesNeedSession(t *testing.T) {
	h := consoletest.New(t)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	b := h.NewBrowser()
	for _, p := range []string{"/api/tenants", "/api/tenants/" + tid, "/api/tenants/" + tid + "/audit", "/api/users?email=a@b.test"} {
		want(t, b.Do("GET", p, nil), 401, "")
	}
	if n := len(h.Portal.Calls()); n != 0 {
		t.Fatalf("the Portal was called %d times without a session", n)
	}
}

// failOwners fails every AuthGate owner call (one owner or the batched list), so the list's enrichment has nothing to add.
type failOwners struct{ next http.RoundTripper }

func (f failOwners) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "/api/owners") {
		return nil, errors.New("down")
	}
	return f.next.RoundTrip(r)
}

// Why: a list that dies with one AuthGate hiccup would hide every tenant from the operator, and a Portal outage must read as 502, not as an empty list.
func TestTenantsListSurvivesOwnerFailure(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})

	d := h.Deps
	hc := *h.AuthGate.HTTP
	hc.Transport = failOwners{hc.Transport}
	d.AuthGate = &authgate.Client{BaseURL: h.AuthGateURL, ClientKey: h.ClientKey, AdminKey: consoletest.AdminKey, HTTP: &hc}
	b2 := h.BrowserFor(console.New(d))
	b2.SetCookie(b.CookieValue())
	r := b2.Do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	if !strings.Contains(string(r.Body), tid) || strings.Contains(string(r.Body), "clientCount") {
		t.Fatalf("want the row without counts: %s", r.Body)
	}

	h.Portal.SetDown(true)
	want(t, b.Do("GET", "/api/tenants", nil), 502, "portal_unavailable")
	want(t, b.Do("GET", "/api/tenants/"+tid, nil), 502, "portal_unavailable")
}

// Why: the operator needs the reason of the last suspension on the page, and a refused attempt is not a suspension.
func TestLastSuspensionFromConsoleAudit(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	uid := h.Portal.AddUser(consoletest.FakeUser{Email: "u@x.test", DisplayName: "U"})
	put := func(action, target, result, reason string) {
		h.Clock.Advance(1) // entries sort by time
		e := console.AuditEntry{Username: "ada", Action: action, Target: target, Result: result, At: h.Clock.Now(), Detail: map[string]string{"reason": reason}}
		if err := h.Store().PutAudit(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	put("tenant-suspend", tid, "success", "old")
	put("tenant-suspend", tid, "success", "chargeback")
	put("tenant-suspend", tid, "failure", "refused")
	put("tenant-suspend", id.New(), "success", "other tenant")
	put("user-suspend", uid, "success", "spam")

	r := b.Do("GET", "/api/tenants/"+tid, nil)
	want(t, r, 200, "")
	var tp struct {
		Last struct{ Reason, Username string } `json:"lastSuspension"`
	}
	if err := json.Unmarshal(r.Body, &tp); err != nil || tp.Last.Reason != "chargeback" || tp.Last.Username != "ada" {
		t.Fatalf("tenant: %s %v", r.Body, err)
	}
	r = b.Do("GET", "/api/users?email=u@x.test", nil)
	want(t, r, 200, "")
	if err := json.Unmarshal(r.Body, &tp); err != nil || tp.Last.Reason != "spam" {
		t.Fatalf("user: %s %v", r.Body, err)
	}
	want(t, b.Do("GET", "/api/users?email=nobody@x.test", nil), 404, "not_found")
}

func lastAudit(t *testing.T, h *consoletest.Harness, action string) console.AuditEntry {
	t.Helper()
	es, _, err := h.Store().ListAudit(context.Background(), h.Clock.Now().UTC().Format("2006-01"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Action == action {
			return e
		}
	}
	t.Fatalf("no %s audit entry", action)
	return console.AuditEntry{}
}

// Why: a half-done suspension must be visible and repeatable; AuthGate goes first so a Portal outage never leaves the Portal saying suspended while the keys still work.
func TestTenantSuspendOrderAndPartial(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	path := "/api/tenants/" + tid + "/suspend"
	body := map[string]string{"reason": "chargeback"}

	h.Portal.SetDown(true)
	r := b.Do("POST", path, body, tokHeader, b.StepUp("tenant-suspend", tid))
	if r.Status != 502 && r.Status != 503 {
		t.Fatalf("want 502 or 503, got %d %s", r.Status, r.Body)
	}
	raw, err := h.AuthGate.GetOwner(context.Background(), tid)
	if err != nil || !strings.Contains(string(raw), `"suspendedAt":"`) {
		t.Fatalf("AuthGate's owner is not suspended: %s %v", raw, err)
	}
	if e := lastAudit(t, h, "tenant-suspend"); e.Result != "partial" || e.Detail["reason"] != "chargeback" || e.Target != tid {
		t.Fatalf("audit: %+v", e)
	}

	h.Portal.SetDown(false)
	want(t, b.Do("POST", path, body, tokHeader, b.StepUp("tenant-suspend", tid)), 200, "")
	if tn, _ := h.Portal.Tenant(tid); tn.SuspendedAt == "" {
		t.Fatal("the Portal was not called on the repeat")
	}
	if e := lastAudit(t, h, "tenant-suspend"); e.Result != "success" {
		t.Fatalf("audit: %+v", e)
	}
}

// Why: a bad reason must not burn the one-use token, and no write may run without step-up.
func TestSuspendNeedsReasonAndStepUp(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	uid := h.Portal.AddUser(consoletest.FakeUser{Email: "u@x.test"})
	for _, c := range []struct{ action, target, path string }{
		{"tenant-suspend", tid, "/api/tenants/" + tid + "/suspend"},
		{"user-suspend", uid, "/api/users/" + uid + "/suspend"},
	} {
		tok := b.StepUp(c.action, c.target)
		for _, reason := range []string{"", "   ", strings.Repeat("a", 201), strings.Repeat("é", 201)} {
			want(t, b.Do("POST", c.path, map[string]string{"reason": reason}, tokHeader, tok), 400, "invalid_reason")
		}
		requireUnspent(t, h, tok) // a refusal costs no token (this also spends it)
		// 200 multi-byte runes are 400 bytes and still fine.
		tok = b.StepUp(c.action, c.target)
		want(t, b.Do("POST", c.path, map[string]string{"reason": " " + strings.Repeat("é", 200) + " "}, tokHeader, tok), 200, "")
		want(t, b.Do("POST", c.path, map[string]string{"reason": "x"}), 403, "step_up_required")
	}
	if u, _ := h.Portal.User(uid); u.SuspendedAt == "" {
		t.Fatal("user not suspended")
	}
}

// Why: the quota audit must carry the real old value, read from AuthGate before the write.
func TestTenantQuotaAndUserActions(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	uid := h.Portal.AddUser(consoletest.FakeUser{Email: "u@x.test"})
	raw, _ := h.AuthGate.GetOwner(context.Background(), tid)
	var o struct{ ClientQuota int }
	_ = json.Unmarshal(raw, &o)

	want(t, b.Do("PATCH", "/api/tenants/"+tid+"/quota", map[string]int{"clientQuota": 7}, tokHeader, b.StepUp("tenant-quota", tid)), 200, "")
	es := h.Portal.TenantAuditEntries(tid)
	if len(es) != 1 || es[0]["action"] != "tenant-quota" {
		t.Fatalf("portal audit: %v", es)
	}
	if e := lastAudit(t, h, "tenant-quota"); e.Detail["from"] != strconv.Itoa(o.ClientQuota) || e.Detail["to"] != "7" {
		t.Fatalf("audit: %+v", e)
	}
	want(t, b.Do("PATCH", "/api/tenants/"+tid+"/quota", map[string]int{"clientQuota": -1}, tokHeader, b.StepUp("tenant-quota", tid)), 400, "invalid_quota")

	for _, c := range []struct{ action, path string }{
		{"user-unsuspend", "/unsuspend"}, {"user-resend-verification", "/resend-verification"}, {"user-factor-reset", "/factor-reset"},
	} {
		want(t, b.Do("POST", "/api/users/"+uid+c.path, nil, tokHeader, b.StepUp(c.action, uid)), 200, "")
	}
}

// Why: a tenant suspension of an unknown or malformed id must not reach either service.
func TestTenantUnsuspendRoute(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme", SuspendedAt: "2026-11-01T00:00:00Z"})
	want(t, b.Do("POST", "/api/tenants/bad/unsuspend", nil), 404, "not_found")
	want(t, b.Do("POST", "/api/tenants/"+tid+"/unsuspend", nil, tokHeader, b.StepUp("tenant-unsuspend", tid)), 200, "")
	if tn, _ := h.Portal.Tenant(tid); tn.SuspendedAt != "" {
		t.Fatal("still suspended")
	}
}

// Why: the page reads the last suspension from the one item the suspend wrote, so a busy audit month cannot slow it, and a refused suspend must leave no item behind.
func TestSuspendWritesLastSuspension(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	other := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Other"})
	path := "/api/tenants/" + tid + "/suspend"
	want(t, b.Do("POST", path, map[string]string{"reason": "chargeback"}, tokHeader, b.StepUp("tenant-suspend", tid)), 200, "")

	d := h.Deps
	var c *dynamotest.Counter
	d.DB, c = dynamotest.Counting(t, h.Deps.DB)
	b2 := h.BrowserFor(console.New(d))
	b2.SetCookie(b.CookieValue())
	want(t, b2.Do("GET", "/api/tenants/"+other, nil), 200, "")
	base := c.Count("GetItem") // the session read and the other page's one last-suspension read
	c.Reset()
	r := b2.Do("GET", "/api/tenants/"+tid, nil)
	want(t, r, 200, "")
	var tp struct {
		Last struct{ Reason, Username string } `json:"lastSuspension"`
	}
	if err := json.Unmarshal(r.Body, &tp); err != nil || tp.Last.Reason != "chargeback" || tp.Last.Username != "ada" {
		t.Fatalf("page: %s %v", r.Body, err)
	}
	if got := c.Count("GetItem"); got != base || c.Count("Query") != 0 {
		t.Fatalf("GetItem %d (want %d), Query %d (want 0)", got, base, c.Count("Query"))
	}
}

// Why: a refused suspension is not a suspension; the page must not show a reason for one that never happened.
func TestRefusedSuspendWritesNoLastSuspension(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	want(t, b.Do("POST", "/api/tenants/"+tid+"/suspend", map[string]string{"reason": " "}, tokHeader, b.StepUp("tenant-suspend", tid)), 400, "invalid_reason")
	v, err := h.Store().LastSuspension(context.Background(), "tenant-suspend", tid)
	if err != nil || v != nil {
		t.Fatalf("item = %+v, %v; want none", v, err)
	}
	if r := b.Do("GET", "/api/tenants/"+tid, nil); strings.Contains(string(r.Body), "lastSuspension") {
		t.Fatalf("page: %s", r.Body)
	}
}

// hookTransport runs before for every request, then sends it on.
type hookTransport struct {
	next   http.RoundTripper
	before func(*http.Request)
}

func (h hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.before(r)
	return h.next.RoundTrip(r)
}

// Why: the four reads of the tenant page are independent; a sequential page costs the sum of them. A barrier proves overlap without a time budget: each read waits for the other three to have started.
func TestTenantPageBranchesOverlap(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})

	var arrived atomic.Int32
	var missed atomic.Int32
	all := make(chan struct{})
	meet := func() {
		if arrived.Add(1) == 4 {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(2 * time.Second):
			missed.Add(1)
		}
	}
	d := h.Deps
	hc := *h.AuthGate.HTTP
	hc.Transport = hookTransport{hc.Transport, func(r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/owners/") || strings.HasSuffix(r.URL.Path, "/api/clients") {
			meet()
		}
	}}
	d.AuthGate = &authgate.Client{BaseURL: h.AuthGateURL, ClientKey: h.ClientKey, AdminKey: consoletest.AdminKey, HTTP: &hc}
	pc := *h.Deps.Portal.HTTP
	pc.Transport = hookTransport{pc.Transport, func(r *http.Request) {
		if r.URL.Path == "/api/operator/tenants/"+tid {
			meet()
		}
	}}
	pcl := *h.Deps.Portal
	pcl.HTTP = &pc
	d.Portal = &pcl
	b2 := h.BrowserFor(console.NewWithLastSuspension(d, func(context.Context, string, string) error { meet(); return nil }))
	b2.SetCookie(b.CookieValue())
	want(t, b2.Do("GET", "/api/tenants/"+tid, nil), 200, "")
	if missed.Load() != 0 || arrived.Load() != 4 {
		t.Fatalf("the reads did not run at the same time: %d arrived, %d timed out", arrived.Load(), missed.Load())
	}
}

// Why: which read fails first must not change the answer; the Portal's error wins, as it did when the reads ran in turn.
func TestTenantPageErrorPrecedence(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	tid := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Acme"})
	d := h.Deps
	hc := *h.AuthGate.HTTP
	hc.Transport = failOwners{hc.Transport}
	d.AuthGate = &authgate.Client{BaseURL: h.AuthGateURL, ClientKey: h.ClientKey, AdminKey: consoletest.AdminKey, HTTP: &hc}
	b2 := h.BrowserFor(console.New(d))
	b2.SetCookie(b.CookieValue())
	want(t, b2.Do("GET", "/api/tenants/"+tid, nil), 502, "")
	h.Portal.SetDown(true)
	want(t, b2.Do("GET", "/api/tenants/"+tid, nil), 502, "portal_unavailable")
}

// Why: a page of 50 tenants must cost AuthGate one request, not fifty; and the counts must land on the right rows.
func TestTenantListOneOwnersCall(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	var ids []string
	for i := range 50 {
		ids = append(ids, h.Portal.AddTenant(consoletest.FakeTenant{Name: "T" + strconv.Itoa(i)}))
	}
	if _, err := h.AuthGate.SetClientQuota(context.Background(), ids[7], 9); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	d := h.Deps
	hc := *h.AuthGate.HTTP
	hc.Transport = hookTransport{hc.Transport, func(r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/owners") {
			mu.Lock()
			calls = append(calls, strings.TrimPrefix(r.URL.Path, "/admin")+"?"+r.URL.Query().Encode()[:4])
			mu.Unlock()
		}
	}}
	d.AuthGate = &authgate.Client{BaseURL: h.AuthGateURL, ClientKey: h.ClientKey, AdminKey: consoletest.AdminKey, HTTP: &hc}
	b2 := h.BrowserFor(console.New(d))
	b2.SetCookie(b.CookieValue())
	r := b2.Do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	if len(calls) != 1 || calls[0] != "/api/owners?ids=" {
		t.Fatalf("owner calls: %q", calls)
	}
	var page struct {
		Tenants []struct {
			TenantID    string `json:"tenantId"`
			ClientQuota *int   `json:"clientQuota"`
		} `json:"tenants"`
	}
	if err := json.Unmarshal(r.Body, &page); err != nil || len(page.Tenants) != 50 {
		t.Fatalf("page: %v, %d rows", err, len(page.Tenants))
	}
	for _, row := range page.Tenants {
		if row.ClientQuota == nil {
			t.Fatalf("row %s has no quota", row.TenantID)
		}
		if (row.TenantID == ids[7]) != (*row.ClientQuota == 9) {
			t.Fatalf("row %s has quota %d", row.TenantID, *row.ClientQuota)
		}
	}
}

// ownersCallsDeps returns the Console deps with an AuthGate client that records every batched owners call.
func ownersCallsDeps(h *consoletest.Harness, calls *[]string, mu *sync.Mutex) console.Deps {
	d := h.Deps
	hc := *h.AuthGate.HTTP
	hc.Transport = hookTransport{hc.Transport, func(r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/owners") {
			mu.Lock()
			*calls = append(*calls, r.URL.Query().Get("ids"))
			mu.Unlock()
		}
	}}
	d.AuthGate = &authgate.Client{BaseURL: h.AuthGateURL, ClientKey: h.ClientKey, AdminKey: consoletest.AdminKey, HTTP: &hc}
	return d
}

// Why: one id that has the ULID shape but fails the service's strict parse must not turn the batch into a 400 and strip every row of its counts.
func TestTenantListOddIDKeepsOtherCounts(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	odd := "8" + strings.Repeat("0", 25) // matches clientIDRE, but ulid.ParseStrict refuses a first character above 7
	h.Portal.AddTenant(consoletest.FakeTenant{TenantID: odd, Name: "Odd"})
	good := h.Portal.AddTenant(consoletest.FakeTenant{Name: "Good"})
	var mu sync.Mutex
	var calls []string
	b2 := h.BrowserFor(console.New(ownersCallsDeps(h, &calls, &mu)))
	b2.SetCookie(b.CookieValue())
	r := b2.Do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	var page struct {
		Tenants []struct {
			TenantID    string `json:"tenantId"`
			ClientQuota *int   `json:"clientQuota"`
		} `json:"tenants"`
	}
	if err := json.Unmarshal(r.Body, &page); err != nil || len(page.Tenants) != 2 {
		t.Fatalf("page: %v %s", err, r.Body)
	}
	for _, row := range page.Tenants {
		if (row.TenantID == good) != (row.ClientQuota != nil) {
			t.Fatalf("row %s: quota %v", row.TenantID, row.ClientQuota)
		}
	}
	if len(calls) != 1 || strings.Contains(calls[0], odd) {
		t.Fatalf("owner calls: %q", calls)
	}
}

// Why: the owners route takes at most 50 ids; a bigger page has to be split, not refused.
func TestTenantListSplitsOwnersCalls(t *testing.T) {
	h := consoletest.New(t)
	b, _ := fullAdmin(t, h, "ada", console.RoleAdmin)
	for i := range 51 {
		h.Portal.AddTenant(consoletest.FakeTenant{Name: "T" + strconv.Itoa(i)})
	}
	var mu sync.Mutex
	var calls []string
	b2 := h.BrowserFor(console.New(ownersCallsDeps(h, &calls, &mu)))
	b2.SetCookie(b.CookieValue())
	r := b2.Do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	if len(calls) != 2 {
		t.Fatalf("owner calls: %d", len(calls))
	}
	if n := strings.Count(string(r.Body), "clientQuota"); n != 51 {
		t.Fatalf("rows with counts: %d", n)
	}
}
