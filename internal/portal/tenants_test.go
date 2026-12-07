package portal

import (
	"encoding/json"
	"testing"
)

// Why: the workspace list read each tenant in turn; one Query and one batch must serve it, in the
// same order as before.
func TestListTenantsOneBatch(t *testing.T) {
	e := newAuthEnv(t)
	u := e.user(t, "many@x.com", goodPW)
	e.withPIN(t, u, pin1)
	for _, name := range []string{"Zed", "alpha", "Mid"} {
		tn := mkOrg(t, e.a.Store, u)
		if err := e.a.Store.RenameOrg(t.Context(), tn.ID, name); err != nil {
			t.Fatal(err)
		}
	}
	b := e.fullSession(t, u, "10.0.0.1")
	c := e.countPortal(t)
	r := b.do("GET", "/api/tenants", nil)
	want(t, r, 200, "")
	var body struct {
		Tenants []struct{ Name, Kind string } `json:"tenants"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil || len(body.Tenants) != 4 {
		t.Fatalf("body = %s (%v)", r.Body, err)
	}
	got := ""
	for _, v := range body.Tenants[1:] {
		got += v.Name + ","
	}
	if body.Tenants[0].Kind != KindPersonal || got != "alpha,Mid,Zed," {
		t.Fatalf("order = %s", r.Body)
	}
	if c.Count("BatchGetItem") != 1 || c.Count("Query") != 1 {
		t.Fatalf("batch %d, query %d, want 1 each (total %d)", c.Count("BatchGetItem"), c.Count("Query"), c.Total())
	}
}
