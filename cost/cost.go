// Package cost turns token usage into an estimated price and stops a run
// that goes over a spending limit.
//
// kritrim ships no price list: prices change more often than releases. The
// caller supplies a Table, in its own currency, for the models it uses
// (illustrative numbers):
//
//	prices := cost.Table{
//		"claude-sonnet-4-5": {In: 3, Out: 15, CacheRead: 0.30, CacheWrite: 3.75},
//		"gpt-5":             {In: 1.25, Out: 10, CacheRead: 0.125},
//	}
//	usd, ok := cost.Of(prices, agent.Model(), res.Usage)
package cost

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/ganeshdipdumbare/kritrim"
)

// Price is what a model charges per million tokens. CacheRead and
// CacheWrite apply to the cached parts of the prompt; left at zero, those
// tokens are priced at In.
type Price struct {
	In         float64
	Out        float64
	CacheRead  float64
	CacheWrite float64
}

// Table maps a model name to its price. A key also matches the same model
// with a version suffix: a date ("-20250929", "-2025-09-29") or a ":" or
// "@" tag ("...-v2:0", "...@001"). It never matches a different model that
// merely shares a prefix, so "gpt-5" does not price "gpt-5-mini".
type Table map[string]Price

// Lookup returns the price for model.
func (t Table) Lookup(model string) (Price, bool) {
	if p, ok := t[model]; ok {
		return p, true
	}
	best, found := "", false
	for k := range t {
		if k != "" && strings.HasPrefix(model, k) && versionSuffix(model[len(k):]) && len(k) > len(best) {
			best, found = k, true
		}
	}
	return t[best], found
}

func versionSuffix(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == ':' || s[0] == '@' {
		return true
	}
	if s[0] != '-' {
		return false
	}
	d := strings.ReplaceAll(s[1:], "-", "")
	if len(d) != 8 || len(s[1:]) != 8 && len(s[1:]) != 10 {
		return false
	}
	for _, c := range d {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Of estimates what u cost on model. ok is false when the table has no
// price for the model.
func Of(t Table, model string, u kritrim.Usage) (float64, bool) {
	p, ok := t.Lookup(model)
	if !ok {
		return 0, false
	}
	return p.of(u), true
}

func (p Price) of(u kritrim.Usage) float64 {
	read, write := p.CacheRead, p.CacheWrite
	if read == 0 {
		read = p.In
	}
	if write == 0 {
		write = p.In
	}
	plain := max(u.In-u.CacheRead-u.CacheWrite, 0)
	return (float64(plain)*p.In + float64(u.CacheRead)*read + float64(u.CacheWrite)*write + float64(u.Out)*p.Out) / 1e6
}

// Budget returns hooks that end a run once its estimated cost exceeds
// limit. The check runs after each model call, so the call that crosses the
// limit has already been paid for; its tool calls are dropped and the run
// stops with Result.Stop == kritrim.StopHook.
//
// The budget is per run: resuming a paused thread, or a sub-agent called
// through AsTool, starts its own count. A model missing from the table
// ends the run too, since its cost cannot be bounded.
func Budget(t Table, limit float64) kritrim.Hooks {
	var mu sync.Mutex
	spent := map[string]float64{}
	return kritrim.Hooks{
		AfterModel: func(ctx context.Context, e *kritrim.ModelEvent) {
			if e.Response == nil {
				return
			}
			// Response.Model names a fallback that answered in the primary's
			// place; Request.Model is only what was asked for.
			model := e.Response.Model
			if model == "" {
				model = e.Request.Model
			}
			p, ok := t.Lookup(model)
			if !ok {
				e.End = fmt.Sprintf("cost: no price for model %q", model)
				return
			}
			id := kritrim.RunIDFrom(ctx)
			mu.Lock()
			spent[id] += p.of(e.Response.Usage)
			total := spent[id]
			mu.Unlock()
			if total > limit {
				e.End = fmt.Sprintf("cost: budget %.4f exceeded (%.4f spent)", limit, total)
			}
		},
		AfterRun: func(ctx context.Context, _ *kritrim.RunEvent) {
			mu.Lock()
			delete(spent, kritrim.RunIDFrom(ctx))
			mu.Unlock()
		},
	}
}
