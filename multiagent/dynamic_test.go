package multiagent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ganeshdipdumbare/kritrim"
)

// teamFactory builds each agent from a queue of mock turns keyed by name,
// and records what it was asked to build.
type teamFactory struct {
	mu     sync.Mutex
	turns  map[string][]kritrim.Turn
	builds []Build
}

func (f *teamFactory) build(ctx context.Context, b Build) (*kritrim.Agent, error) {
	f.mu.Lock()
	f.builds = append(f.builds, b)
	turns := f.turns[b.Spec.Name]
	f.mu.Unlock()
	return kritrim.New(kritrim.Config{Model: kritrim.Mock(turns...), Instructions: b.Spec.Instructions, Tools: b.Tools, Hooks: b.Hooks})
}

func runTeam(t *testing.T, tool kritrim.Tool, args map[string]any) (string, error) {
	t.Helper()
	parent, err := kritrim.New(kritrim.Config{Model: kritrim.Mock(), Tools: []kritrim.Tool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	return parent.CallTool(context.Background(), tool.Name, args)
}

func agentsArg(specs ...map[string]any) []any {
	out := make([]any, len(specs))
	for i, s := range specs {
		out[i] = s
	}
	return out
}

func TestTeamSequence(t *testing.T) {
	f := &teamFactory{turns: map[string][]kritrim.Turn{
		"draft":  {{Text: "draft text", Usage: kritrim.Usage{In: 10, Out: 5}}},
		"review": {{Text: "reviewed", Usage: kritrim.Usage{In: 10, Out: 5}}},
	}}
	tool, err := TeamTool(TeamConfig{Factory: f.build})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "write",
		"agents": agentsArg(
			map[string]any{"name": "draft", "instructions": "draft it"},
			map[string]any{"name": "review", "instructions": "review it"},
		)})
	if err != nil || out != "reviewed" {
		t.Fatalf("%q %v", out, err)
	}
	if len(f.builds) != 2 || f.builds[0].Spec.Instructions != "draft it" {
		t.Fatalf("builds %+v", f.builds)
	}
}

func TestTeamSwarm(t *testing.T) {
	f := &teamFactory{turns: map[string][]kritrim.Turn{
		"triage": {kritrim.TurnTool("handoff_to_expert", map[string]any{"task": "deep dive"}), {Text: "handing off"}},
		"expert": {{Text: "expert answer"}},
	}}
	tool, _ := TeamTool(TeamConfig{Factory: f.build})
	out, err := runTeam(t, tool, map[string]any{"mode": "swarm", "task": "help",
		"agents": agentsArg(
			map[string]any{"name": "triage", "instructions": "route"},
			map[string]any{"name": "expert", "instructions": "answer", "description": "knows things"},
		)})
	if err != nil || out != "expert answer" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestTeamToolAllowlist(t *testing.T) {
	search := kritrim.NewTool("search", "s", func(ctx context.Context, in struct{}) (string, error) { return "r", nil })
	f := &teamFactory{turns: map[string][]kritrim.Turn{"a": {{Text: "ok"}}}}
	tool, _ := TeamTool(TeamConfig{Factory: f.build, Tools: []kritrim.Tool{search}})

	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x",
		"agents": agentsArg(map[string]any{"name": "a", "instructions": "i", "tools": []any{"shell"}})}); err == nil {
		t.Fatal("tool outside the allowlist accepted")
	}
	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x",
		"agents": agentsArg(map[string]any{"name": "a", "instructions": "i", "tools": []any{"search"}})}); err != nil {
		t.Fatal(err)
	}
	if got := f.builds[len(f.builds)-1].Tools; len(got) != 1 || got[0].Name != "search" {
		t.Fatalf("tools %+v", got)
	}
	if !strings.Contains(tool.Description, "search") {
		t.Fatalf("description %q", tool.Description)
	}
}

func TestTeamNoRecursion(t *testing.T) {
	inner, _ := TeamTool(TeamConfig{Factory: (&teamFactory{}).build})
	if _, err := TeamTool(TeamConfig{Factory: (&teamFactory{}).build, Tools: []kritrim.Tool{inner}}); err == nil {
		t.Fatal("team tool allowed on its own sub-agents")
	}
}

func TestTeamLimits(t *testing.T) {
	f := &teamFactory{turns: map[string][]kritrim.Turn{}}
	tool, _ := TeamTool(TeamConfig{Factory: f.build, MaxAgents: 2})
	many := agentsArg(
		map[string]any{"name": "a", "instructions": "i"},
		map[string]any{"name": "b", "instructions": "i"},
		map[string]any{"name": "c", "instructions": "i"},
	)
	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x", "agents": many}); err == nil {
		t.Fatal("MaxAgents not enforced")
	}
	dup := agentsArg(map[string]any{"name": "a", "instructions": "i"}, map[string]any{"name": "a", "instructions": "i"})
	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x", "agents": dup}); err == nil {
		t.Fatal("duplicate names accepted")
	}
	bad := agentsArg(map[string]any{"name": "has space", "instructions": "i"})
	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x", "agents": bad}); err == nil {
		t.Fatal("bad name accepted")
	}
	if _, err := runTeam(t, tool, map[string]any{"mode": "graph", "task": "x", "agents": dup[:1]}); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if len(f.builds) != 0 {
		t.Fatalf("built agents for an invalid team: %d", len(f.builds))
	}
}

func TestTeamTokenBudget(t *testing.T) {
	f := &teamFactory{turns: map[string][]kritrim.Turn{
		"a": {{Text: "one", Usage: kritrim.Usage{In: 60, Out: 0}}},
		"b": {{Text: "two", Usage: kritrim.Usage{In: 60, Out: 0}}},
		"c": {{Text: "three"}},
	}}
	tool, _ := TeamTool(TeamConfig{Factory: f.build, Tokens: 100})
	_, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x", "agents": agentsArg(
		map[string]any{"name": "a", "instructions": "i"},
		map[string]any{"name": "b", "instructions": "i"},
		map[string]any{"name": "c", "instructions": "i"},
	)})
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("budget not enforced: %v", err)
	}
}

func TestTeamFactoryError(t *testing.T) {
	tool, _ := TeamTool(TeamConfig{Factory: func(ctx context.Context, b Build) (*kritrim.Agent, error) {
		return nil, errors.New("no models left")
	}})
	if _, err := runTeam(t, tool, map[string]any{"mode": "sequence", "task": "x",
		"agents": agentsArg(map[string]any{"name": "a", "instructions": "i"})}); err == nil {
		t.Fatal("factory error swallowed")
	}
	if _, err := TeamTool(TeamConfig{}); err == nil {
		t.Fatal("nil factory accepted")
	}
}
