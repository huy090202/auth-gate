package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/huy090202/auth-gate/internal/platform/webapi"
)

var errOwnClient = &webapi.Error{Status: http.StatusConflict, Code: "own_client_protected"}

// clientIDRE is the form id.New gives every client: a 26-character ULID in
// upper-case Crockford base 32.
var clientIDRE = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)

// clientID returns the {id} of the route, or 404 when it cannot be a client's.
// An id is any path segment, and whatever sits between the browser and AuthGate
// may decode percent-encoding once more, so a segment that is not a plain id
// never goes into an AuthGate path, and never reaches a guard.
func clientID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !clientIDRE.MatchString(id) {
		return "", &webapi.Error{Status: http.StatusNotFound, Code: "not_found"}
	}
	return id, nil
}

// subjectID returns the {subjectId} of the route. Subjects are the callers' own
// ids, so AuthGate's rule (1 to 256 bytes) stands, minus what could change a path:
// no '/', '?', '#', '%', control character, and not a dot segment.
func subjectID(r *http.Request) (string, error) {
	v := r.PathValue("subjectId")
	if !webapi.ValidSubject(v) {
		return "", &webapi.Error{Status: http.StatusBadRequest, Code: "invalid_id"}
	}
	return v, nil
}

// clientRoutes serves /api/clients/* and /api/audit for a full session. The
// catch-all patterns keep the answer to a session at the wrong stage, and to a
// path that is not a route, what they were before the routes existed.
func (a *App) clientRoutes(mux *http.ServeMux) {
	full := a.session(StageFull)
	mux.Handle("GET /api/clients", full(webapi.HandlerFunc(a.listClients)))
	mux.Handle("GET /api/clients/{id}", full(webapi.HandlerFunc(a.getClient)))
	mux.Handle("POST /api/clients", a.audited("create-client", full(webapi.HandlerFunc(a.createClient))))
	mux.Handle("PATCH /api/clients/{id}", a.audited("update-client", full(webapi.HandlerFunc(a.updateClient))))
	mux.Handle("POST /api/clients/{id}/keys", a.audited("rotate-key", full(a.clientWrite("rotate-key", http.StatusCreated,
		func(ctx context.Context, a *App, id string) (json.RawMessage, error) {
			return a.AuthGate.RotateKey(ctx, id)
		}))))
	mux.Handle("DELETE /api/clients/{id}/keys/previous", a.audited("revoke-previous-keys", full(a.clientWrite("revoke-previous-keys", http.StatusOK,
		func(ctx context.Context, a *App, id string) (json.RawMessage, error) {
			raw, err := a.AuthGate.RevokePreviousKeys(ctx, id)
			var out struct {
				Revoked int `json:"revoked"`
			}
			if err == nil && json.Unmarshal(raw, &out) == nil {
				setAuditDetail(ctx, "revoked", strconv.Itoa(out.Revoked))
			}
			return raw, err
		}))))
	mux.Handle("POST /api/clients/{id}/disable", a.audited("disable-client", full(a.clientWrite("disable-client", http.StatusOK,
		func(ctx context.Context, a *App, id string) (json.RawMessage, error) {
			return a.AuthGate.DisableClient(ctx, id)
		}))))
	mux.Handle("DELETE /api/clients/{id}", a.audited("delete-client", full(a.clientWrite("delete-client", http.StatusNoContent,
		func(ctx context.Context, a *App, id string) (json.RawMessage, error) {
			return nil, a.AuthGate.DeleteClient(ctx, id)
		}))))
	mux.Handle("POST /api/clients/{id}/enable", a.audited("enable-client", full(webapi.HandlerFunc(a.enableClient))))
	mux.Handle("DELETE /api/clients/{id}/subjects/{subjectId}", a.audited("purge-subject", full(webapi.HandlerFunc(a.purgeSubject))))
	mux.Handle("GET /api/audit", full(webapi.HandlerFunc(a.listAudit)))
	// Not routes yet, or other methods on the routes above: they answer by stage, then 404.
	for _, p := range []string{"/api/clients", "/api/clients/", "/api/audit"} {
		mux.Handle(p, full(http.HandlerFunc(notFound)))
	}
}

// isOwnClient says whether id is a client the Console must never change: its own and
// the Portal's. An empty configured id (the Portal's, in Dev) never matches.
func (a *App) isOwnClient(id string) bool {
	return id != "" && (id == a.Config.AuthGateClientID || id == a.Config.PortalClientID)
}

// listClients is one page of clients. With ?owner=<tenant id> it is that tenant's
// clients; any other owner is 400 (the operator's own clients are filtered by the SPA).
func (a *App) listClients(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var raw json.RawMessage
	var err error
	if q.Has("owner") {
		owner := q.Get("owner")
		if !clientIDRE.MatchString(owner) {
			return &webapi.Error{Status: http.StatusBadRequest, Code: "invalid_owner"}
		}
		raw, err = a.AuthGate.ListClientsOwned(r.Context(), owner, q.Get("cursor"))
	} else {
		raw, err = a.AuthGate.ListClients(r.Context(), q.Get("cursor"))
	}
	if err != nil {
		return webapi.AuthGateError(err)
	}
	webapi.WriteRaw(w, http.StatusOK, raw)
	return nil
}

func (a *App) getClient(w http.ResponseWriter, r *http.Request) error {
	id, err := clientID(r)
	if err != nil {
		return err
	}
	raw, err := a.AuthGate.GetClient(r.Context(), id)
	if err != nil {
		return webapi.AuthGateError(err)
	}
	if a.isOwnClient(id) {
		// Tell the SPA up front, so it shows the client read-only instead of learning from a refused write.
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil {
			m["ownClient"] = json.RawMessage("true")
			if marked, err := json.Marshal(m); err == nil {
				raw = marked
			}
		}
	}
	webapi.WriteRaw(w, http.StatusOK, raw)
	return nil
}

type pinPolicyBody struct {
	Length      int `json:"length"`
	MaxAttempts int `json:"maxAttempts"`
	LockoutSec  int `json:"lockoutSec"`
}

type rateLimitBody struct {
	Burst     int     `json:"burst"`
	PerSecond float64 `json:"perSecond"`
}

// createClient registers a client. Only the fields AuthGate's create takes are
// passed on, under their own names. The answer carries the key, once.
func (a *App) createClient(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name    string   `json:"name"`
		RPID    string   `json:"rpId"`
		Origins []string `json:"origins"`
		// RelatedOrigins is passed on only when typed, so AuthGate's own default applies otherwise.
		RelatedOrigins []string       `json:"relatedOrigins,omitempty"`
		PinPolicy      *pinPolicyBody `json:"pinPolicy"`
		TokenTTLSec    *int           `json:"tokenTtlSec"`
	}
	if err := webapi.DecodeBody(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	raw, err := a.AuthGate.CreateClient(r.Context(), body)
	if err != nil {
		return webapi.AuthGateError(err)
	}
	// What was typed is recorded only now that AuthGate has accepted it.
	setAuditDetail(ctx, "name", in.Name)
	setAuditDetail(ctx, "rpId", in.RPID)
	setAuditDetail(ctx, "origins", strings.Join(in.Origins, ","))
	if len(in.RelatedOrigins) > 0 {
		setAuditDetail(ctx, "relatedOrigins", strings.Join(in.RelatedOrigins, ","))
	}
	var out struct {
		ClientID string `json:"clientId"`
	}
	_ = json.Unmarshal(raw, &out)
	setAuditTarget(r.Context(), out.ClientID)
	webapi.WriteRaw(w, http.StatusCreated, raw)
	return nil
}

// updateClient patches a client. The body is decoded the way AuthGate decodes
// it (case-insensitive keys included) and only the decoded fields are passed on
// under their canonical names, so what asks for a step-up is what AuthGate would
// apply, not what the raw keys look like. Origins, related origins, PIN policy and
// token lifetime need a step-up; a rename alone needs no token. rpId is
// passed on as it came so AuthGate refuses it.
func (a *App) updateClient(w http.ResponseWriter, r *http.Request) error {
	x, _ := sessionFrom(r.Context())
	id, err := clientID(r)
	if err != nil {
		return err
	}
	setAuditTarget(r.Context(), id)
	var in struct {
		Name           *string         `json:"name"`
		Origins        []string        `json:"origins"`
		RelatedOrigins []string        `json:"relatedOrigins"`
		PinPolicy      *pinPolicyBody  `json:"pinPolicy"`
		TokenTTLSec    *int            `json:"tokenTtlSec"`
		RateLimit      *rateLimitBody  `json:"rateLimit"`
		RPID           json.RawMessage `json:"rpId"`
	}
	if err := webapi.DecodeBody(r, &in); err != nil {
		return err
	}
	out := map[string]any{}
	var fields []string
	ctx := r.Context()
	values := map[string]string{} // recorded once AuthGate has accepted the patch
	if in.Name != nil {
		out["name"] = in.Name
		fields = append(fields, "name")
		values["name"] = *in.Name
	}
	sensitive := false
	set := func(k string, v any) {
		out[k], sensitive = v, true
		fields = append(fields, k)
	}
	// The detail names what was asked to change and the new values; the old ones are not read.
	if in.Origins != nil {
		set("origins", in.Origins)
		values["origins"] = strings.Join(in.Origins, ",")
	}
	if in.RelatedOrigins != nil {
		set("relatedOrigins", in.RelatedOrigins)
		values["relatedOrigins"] = strings.Join(in.RelatedOrigins, ",")
	}
	if in.PinPolicy != nil {
		set("pinPolicy", in.PinPolicy)
		values["pinPolicy"] = fmt.Sprintf("length=%d,maxAttempts=%d,lockoutSec=%d", in.PinPolicy.Length, in.PinPolicy.MaxAttempts, in.PinPolicy.LockoutSec)
	}
	if in.TokenTTLSec != nil {
		set("tokenTtlSec", in.TokenTTLSec)
		values["tokenTtlSec"] = strconv.Itoa(*in.TokenTTLSec)
	}
	if in.RateLimit != nil {
		set("rateLimit", in.RateLimit)
		values["rateLimit"] = fmt.Sprintf("burst=%d,perSecond=%g", in.RateLimit.Burst, in.RateLimit.PerSecond)
	}
	if in.RPID != nil {
		set("rpId", in.RPID)
	}
	if len(fields) > 0 {
		setAuditDetail(ctx, "fields", strings.Join(fields, ","))
	}
	var tok *stepUp
	if sensitive {
		var err error
		if tok, err = a.checkStepUp(r, x, "update-client", id); err != nil {
			return err
		}
	}
	if a.isOwnClient(id) {
		return errOwnClient
	}
	body, err := json.Marshal(out)
	if err != nil {
		return err
	}
	if err := a.spendStepUp(r, tok); err != nil {
		return err
	}
	raw, err := a.AuthGate.UpdateClient(r.Context(), id, body)
	if err != nil {
		return webapi.AuthGateError(err)
	}
	for k, v := range values {
		setAuditDetail(ctx, k, v)
	}
	webapi.WriteRaw(w, http.StatusOK, raw)
	return nil
}

// clientWrite is a step-up action on a client other than the Console's own: the
// token is checked first, the own-client guard next, and the token spent only
// when the call is about to go out. An answer that carries a key is no-store like
// every /api answer.
func (a *App) clientWrite(action string, status int, call func(context.Context, *App, string) (json.RawMessage, error)) webapi.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := clientID(r)
		if err != nil {
			return err
		}
		setAuditTarget(r.Context(), id)
		x, _ := sessionFrom(r.Context())
		tok, err := a.checkStepUp(r, x, action, id)
		if err != nil {
			return err
		}
		if a.isOwnClient(id) {
			return errOwnClient
		}
		if err := a.spendStepUp(r, tok); err != nil {
			return err
		}
		raw, err := call(r.Context(), a, id)
		if err != nil {
			return webapi.AuthGateError(err)
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return nil
		}
		webapi.WriteRaw(w, status, raw)
		return nil
	}
}

func (a *App) enableClient(w http.ResponseWriter, r *http.Request) error {
	id, err := clientID(r)
	if err != nil {
		return err
	}
	setAuditTarget(r.Context(), id)
	raw, err := a.AuthGate.EnableClient(r.Context(), id)
	if err != nil {
		return webapi.AuthGateError(err)
	}
	webapi.WriteRaw(w, http.StatusOK, raw)
	return nil
}

func (a *App) purgeSubject(w http.ResponseWriter, r *http.Request) error {
	id, err := clientID(r)
	if err != nil {
		return err
	}
	subject, err := subjectID(r)
	if err != nil {
		return err
	}
	setAuditTarget(r.Context(), id+"/"+subject)
	x, _ := sessionFrom(r.Context())
	tok, err := a.checkStepUp(r, x, "purge-subject", id+"/"+subject)
	if err != nil {
		return err
	}
	if a.isOwnClient(id) {
		return errOwnClient
	}
	if err := a.spendStepUp(r, tok); err != nil {
		return err
	}
	if err := a.AuthGate.PurgeSubject(r.Context(), id, subject); err != nil {
		return webapi.AuthGateError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
