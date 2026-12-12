# The AuthGate API

## One base URL

One Go binary runs as three Lambda functions behind one CloudFront distribution, which
routes by path. Integrators see a single base URL, the distribution's `*.cloudfront.net`
name or an optional custom domain, `api.<domain>` (parameters `DomainName` and
`CertificateArn`, set by `03-deploy.sh` from SSM; DNS is yours to create, see
[Custom domain](custom-domain.md#custom-domain)).

| Path | Role | Credential |
| --- | --- | --- |
| `/api/clients*`, `/api/owners*` | `admin` | `x-internal-access-key: <admin key>` |
| `/api/portal*` | `admin` | `x-internal-access-key: <portal key>` and `x-tenant-id` |
| `/.well-known/*` | `jwks` | none |
| everything else | `verify` | `x-internal-access-key: <client key>` |

The Function URLs behind the door refuse direct calls: CloudFront adds a secret
`x-origin-verify` header and `verify` and `admin` answer 401 without it. See
[one-door-cloudfront](../memo/one-door-cloudfront.md) and
[three-roles-one-binary](../memo/three-roles-one-binary.md).

## Credential model

- The **admin key** (SSM SecureString, read at cold start) creates clients and rotates
  their keys.
- The **portal key** (SSM SecureString, `portal-key`) is the Portal's credential. It opens only
  `/api/portal/*`, where every call names a tenant in `x-tenant-id` and reaches only that
  tenant's clients. The admin key does not open those routes and the portal key does not open
  the admin routes: each answers `401 unauthorized` on the other's
  ([memo](../memo/client-ownership.md)).
- A **client key** (`ag_` plus 32 random bytes) identifies one calling backend. It is
  returned once; only its SHA-256 is stored, and `clientId` is derived from it, never
  taken from the body ([memo](../memo/client-key-is-a-hash-lookup.md)).
- Rotating a client key keeps the previous key valid for 24 hours.
  `DELETE /api/clients/{id}/keys/previous` ends that grace at once and leaves the current key
  alone. Only hashes are stored, so an operator cannot name a leaked key; this route cuts off
  every previous key instead.
- A disabled client's keys answer 401, the same body as an unknown key. Tokens already issued
  stay valid until `exp`, because consumers verify them offline.
- A client key on an admin route is a 401, and the 401 body never names the key or header.

Each client registers its `rpId` and `origins`, so it can only verify passkeys for its
own domains. A subject is an opaque string chosen by the client; ids containing `#` are
rejected. PINs are argon2id hashed and locked after repeated failures.

## Admin API

All under `/api/clients`, with `x-internal-access-key: <admin key>`.

| Route | What it does |
| --- | --- |
| `POST /api/clients` | Create a client; the key is returned once. |
| `GET /api/clients` | List clients, paged with `?cursor=`. Summaries only, no key material. With `?owner=<tenantId>` it lists only that tenant's clients, from the owner index, with the same summaries and cursor; a malformed id answers `400 invalid_owner`. |
| `GET /api/clients/{id}` | One client. |
| `PATCH /api/clients/{id}` | Change `name`, `origins`, `relatedOrigins`, `pinPolicy`, `tokenTtlSec` or `rateLimit`. `rpId` cannot change: existing passkeys are bound to it. |
| `POST /api/clients/{id}/disable` | Disable the client. |
| `POST /api/clients/{id}/enable` | Enable the client again. |
| `POST /api/clients/{id}/keys` | Rotate the key; the old one lives 24 hours. A rotate that loses a race with another answers `409 rotate_conflict` and issues nothing. |
| `DELETE /api/clients/{id}/keys/previous` | End every previous key's grace now: `{"revoked": n}`. |
| `DELETE /api/clients/{id}/subjects/{subjectId}` | Purge one subject's factors. |
| `DELETE /api/clients/{id}` | Soft delete, for any client: its keys answer 401 at once, it leaves every list and frees its owner's quota slot. `404` for an unknown or already deleted client. |

The client list reads an index item written with each client. Clients created before it
existed need `05-backfill-clients.sh` once per stage. Each summary carries `owner` (the tenant
id) when a tenant owns the client, and omits it for an operator's.

Tenants are managed under `/api/owners/{tenantId}`, with the admin key. A tenant has no item
until it first creates a client or an operator changes it; then it has the defaults.

| Route | What it does |
| --- | --- |
| `GET /api/owners?ids=<id>,<id>` | The owners of 1 to 50 tenants in one batched read: `{"owners":[...]}`, each in the shape below, one per id, in the order given (a repeated id answers at each position). A tenant with no owner item has the defaults, exactly as `GET /api/owners/{tenantId}` does. A malformed id, no ids or more than 50 answer `400 {"error":"invalid_id"}`. |
| `GET /api/owners/{tenantId}` | `clientCount`, `clientQuota` (default 5) and `suspendedAt` when set. |
| `PATCH /api/owners/{tenantId}` | Set `clientQuota`, 0 to 1000. Below the current count, existing clients stay and creates are refused; 0 freezes creation. |
| `POST /api/owners/{tenantId}/suspend` | Refuse the tenant's creates and portal writes, and stop its keys. |
| `POST /api/owners/{tenantId}/unsuspend` | Lift it. |

### Portal API

What the Portal's backend calls, with `x-internal-access-key: <portal key>` and
`x-tenant-id: <ULID>` (a missing or malformed one answers `400 invalid_tenant`). The routes
mirror the admin ones on the tenant's own clients:

| Route | What it does |
| --- | --- |
| `POST /api/portal/clients` | Create a client owned by the tenant; the key is returned once. The rate limit is forced to burst 20, 10 per second, whatever the body says. `409 quota_exceeded` at the quota. |
| `GET /api/portal/clients` | List the tenant's clients, paged with `?cursor=`. |
| `GET /api/portal/clients/{id}` | One client. |
| `PATCH /api/portal/clients/{id}` | Change `name`, `origins`, `relatedOrigins`, `pinPolicy` or `tokenTtlSec`. `rateLimit` answers `400 invalid_client`. |
| `POST /api/portal/clients/{id}/disable`, `.../enable` | Disable or enable. Enable answers `409 disabled_by_operator` for a client an operator disabled. |
| `POST /api/portal/clients/{id}/keys` | Rotate the key. |
| `DELETE /api/portal/clients/{id}/keys/previous` | End every previous key's grace now. |
| `DELETE /api/portal/clients/{id}/subjects/{subjectId}` | Purge one subject's factors. |
| `DELETE /api/portal/clients/{id}` | Soft delete; frees a quota slot. `409 disabled_by_operator` for a client an operator disabled. |

A client of another tenant, of an operator, a deleted one and an unknown id all answer
`404 client_not_found`. While the tenant is suspended every write answers
`409 tenant_suspended` at once (except a write already in flight when the suspension lands: a portal write reads the counters, then writes; only a create is atomic with them), and its clients' keys stop working within 30 seconds (each
instance caches the tenant's state that long); an operator's clients never read it.

### Client fields

Create and PATCH also take `pinPolicy`, `tokenTtlSec` and, on PATCH only, `rateLimit` (the Portal routes refuse it). The table below lists the fields with rules of their own. A field left out of a PATCH stays as it is.

| Field | Rules |
| --- | --- |
| `name` | The client's display name. |
| `rpId` | The domain a passkey is bound to. Set at create; it cannot change. |
| `origins` | Each one is the `rpId` or under it. |
| `relatedOrigins` | Optional. Origins on other domains whose passkey answers are accepted ([how](#one-client-for-many-apps)). `https://host[:port]` only, none under the `rpId`, at most 20 entries and 5 labels. Absent on PATCH leaves it unchanged; `[]` clears it. Every client view returns it, sorted, and `[]` when empty. |

A refused `relatedOrigins` answers `400` with the field and a reason:

```json
{"error":"invalid_client","field":"relatedOrigins","reason":"not_https_origin"}
```

Every other `invalid_client` stays `{"error":"invalid_client"}`. The reasons:

| Reason | Meaning |
| --- | --- |
| `not_https_origin` | Not `https://host[:port]`. A path, query, fragment, user info or a trailing `/` is refused, and so is `http`, even for `localhost`. The host must be a plain ASCII host name (punycode for international names), no wildcard. |
| `under_rp_id` | The origin is the `rpId` or under it. It belongs in `origins`. |
| `no_registrable_domain` | The host is an IP address, or a public suffix such as `pages.dev`. |
| `duplicate_origin` | Listed twice, or also in `origins`. The scheme and host are compared in lower case. |
| `too_many_labels` | More than 5 distinct labels (see below). |
| `too_many_related_origins` | More than 20 entries. |

### Deleting clients

A delete is soft, so the factors (PINs and passkeys) of a deleted client stay in the table until
`07-prune-factors.sh` removes them. Both pruning scripts run by hand under the admin profile
(`ADMIN_PROFILE=default`), and neither runs in CI.

- `06-prune-clients.sh` lists every client through the admin API and proposes the test clients
  that piled up, by name: `smoke`, `bruno boundary A`, `B` and `C`, `bruno demo`,
  `bruno demo renamed`, `bruno rate limit`, `bruno portal` and `rate-limit-probe`. It matches by name across
  every owner, including a Portal tenant's, so check the listing before answering. `--keep <id>`
  drops one from the proposal and `--also <id>` adds one. It never offers the Console's own
  client (output `AuthGateClientId` of `auth-gate-console-<stage>`) nor the Portal's
  (`auth-gate-portal-<stage>`), and it refuses to run if those ids do not
  read cleanly. It deletes only after you type `delete <n>`. The admin key goes to curl on stdin and
  is never printed.
- `07-prune-factors.sh` counts the factor items of soft-deleted clients; with `--apply` it
  deletes them. It needs `Scan`, which no Lambda role or the deployer has. Safe to rerun.

The smokes now delete the clients they create, so CI no longer adds to the pile.

A rotate that loses a race to a delete can leave an orphan `K#` key item that points at a deleted
client. `Authenticate` refuses it, so it does no harm.

## Rate limit

The `verify` role is limited per client with a token bucket stored in the table. A new
client holds **100 tokens (burst) and refills 50 per second**. A call that finds the
bucket empty gets **429** with the body `{"error":"rate_limited"}` and a `Retry-After`
header in whole seconds. The `admin` role is not limited. Change one client's bucket
with the admin key, no deploy needed (`perSecond` must be above 0):

```bash
curl -X PATCH "$BASE/api/clients/$CLIENT_ID" \
  -H "x-internal-access-key: $ADMIN_KEY" -H 'content-type: application/json' \
  -d '{"rateLimit": {"burst": 200, "perSecond": 100}}'
```

Each call spends its token with one conditional write, so simultaneous callers on a full
bucket are served up to the burst instead of taking turns. If DynamoDB throttles the
limiter's own calls, the request is refused with the same **429** and `Retry-After: 1`,
because a client flooding its own bucket is the one that gets throttled. If the table fails
in any other way the limiter lets the request through
([memo](../memo/rate-limit-bucket.md)).

## The WebAuthn relay

The browser runs `navigator.credentials.create/get`, but only against the client's own
backend, which relays to auth-gate
([memo](../memo/webauthn-without-a-browser.md)):

```text
browser ──► client backend ──► POST /api/webauthn/registrations ──► options
browser ◄── client backend ◄──────────────────────────────────────┘
browser (navigator.credentials.create) ──► attestation ──► client backend
                        client backend ──► POST /api/webauthn/registrations/{id} ──► credentialId
```

Verification is the same shape: `POST /api/challenges`, then
`POST /api/challenges/{id}/verify`. A PIN uses the same two calls
([memo](../memo/pin-goes-through-a-challenge.md)). Challenges are single use, live five
minutes and are scoped to the client ([memo](../memo/challenge-is-client-scoped.md)).

## Recovery codes

A third factor, for a person who lost their PIN or passkey. All routes are on the `verify`
role, under the client key ([memo](../memo/recovery-codes.md)).

| Route | What it does |
| --- | --- |
| `POST /api/factors/recovery-codes` | Body `{subjectId}`. Replaces any earlier set with ten new codes and clears the codes' lockout: `201 {codes, recoveryCodesLeft: 10}`. The codes appear only in this response. A lost race with another regeneration, or a code use racing one, answers `409 conflict`; retry. |
| `DELETE /api/factors/recovery-codes/{subjectId}` | Remove the set: `204`, also when there is none. |
| `GET /api/factors/{subjectId}` | Now also carries `recoveryCodesLeft`. |
| `POST /api/challenges` | Body `factor: "recovery_code"`. `404 factor_not_found` when no codes are left, `423 locked` while the codes are locked. |
| `POST /api/challenges/{id}/verify` | Body `{recoveryCode}`: exactly one of `pin`, `credential` and `recoveryCode`, otherwise `400 invalid_json`. A right code answers `200 {token, expiresAt, factor: "recovery_code", recoveryCodesLeft}` and is spent; if issuing the token then fails, the caller gets an error and the code stays spent (the other codes are kept). |

A code is ten characters of Crockford base32 shown as `XXXXX-XXXXX`; input is upper-cased
and spaces and dashes are ignored. A wrong or spent code answers `400 verification_failed
{attemptsRemaining}`. The client's `pinPolicy` (`maxAttempts`, `lockoutSec`) applies to the
codes' own counter, so a locked set answers `423 locked {lockedUntil}`. The PIN's counter and
the codes' counter never touch each other.

## How a consumer verifies a token

A successful verify returns `{token, expiresAt, factor}` (plus `recoveryCodesLeft` for a
recovery code). The token is an ES256 JWT.

1. Fetch `<base URL>/.well-known/jwks.json` (cacheable for 300 s) and pick the key whose
   `kid` matches the token header. Verify the signature.
2. Check `iss` is your auth-gate base URL (`https://<host>`), `exp` has not passed, and
   `aud` is your own `clientId`.
3. Check `purpose` equals the action you are about to allow. A token issued for
   `transfer` does not authorise `change-email`. `sub` is your `subjectId`, `amr` is
   `["pin"]`, `["webauthn"]` or `["recovery_code"]`, and `jti` is the challenge id.

Tokens last `tokenTtlSec` (client default 300, max 900). KMS signs them, not a key in
SSM ([memo](../memo/kms-signs-not-ssm.md)).

## One client for many apps

A system that has several apps, or hubs, uses one AuthGate client for all of them, so that one
passkey works in every hub. A passkey is bound to the `rpId`, so one enrolment serves every hub. The
`rpId` cannot change later: existing passkeys are bound to it.

- **Subdomains go in `origins`.** With `rpId` `example.com`, list `https://hub.example.com` and
  `https://app.example.com`. Nothing else is needed.
- **Other domains go in `relatedOrigins`.** A hub on `https://hub.example.net` or
  `https://my-hub.pages.dev` is not under `example.com`. List it in `relatedOrigins` and the browser
  may ask for a passkey of `example.com` there. AuthGate then accepts the answer, for registration
  and for assertion. Why a separate field: [memo](../memo/related-origins.md).
- **Host the file.** The browser reads `https://<rpId>/.well-known/webauthn` before it allows the
  request. The Portal and the Console show the exact content on the client page, with a Copy button:

  ```json
  {"origins": ["https://hub.example.net", "https://my-hub.pages.dev"]}
  ```

  The file lives on the `rpId`'s own domain, which AuthGate does not serve. AuthGate never fetches
  it, so it cannot tell whether the file is hosted or right. Serve it over HTTPS, with no redirect,
  and with `Content-Type: application/json`. A missing file shows up as a failed passkey prompt on
  that hub; the PIN still works.
- **At most 5 labels.** Browsers read only 5 distinct labels from the file, and AuthGate refuses
  more (`too_many_labels`). A label is the registrable domain without its public suffix, so
  `hub.example.net` and `demo.hub.example.net` are one label, `example`. Each project on
  `pages.dev` is its own label, because `pages.dev` is a public suffix: `my-hub.pages.dev` and
  `other-hub.pages.dev` count as two. Origins under the `rpId` are not in the file and are not
  counted.
- **Browser support.** Chrome and Edge 128 and later, and Safari 18 and later. Firefox cannot use
  related origins. Detect support in the browser with
  `PublicKeyCredential.getClientCapabilities()` and its `relatedOrigins` entry, and fall back to the
  PIN when it is not there.
- **The sign-in flow.**
  1. The user enters an email.
  2. Your backend maps that email to a `subjectId`.
  3. Your backend opens a challenge (`POST /api/challenges`).
  4. The browser shows the device prompt, or a QR code if the passkey is on another device.
  5. Your backend verifies the token against the JWKS
     ([how](#how-a-consumer-verifies-a-token)).
- **What stays your job.** AuthGate is a second factor: it does not sign users in.
  - The session shared across your hubs.
  - A fallback when the user has no passkey: a PIN or a recovery code.
  - An identical answer for an unknown and a known email, so that nobody can test which emails have
    accounts.

## Rotating the signing key

Order matters, because consumers cache the JWKS for 300 s:

1. Create the new KMS key.
2. Add its id to `KMS_KEY_IDS` on the `jwks` function, so it is published first.
3. Switch `KMS_KEY_ID` on the `verify` function to the new key.
4. After 15 minutes (the longest token lifetime) remove the old id from `KMS_KEY_IDS`.
