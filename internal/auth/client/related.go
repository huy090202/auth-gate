package client

import (
	"net"
	"net/url"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// Reason codes of a refused relatedOrigins.
const (
	reasonNotHTTPS       = "not_https_origin"
	reasonUnderRPID      = "under_rp_id"
	reasonNoRegistrable  = "no_registrable_domain"
	reasonDuplicate      = "duplicate_origin"
	reasonTooManyLabels  = "too_many_labels"
	reasonTooManyEntries = "too_many_related_origins"
)

const (
	maxRelatedOrigins = 20
	maxRelatedLabels  = 5
)

// FieldError is a validation failure tied to one input field. It wraps
// ErrInvalid, so errors.Is(err, ErrInvalid) stays true. Msg is a short
// sentence for logs; it holds no secret.
type FieldError struct{ Field, Reason, Msg string }

func (e *FieldError) Error() string { return ErrInvalid.Error() + ": " + e.Msg }

// Unwrap returns ErrInvalid.
func (e *FieldError) Unwrap() error { return ErrInvalid }

func relatedErr(reason, msg string) error {
	return &FieldError{Field: "relatedOrigins", Reason: reason, Msg: msg}
}

// validateRelatedOrigins checks the relatedOrigins of a client whose lower-cased
// rpId is rpID. The first failing rule wins.
func validateRelatedOrigins(rpID string, origins, related []string) error {
	if len(related) > maxRelatedOrigins {
		return relatedErr(reasonTooManyEntries, "relatedOrigins has more than 20 entries")
	}
	key := func(u *url.URL) string { return strings.ToLower(u.Scheme + "://" + u.Host) }
	seen := make(map[string]bool, len(related)+len(origins))
	for _, o := range origins {
		if u, err := url.Parse(o); err == nil {
			seen[key(u)] = true
		}
	}
	labels := map[string]bool{}
	for _, o := range related {
		u, err := url.Parse(o)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" ||
			u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return relatedErr(reasonNotHTTPS, "related origin must be https://host[:port] with no path")
		}
		host := strings.ToLower(u.Hostname())
		if !plainHost(host) || !plainPort(u.Host, u.Hostname()) {
			return relatedErr(reasonNotHTTPS, "related origin must be https://host[:port] with a plain ASCII host name")
		}
		if host == rpID || strings.HasSuffix(host, "."+rpID) {
			return relatedErr(reasonUnderRPID, "related origin must not be under the rpId")
		}
		etld1, err := publicsuffix.EffectiveTLDPlusOne(host)
		if net.ParseIP(host) != nil || err != nil {
			return relatedErr(reasonNoRegistrable, "related origin has no registrable domain")
		}
		k := key(u)
		if seen[k] {
			return relatedErr(reasonDuplicate, "duplicate related origin")
		}
		seen[k] = true
		ps, _ := publicsuffix.PublicSuffix(etld1)
		labels[strings.TrimSuffix(etld1, "."+ps)] = true
	}
	if len(labels) > maxRelatedLabels {
		return relatedErr(reasonTooManyLabels, "relatedOrigins spans more than 5 labels")
	}
	return nil
}

// plainHost reports whether host (lower-cased) is made of ASCII LDH labels: what a
// browser sends in an Origin header. No wildcard, no IDN (the tenant types punycode).
func plainHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, l := range strings.Split(host, ".") {
		if len(l) < 1 || len(l) > 63 {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// plainPort reports whether the port part of hostPort, if there is one, is 1-65535.
func plainPort(hostPort, hostname string) bool {
	rest := strings.TrimPrefix(hostPort, hostname)
	if rest == "" {
		return true
	}
	p, ok := strings.CutPrefix(rest, ":")
	if !ok || p == "" || len(p) > 5 {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
		n = n*10 + int(p[i]-'0')
	}
	return n >= 1 && n <= 65535
}
