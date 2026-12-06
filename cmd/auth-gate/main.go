// Command auth-gate is one binary for three Lambda roles (verify, admin, jwks),
// selected by ROLE. ROLE=dev serves all three locally on one port.
package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"

	"github.com/huy090202/auth-gate/internal/auth/challenge"
	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/auth/factor"
	"github.com/huy090202/auth-gate/internal/auth/handler"
	"github.com/huy090202/auth-gate/internal/auth/service"
	"github.com/huy090202/auth-gate/internal/auth/token"
	"github.com/huy090202/auth-gate/internal/platform/config"
	"github.com/huy090202/auth-gate/internal/platform/dynamo"
	"github.com/huy090202/auth-gate/internal/platform/httpx"
	"github.com/huy090202/auth-gate/internal/platform/kmsx"
	"github.com/huy090202/auth-gate/internal/platform/ratelimit"
	"github.com/huy090202/auth-gate/internal/platform/ssmx"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	if cfg.Role == config.RoleDev {
		runDev(ctx, cfg)
		return
	}
	// Lambda roles log JSON, so Logs Insights reads the access line's fields.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		log.Fatalf("load aws config: %v", err)
	}
	// Every parameter this role needs is read at once, with one client.
	var secretNames []string
	if cfg.Role == config.RoleAdmin {
		secretNames = append(secretNames, cfg.AdminKeyParam, cfg.PortalKeyParam)
	}
	// jwks is public; verify and admin only answer requests that came through CloudFront.
	if cfg.Role != config.RoleJWKS {
		secretNames = append(secretNames, cfg.OriginVerifyParam)
	}
	secrets := mustSecrets(ctx, ssmx.NewReader(awsCfg), secretNames...)
	var h http.Handler
	switch cfg.Role {
	case config.RoleVerify:
		var signer token.Signer
		if cfg.LocalSigner {
			signer = mustLocalSigner()
		} else {
			signer = token.NewKMSSigner(kmsx.New(awsCfg), cfg.KMSKeyID)
		}
		db := mustDynamo(ctx, cfg)
		svc := newService(db, cfg, signer)
		h = handler.NewVerify(svc, svc.Clients, &ratelimit.Limiter{DB: db, Table: cfg.Table})
	case config.RoleAdmin:
		svc := newService(mustDynamo(ctx, cfg), cfg, nil)
		h = adminRole(
			handler.NewAdmin(svc, secrets[0]),
			handler.NewPortal(svc, secrets[1]),
		)
	case config.RoleJWKS:
		var signers []token.Signer
		if cfg.LocalSigner {
			signers = append(signers, mustLocalSigner())
		} else {
			kms := kmsx.New(awsCfg)
			for _, id := range cfg.KMSKeyIDs {
				signers = append(signers, token.NewKMSSigner(kms, id))
			}
		}
		h = handler.NewJWKS(signers...)
	}
	if cfg.Role != config.RoleJWKS {
		h = httpx.RequireKey("x-origin-verify", httpx.StaticKey(secrets[len(secrets)-1]))(h)
	}
	// A Function URL sends the API Gateway v2 (HTTP API) payload.
	lambda.Start(httpadapter.NewV2(h).ProxyWithContext)
}

// adminRole serves the admin function: the portal routes go to the portal
// handler and every other path to the admin handler. Each handler checks its
// own key before its routes see the request, so neither key opens the other's.
func adminRole(admin, portal http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/portal/") {
			portal.ServeHTTP(w, r)
			return
		}
		admin.ServeHTTP(w, r)
	})
}

// runDev serves verify, admin (with the portal routes) and jwks under
// /verify, /admin and /jwks on :PORT with a local signer and no origin check.
func runDev(ctx context.Context, cfg config.Config) {
	adminKey := os.Getenv("ADMIN_KEY")
	if adminKey == "" {
		log.Fatal("ROLE=dev requires ADMIN_KEY")
	}
	portalKey := os.Getenv("PORTAL_KEY")
	if portalKey == "" {
		portalKey = "dev-portal"
	}
	// One signer instance, so tokens from /verify check against /jwks.
	signer := mustLocalSigner()
	db := mustDynamo(ctx, cfg)
	svc := newService(db, cfg, signer)
	limiter := &ratelimit.Limiter{DB: db, Table: cfg.Table}
	mux := http.NewServeMux()
	mux.Handle("/verify/", http.StripPrefix("/verify", handler.NewVerify(svc, svc.Clients, limiter)))
	mux.Handle("/admin/", http.StripPrefix("/admin", adminRole(handler.NewAdmin(svc, adminKey), handler.NewPortal(svc, portalKey))))
	mux.Handle("/jwks/", http.StripPrefix("/jwks", handler.NewJWKS(signer)))
	addr := ":" + cfg.Port
	log.Printf("auth-gate dev listening on %s", addr)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// mustDynamo builds the DynamoDB client; against a local endpoint it also creates the table.
func mustDynamo(ctx context.Context, cfg config.Config) *dynamodb.Client {
	db, err := dynamo.New(ctx, cfg.DynamoEndpoint)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.DynamoEndpoint != "" {
		if err := dynamo.EnsureTable(ctx, db, cfg.Table); err != nil {
			log.Fatal(err)
		}
	}
	return db
}

func newService(db *dynamodb.Client, cfg config.Config, signer token.Signer) *service.Service {
	return &service.Service{
		Clients:    &client.Service{Store: client.NewDynamoStore(db, cfg.Table)},
		Factors:    factor.NewDynamoStore(db, cfg.Table),
		Challenges: challenge.NewDynamoStore(db, cfg.Table),
		Signer:     signer,
		Issuer:     cfg.BaseURL,
	}
}

func mustLocalSigner() *token.LocalSigner {
	s, err := token.NewLocalSigner("local")
	if err != nil {
		log.Fatal(err)
	}
	return s
}

// mustSecrets reads SSM parameters at cold start, concurrently, in the order
// given; a failure or an empty value is fatal.
func mustSecrets(ctx context.Context, r *ssmx.Reader, names ...string) []string {
	v, err := r.GetAll(ctx, names...)
	if err != nil {
		log.Fatal(err)
	}
	return v
}
