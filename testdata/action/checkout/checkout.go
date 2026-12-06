// Package checkout labels orders. It does not use package fee, so a change
// to a fee selects none of its tests.
package checkout

import "fmt"

// Label returns the label of an order.
func Label(order int) string {
	return fmt.Sprintf("order %d", order)
}
