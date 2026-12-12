# Related origins for passkeys — design

Date: 2026-12-12. Status: draft for the owner's review. Branch `feat/related-origins`.

## 1. Purpose

A passkey is bound to one domain, the client's `rpId`. Today a client lists `origins`, and every
origin must be the `rpId` or one of its subdomains (`internal/auth/client/client.go`, the suffix check
in `CreateInput.Validate`). So one client cannot offer passkeys on sites that live on other domains.

Infinity, the first real integrator, has one production client, with `rpId` `infinity365.vn`. Three of
its hubs sit under that domain. Four do not:

- `https://hub.infi360.vn`
- `https://demo-01.hub.infi360.vn`
- `https://hub-app-c0k.pages.dev`
- `https://ja-hub-demo.pages.dev`

Today those four get PIN and recovery codes, but no passkey.

WebAuthn **Related Origin Requests** (ROR) solve this in the browser:

- A page on another origin may ask for a passkey of `rpId` X.
- The browser first fetches `https://X/.well-known/webauthn` and checks that the file lists that
  origin.
- Chrome and Edge (128+) and Safari (18+) support it. Firefox does not yet.

The server side needs only one change: AuthGate must accept the answer from that origin.

This feature adds a client field `relatedOrigins`: origins outside the `rpId` whose passkey answers
AuthGate accepts.

Decided by the owner on 2026-12-12:

1. **The field.** It is a separate field `relatedOrigins`. `origins` keeps its rule that every
   origin is under the `rpId`.
2. **Who can edit it.** Tenants can, in the Portal, and so can operators, in the Console and the
   Admin API. The same holds for `origins` today.
3. **The `.well-known` file.** AuthGate never fetches it. The Portal and the Console show the exact
   file content to host, with a Copy button.
4. **The label limit.** Browsers read at most 5 distinct labels from the file. AuthGate counts the
   labels with the Public Suffix List (`golang.org/x/net/publicsuffix`) and refuses more than 5.

Done means:

1. A client can be created or patched with `relatedOrigins` through:
   - the Admin API;
   - the Portal routes (`/api/portal/*`);
   - the Portal web app;
   - the Console web app.

   Every client view returns the field.
2. For both registration and assertion, a passkey answer from an origin in `relatedOrigins` verifies.
   An answer from an origin in neither list is still refused.
3. The client detail page shows the file to host at `https://<rpId>/.well-known/webauthn`.
4. The tests in §9 pass, and `pnpm run check` passes with the Go tests against DynamoDB Local.
5. Stg is deployed by CI and prod by `deploy-prod.yml`. The owner saves the four related origins on
   Infinity's production client, and a passkey works on one Infinity demo hub in Chrome and Safari.

## 2. Non-goals

- **Fetching or checking the `.well-known` file from AuthGate,** at save time or later. That would
  mean outbound calls to hosts a tenant chooses (SSRF), and a check that is true only at that moment.
- **Hosting the file for the integrator.** It must live on the `rpId`'s own domain, which AuthGate
  does not serve.
- **Iframes across origins** (`topOrigin`, `crossOrigin: true`). Unchanged; still refused.
- **Discoverable passkeys,** that is sign-in with no username. This is a separate feature.
- **A browser-support switch on the server.** The integrator detects support in the browser
  (`PublicKeyCredential.getClientCapabilities()` → `relatedOrigins`) and falls back to the PIN.
- **The public docs site** (repository `auth-app`). It gets the new field in a follow-up branch there.

## 3. Data model

`client.Client` gains `RelatedOrigins []string`.

- It is stored as the String Set attribute `relatedOrigins` on the client item, like `origins`.
- When the set is empty, the attribute is absent: DynamoDB has no empty set. A patch to `[]` removes
  the attribute (`REMOVE relatedOrigins`).
- A client without the attribute reads as an empty list. Existing clients need no backfill.
- `client.Summary`, the list view, does not change.
- `client.CreateInput` gains `RelatedOrigins []string`, optional.
- `client.Patch` gains `RelatedOrigins []string`: `nil` keeps the stored value, and a non-nil empty
  slice clears it. `Patch.empty()` counts it.
- `Service.Update` merges the patch into the stored client and validates the result as a whole, as it
  does for `origins` today.

## 4. Validation

The rules are in `CreateInput.Validate`, so they run on create and on every merged update. Each
failure wraps `client.ErrInvalid` and carries a reason (§5.3).

For each entry of `relatedOrigins`:

1. It parses as `https://host[:port]`: scheme `https`, a host, no path, query, fragment or user info.
   `http` is refused, even for `localhost`. Local development uses `origins` under `rpId`
   `localhost`. Reason: `not_https_origin`.
2. The host is not the `rpId` and not under it. Such an origin belongs in `origins`, and it needs no
   ROR. Reason: `under_rp_id`.
3. The host has a registrable domain. Reason: `no_registrable_domain`. This refuses:
   - an IP address;
   - a host that is itself a public suffix, such as `pages.dev`;
   - a host for which `publicsuffix.EffectiveTLDPlusOne` errors.
4. It appears once in `relatedOrigins`, and it is not also in `origins`. Comparison is exact, after
   lower-casing the scheme and host. Reason: `duplicate_origin`.

For the list as a whole:

5. **At most 5 distinct labels.** A label is the registrable domain without its public suffix:
   - `hub.infi360.vn` and `demo-01.hub.infi360.vn` are both `infi360`;
   - `hub-app-c0k.pages.dev` is `hub-app-c0k`, because `pages.dev` is a public suffix.

   The `rpId`'s own origins are not counted: they are not listed in the file. Reason:
   `too_many_labels`.
6. **At most 20 entries,** which bounds the item size. Many subdomains can share one label. Reason:
   `too_many_related_origins`.

The order of entries does not matter. With at most 5 labels, the browser reads every entry. Views
return the list sorted.

The `rpId`, `origins`, the PIN policy and the token lifetime rules do not change.

## 5. API

### 5.1 AuthGate

- `POST /api/clients`, under the admin key, accepts an optional `relatedOrigins: string[]`. So does
  `POST /api/portal/clients`, under the portal key and `x-tenant-id`.
- `PATCH /api/clients/{id}` and the Portal route's patch accept `relatedOrigins`:
  - absent leaves it unchanged;
  - `[]` clears it;
  - `null` decodes like absent, as it does for `origins` today.

  `decodePatch` is shared by both routes. `rpId` and, on the Portal route, `rateLimit` are still
  refused.
- `clientView` always has `relatedOrigins`, with `[]` when there are none, like `origins`. This is an
  additive change. Callers that ignore unknown fields are unaffected.

### 5.2 Portal and Console backends

- **Portal** (`internal/portal/clients.go`):
  - create passes `relatedOrigins` through;
  - update takes it as `*[]string`, so that "absent" and `[]` stay distinct, as `origins` does.
- **Console** (`internal/console/clients.go`): the same, against the Admin API.
- **Audit:**
  - Create records the detail `relatedOrigins`, the entries joined with `,`.
  - The Portal's update adds `relatedOrigins` to its `fields` detail.
  - The Console's update records the new value, as it does for `origins`.
- **No step-up,** as for `origins`. The field cannot open passkeys to an origin unless the `rpId`'s
  domain hosts a file that lists it.

### 5.3 The validation reason

A validation failure on `relatedOrigins` answers:

```text
400 {"error": "invalid_client", "field": "relatedOrigins", "reason": "<reason>"}
```

`reason` is one of the six codes in §4. Today `invalid_client` carries no detail, and that stays true
for every other validation failure. The two keys are additive.

`internal/platform/webapi` passes `field` and `reason` through, by adding them to `authGateExtra`, so
the Portal and the Console web apps can show a specific message.

## 6. WebAuthn

`webauthn.For(c)` builds the relying party with:

- `RPID: c.RPID`, unchanged;
- `RPOrigins: c.Origins` followed by `c.RelatedOrigins`.

go-webauthn v0.18.2 does two things, in both ceremonies:

- it checks that `clientDataJSON.origin` is in `RPOrigins` (`CollectedClientData.Verify`);
- it checks the `rpIdHash` in the authenticator data against `RPID`.

A passkey made on `hub.infi360.vn` is therefore bound to `infinity365.vn`, and it works on every hub of
the client. No other code reads `Origins` for WebAuthn.

## 7. Web apps

The Portal (`portal-web`) and the Console (`console-web`) both change in the shared client form, in
`ClientNew`, and in `ClientDetail`. The helpers are in `@authgate/web-kit/clients`.

- **A new textarea, "Related origins (optional)",** sits under "Allowed origins", one origin per line.
  It is parsed with `splitOrigins`. Its help text: "Sites outside the relying party id that may use
  its passkeys. Each one must also be listed in https://<rpId>/.well-known/webauthn."
  - On create, the field is sent only when it is not empty.
  - On edit, it is sent when it changed, and an emptied field sends `[]`.
- **A `400 invalid_client` with `field: "relatedOrigins"`** shows the message for its `reason` under
  that textarea, with one string per reason. Any other `invalid_client` keeps today's generic
  message.
- **A "File to host" panel** appears on the detail page when the client has related origins. It
  shows:
  - the URL `https://<rpId>/.well-known/webauthn`;
  - the JSON `{"origins": [...]}`, built from `relatedOrigins` in a new web-kit helper with a test,
    with a Copy button;
  - this note: "Serve it over HTTPS, with no redirect, as `Content-Type: application/json`. Browsers
    without Related Origin Requests support (Firefox today) cannot use passkeys on these sites."
- Every new string has an English and a Vietnamese copy. The existing `strings.test.ts` keeps the two
  in step.

## 8. Docs

- **`docs/reference/api.md`:**
  - add `relatedOrigins` to the client fields;
  - add the `400 invalid_client` `field`/`reason` shape;
  - rewrite "One client for many apps" around ROR: the rules, the 5-label limit, browser support,
    the file, and the PIN fallback.
- **`docs/reference/portal.md`** and **`docs/reference/console.md`:** add the field and the "File to
  host" panel.
- **`docs/memo/related-origins.md`** (new) records the reasons behind each choice:
  - a separate field, rather than a looser `origins`;
  - no fetch of the file;
  - Public Suffix List label counting;
  - tenant-editable, with no step-up.
- **The `auth-app` repository** (follow-up, not this branch) adds the field to the public docs'
  `setup` and `api` pages.

## 9. Tests

Each test states why it exists.

- **`internal/auth/client` validation** (table test):
  - `http` is refused;
  - an origin under the `rpId` is refused with `under_rp_id`;
  - an IP address and `pages.dev` are refused with `no_registrable_domain`;
  - a duplicate within the list, and one also in `origins`, are refused;
  - 5 labels pass, and 6 are refused with `too_many_labels`;
  - several subdomains under one label pass;
  - 21 entries are refused;
  - a merged patch of `[]` clears the field.
- **`internal/auth/client` store** (DynamoDB Local):
  - the field round-trips;
  - a patch to `[]` removes the attribute;
  - an item without the attribute reads as an empty list.
- **`internal/auth/webauthn`:**
  - registration and assertion from an origin in `relatedOrigins` succeed. These use the existing
    `virtualwebauthn` fixture, with the `rpId` unchanged and the origin on another domain;
  - an origin in neither list is still refused.
- **`internal/auth/handler`:**
  - the Admin API and Portal route create and patch accept the field;
  - a refused value answers `invalid_client` with `field` and `reason`;
  - the client view always carries `relatedOrigins`.
- **`internal/portal` and `internal/console`:**
  - `relatedOrigins` passes through on create and update;
  - the audit detail is recorded;
  - `field` and `reason` reach the browser.
- **Bruno `bruno/02-clients`:**
  - create a client with `relatedOrigins`;
  - a patch with an origin under the `rpId` answers `400 invalid_client` with reason `under_rp_id`.
- **web-kit:** the file JSON helper.
- **Web apps:** the related-origins reason maps to its message.

A real-browser check is manual, after deploy, and it follows Infinity's guide: one demo hub first, in
Chrome and Safari.

## 10. Rollout

1. Merge. CI deploys stg. No migration is needed.
2. Run `deploy-prod.yml` on the merge commit.
3. The owner, in the prod Portal, sets `relatedOrigins` on Infinity's production client to the four
   origins in §1. The detail page then shows the file content.
4. Infinity publishes `https://infinity365.vn/.well-known/webauthn` and turns passkeys on for one demo
   hub, then for `hub.infi360.vn`.

## 11. Known limits

- AuthGate cannot tell whether the file is hosted or correct. A missing file shows up in the browser
  as a failed passkey prompt on that hub. The PIN still works.
- Firefox, and older Chrome and Safari, cannot use passkeys on related origins.
- The Public Suffix List is compiled into `golang.org/x/net/publicsuffix`, so a suffix added later
  is counted only after a dependency bump.
- A tenant can list any origin, as it can name any `rpId` today. Without the file on the `rpId`'s
  domain, that grants nothing.
