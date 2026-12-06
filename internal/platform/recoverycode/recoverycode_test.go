package recoverycode

import (
	"regexp"
	"testing"
)

// Why: the normalised spelling is what gets hashed, so a drift here makes every
// stored code unusable (or lets a malformed input match one).
func TestNormalise(t *testing.T) {
	for in, want := range map[string]string{"abcde-fghij": "ABCDE-FGHIJ", "ABCDEFGHIJ": "ABCDE-FGHIJ", " abcde fghij ": "ABCDE-FGHIJ",
		"ab-cd-ef-gh-ij": "ABCDE-FGHIJ", "short": "SHORT"} {
		if got := Normalise(in); got != want {
			t.Errorf("Normalise(%q) = %q, want %q", in, got, want)
		}
	}
}

// Why: a set with a bad shape or a repeated code would hand users codes they
// cannot type or that collide on one stored key.
func TestNewCodesShape(t *testing.T) {
	codes, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != Count {
		t.Fatalf("got %d codes, want %d", len(codes), Count)
	}
	shape := regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{5}-[0-9A-HJKMNP-TV-Z]{5}$`)
	seen := map[string]bool{}
	for _, c := range codes {
		if !shape.MatchString(c) {
			t.Errorf("code has the wrong shape")
		}
		if seen[c] {
			t.Errorf("a code repeats within one set")
		}
		seen[c] = true
	}
}
