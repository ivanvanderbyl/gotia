package checkout

import "testing"

func TestLabel(t *testing.T) {
	if got := Label(7); got != "order 7" {
		t.Fatalf("Label(7) = %q", got)
	}
}
