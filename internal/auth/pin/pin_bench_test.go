package pin

import "testing"

// BenchmarkHash measures one argon2id derivation at the Current cost: the price of every PIN
// verification, and so what the verify function's memory size has to buy.
func BenchmarkHash(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Hash("493817"); err != nil {
			b.Fatal(err)
		}
	}
}
