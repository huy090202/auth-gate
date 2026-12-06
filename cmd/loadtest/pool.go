package main

import (
	"math/rand/v2"
	"slices"
	"sync"

	"github.com/descope/virtualwebauthn"
)

// Subject is one seeded subject and what the load test holds to verify it.
// Codes are the unspent recovery codes, spent from the front.
type Subject struct {
	ID           string
	PIN          string
	HasPasskey   bool
	Cred         *virtualwebauthn.Credential
	Codes        []string
	RecoveryLeft int
}

// eligible reports whether s can serve a verification of kind.
func (s Subject) eligible(kind string) bool {
	switch kind {
	case kindPasskey:
		return s.HasPasskey
	case kindRecovery:
		return s.RecoveryLeft > 0
	default:
		return true
	}
}

// Pool hands out subjects one verification at a time: a subject taken is not
// handed out again until it is put back.
type Pool struct {
	mu       sync.Mutex
	rnd      *rand.Rand
	subjects []Subject
	busy     []bool
	index    map[string]int
}

// NewPool returns a pool of subjects, all free. rnd is used under the pool's
// lock only.
func NewPool(subjects []Subject, rnd *rand.Rand) *Pool {
	p := &Pool{rnd: rnd, subjects: slices.Clone(subjects), busy: make([]bool, len(subjects)), index: map[string]int{}}
	for i, s := range subjects {
		p.index[s.ID] = i
	}
	return p
}

// tries is how many random eligible subjects Take looks at before it gives up.
const tries = 3

// Take picks a random free subject eligible for kind. It looks at up to three
// random eligible subjects; when all three are busy, or none is eligible, it
// returns false and the start counts as dropped.
func (p *Pool) Take(kind string) (Subject, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var eligible []int
	for i, s := range p.subjects {
		if s.eligible(kind) {
			eligible = append(eligible, i)
		}
	}
	if len(eligible) == 0 {
		return Subject{}, false
	}
	for range tries {
		i := eligible[p.rnd.IntN(len(eligible))]
		if !p.busy[i] {
			p.busy[i] = true
			return p.subjects[i], true
		}
	}
	return Subject{}, false
}

// Put returns a subject taken from the pool, with its updated state.
func (p *Pool) Put(s Subject) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i, ok := p.index[s.ID]
	if !ok {
		return
	}
	p.subjects[i] = s
	p.busy[i] = false
}
