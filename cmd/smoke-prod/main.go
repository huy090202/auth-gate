// Command smoke-prod runs one PIN round trip against the live prod AuthGate with the fixed
// smoke-prod client: open a challenge, answer it with the stored PIN, and check the token
// against the published JWKS. It creates and deletes nothing, so it is safe on the live table.
//
//	SMOKE_KEY=... SMOKE_PIN=... go run ./cmd/smoke-prod -base-url https://api.example.com
//
// The key and the PIN come from the environment only, so they stay off the process list, and
// no error or output line ever contains them. Exit 0 only if the token's claims match.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/huy090202/auth-gate/internal/platform/authgate"
)

const purpose = "smoke"

func main() {
	baseURL := flag.String("base-url", "", "auth-gate base URL (the custom domain; token iss)")
	subject := flag.String("subject", "smoke-prod-subject", "subject whose PIN is enrolled")
	flag.Parse()
	key, pin := os.Getenv("SMOKE_KEY"), os.Getenv("SMOKE_PIN")
	if *baseURL == "" || key == "" || pin == "" {
		fmt.Fprintln(os.Stderr, "usage: SMOKE_KEY=... SMOKE_PIN=... smoke-prod -base-url URL [-subject S]")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hc := &http.Client{Timeout: 15 * time.Second}
	if err := run(ctx, strings.TrimRight(*baseURL, "/"), key, *subject, pin, hc); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL", err)
		os.Exit(1)
	}
}

// run does the round trip. Errors name the step and the kind of failure, never a secret: the
// authgate client drops request detail from its errors, and nothing here formats key or pin.
func run(ctx context.Context, base, clientKey, subject, pin string, hc *http.Client) error {
	api := &authgate.Client{BaseURL: base, ClientKey: clientKey, HTTP: hc}

	ch, err := api.CreateChallenge(ctx, subject, purpose, "pin")
	if err != nil {
		return fmt.Errorf("open challenge: %w", err)
	}
	fmt.Println("ok challenge opened")

	tok, err := api.VerifyChallenge(ctx, ch.ID, &pin, nil)
	if err != nil {
		return fmt.Errorf("verify pin: %w", err)
	}
	if tok == "" {
		return errors.New("verify pin: no token in the answer")
	}
	fmt.Println("ok pin verified")

	// The client id is not known to this command; the token names it. The signature, iss, sub
	// and purpose are checked against the live JWKS, and aud must be present.
	aud, ok := unverifiedAud(tok)
	if !ok {
		return errors.New("token: no aud claim")
	}
	v := &authgate.Verifier{BaseURL: base, Audience: aud, HTTP: hc}
	claims, err := v.Verify(ctx, tok, subject, purpose)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	if claims.JTI != ch.ID {
		return errors.New("token: jti is not the challenge id")
	}
	if !slices.Equal(claims.AMR, []string{"pin"}) {
		return fmt.Errorf("token: amr = %v, want [pin]", claims.AMR)
	}
	fmt.Println("ok token verified")
	return nil
}

// unverifiedAud reads aud from the payload. Verify then checks the signature and that claim.
func unverifiedAud(tok string) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var c struct {
		Aud string `json:"aud"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Aud == "" {
		return "", false
	}
	return c.Aud, true
}
