package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/descope/virtualwebauthn"
	"golang.org/x/sync/errgroup"

	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/auth/pin"
	"github.com/huy090202/auth-gate/internal/testapi"
)

const (
	kindPINOK    = "pin_ok"
	kindPINWrong = "pin_wrong"
	kindPasskey  = "passkey"
	kindRecovery = "recovery"
	kindFactors  = "factors"

	routeBegin   = "begin"   // POST /api/challenges
	routeVerify  = "verify"  // POST /api/challenges/{id}/verify
	routeFactors = "factors" // GET /api/factors/{subjectId}

	rpID    = "loadtest.local"
	origin  = "https://loadtest.local"
	purpose = "loadtest"

	seedConcurrency = 8
	cleanupTimeout  = 2 * time.Minute
	requestTimeout  = 30 * time.Second // above the ramp's 5 s p99 stop, so slow answers are timed, not cut off

	rampStep       = 5
	rampMinute     = time.Minute
	rampErrorShare = 0.05
	rampMaxP99ms   = 5000

	maxNotes = 10 // unexpected answers printed per run; the rest are only counted
)

// mix is the verification kinds and their shares of the starts, out of 100.
var mix = []struct {
	kind   string
	weight int
}{
	{kindPINOK, 75},
	{kindPINWrong, 5},
	{kindPasskey, 12},
	{kindRecovery, 3},
	{kindFactors, 5},
}

// Clock is the time source the driver runs on; tests replace it.
type Clock interface {
	Now() time.Time
	NewTicker(d time.Duration) Ticker
}

// Ticker is the part of time.Ticker the driver uses.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type realClock struct{}

type realTicker struct{ *time.Ticker }

func (realClock) Now() time.Time                   { return time.Now() }
func (realClock) NewTicker(d time.Duration) Ticker { return realTicker{time.NewTicker(d)} }
func (t realTicker) C() <-chan time.Time           { return t.Ticker.C }

// Deps is what the driver runs with: the admin key, the HTTP client (nil keeps
// testapi's own), the clock and the output streams.
type Deps struct {
	AdminKey       string
	HTTP           *http.Client
	Clock          Clock
	Stdout, Stderr io.Writer
}

// rateRun is one rate's results, as written to -out.
type rateRun struct {
	Rate      int       `json:"rate"`
	Summaries []Summary `json:"summaries"`
}

type driver struct {
	cfg  Config
	deps Deps
	api  *testapi.Client
	rp   virtualwebauthn.RelyingParty
	auth virtualwebauthn.Authenticator

	// clientID and key are never printed.
	clientID, key string

	started int64 // verifications started this run, dropped ones included
	notes   atomic.Int32
}

// run is the whole command: it returns the exit code, 2 for a bad command
// line or a cap, 1 for a failed or interrupted run.
func run(ctx context.Context, args []string, deps Deps) int {
	cfg, err := parseConfig(args, deps.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		sayln(deps.Stderr, "loadtest:", err)
		return 2
	}
	if deps.AdminKey == "" {
		sayln(deps.Stderr, "loadtest: $ADMIN_KEY is required")
		return 2
	}
	api, err := testapi.New(cfg.BaseURL, requestTimeout)
	if err != nil {
		sayln(deps.Stderr, "loadtest:", err)
		return 2
	}
	if deps.HTTP != nil {
		api.HTTP = deps.HTTP
	}
	d := &driver{
		cfg:  cfg,
		deps: deps,
		api:  api,
		rp:   virtualwebauthn.RelyingParty{Name: "loadtest", ID: rpID, Origin: origin},
		auth: virtualwebauthn.NewAuthenticator(),
	}
	if cfg.Cleanup {
		return d.cleanupMode(ctx)
	}
	return d.loadTest(ctx)
}

func (d *driver) fail(what string, err error) {
	sayln(d.deps.Stderr, "FAIL", what+":", err)
}

// loadTest is one run: set up, seed, the fixed rates, the ramp, the report.
// Cleanup runs in a defer once the client exists, on every return path.
func (d *driver) loadTest(ctx context.Context) (code int) {
	var created struct{ ClientID, AccessKey string }
	if err := d.call(ctx, "create client", http.MethodPost, "/api/clients", d.deps.AdminKey, map[string]any{
		"name": fmt.Sprintf("loadtest-%d", d.deps.Clock.Now().Unix()), "rpId": rpID, "origins": []string{origin},
	}, http.StatusCreated, &created); err != nil {
		d.fail("set up", err)
		return 1
	}
	d.clientID, d.key = created.ClientID, created.AccessKey
	sayln(d.deps.Stdout, "ok client created")

	subjects := newSubjects(d.cfg.Subjects)
	defer func() {
		if !d.cleanUp(subjects) && code == 0 {
			code = 1
		}
	}()

	if err := d.call(ctx, "patch client", http.MethodPatch, "/api/clients/"+url.PathEscape(d.clientID), d.deps.AdminKey, map[string]any{
		"rateLimit": map[string]any{"burst": 10000, "perSecond": 5000},
		"pinPolicy": map[string]any{"maxAttempts": 10},
	}, http.StatusOK, nil); err != nil {
		d.fail("set up", err)
		return 1
	}
	if err := d.seed(ctx, subjects); err != nil {
		d.fail("seed", err)
		return 1
	}
	say(d.deps.Stdout, "ok %d subjects seeded\n", len(subjects))

	pool := NewPool(subjects, mrand.New(mrand.NewPCG(mrand.Uint64(), mrand.Uint64()))) //nolint:gosec // G404: subject pick order, not a security value
	runs := d.measure(ctx, pool)
	if err := d.writeReport(runs); err != nil {
		d.fail("report", err)
		return 1
	}
	if ctx.Err() != nil {
		sayln(d.deps.Stderr, "interrupted")
		return 1
	}
	return 0
}

// newSubjects returns n subjects with ids and PINs, before any is enrolled, so
// cleanup purges every one a cancelled seed may have touched.
func newSubjects(n int) []Subject {
	subjects := make([]Subject, n)
	for i := range subjects {
		subjects[i] = Subject{ID: "lt-" + testapi.RandHex(6), PIN: newPIN()}
	}
	return subjects
}

// newPIN returns a random PIN the default policy accepts.
func newPIN() string {
	policy := client.DefaultPinPolicy()
	for {
		var b strings.Builder
		for range policy.Length {
			n, err := rand.Int(rand.Reader, big.NewInt(10))
			if err != nil {
				panic(err) // crypto/rand does not fail on supported platforms
			}
			b.WriteByte("0123456789"[n.Int64()])
		}
		if p := b.String(); pin.Validate(p, policy) == nil {
			return p
		}
	}
}

// wrongPIN returns a PIN of the same length that differs from p.
func wrongPIN(p string) string {
	b := []byte(p)
	b[len(b)-1] = '0' + (b[len(b)-1]-'0'+1)%10
	return string(b)
}

// seed enrolls every subject, at most seedConcurrency at a time: a PIN for
// all, a passkey for i%10 < 3, recovery codes for 3 <= i%10 < 6.
func (d *driver) seed(ctx context.Context, subjects []Subject) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(seedConcurrency)
	for i := range subjects {
		g.Go(func() error { return d.seedOne(gctx, i, &subjects[i]) })
	}
	return g.Wait()
}

func (d *driver) seedOne(ctx context.Context, i int, s *Subject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.call(ctx, "enroll pin", http.MethodPost, "/api/factors/pin", d.key, map[string]any{
		"subjectId": s.ID, "pin": s.PIN,
	}, http.StatusCreated, nil); err != nil {
		return err
	}
	switch {
	case i%10 < 3:
		return d.enrollPasskey(ctx, s)
	case i%10 < 6:
		return d.newRecoveryCodes(ctx, s)
	}
	return nil
}

// enrollPasskey registers a virtual passkey the way cmd/smoke does.
func (d *driver) enrollPasskey(ctx context.Context, s *Subject) error {
	var reg struct {
		RegistrationID string          `json:"registrationId"`
		PublicKey      json.RawMessage `json:"publicKey"`
	}
	if err := d.call(ctx, "begin registration", http.MethodPost, "/api/webauthn/registrations", d.key, map[string]any{
		"subjectId": s.ID, "displayName": "Load test",
	}, http.StatusCreated, &reg); err != nil {
		return err
	}
	ao, err := virtualwebauthn.ParseAttestationOptions(string(reg.PublicKey))
	if err != nil {
		return fmt.Errorf("parse creation options: %w", err)
	}
	if ao.RelyingPartyID != rpID {
		return fmt.Errorf("begin registration: rp.id = %q, want %q", ao.RelyingPartyID, rpID)
	}
	cred := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	attestation := virtualwebauthn.CreateAttestationResponse(d.rp, d.auth, cred, *ao)
	if err := d.call(ctx, "finish registration", http.MethodPost, "/api/webauthn/registrations/"+url.PathEscape(reg.RegistrationID), d.key, map[string]any{
		"credential": json.RawMessage(attestation),
	}, http.StatusCreated, nil); err != nil {
		return err
	}
	s.HasPasskey, s.Cred = true, &cred
	return nil
}

// newRecoveryCodes generates a fresh set of codes, replacing any earlier one.
func (d *driver) newRecoveryCodes(ctx context.Context, s *Subject) error {
	var gen struct {
		Codes []string `json:"codes"`
	}
	if err := d.call(ctx, "generate recovery codes", http.MethodPost, "/api/factors/recovery-codes", d.key, map[string]any{
		"subjectId": s.ID,
	}, http.StatusCreated, &gen); err != nil {
		return err
	}
	s.Codes, s.RecoveryLeft = gen.Codes, len(gen.Codes)
	return nil
}

// measure runs the fixed rates, then the ramp, printing each rate's table.
func (d *driver) measure(ctx context.Context, pool *Pool) []rateRun {
	var runs []rateRun
	runOne := func(rate int, dur time.Duration) []Sample {
		samples, dropped := d.step(ctx, pool, rate, dur)
		r := rateRun{Rate: rate, Summaries: Summarise(samples, dropped)}
		runs = append(runs, r)
		d.printTable(r)
		return samples
	}
	for _, rate := range d.cfg.Rates {
		runOne(rate, d.cfg.Step)
		if ctx.Err() != nil {
			return runs
		}
	}
	if !d.cfg.Ramp {
		return runs
	}
	for rate := d.cfg.Rates[len(d.cfg.Rates)-1] + rampStep; ; rate += rampStep {
		if rate > d.cfg.MaxRate {
			say(d.deps.Stdout, "ramp stop: rate %d would pass -max-rate %d\n", rate, d.cfg.MaxRate)
			return runs
		}
		if n := starts(rate, rampMinute); d.started+n > d.cfg.MaxRequests {
			say(d.deps.Stdout, "ramp stop: rate %d would pass -max-requests %d\n", rate, d.cfg.MaxRequests)
			return runs
		}
		samples := runOne(rate, rampMinute)
		if ctx.Err() != nil {
			return runs
		}
		if reason := rampStop(samples); reason != "" {
			say(d.deps.Stdout, "ramp stop at rate %d: %s\n", rate, reason)
			return runs
		}
	}
}

// rampStop says why a ramp minute's samples end the ramp, or "" to go on.
func rampStop(samples []Sample) string {
	var failed int
	var verify []int64
	for _, s := range samples {
		if s.Status == http.StatusTooManyRequests || s.Status >= 500 {
			failed++
		}
		if s.Route == routeVerify {
			verify = append(verify, s.Dur.Milliseconds())
		}
	}
	if len(samples) > 0 && float64(failed)/float64(len(samples)) > rampErrorShare {
		return fmt.Sprintf("5xx and 429 are %d of %d answers", failed, len(samples))
	}
	slices.Sort(verify)
	if p99 := nearestRank(verify, 99); p99 > rampMaxP99ms {
		return fmt.Sprintf("verify p99 is %d ms", p99)
	}
	return ""
}

// recorder collects one rate's samples and drops from concurrent verifications.
type recorder struct {
	mu      sync.Mutex
	samples []Sample
	dropped map[string]int
}

func (r *recorder) add(s Sample) {
	r.mu.Lock()
	r.samples = append(r.samples, s)
	r.mu.Unlock()
}

// step starts one verification every 1/rate seconds for dur, each in its own
// goroutine, then waits for the last to finish.
func (d *driver) step(ctx context.Context, pool *Pool, rate int, dur time.Duration) ([]Sample, map[string]int) {
	rec := &recorder{dropped: map[string]int{}}
	ticker := d.deps.Clock.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()
	var wg sync.WaitGroup
	for range starts(rate, dur) {
		select {
		case <-ctx.Done():
		case <-ticker.C():
		}
		if ctx.Err() != nil {
			break
		}
		d.started++
		kind := pickKind()
		s, ok := pool.Take(kind)
		if !ok {
			rec.mu.Lock()
			rec.dropped[kind]++
			rec.mu.Unlock()
			continue
		}
		wg.Go(func() { pool.Put(d.verify(ctx, kind, s, rec)) })
	}
	wg.Wait()
	return rec.samples, rec.dropped
}

func pickKind() string {
	n := mrand.IntN(100) //nolint:gosec // G404: traffic mix, not a security value
	for _, m := range mix {
		if n < m.weight {
			return m.kind
		}
		n -= m.weight
	}
	return mix[0].kind
}

// verify runs one verification of kind for s and returns s with its updated
// state: the passkey counter, the spent recovery code.
func (d *driver) verify(ctx context.Context, kind string, s Subject, rec *recorder) Subject {
	if kind == kindFactors {
		d.timed(ctx, rec, kind, routeFactors, http.MethodGet, "/api/factors/"+url.PathEscape(s.ID), nil, http.StatusOK)
		return s
	}
	factor := "pin"
	switch kind {
	case kindPasskey:
		factor = "webauthn"
	case kindRecovery:
		factor = "recovery_code"
	}
	raw, ok := d.timed(ctx, rec, kind, routeBegin, http.MethodPost, "/api/challenges", map[string]any{
		"subjectId": s.ID, "purpose": purpose, "factor": factor,
	}, http.StatusCreated)
	if !ok {
		return s
	}
	var ch struct {
		ChallengeID string          `json:"challengeId"`
		PublicKey   json.RawMessage `json:"publicKey"`
	}
	if err := json.Unmarshal(raw, &ch); err != nil {
		d.note(kind, routeBegin, fmt.Errorf("decode challenge: %w", err))
		return s
	}
	var body map[string]any
	want := http.StatusOK
	switch kind {
	case kindPINOK:
		body = map[string]any{"pin": s.PIN}
	case kindPINWrong:
		body = map[string]any{"pin": wrongPIN(s.PIN)}
		want = http.StatusBadRequest
	case kindPasskey:
		opts, err := virtualwebauthn.ParseAssertionOptions(string(ch.PublicKey))
		if err != nil {
			d.note(kind, routeBegin, fmt.Errorf("parse request options: %w", err))
			return s
		}
		// virtualwebauthn does not bump the sign counter; a real authenticator does.
		s.Cred.Counter++
		body = map[string]any{"credential": json.RawMessage(virtualwebauthn.CreateAssertionResponse(d.rp, d.auth, *s.Cred, *opts))}
	case kindRecovery:
		body = map[string]any{"recoveryCode": s.Codes[0]}
		s.Codes = s.Codes[1:]
		s.RecoveryLeft = len(s.Codes)
	}
	d.timed(ctx, rec, kind, routeVerify, http.MethodPost, "/api/challenges/"+url.PathEscape(ch.ChallengeID)+"/verify", body, want)
	if kind == kindRecovery && s.RecoveryLeft < 2 && ctx.Err() == nil {
		// Not sampled: it keeps the subject usable, it is not the measured flow.
		if err := d.newRecoveryCodes(ctx, &s); err != nil {
			d.note(kind, "regenerate", err)
		}
	}
	return s
}

// timed sends one measured request and records it. A wrong PIN's expected
// answer is 400 verification_failed; every other route expects want. It
// returns the body and whether the answer was expected. A request cut off
// because the run was stopped is not recorded.
func (d *driver) timed(ctx context.Context, rec *recorder, kind, route, method, path string, body any, want int) ([]byte, bool) {
	start := d.deps.Clock.Now()
	status, raw, err := d.api.Do(ctx, method, path, d.key, body)
	dur := d.deps.Clock.Now().Sub(start)
	if err != nil && ctx.Err() != nil {
		return nil, false
	}
	ok := err == nil && status == want
	if ok && want == http.StatusBadRequest {
		var e struct {
			Error string `json:"error"`
		}
		ok = json.Unmarshal(raw, &e) == nil && e.Error == "verification_failed"
	}
	rec.add(Sample{Kind: kind, Route: route, Status: status, Dur: dur, Expected: ok})
	if !ok {
		if err == nil {
			err = statusError(status, want, raw)
		}
		d.note(kind, route, transportError(err))
	}
	return raw, ok
}

// note prints an unexpected answer, up to maxNotes per run.
func (d *driver) note(kind, route string, err error) {
	if n := d.notes.Add(1); n <= maxNotes {
		say(d.deps.Stderr, "unexpected: %s %s: %v\n", kind, route, err)
		if n == maxNotes {
			sayln(d.deps.Stderr, "unexpected: further answers are counted, not printed")
		}
	}
}

// call sends one unmeasured request and requires status want. Its error
// names what was done, never the path: paths carry client and subject ids.
func (d *driver) call(ctx context.Context, what, method, path, key string, body any, want int, out any) error {
	status, raw, err := d.api.Do(ctx, method, path, key, body)
	if err != nil {
		return fmt.Errorf("%s: %w", what, transportError(err))
	}
	if status != want {
		return fmt.Errorf("%s: %w", what, statusError(status, want, raw))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: decode: %w", what, err)
	}
	return nil
}

// statusError describes an answer that was not want. Only an error answer's
// body is shown, as smoke shows it: a success body can carry a token or key.
func statusError(status, want int, raw []byte) error {
	if status >= 400 {
		return fmt.Errorf("status %d, want %d: %s", status, want, bytes.TrimSpace(raw))
	}
	return fmt.Errorf("status %d, want %d", status, want)
}

// transportError drops the URL a *url.Error carries, since it holds ids.
func transportError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (d *driver) printTable(r rateRun) {
	w := tabwriter.NewWriter(d.deps.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	say(d.deps.Stdout, "\nrate %d/s\n", r.Rate)
	sayln(w, "kind\troute\tcount\tp50\tp95\tp99\tmax\t4xx\t429\t5xx\tunexpected\tdropped\t")
	for _, s := range r.Summaries {
		say(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t\n",
			s.Kind, s.Route, s.Count, s.P50, s.P95, s.P99, s.Max, s.Status4xx, s.Status429, s.Status5xx, s.Unexpected, s.Dropped)
	}
	_ = w.Flush()
}

func (d *driver) writeReport(runs []rateRun) error {
	if runs == nil {
		runs = []rateRun{}
	}
	b, err := json.MarshalIndent(map[string]any{"runs": runs}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(d.cfg.Out, append(b, '\n'), 0o600); err != nil {
		return err
	}
	sayln(d.deps.Stdout, "\nok results written to", d.cfg.Out)
	return nil
}

// cleanUp purges every subject, then deletes the client, on its own deadline
// so a cancelled run still cleans up. It reports whether both succeeded.
func (d *driver) cleanUp(subjects []Subject) bool {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	var (
		g      errgroup.Group
		mu     sync.Mutex
		failed int
		first  error
	)
	g.SetLimit(seedConcurrency)
	for _, s := range subjects {
		g.Go(func() error {
			err := d.call(ctx, "purge subject", http.MethodDelete,
				"/api/clients/"+url.PathEscape(d.clientID)+"/subjects/"+url.PathEscape(s.ID), d.deps.AdminKey, nil, http.StatusNoContent, nil)
			if err != nil {
				mu.Lock()
				failed++
				first = cmp.Or(first, err)
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	ok := true
	if failed > 0 {
		say(d.deps.Stderr, "FAIL cleanup: %d of %d subjects not purged: %v\n", failed, len(subjects), first)
		ok = false
	} else {
		sayln(d.deps.Stdout, "ok subjects purged")
	}
	if err := d.call(ctx, "delete client", http.MethodDelete, "/api/clients/"+url.PathEscape(d.clientID), d.deps.AdminKey, nil, http.StatusNoContent, nil); err != nil {
		d.fail("cleanup", err)
		return false
	}
	sayln(d.deps.Stdout, "ok client deleted")
	return ok
}

// cleanupMode deletes every client named loadtest-*, for a run that was killed
// before its own cleanup. It lists every page first, so deleting cannot shift
// the pages it still has to read.
func (d *driver) cleanupMode(ctx context.Context) int {
	var ids []string
	cursor := ""
	for {
		path := "/api/clients"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Clients []struct {
				ClientID string `json:"clientId"`
				Name     string `json:"name"`
			} `json:"clients"`
			NextCursor string `json:"nextCursor"`
		}
		if err := d.call(ctx, "list clients", http.MethodGet, path, d.deps.AdminKey, nil, http.StatusOK, &page); err != nil {
			d.fail("cleanup", err)
			return 1
		}
		for _, c := range page.Clients {
			if strings.HasPrefix(c.Name, "loadtest-") {
				ids = append(ids, c.ClientID)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	deleted := 0
	for _, id := range ids {
		if err := d.call(ctx, "delete client", http.MethodDelete, "/api/clients/"+url.PathEscape(id), d.deps.AdminKey, nil, http.StatusNoContent, nil); err != nil {
			d.fail("cleanup", err)
			continue
		}
		deleted++
	}
	say(d.deps.Stdout, "ok %d loadtest clients deleted\n", deleted)
	if deleted != len(ids) {
		return 1
	}
	return 0
}

// say and sayln write progress and results; a failed write to the terminal is
// not worth stopping a run for.
func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func sayln(w io.Writer, a ...any) { _, _ = fmt.Fprintln(w, a...) }
