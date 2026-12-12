import { describe, expect, it } from 'vitest';
import { relatedOriginsError } from '../src/client-form';
import { sameOrigins, wellKnownFile, wellKnownUrl } from '../src/lib/clients';

describe('related origins helpers', () => {
  // Why: this is the exact file the integrator hosts; its shape is fixed by the WebAuthn spec.
  it('builds the .well-known file and its URL', () => {
    expect(wellKnownFile(['https://hub.infi360.vn', 'https://ja-hub-demo.pages.dev']))
      .toBe('{\n  "origins": [\n    "https://hub.infi360.vn",\n    "https://ja-hub-demo.pages.dev"\n  ]\n}\n');
    expect(wellKnownUrl('infinity365.vn')).toBe('https://infinity365.vn/.well-known/webauthn');
  });

  // Why: an unchanged list typed in another order must not be sent (a step-up and an audit entry for nothing).
  it('compares origin lists ignoring order', () => {
    expect(sameOrigins(['b', 'a'], ['a', 'b'])).toBe(true);
    expect(sameOrigins(['a'], ['a', 'b'])).toBe(false);
    expect(sameOrigins([], [])).toBe(true);
  });

  // Why: each refusal reason must reach its own message; anything else keeps the generic one.
  it('maps a refusal reason to its message', () => {
    const s = { relatedReasons: { not_https_origin: 'N', under_rp_id: 'U', no_registrable_domain: 'R', duplicate_origin: 'D', too_many_labels: 'L', too_many_related_origins: 'M' } };
    expect(relatedOriginsError({ code: 'invalid_client', extras: { field: 'relatedOrigins', reason: 'under_rp_id' } }, s)).toBe('U');
    expect(relatedOriginsError({ code: 'invalid_client', extras: { field: 'relatedOrigins', reason: 'something_new' } }, s)).toBeUndefined();
    expect(relatedOriginsError({ code: 'invalid_client', extras: {} }, s)).toBeUndefined();
    expect(relatedOriginsError(new Error('x'), s)).toBeUndefined();
  });
});
