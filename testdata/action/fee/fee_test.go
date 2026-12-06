package fee

import "testing"

func TestFee(t *testing.T) {
	if got := Fee(1000); got <= 0 {
		t.Fatalf("Fee(1000) = %d, want a positive fee", got)
	}
}
