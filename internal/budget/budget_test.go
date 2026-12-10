package budget_test

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"jobpilot/internal/aiusage"
	"jobpilot/internal/budget"
	"jobpilot/internal/testpg"
)

func TestLedger(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	l := &budget.Ledger{Pool: pool, LimitUSD: 1}
	for _, u := range []aiusage.Usage{
		{Service: "matcher", Purpose: "match", Model: "m", InputTokens: 10, CostUSD: 0.25},
		{Service: "cv-editor", Purpose: "cv_generate", Model: "m", VacancyID: 0, CostUSD: 0.125},
	} {
		if err := l.Record(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for name, f := range map[string]func(context.Context) (float64, error){
		"Spent": l.Spent, "SpentToday": l.SpentToday,
	} {
		got, err := f(ctx)
		if err != nil || math.Abs(got-0.375) > 1e-9 {
			t.Fatalf("%s = %v, %v; want 0.375", name, got, err)
		}
	}
	rem, _ := l.Remaining(ctx)
	if math.Abs(rem-0.625) > 1e-9 {
		t.Fatalf("Remaining = %v", rem)
	}
}

func TestHirifyTake(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()

	tests := []struct {
		name   string
		action string
		limit  int
		calls  int
		want   int // successful takes
	}{
		{"zero limit", "zero", 0, 3, 0},
		{"under limit", budget.ActionRead, 10, 4, 4},
		{"hits limit", budget.ActionReveal, 2, 5, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok := 0
			for range tc.calls {
				took, err := budget.HirifyTake(ctx, pool, tc.action, tc.limit)
				if err != nil {
					t.Fatal(err)
				}
				if took {
					ok++
				}
			}
			if ok != tc.want {
				t.Fatalf("takes = %d, want %d", ok, tc.want)
			}
			used, err := budget.HirifyUsedToday(ctx, pool, tc.action)
			if err != nil || used != tc.want {
				t.Fatalf("used = %d, %v; want %d", used, err, tc.want)
			}
		})
	}

	// Refund gives one back, never below zero.
	if err := budget.HirifyRefund(ctx, pool, budget.ActionReveal); err != nil {
		t.Fatal(err)
	}
	if used, _ := budget.HirifyUsedToday(ctx, pool, budget.ActionReveal); used != 1 {
		t.Fatalf("after refund used = %d, want 1", used)
	}
	_ = budget.HirifyRefund(ctx, pool, "zero")
	if used, _ := budget.HirifyUsedToday(ctx, pool, "zero"); used != 0 {
		t.Fatalf("refund went below zero: %d", used)
	}
}

func TestHirifyTakeConcurrent(t *testing.T) {
	pool := testpg.New(t)
	ctx := context.Background()
	const limit = 25
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			took, err := budget.HirifyTake(ctx, pool, "conc", limit)
			if err != nil {
				t.Error(err)
			}
			if took {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != limit {
		t.Fatalf("concurrent takes = %d, want %d", ok.Load(), limit)
	}
}
