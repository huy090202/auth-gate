package portal

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/huy090202/auth-gate/internal/platform/authgate"
	"github.com/huy090202/auth-gate/internal/platform/avatar"
	"github.com/huy090202/auth-gate/internal/platform/password"
	"github.com/huy090202/auth-gate/internal/platform/ratelimit"
	"github.com/huy090202/auth-gate/internal/platform/viewerip"
	"github.com/huy090202/auth-gate/internal/platform/webapi"
	"github.com/huy090202/auth-gate/internal/platform/websession"
	"github.com/huy090202/auth-gate/internal/portal/hibp"
	"github.com/huy090202/auth-gate/internal/portal/mail"
	"github.com/huy090202/auth-gate/internal/portal/turnstile"
)

// Deps is what the handlers need from outside.
type Deps struct {
	Config    Config
	DB        *dynamodb.Client
	Limiter   *ratelimit.Limiter
	AuthGate  *authgate.Client
	Tokens    *authgate.Verifier
	Mail      mail.Sender
	Turnstile turnstile.Verifier
	Passwords hibp.Checker
	Avatars   avatar.Store
	Now       func() time.Time
	// Sleep waits for d or until ctx ends; nil waits on a real timer. Tests inject a recorder.
	Sleep func(ctx context.Context, d time.Duration)
}

// App holds the dependencies of the handlers.
type App struct {
	Deps
	Store *Store
	// newToken makes an email token and its hash; tests replace it.
	newToken func() (token, hash string, err error)
	// verifyPassword is password.Verify; a field so a test can count the calls.
	verifyPassword func(password, stored string) bool
	// resumeBudget is how long a workspace list spends finishing a pending
	// organisation deletion; a test shortens it.
	resumeBudget time.Duration

	// The store calls the independent-read paths overlap; fields so a test can
	// slow or count them. newApp sets each to the Store's method.
	getMembership      func(ctx context.Context, tenantID, userID string) (Membership, error)
	getTenant          func(ctx context.Context, tenantID string) (Tenant, error)
	resetLoginFailures func(ctx context.Context, userID string) error
	clearFail          func(ctx context.Context, scope, key string) error
	setLastSignIn      func(ctx context.Context, userID string, at time.Time) error
}

// resumeDeletionBudget is the time a workspace list gives a pending deletion
// before it moves on; the next visit continues.
const resumeDeletionBudget = 2 * time.Second

// New returns the Portal's HTTP handler.
func New(d Deps) http.Handler { return newApp(d).handler() }

func newApp(d Deps) *App {
	st := &Store{DB: d.DB, Table: d.Config.Table, Now: d.Now}
	return &App{
		Deps: d, Store: st, newToken: websession.NewToken, verifyPassword: password.Verify, resumeBudget: resumeDeletionBudget,
		getMembership: st.GetMembership, getTenant: st.GetTenant,
		resetLoginFailures: st.ResetLoginFailures, clearFail: st.ClearFail, setLastSignIn: st.SetLastSignIn,
	}
}

// handler is the mux every route of the Portal registers on. Later tasks add
// their route groups before the "/api/" catch-all.
func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	a.mountSignup(mux)
	a.mountReset(mux)
	a.mountAuth(mux)
	a.mountMe(mux)
	a.mountProfile(mux)
	a.mountStepUp(mux)
	a.mountTenants(mux)
	a.mountOrgs(mux)
	a.mountOrgDelete(mux)
	a.mountInvites(mux)
	a.mountClients(mux)
	a.mountOperator(mux)
	mux.HandleFunc("/api/", notFound)
	return webapi.NoStore(webapi.RequireJSON(mux))
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	webapi.WriteErr(w, &webapi.Error{Status: http.StatusNotFound, Code: "not_found"})
}

// clientIP is the viewer address CloudFront sets. When it is missing the caller
// is "unknown", so a gap never lifts a limit and no caller-controlled header
// picks a key. In Dev there is no CloudFront, so the socket address is used.
func (a *App) clientIP(r *http.Request) (ip string, ok bool) {
	if a.Config.Dev {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			return host, true
		}
		return "unknown", false
	}
	if ip := viewerip.FromHeader(r.Header); ip != "" {
		return ip, true
	}
	return "unknown", false
}
