// Package fee computes order fees.
package fee

// Fee returns the fee, in cents, for an amount in cents.
func Fee(amount int) int {
	return amount / 100
}
