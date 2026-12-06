package main

import (
	"math/rand/v2"
	"sync"
	"testing"
)

func TestPoolNeverHandsOutABusySubject(t *testing.T) {
	subjects := make([]Subject, 5)
	for i := range subjects {
		subjects[i] = Subject{ID: string(rune('a' + i)), PIN: "135790"}
	}
	p := NewPool(subjects, rand.New(rand.NewPCG(1, 2))) //nolint:gosec // G404: test pick order, not a security value

	var (
		mu   sync.Mutex
		held = map[string]bool{}
		wg   sync.WaitGroup
	)
	for range 50 {
		wg.Go(func() {
			for range 1000 {
				s, ok := p.Take("pin_ok")
				if !ok {
					continue
				}
				mu.Lock()
				if held[s.ID] {
					t.Errorf("subject %s handed out twice", s.ID)
				}
				held[s.ID] = true
				mu.Unlock()

				mu.Lock()
				held[s.ID] = false
				mu.Unlock()
				p.Put(s)
			}
		})
	}
	wg.Wait()
}

func TestPoolEligibility(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: test pick order, not a security value

	p := NewPool([]Subject{{ID: "a"}, {ID: "b"}}, rnd)
	if _, ok := p.Take("passkey"); ok {
		t.Error("Take(passkey) = true with no passkey subject")
	}

	p = NewPool([]Subject{{ID: "spent", RecoveryLeft: 0}, {ID: "fresh", RecoveryLeft: 3, Codes: []string{"x", "y", "z"}}}, rnd)
	for range 20 {
		s, ok := p.Take("recovery")
		if !ok || s.ID != "fresh" {
			t.Fatalf("Take(recovery) = %q, %v; want fresh, true", s.ID, ok)
		}
		p.Put(s)
	}
}
