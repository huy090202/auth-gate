// Package recoverycode makes and normalises recovery codes. The Portal and
// AuthGate both use it, so a code is spelled the same way in both.
package recoverycode

import (
	"crypto/rand"
	"fmt"
	"strings"
)

const (
	// alphabet is Crockford's base32: no I, L, O or U.
	alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	// Count is the number of codes in one set.
	Count = 10
	// Len is the characters in one code, shown as XXXXX-XXXXX.
	Len = 10
)

// New makes a set of Count random codes. Thirty-two symbols divide 256, so a
// byte's low five bits are uniform.
func New() ([]string, error) {
	codes := make([]string, Count)
	buf := make([]byte, Len)
	for i := range codes {
		if _, err := rand.Read(buf); err != nil {
			return nil, fmt.Errorf("recovery code: %w", err)
		}
		raw := make([]byte, Len)
		for j, b := range buf {
			raw[j] = alphabet[b&31]
		}
		codes[i] = string(raw[:5]) + "-" + string(raw[5:])
	}
	return codes, nil
}

// Normalise is the one spelling of a code used to hash and to compare:
// upper case, spaces and dashes dropped, then the dash put back in the middle.
// Anything that is not ten characters long keeps no dash, so it matches nothing.
func Normalise(s string) string {
	s = strings.ToUpper(s)
	s = strings.NewReplacer(" ", "", "-", "").Replace(s)
	if len(s) != Len {
		return s
	}
	return s[:5] + "-" + s[5:]
}
