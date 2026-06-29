package store

import (
	"math"
	"testing"
)

func TestVectorRoundTrip(t *testing.T) {
	t.Parallel()
	in := []float32{0, 1, -1, 0.5, -0.25, 3.14159, 1e-7, -2.5e3}
	lit := encodeVector(in)
	out, err := decodeVector(lit)
	if err != nil {
		t.Fatalf("decodeVector(%q): %v", lit, err)
	}
	if len(out) != len(in) {
		t.Fatalf("len = %d, want %d", len(out), len(in))
	}
	for i := range in {
		if math.Abs(float64(in[i]-out[i])) > 1e-4 {
			t.Fatalf("element %d: got %v, want %v", i, out[i], in[i])
		}
	}
}

func TestDecodeVector_Empty(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"[]", "", "  []  "} {
		v, err := decodeVector(s)
		if err != nil {
			t.Fatalf("decodeVector(%q): %v", s, err)
		}
		if len(v) != 0 {
			t.Fatalf("decodeVector(%q) len = %d, want 0", s, len(v))
		}
	}
}
