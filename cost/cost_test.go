package cost

import (
	"context"
	"math"
	"testing"

	"github.com/ganeshdipdumbare/kritrim"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestOf(t *testing.T) {
	tab := Table{"m": {In: 3, Out: 15, CacheRead: 0.3, CacheWrite: 3.75}}
	// 1M prompt tokens: 600k plain, 300k cache read, 100k cache write; 200k out.
	got, ok := Of(tab, "m", kritrim.Usage{In: 1_000_000, Out: 200_000, CacheRead: 300_000, CacheWrite: 100_000})
	want := 0.6*3 + 0.3*0.3 + 0.1*3.75 + 0.2*15
	if !ok || !near(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if _, ok := Of(tab, "other", kritrim.Usage{In: 1}); ok {
		t.Fatal("unknown model priced")
	}
}

func TestCacheDefaultsToInputPrice(t *testing.T) {
	got, _ := Of(Table{"m": {In: 2}}, "m", kritrim.Usage{In: 1_000_000, CacheRead: 500_000})
	if !near(got, 2) {
		t.Fatalf("got %v", got)
	}
}

func TestLookupVersionSuffix(t *testing.T) {
	tab := Table{"claude-sonnet-4": {In: 1}, "claude-sonnet-4-5": {In: 3}, "gpt-5": {In: 5}, "anthropic.claude-v2": {In: 7}, "": {In: 99}}
	cases := map[string]float64{
		"claude-sonnet-4-5":          3,
		"claude-sonnet-4-5-20250929": 3,
		"claude-sonnet-4-20250514":   1,
		"gpt-5-2025-08-07":           5,
		"anthropic.claude-v2:1":      7,
		"claude-sonnet-4-5@20250929": 3,
	}
	for model, want := range cases {
		if p, ok := tab.Lookup(model); !ok || p.In != want {
			t.Errorf("%s: %+v %v", model, p, ok)
		}
	}
	for _, model := range []string{"gpt-5-mini", "claude-sonnet-4-6", "gpt-50", "other", "gpt-5-202508"} {
		if p, ok := tab.Lookup(model); ok {
			t.Errorf("%s matched %+v", model, p)
		}
	}
}

type named struct {
	kritrim.Model
	name string
}

func (n named) Name() string { return n.name }

func TestBudgetEndsRun(t *testing.T) {
	echo := kritrim.NewTool("echo", "echo", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	model := named{kritrim.Mock(
		kritrim.Turn{ToolCalls: []kritrim.ToolCall{{ID: "1", Name: "echo"}}, Usage: kritrim.Usage{In: 400_000, Out: 0}},
		kritrim.Turn{ToolCalls: []kritrim.ToolCall{{ID: "2", Name: "echo"}}, Usage: kritrim.Usage{In: 400_000, Out: 0}},
		kritrim.Turn{Text: "never reached"},
	), "m"}
	a, err := kritrim.New(kritrim.Config{Model: model, Tools: []kritrim.Tool{echo},
		Hooks: Budget(Table{"m": {In: 1}}, 0.5)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	res, err := a.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != kritrim.StopHook || len(res.Steps) != 2 {
		t.Fatalf("stop=%s steps=%d", res.Stop, len(res.Steps))
	}
	if n := len(res.Steps[1].ToolCalls); n != 0 {
		t.Fatalf("tool calls ran past the budget: %d", n)
	}
}

func TestBudgetUnknownModelEnds(t *testing.T) {
	a, err := kritrim.New(kritrim.Config{Model: named{kritrim.Mock(kritrim.Turn{Text: "hi"}), "unpriced"},
		Hooks: Budget(Table{"m": {In: 1}}, 10)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	res, err := a.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != kritrim.StopHook {
		t.Fatalf("stop=%s", res.Stop)
	}
}

func TestBudgetIsPerRun(t *testing.T) {
	model := named{kritrim.Mock(
		kritrim.Turn{Text: "a", Usage: kritrim.Usage{In: 400_000}},
		kritrim.Turn{Text: "b", Usage: kritrim.Usage{In: 400_000}},
	), "m"}
	a, err := kritrim.New(kritrim.Config{Model: model, Hooks: Budget(Table{"m": {In: 1}}, 0.5)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := 0; i < 2; i++ {
		res, err := a.Run(context.Background(), "go")
		if err != nil {
			t.Fatal(err)
		}
		if res.Stop != kritrim.StopDone {
			t.Fatalf("run %d stop=%s", i, res.Stop)
		}
	}
}

type failing struct{ name string }

func (f failing) Name() string { return f.name }
func (failing) Generate(ctx context.Context, req kritrim.Request) (*kritrim.Response, error) {
	return nil, &kritrim.StatusError{Provider: "x", Code: 503, Status: "503"}
}
func (f failing) Stream(ctx context.Context, req kritrim.Request, emit func(kritrim.Delta)) (*kritrim.Response, error) {
	return f.Generate(ctx, req)
}

func TestBudgetPricesTheFallbackThatAnswered(t *testing.T) {
	// The cheap primary fails; the expensive fallback answers and must be
	// priced as itself.
	tab := Table{"cheap": {In: 0.01}, "pricey": {In: 100}}
	a, err := kritrim.New(kritrim.Config{
		Model:    failing{"cheap"},
		Fallback: []kritrim.Model{named{kritrim.Mock(kritrim.Turn{Text: "hi", Usage: kritrim.Usage{In: 10_000}}), "pricey"}},
		Retry:    &kritrim.Retry{Max: 1},
		Hooks:    Budget(tab, 0.5),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	res, err := a.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != kritrim.StopHook { // 10k tokens at 100/M = 1.0 > 0.5
		t.Fatalf("stop=%s: fallback priced as the primary", res.Stop)
	}
}

func TestBudgetUnpricedFallbackEnds(t *testing.T) {
	a, err := kritrim.New(kritrim.Config{
		Model:    failing{"cheap"},
		Fallback: []kritrim.Model{named{kritrim.Mock(kritrim.Turn{Text: "hi"}), "unknown"}},
		Retry:    &kritrim.Retry{Max: 1},
		Hooks:    Budget(Table{"cheap": {In: 1}}, 10),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	res, err := a.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != kritrim.StopHook {
		t.Fatalf("stop=%s", res.Stop)
	}
}
