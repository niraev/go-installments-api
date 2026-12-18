// Package plan splits an order total into a "pay in 4" installment schedule.
package plan

import (
	"errors"
	"time"
)

// Default schedule: 4 payments, one today and then every two weeks.
const (
	DefaultCount    = 4
	DefaultInterval = 14 * 24 * time.Hour
)

var ErrInvalidAmount = errors.New("total must be at least one cent per installment")

// Item is one scheduled payment.
type Item struct {
	Seq         int       // 1-based position in the schedule
	AmountCents int64     // amount due, in minor units
	DueDate     time.Time // date the payment is due
}

// Split divides totalCents into count installments starting at start.
//
// Money is kept in integer cents so no rounding error can creep in. When the
// total does not divide evenly, the leftover cents go to the first
// installment, so the sum of the schedule always equals the total.
func Split(totalCents int64, count int, start time.Time, interval time.Duration) ([]Item, error) {
	if count <= 0 || totalCents < int64(count) {
		return nil, ErrInvalidAmount
	}

	base := totalCents / int64(count)
	remainder := totalCents % int64(count)

	items := make([]Item, count)
	for i := range items {
		amount := base
		if i == 0 {
			amount += remainder
		}
		items[i] = Item{
			Seq:         i + 1,
			AmountCents: amount,
			DueDate:     start.Add(time.Duration(i) * interval).Truncate(24 * time.Hour),
		}
	}
	return items, nil
}
