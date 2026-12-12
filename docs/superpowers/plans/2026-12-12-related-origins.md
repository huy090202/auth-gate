# Related origins for passkeys Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A client gets a `relatedOrigins` field, so that passkeys of its `rpId` also verify from sites on other domains (WebAuthn Related Origin Requests).

**Architecture:** The field is stored on the client item next to `origins`. It is validated in `client.CreateInput.Validate`, which also runs on every merged update, and it is appended to `RPOrigins` when the relying party is built. It passes through the Admin API, the Portal route, and the Portal and Console backends. Both web apps edit it in the shared client form, and they show the `.well-known/webauthn` file to host.

**Tech Stack:** Go 1.x (go-webauthn v0.18.2, `golang.org/x/net/publicsuffix`), DynamoDB Local for store tests, React + Mantine + Vitest (`@authgate/web-kit`, `portal-web`, `console-web`), Bruno YAML.

**Spec:** `docs/superpowers/specs/2026-12-12-related-origins-design.md`

## Global Constraints

- Code, comments, docs and commit messages are in English. Use Conventional Commits. Commit on `feat/related-origins` only, and never push.
- Every test starts with a `// Why:` comment (Go) or a `// Why:` line (TS) that says why it exists. Do not add tests beyond the ones named here.
- Reason codes, verbatim: `not_https_origin`, `under_rp_id`, `no_registrable_domain`, `duplicate_origin`, `too_many_labels`, `too_many_related_origins`.
- Limits, verbatim: at most **5** distinct labels, and at most **20** entries.
- Error body for a refused `relatedOrigins`: `400 {"error":"invalid_client","field":"relatedOrigins","reason":"<reason>"}`. Every other `invalid_client` stays exactly `{"error":"invalid_client"}`.
- JSON name `relatedOrigins` everywhere: API, DynamoDB attribute, audit detail key, TS types.
- In each app, `relatedOrigins` is treated exactly like `origins`. In the Portal no step-up is needed. In the Console the PATCH already needs the `update-client` step-up for anything beyond the name, and `relatedOrigins` joins that group. (Ruling: the spec's "no step-up, as for origins" means "no new step-up"; the Console has always stepped up for `origins`.)
- AuthGate never fetches the `.well-known` file.
- `rpId`, `origins`, PIN policy, token lifetime and rate-limit rules are unchanged.
- A key, a PIN or a client id is never printed in a test failure, a log or a doc.
- Go tests that touch DynamoDB need DynamoDB Local: `DYNAMO_ENDPOINT=http://localhost:8000`. The full gate is `PATH="$HOME/go/bin:$PATH" pnpm run check`.

## Review Focus

1. **A pasted trailing slash** (`https://hub.infi360.vn/`) is the most likely typing mistake. It must be refused with `not_https_origin`, and the web message must say "not even a trailing /". Test: Task 1 table, row "trailing slash".
2. **Case variants of one site** (`https://Hub.infi360.vn` next to `https://hub.infi360.vn`) must be refused as `duplicate_origin`, not stored twice. Test: Task 1 table, row "duplicate by case".
3. **A patch of `origins` alone on a client with related origins** must keep the stored related origins, and must re-validate them against the new origins. Test: Task 2, `TestPatchOriginsKeepsAndRechecksRelatedOrigins`.
4. **A legacy client without the attribute** must read as `[]` in every view, and a name-only patch must not add the attribute. Test: Task 2, `TestRelatedOriginsStore` ("absent attribute" case), and Task 4, `TestClientViewAlwaysHasRelatedOrigins`.
5. **Editing a client whose related origins did not change** must not send `relatedOrigins`. The server returns the list sorted, and the user may type it in another order. Sending it would spend a Console step-up for nothing and write a false audit entry. Test: Task 6, `sameOrigins` in `packages/web-kit/test/related-origins.test.ts`.

---

## File map

| File | Change | Task |
|---|---|---|
| `go.mod`, `go.sum` | `golang.org/x/net` becomes a direct dependency | 1 |
| `internal/auth/client/related.go` | new: `FieldError`, `validateRelatedOrigins` | 1 |
| `internal/auth/client/client.go` | `Client`, `CreateInput`, `Patch` gain the field; `Validate`, `Create`, `Update` use it | 1, 2 |
| `internal/auth/client/store.go` | write, read, SET or REMOVE `relatedOrigins` | 2 |
| `internal/auth/client/client_test.go` | validation table, store and update tests | 1, 2 |
| `internal/auth/webauthn/webauthn.go`, `webauthn_test.go` | `RPOrigins` = origins + related | 3 |
| `internal/auth/handler/admin.go`, `respond.go`, `handler_test.go` | decode, view, error extra | 4 |
| `bruno/02-clients/01-create.yml`, `02-get.yml`, new `08-patch-related-under-rpid.yml` | Bruno cases | 4 |
| `internal/platform/webapi/webapi.go`, `webapi_test.go` | `field`, `reason` pass through | 5 |
| `internal/portal/clients.go`, `clients_test.go` | pass through, audit | 5 |
| `internal/console/clients.go`, `clients_test.go` | pass through, audit | 5 |
| `packages/web-kit/src/lib/clients.ts`, `src/client-form.tsx`, new `test/related-origins.test.ts` | helpers, form field, panel, error mapping | 6 |
| `portal-web/src/lib/clients.ts`, `portal-web/src/strings.ts`, `console-web/src/lib/clients.ts`, `console-web/src/strings.ts` | types and EN/VI strings | 6 |
| `portal-web/src/screens/{ClientNew,ClientDetail}.tsx`, `console-web/src/screens/{ClientNew,ClientDetail}.tsx` | send the field, map the error, show the panel | 7 |
| `docs/reference/api.md`, `portal.md`, `console.md`, new `docs/memo/related-origins.md` | docs | 8 |

---

### Task 1: Validation of `relatedOrigins`

**Files:**
- Create: `internal/auth/client/related.go`
- Modify: `internal/auth/client/client.go` (`Client` struct near line 83, `CreateInput` near line 150, `Validate` lines 159–215)
- Modify: `go.mod`, `go.sum`
- Test: `internal/auth/client/client_test.go` (new `TestRelatedOriginsValidate`)

**Interfaces:**
- Produces:
  - `client.Client.RelatedOrigins []string`
  - `client.CreateInput.RelatedOrigins []string`
  - `type FieldError struct{ Field, Reason, Msg string }`, with `func (e *FieldError) Error() string` (returns `"client: invalid input: " + Msg`) and `func (e *FieldError) Unwrap() error { return ErrInvalid }`. `errors.Is(err, ErrInvalid)` stays true, so `respond.go` and every caller keep working.
  - `func validateRelatedOrigins(rpID string, origins, related []string) error`: nil, or a `*FieldError` with `Field: "relatedOrigins"`.

- [ ] **Step 1: Add the dependency**

Run: `go get golang.org/x/net@v0.58.0 && go mod tidy`
Expected: `go.mod` lists `golang.org/x/net v0.58.0` in a `require` block (direct). This version is already in `go.sum` as indirect.

- [ ] **Step 2: Write the failing table test**

Add `TestRelatedOriginsValidate` to `client_test.go`, with the comment `// Why: every rule of spec §4 must refuse with its own reason, and Infinity's real list must pass.` Base input: `client.CreateInput{Name: "shop", RPID: "infinity365.vn", Origins: []string{"https://hae.infinity365.vn"}}`. Each row sets `RelatedOrigins` and expects `""` (valid) or a reason. Check the reason with `var fe *client.FieldError; errors.As(err, &fe) && fe.Field == "relatedOrigins" && fe.Reason == want`, and also `errors.Is(err, client.ErrInvalid)`.

| Row | `RelatedOrigins` | Want |
|---|---|---|
| none | `nil` | `""` |
| Infinity's four | `https://hub.infi360.vn`, `https://demo-01.hub.infi360.vn`, `https://hub-app-c0k.pages.dev`, `https://ja-hub-demo.pages.dev` | `""` |
| with port | `https://hub.infi360.vn:8443` | `""` |
| http | `http://hub.infi360.vn` | `not_https_origin` |
| trailing slash | `https://hub.infi360.vn/` | `not_https_origin` |
| path | `https://hub.infi360.vn/app` | `not_https_origin` |
| user info | `https://u@hub.infi360.vn` | `not_https_origin` |
| http localhost | `http://localhost:3000` | `not_https_origin` |
| is the rpId | `https://infinity365.vn` | `under_rp_id` |
| under the rpId | `https://ceo-hn10.infinity365.vn` | `under_rp_id` |
| IP | `https://203.0.113.7` | `no_registrable_domain` |
| public suffix | `https://pages.dev` | `no_registrable_domain` |
| duplicate | `https://hub.infi360.vn` twice | `duplicate_origin` |
| duplicate by case | `https://Hub.infi360.vn`, `https://hub.infi360.vn` | `duplicate_origin` |
| 5 labels | `https://a.one.vn`, `https://b.two.vn`, `https://c.three.vn`, `https://d.four.vn`, `https://e.five.vn` | `""` |
| 6 labels | the 5 above plus `https://f.six.vn` | `too_many_labels` |
| many subdomains, one label | `https://s1.infi360.vn` … `https://s20.infi360.vn` (20 entries) | `""` |
| 21 entries | `https://s1.infi360.vn` … `https://s21.infi360.vn` | `too_many_related_origins` |
| pages.dev projects are separate labels | 6 `https://pN.pages.dev` | `too_many_labels` |

An entry equal to an `origins` entry is always under the `rpId`, so `under_rp_id` (rule 2) fires before `duplicate_origin` (rule 4). Keep the `origins` part of rule 4 as defence in depth, with no row of its own; "duplicate by case" pins the case-folding.

Also add one row that proves the rpId's own origins are not counted: rpId `infinity365.vn`, origins `https://hae.infinity365.vn`, related = the "5 labels" list. Want `""`.

- [ ] **Step 3: Run it to verify it fails**

Run: `go test ./internal/auth/client/ -run TestRelatedOriginsValidate`
Expected: FAIL. The build fails on the unknown field `RelatedOrigins` and the unknown type `FieldError`.

- [ ] **Step 4: Implement**

- Add the field to `Client` and `CreateInput`.
- In `Validate`, after the `origins` loop, call `if err := validateRelatedOrigins(rp, in.Origins, in.RelatedOrigins); err != nil { return err }`.
- In `related.go`, check in this order, and the first failure wins:
  1. `len(related) > 20` gives `too_many_related_origins`.
  2. Then, per entry in order:
     1. `url.Parse`. Refuse with `not_https_origin` unless the scheme is `https`, `Hostname() != ""`, and `Path`, `RawQuery`, `Fragment` and `User` are all empty.
     2. The lower-cased host equals `rp` or ends in `"."+rp`: `under_rp_id`.
     3. `net.ParseIP(host) != nil`, or `publicsuffix.EffectiveTLDPlusOne(host)` errors: `no_registrable_domain`. Check the IP first, because `EffectiveTLDPlusOne("203.0.113.7")` returns a value and no error.
     4. The key is `strings.ToLower(u.Scheme + "://" + u.Host)`. If it was already seen among the related entries, or it equals the same key of any `origins` entry: `duplicate_origin`.
  3. Labels: for each entry, `etld1` is the value from step 2.3 and `ps, _ := publicsuffix.PublicSuffix(etld1)`. The label is `strings.TrimSuffix(etld1, "."+ps)`. More than 5 distinct labels gives `too_many_labels`.
- Put the reason strings in unexported consts in `related.go`. `Msg` is a short English sentence for logs. It holds no secret, because origins are not secret.

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test ./internal/auth/client/ -run 'TestRelatedOriginsValidate|TestCreateInputValidate'`
Expected: PASS. `TestCreateInputValidate` still passes unchanged.

- [ ] **Step 6: Commit**

```bash
git add go.mod go.sum internal/auth/client/related.go internal/auth/client/client.go internal/auth/client/client_test.go
git commit -m "feat(client): validate relatedOrigins with public-suffix label counting"
```

---

### Task 2: Store and service carry `relatedOrigins`

**Files:**
- Modify: `internal/auth/client/client.go` (`Patch` near line 113, `empty()` line 122, `Service.Create` near line 256, `Service.Update` near line 588)
- Modify: `internal/auth/client/store.go` (`CreateClient` line 166, read near line 411, `UpdateClient` lines 440–480)
- Test: `internal/auth/client/client_test.go`

**Interfaces:**
- Consumes: `CreateInput.RelatedOrigins` and `validateRelatedOrigins` from Task 1.
- Produces:
  - `client.Patch.RelatedOrigins []string`. `nil` keeps the stored value. A non-nil empty slice clears it.
  - `Service.Create` stores `in.RelatedOrigins`.
  - `Service.Get` and `Service.Update` return `Client.RelatedOrigins`, which is `nil` or empty when absent. Order is not guaranteed; views sort it (Task 4).

- [ ] **Step 1: Write the failing tests**

Use the existing DynamoDB Local helpers in `client_test.go`, the same way as `TestUpdateKeepsKeyHashes`.

- `TestRelatedOriginsStore`, with the comment `// Why: DynamoDB has no empty set, so "none" must be an absent attribute both ways.` It runs these subcases in order:
  - "round-trips": create with `RelatedOrigins: {"https://hub.infi360.vn", "https://ja-hub-demo.pages.dev"}`. `Get` returns the same two, compared as a sorted list.
  - "patch replaces": `Update(id, Patch{RelatedOrigins: {"https://hub.infi360.vn"}})` returns, and stores, exactly that one.
  - "patch [] removes": `Update(id, Patch{RelatedOrigins: []string{}})` succeeds and returns `len == 0`. A raw `GetItem` of the client item has no `relatedOrigins` key.
  - "absent attribute": a client created without the field returns `len == 0` from `Get`. After `Update(id, Patch{Name: ptr("x")})`, the raw item still has no `relatedOrigins` key.
- `TestPatchOriginsKeepsAndRechecksRelatedOrigins`, with the comment `// Why: an update is validated as a whole; changing origins must neither drop nor bypass the related ones.` The client has rpId `example.com`, origins `https://app.example.com`, related `https://hub.other.vn`.
  - `Update(Patch{Origins: {"https://b.example.com"}})` succeeds, and the related list is unchanged.
  - `Update(Patch{RelatedOrigins: {"https://x.example.com"}})` fails with `FieldError` reason `under_rp_id`, and the stored client is unchanged.
- `TestPatchOnlyRelatedOriginsIsNotEmpty`, with the comment `// Why: a patch carrying only relatedOrigins is a real edit, not "nothing to update".` `Update(id, Patch{RelatedOrigins: []string{}})` on a client without the field succeeds. The empty-patch check counts the field, and a REMOVE-only expression is valid.

- [ ] **Step 2: Run them to verify they fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/client/ -run 'TestRelatedOriginsStore|TestPatchOriginsKeepsAndRechecksRelatedOrigins|TestPatchOnlyRelatedOriginsIsNotEmpty'`
Expected: FAIL. `Patch.RelatedOrigins` is undefined.

- [ ] **Step 3: Implement**

- `Patch.RelatedOrigins`. `empty()` also requires `p.RelatedOrigins == nil`.
- `Service.Create` copies `in.RelatedOrigins` into the `Client`.
- `Service.Update` starts `merged` with `RelatedOrigins: c.RelatedOrigins`, and overrides it when `p.RelatedOrigins != nil`.
- `CreateClient` writes `item["relatedOrigins"]` as an SS only when `len > 0`.
- The read sets `RelatedOrigins: getSS(it, "relatedOrigins")`.
- `UpdateClient`:
  - `len > 0` gives `relatedOrigins = :ro` in `sets`;
  - an empty non-nil slice gives `relatedOrigins` in a new `removes` list.
  - The expression is `"SET …"` when there are sets, plus `" REMOVE …"` when there are removes. Either may be absent, but not both.
  - The "nothing to update" error fires only when both are empty.
  - The name-change transaction path uses the same expression.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/client/`
Expected: PASS. The whole package passes, existing tests included.

- [ ] **Step 5: Commit**

```bash
git add internal/auth/client/
git commit -m "feat(client): store relatedOrigins; a patch to [] removes the attribute"
```

---

### Task 3: WebAuthn accepts answers from related origins

**Files:**
- Modify: `internal/auth/webauthn/webauthn.go:18`
- Test: `internal/auth/webauthn/webauthn_test.go`

**Interfaces:**
- Consumes: `client.Client.RelatedOrigins` (Task 1), and `client.CreateInput.RelatedOrigins` through `Service.Create` (Task 2).
- Produces: `webauthn.For(c)` with `RPOrigins = append(slices.Clone(c.Origins), c.RelatedOrigins...)`. Clone first, so the client's slice is never aliased.

- [ ] **Step 1: Write the failing tests**

- Give `newFixture` an optional `related ...string` parameter that sets `CreateInput.RelatedOrigins`. Existing callers keep compiling and pass nothing.
- `TestWebAuthnAcceptsRelatedOrigin`, with the comment `// Why: a passkey of the rpId must register and sign in from a related origin, bound to the same rpId.`
  - The fixture uses `related = "https://hub.other.vn"`.
  - Set `rp := virtualwebauthn.RelyingParty{Name: "Demo", ID: "app.example.com", Origin: "https://hub.other.vn"}`.
  - `f.register(t, rp, &auth, cred)` gives no error.
  - Then `auth.AddCredential(cred)` and `f.assert(t, auth, cred)` gives no error. The assertion must be answered with `rp`'s origin, so extend `assert` with an `rp` parameter. Today it uses `goodRP`; update its callers to pass `goodRP`.
- `TestWebAuthnRefusesOriginInNeitherList`, with the comment `// Why: adding related origins must not open the client to any other origin.`
  - The fixture has related `https://hub.other.vn`.
  - Registration from origin `https://evil.other.vn` with rpId `app.example.com` returns `service.ErrRegistrationFailed`.

- [ ] **Step 2: Run them to verify they fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/webauthn/ -run 'Related|NeitherList'`
Expected: `TestWebAuthnAcceptsRelatedOrigin` FAILs with `ErrRegistrationFailed`.

- [ ] **Step 3: Implement the `For` change**

- [ ] **Step 4: Run the package to verify it passes**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/webauthn/`
Expected: PASS, with `TestWebAuthnRejectsWrongOriginAndRPID` still passing.

- [ ] **Step 5: Commit**

```bash
git add internal/auth/webauthn/
git commit -m "feat(webauthn): accept passkey answers from a client's related origins"
```

---

### Task 4: AuthGate API: decode, view, error reason, Bruno

**Files:**
- Modify: `internal/auth/handler/admin.go`:
  - `clientView` lines 50–63;
  - `decodeCreate` lines 104–120;
  - `decodePatch` lines 151–174;
  - `viewOf` near line 257.
- Modify: `internal/auth/handler/respond.go:39`
- Test: `internal/auth/handler/handler_test.go`
- Modify: `bruno/02-clients/01-create.yml`, `bruno/02-clients/02-get.yml`
- Create: `bruno/02-clients/08-patch-related-under-rpid.yml`

**Interfaces:**
- Consumes:
  - `client.FieldError` from Task 1;
  - `Patch.RelatedOrigins` and `CreateInput.RelatedOrigins` from Tasks 1 and 2.
- Produces:
  - a JSON field `relatedOrigins` on create and patch bodies, on both the admin and portal routes, since they share `decodeCreate` and `decodePatch`;
  - `clientView.RelatedOrigins []string` with the tag `json:"relatedOrigins"`, always present, sorted, and `[]` when empty;
  - a `400` body with `field` and `reason` for a `*client.FieldError`.

- [ ] **Step 1: Write the failing tests**

Use the existing helpers `newEnv`, `admin_`, `portal_`, `portalCreate` and `wantError`.

- `TestRelatedOriginsThroughAdminAndPortal`, with the comment `// Why: both routes share the decoders; the field must be accepted, returned sorted, and cleared by [].`
  - Admin `POST /api/clients` with rpId `app.example.com`, origins `https://app.example.com`, and `relatedOrigins: ["https://z.other.vn","https://a.other.vn"]` gives 201.
  - `GET` returns `relatedOrigins == ["https://a.other.vn","https://z.other.vn"]`.
  - `PATCH {"relatedOrigins":[]}` gives 200 with `relatedOrigins == []`.
  - `PATCH {"name":"n"}` leaves the field unchanged.
  - The same create-then-patch round on the portal route, under a tenant.
- `TestRelatedOriginsRefusalCarriesReason`, with the comment `// Why: the web apps show a message per reason; other invalid_client answers must stay bare.`
  - `PATCH {"relatedOrigins":["https://x.app.example.com"]}` answers 400 with the exact body `{"error":"invalid_client","field":"relatedOrigins","reason":"under_rp_id"}` plus a newline.
  - In the same test, `PATCH {"origins":["https://evil.test"]}` still answers exactly `{"error":"invalid_client"}` plus a newline.
- `TestClientViewAlwaysHasRelatedOrigins`, with the comment `// Why: callers may rely on the key; a client without the attribute must show [].` A client created without the field shows `"relatedOrigins":[]` in the raw body of `GET` and of `PATCH {"name":"n"}`.

- [ ] **Step 2: Run them to verify they fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/handler/ -run 'RelatedOrigins'`
Expected: FAIL. The field is missing from the view.

- [ ] **Step 3: Implement**

- Add `RelatedOrigins []string \`json:"relatedOrigins"\`` to the two decode bodies, and pass it into `CreateInput` and `Patch`. In `decodePatch`, JSON `null` and absent both decode to nil, which is the intended behaviour.
- In `viewOf`, normalise to `[]` and sort a copy with `slices.Sorted(slices.Values(c.RelatedOrigins))`.
- In `respond.go`, before the `client.ErrInvalid` case, add `case errors.As(err, &fe):` with `var fe *client.FieldError` declared beside `vf`. That case writes `invalid_client` with `map[string]any{"field": fe.Field, "reason": fe.Reason}`.

- [ ] **Step 4: Run the handler package to verify it passes**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/handler/`
Expected: PASS. The existing exact-body assertions `{"error":"invalid_client"}` still pass.

- [ ] **Step 5: Add the Bruno cases**

- `01-create.yml`:
  - add `"relatedOrigins": ["https://hub.example.net"]` to the body;
  - add a doc bullet: "`relatedOrigins`: sites on other domains that may use this client's passkeys; the rpId's domain must list them in `/.well-known/webauthn`."
- `02-get.yml`: add the test `"relatedOrigins round-trips"`, which checks `expect(res.getBody().relatedOrigins).to.eql(["https://hub.example.net"])`.
- `08-patch-related-under-rpid.yml` (seq 8):
  - copy the shape of `06-patch-rpid.yml`;
  - `PATCH {{baseUrl}}/api/clients/{{clientId}}` with body `{"relatedOrigins": ["https://localhost"]}`;
  - tests: status 400, `error === "invalid_client"`, `field === "relatedOrigins"`, `reason === "under_rp_id"`;
  - docs: "A related origin under the rpId belongs in `origins`. **Expected: 400 with reason `under_rp_id`.**"

  Check that no other file in `02-clients` already uses seq 8. If one does, take the next free number.

- [ ] **Step 6: Commit**

```bash
git add internal/auth/handler/ bruno/02-clients/
git commit -m "feat(api): relatedOrigins on client create, patch and view; 400 names field and reason"
```

---

### Task 5: Portal and Console backends pass the field and the reason through

**Files:**
- Modify: `internal/platform/webapi/webapi.go:86`, Test: `internal/platform/webapi/webapi_test.go`
- Modify: `internal/portal/clients.go`:
  - the create body at line 120;
  - the create audit at line 167;
  - the update body at line 199;
  - the `fields` map at line 219.
- Test: `internal/portal/clients_test.go`
- Modify: `internal/console/clients.go`:
  - the create body at line 149;
  - the create audit at line 172;
  - the update body at line 195;
  - the `set` calls near line 220.
- Test: `internal/console/clients_test.go`

**Interfaces:**
- Consumes: the AuthGate API from Task 4.
- Produces:
  - Portal and Console routes accept `relatedOrigins` on create and on PATCH;
  - a browser-facing 400 `invalid_client` that carries `field` and `reason` when AuthGate sent them;
  - the audit detail key `relatedOrigins`.

- [ ] **Step 1: Write the failing tests**

- `webapi_test.go`, `TestAuthGateErrorPassesFieldAndReason`, with the comment `// Why: the web apps need the reason to show a specific message; the allow-list must carry it.` An `*authgate.Error{Status: 400, Code: "invalid_client", Extra: {"field": "relatedOrigins", "reason": "too_many_labels", "secret": "x"}}` turns into an error whose written body has `field` and `reason`, and has no `secret`.
- `portal/clients_test.go`, `TestRelatedOriginsPassThroughAndAudit`, with the comment `// Why: the field must reach AuthGate as typed, [] must stay [], and the audit must name it.` It uses `withPortalAPI` and `rt.seen()`, in the style of `TestPatchWithEmptyOriginsIsForwardedAndAudited`.
  - Create with `relatedOrigins: ["https://hub.infi360.vn"]`. The forwarded body contains `"relatedOrigins":["https://hub.infi360.vn"]`. The `client-create` audit detail has `relatedOrigins == "https://hub.infi360.vn"`.
  - `PATCH {"relatedOrigins": []}`. The forwarded body contains `"relatedOrigins":[]`. The `client-update` audit `fields == "relatedOrigins"`.
  - The scripted AuthGate answers `400 {"error":"invalid_client","field":"relatedOrigins","reason":"under_rp_id"}`. The browser gets 400 with those three keys.
- `console/clients_test.go`, `TestRelatedOriginsPassThroughAndAudit`, with the same comment. It uses `consoletest.New`, `fullAdmin`, `StepUp`, `auditOf` and `detailIs`.
  - Create with rpId `app.test`, origins `https://app.test`, related `https://hub.other.vn`, which gives 201. The `create-client` detail includes `"relatedOrigins": "https://hub.other.vn"`.
  - `PATCH {"relatedOrigins": ["https://a.other.vn","https://b.other.vn"]}` without a token gives 403 `step_up_required`. With an `update-client` step-up token it gives 200. The `update-client` detail has `fields == "relatedOrigins"` and `relatedOrigins == "https://a.other.vn,https://b.other.vn"`.
  - A stepped-up `PATCH {"relatedOrigins": ["https://x.app.test"]}` gives 400 with `field == "relatedOrigins"` and `reason == "under_rp_id"`.

- [ ] **Step 2: Run them to verify they fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/webapi/ ./internal/portal/ ./internal/console/ -run 'FieldAndReason|RelatedOrigins'`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `authGateExtra` gains `"field"` and `"reason"`.
- Portal:
  - the create body gets `RelatedOrigins []string \`json:"relatedOrigins,omitempty"\``;
  - after acceptance, record the audit detail `relatedOrigins` (joined with `,`), but only when the field is non-empty;
  - the update body gets `RelatedOrigins *[]string \`json:"relatedOrigins,omitempty"\``;
  - add `"relatedOrigins": in.RelatedOrigins != nil` to the `fields` map.
- Console:
  - the create body gets `RelatedOrigins []string \`json:"relatedOrigins,omitempty"\``, with the same audit rule as the Portal;
  - the update body gets `RelatedOrigins []string \`json:"relatedOrigins"\``;
  - `if in.RelatedOrigins != nil { set("relatedOrigins", in.RelatedOrigins); values["relatedOrigins"] = strings.Join(in.RelatedOrigins, ",") }`. `set` marks it sensitive, which is the step-up ruling in the Global Constraints.

  Check how `values` reaches the audit. An empty join `""` must still be recorded, so that clearing shows up in the audit. If the existing code drops empty values, keep `fields` correct and leave it at that.
- Update the doc comments on both `updateClient` functions to name related origins.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/webapi/ ./internal/portal/ ./internal/console/`
Expected: PASS. `TestAuditDetailIsAnAllowList` still passes unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/platform/webapi/ internal/portal/ internal/console/
git commit -m "feat(portal,console): pass relatedOrigins and its refusal reason through; audit it"
```

---

### Task 6: web-kit helpers, the form field and strings

**Files:**
- Modify: `packages/web-kit/src/lib/clients.ts`
- Modify: `packages/web-kit/src/client-form.tsx`
- Create: `packages/web-kit/test/related-origins.test.ts`
- Modify: `portal-web/src/lib/clients.ts` and `console-web/src/lib/clients.ts`. Add `relatedOrigins: string[]` to `ClientView`, and re-export the new helpers next to `splitOrigins`.
- Modify: `portal-web/src/strings.ts` and `console-web/src/strings.ts`. Fill the new `clientForm` keys in EN (around line 381 / 323) and VI (around line 966 / 996).

**Interfaces:**
- Consumes: the API shape from Task 4 (`relatedOrigins`, `field`, `reason`).
- Produces, from `@authgate/web-kit/clients`:
  - `wellKnownUrl(rpId: string): string`, which returns `` `https://${rpId}/.well-known/webauthn` ``;
  - `wellKnownFile(relatedOrigins: string[]): string`, which returns `JSON.stringify({ origins: relatedOrigins }, null, 2) + '\n'`;
  - `sameOrigins(a: string[], b: string[]): boolean`, which is true when both hold the same entries, ignoring order.
- Produces, from `@authgate/web-kit/client-form`:
  - `FormState.relatedOrigins: string`, with `''` in `emptyForm`, and `formFrom` joining `c.relatedOrigins` with `'\n'`. `ClientLike` gains `relatedOrigins: string[]`.
  - `type RelatedReason = 'not_https_origin' | 'under_rp_id' | 'no_registrable_domain' | 'duplicate_origin' | 'too_many_labels' | 'too_many_related_origins'`.
  - `ClientFormStrings` gains `relatedOrigins: string`, `relatedOriginsHint: string`, `relatedReasons: Record<RelatedReason, string>`, `wellKnownTitle: string`, `wellKnownNote: string`.
  - `relatedOriginsError(err: unknown, s: Pick<ClientFormStrings, 'relatedReasons'>): string | undefined`. It returns the message when `err` has `code === 'invalid_client'`, `extras.field === 'relatedOrigins'` and a known `extras.reason`. Otherwise it returns `undefined`, and the caller keeps its generic path.
  - `KitClientFields` renders a `Textarea` for `relatedOrigins` right after the origins textarea. It is not required, has `rows={3}` and `spellCheck={false}`, and shows `err('relatedOrigins')`.
  - `WellKnownPanel({ rpId, relatedOrigins, strings, copy }: { rpId: string; relatedOrigins: string[]; strings: ClientFormStrings; copy: CopyStrings })`. It renders `null` when the list is empty. Otherwise it renders a `section.panel.glass` with the heading `strings.wellKnownTitle`, the URL in a `<code>`, the file in a `<pre>`, a `CopyButton` with the file content, and `strings.wellKnownNote`.

- [ ] **Step 1: Write the failing tests**

In `packages/web-kit/test/related-origins.test.ts`:

- `// Why: this is the exact file the integrator hosts; its shape is fixed by the WebAuthn spec.`
  - `wellKnownFile(['https://hub.infi360.vn','https://ja-hub-demo.pages.dev'])` equals `'{\n  "origins": [\n    "https://hub.infi360.vn",\n    "https://ja-hub-demo.pages.dev"\n  ]\n}\n'`.
  - `wellKnownUrl('infinity365.vn')` equals `'https://infinity365.vn/.well-known/webauthn'`.
- `// Why: an unchanged list typed in another order must not be sent (a step-up and an audit entry for nothing).`
  - `sameOrigins(['b','a'], ['a','b'])` is true.
  - `sameOrigins(['a'], ['a','b'])` is false.
  - `sameOrigins([], [])` is true.
- `// Why: each refusal reason must reach its own message; anything else keeps the generic one.` With `s = { relatedReasons: { not_https_origin: 'N', under_rp_id: 'U', no_registrable_domain: 'R', duplicate_origin: 'D', too_many_labels: 'L', too_many_related_origins: 'M' } }`:
  - `{code:'invalid_client', extras:{field:'relatedOrigins', reason:'under_rp_id'}}` gives `'U'`;
  - the same with reason `'something_new'` gives `undefined`;
  - `{code:'invalid_client', extras:{}}` gives `undefined`;
  - `new Error('x')` gives `undefined`.

- [ ] **Step 2: Run them to verify they fail**

Run: `pnpm --filter @authgate/web-kit test`
Expected: FAIL, because the exports are missing.

- [ ] **Step 3: Implement the helpers, the form field and the panel**

- [ ] **Step 4: Fill the strings in both apps**

The keys go under `clientForm`. The EN copy is fixed by the spec, and the same text goes in both apps.

| Key | EN | VI |
|---|---|---|
| `relatedOrigins` | `Related origins (optional)` | `Origin liên kết (không bắt buộc)` |
| `relatedOriginsHint` | `Sites outside the relying party id that may use its passkeys. Each one must also be listed in https://<rpId>/.well-known/webauthn.` | `Các site nằm ngoài relying party id được phép dùng passkey của nó. Mỗi site cũng phải có trong https://<rpId>/.well-known/webauthn.` |
| `wellKnownTitle` | `File to host` | `Tệp cần đăng` |
| `wellKnownNote` | `Serve it over HTTPS, with no redirect, as Content-Type: application/json. Browsers without Related Origin Requests support (Firefox today) cannot use passkeys on these sites.` | `Phục vụ qua HTTPS, không chuyển hướng, với Content-Type: application/json. Trình duyệt chưa hỗ trợ Related Origin Requests (hiện là Firefox) không dùng được passkey trên các site này.` |
| `relatedReasons.not_https_origin` | `Each line must be https://host or https://host:port, with no path, not even a trailing /.` | `Mỗi dòng phải là https://host hoặc https://host:port, không có đường dẫn, kể cả dấu / ở cuối.` |
| `relatedReasons.under_rp_id` | `This site is under the relying party id. Put it in Allowed origins instead.` | `Site này nằm dưới relying party id. Hãy đưa nó vào Allowed origins.` |
| `relatedReasons.no_registrable_domain` | `Use a site with its own domain, not an IP address or a shared suffix such as pages.dev.` | `Hãy dùng site có tên miền riêng, không phải địa chỉ IP hay hậu tố dùng chung như pages.dev.` |
| `relatedReasons.duplicate_origin` | `Each site may appear once, and not also in Allowed origins.` | `Mỗi site chỉ xuất hiện một lần, và không được trùng với Allowed origins.` |
| `relatedReasons.too_many_labels` | `At most 5 different domains. Browsers ignore the rest.` | `Tối đa 5 tên miền khác nhau. Trình duyệt bỏ qua phần còn lại.` |
| `relatedReasons.too_many_related_origins` | `At most 20 related origins.` | `Tối đa 20 origin liên kết.` |

In the VI strings, replace "Allowed origins" with whatever the app's VI label for the `origins` field is, so the message names the field the user sees.

- [ ] **Step 5: Run the checks to verify they pass**

Run: `pnpm --filter @authgate/web-kit test && pnpm --filter portal-web test && pnpm --filter console-web test && pnpm -r typecheck`
Expected: PASS. The `strings.test.ts` of both apps passes, so EN and VI are in step. Typecheck passes in all three packages.

- [ ] **Step 6: Commit**

```bash
git add packages/web-kit/ portal-web/src/lib/clients.ts portal-web/src/strings.ts console-web/src/lib/clients.ts console-web/src/strings.ts
git commit -m "feat(web): related origins field, .well-known file helpers and strings"
```

---

### Task 7: The screens send the field, show the reason, and show the file

**Files:**
- Modify: `portal-web/src/screens/ClientNew.tsx` and `portal-web/src/screens/ClientDetail.tsx` (the save handler around lines 100–125, and the panel stack around line 142)
- Modify: `console-web/src/screens/ClientNew.tsx` and `console-web/src/screens/ClientDetail.tsx` (the save handler around lines 115–145)

**Interfaces:**
- Consumes: from Task 6, `splitOrigins`, `sameOrigins`, `relatedOriginsError`, `WellKnownPanel`, `FormState.relatedOrigins` and `ClientView.relatedOrigins`.

The same change goes in all four screens. One implementer does the whole batch.

- [ ] **Step 1: Create screens**

In each `ClientNew`:
- `const related = splitOrigins(form.relatedOrigins)`;
- if `related.length > 0`, set `body.relatedOrigins = related`;
- inside the `a.run` callback, catch the error and call `relatedOriginsError(err, t.clientForm)`. When it returns a message, `setErrors({ ...e, relatedOrigins: msg })` and return without rethrowing. Otherwise rethrow, so `Feedback` shows the generic message as today.

- [ ] **Step 2: Detail screens**

In each `ClientDetail` save handler:
- `const related = splitOrigins(form.relatedOrigins)`;
- if `!sameOrigins(related, client.relatedOrigins)`, set `body.relatedOrigins = related`. An emptied field sends `[]`.
- Map the error the same way as on create. In the Console, the call is inside `guard(() => stepUp(...))`. Catch around the `guard` result the way the screen already handles a failed save. Do not catch inside `stepUp`, so a step-up refusal is not swallowed.
- Render `<WellKnownPanel rpId={client.rpId} relatedOrigins={client.relatedOrigins} strings={t.clientForm} copy={…} />` in the panel stack after the settings form. Use the app's existing `CopyStrings` source, the same object it passes to `ShownOnce` or `CopyButton` today.

- [ ] **Step 3: Verify**

Run: `pnpm --filter portal-web test && pnpm --filter console-web test && pnpm -r typecheck && pnpm -r lint`
Expected: PASS.

Then check by hand against the local stack, following `docs/reference/development.md` for how to run the apps locally:
- create a client with one related origin;
- the detail page shows the panel with the sorted JSON;
- type `https://x.<rpId>` and save: the `under_rp_id` message appears under the textarea;
- clear the field and save: the panel disappears.

If the local stack cannot run, say so in the report instead of claiming the check.

- [ ] **Step 4: Commit**

```bash
git add portal-web/src/screens/ console-web/src/screens/
git commit -m "feat(web): edit related origins and show the file to host on the client page"
```

---

### Task 8: Docs and the final gate

**Files:**
- Modify: `docs/reference/api.md`:
  - the client fields table;
  - the error section;
  - "One client for many apps" (line 199).
- Modify: `docs/reference/portal.md`, `docs/reference/console.md`
- Create: `docs/memo/related-origins.md`

**Interfaces:**
- Consumes: the behaviour shipped in Tasks 1–7. The docs describe it, they do not change it.

- [ ] **Step 1: `api.md`**

- Add the `relatedOrigins` row: optional, `https` only, not under the `rpId`, at most 20 entries and 5 labels, returned sorted, `[]` clears it on PATCH.
- Add the `400 invalid_client` shape with `field`/`reason`, and the six reasons with one line each.
- Rewrite "One client for many apps" so it covers:
  - subdomains go in `origins`;
  - other domains go in `relatedOrigins`;
  - the file at `https://<rpId>/.well-known/webauthn`, with its exact JSON shape and serving rules (HTTPS, no redirect, `application/json`);
  - the 5-label limit, with the `pages.dev` example (each project is its own label);
  - browser support: Chrome and Edge 128+, Safari 18+, not Firefox;
  - detect support with `PublicKeyCredential.getClientCapabilities()` → `relatedOrigins`, and fall back to the PIN.

  Use example domains (`example.com`, `example.net`), not Infinity's.

- [ ] **Step 2: `portal.md` and `console.md`**

One short paragraph each: the new field on the client form, and the "File to host" panel on the client page. In `console.md`, state that a change needs the `update-client` step-up, like `origins`.

- [ ] **Step 3: `docs/memo/related-origins.md`**

Follow the shape of the existing memos (for example `docs/memo/recovery-codes.md`). Give one short section per decision, each with its reason, taken from the spec §1 and §2:
- a separate field rather than a looser `origins`;
- no fetch of the file (SSRF, and a check true only at that moment);
- label counting with the Public Suffix List, and its limit (the list is compiled in, so new suffixes come with a dependency bump);
- tenant-editable with no new step-up (the field grants nothing without the file on the `rpId`'s domain).

Link the memo from `api.md` "One client for many apps".

- [ ] **Step 4: Full gate**

Run: `PATH="$HOME/go/bin:$PATH" pnpm run check`, with DynamoDB Local running.
Expected: exit 0. If it fails, fix the cause in the task that owns it. Do not weaken a test.

- [ ] **Step 5: Commit**

```bash
git add docs/
git commit -m "docs: related origins in the API, Portal and Console references; memo"
```
