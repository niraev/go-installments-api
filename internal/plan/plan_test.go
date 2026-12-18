package plan

import (
	"testing"
	"time"
)

func TestSplit(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		total   int64
		want    []int64
		wantErr bool
	}{
		{name: "even split", total: 10000, want: []int64{2500, 2500, 2500, 2500}},
		{name: "remainder goes to first", total: 10003, want: []int64{2503, 2500, 2500, 2500}},
		{name: "smallest valid total", total: 4, want: []int64{1, 1, 1, 1}},
		{name: "too small", total: 3, wantErr: true},
		{name: "negative", total: -100, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			items, err := Split(tc.total, DefaultCount, start, DefaultInterval)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", items)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var sum int64
			for i, it := range items {
				if it.AmountCents != tc.want[i] {
					t.Errorf("installment %d: got %d, want %d", i+1, it.AmountCents, tc.want[i])
				}
				if it.Seq != i+1 {
					t.Errorf("installment %d: seq %d", i+1, it.Seq)
				}
				wantDue := start.AddDate(0, 0, 14*i)
				if !it.DueDate.Equal(wantDue) {
					t.Errorf("installment %d: due %v, want %v", i+1, it.DueDate, wantDue)
				}
				sum += it.AmountCents
			}
			if sum != tc.total {
				t.Errorf("schedule sums to %d, want %d", sum, tc.total)
			}
		})
	}
}
