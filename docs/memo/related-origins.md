# Related origins: a separate field, no fetch of the file, labels counted with the Public Suffix List

## Decision

A client has a field `relatedOrigins`: origins outside the `rpId` whose passkey answers AuthGate accepts.

- `origins` keeps its rule that every origin is the `rpId` or under it.
- AuthGate never fetches `https://<rpId>/.well-known/webauthn`. The Portal and the Console show the exact content to host.
- At most 5 distinct labels and 20 entries, counted with the Public Suffix List.
- Tenants and operators edit the field alike. The Console asks for its usual `update-client` step-up; no new step-up exists.

## Context

A passkey is bound to the `rpId`. A system with hubs on other domains cannot use one client for them, so those hubs got the PIN and recovery codes but no passkey. WebAuthn Related Origin Requests let a page on another origin ask for a passkey of the `rpId`, if the file on the `rpId`'s domain lists that origin. The server's only job is to accept the answer from that origin. Routes, reasons and the file are in the [API reference](../reference/api.md#one-client-for-many-apps).

## Why a separate field

Loosening `origins` would drop its simple rule: every entry is under the `rpId`, so the browser needs no file and the check is a suffix match. A separate field keeps that rule, and keeps the risky part visible. An origin in `relatedOrigins` works only if the file says so. The rules differ too: `relatedOrigins` is `https` only, refuses anything under the `rpId` (it belongs in `origins`), and has limits that `origins` does not need. A client with no related origins behaves exactly as before, and existing clients need no backfill.

## Why AuthGate does not fetch the file

A fetch at save time would make AuthGate call hosts a tenant chooses. That is a server-side request forgery path, and it needs an allow-list, timeouts and redirect rules to be safe. It would also prove little: the file can change a minute later, so a pass is true only at that moment. The browser already fetches the file on every request and is the right judge. AuthGate shows the content to host and says what a missing file looks like: a failed passkey prompt on that hub, with the PIN still working.

## Why count labels with the Public Suffix List

Browsers read at most 5 distinct labels from the file, and ignore the rest, so a sixth origin would save fine and then fail in the browser with no sign of why. AuthGate refuses it at save time (`too_many_labels`). A label is the registrable domain without its public suffix: `hub.example.net` and `demo.hub.example.net` are one label, `example`. That is why the list is needed. On `pages.dev`, a public suffix, each project is its own label, which a naive "last two parts" rule would get wrong. The same list refuses an IP address or a bare suffix (`no_registrable_domain`).

The list is compiled into `golang.org/x/net/publicsuffix`. A suffix added later is counted only after a dependency bump, so for a new suffix AuthGate can briefly count differently from the browser. The cost is small: a count that is off by one is found when the passkey prompt fails, and the PIN still works.

## Why tenants can edit it, with no new step-up

A tenant can already name any `rpId` and any `origins`, and the Portal needs no step-up for them. The new field grants nothing by itself: a passkey answer from a related origin verifies only if the file on the `rpId`'s domain lists that origin, and the tenant who does not control that domain cannot publish the file. So the field adds no power that needs a stronger check. The Console already asks for the `update-client` step-up for any change beyond the name, and `relatedOrigins` joins that group. The audit records the field in both apps.

## What it costs

- AuthGate cannot tell whether the file is hosted or correct.
- Firefox, and Chrome before 128 and Safari before 18, cannot use passkeys on related origins. The integrator detects it with `PublicKeyCredential.getClientCapabilities()` and falls back to the PIN.
- The Public Suffix List is as old as the dependency.
- Iframes across origins (`topOrigin`, `crossOrigin: true`) are still refused.
