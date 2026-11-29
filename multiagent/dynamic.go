package multiagent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/ganeshdipdumbare/kritrim"
)

// AgentSpec is one sub-agent the model asked for.
type AgentSpec struct {
	Name         string   `json:"name" desc:"short unique name: letters, digits, '_' or '-'"`
	Description  string   `json:"description,omitempty" desc:"what this agent is for; shown to the others in a swarm"`
	Instructions string   `json:"instructions" desc:"the agent's system prompt"`
	Tools        []string `json:"tools,omitempty" desc:"names of tools this agent may use, from the allowed list"`
}

// Build is what a TeamConfig.Factory gets for one sub-agent.
type Build struct {
	Spec AgentSpec
	// Tools are the allowlisted tools Spec named, already resolved.
	Tools []kritrim.Tool
	// Hooks enforce the team's shared token budget. Put them in the
	// agent's Config.Hooks, chained with any of your own.
	Hooks kritrim.Hooks
}

// TeamConfig configures TeamTool.
type TeamConfig struct {
	// Name is the tool's name. Default "run_team".
	Name string
	// Factory builds each sub-agent. It owns the model, limits, approval
	// and everything else in Config, so the model chooses only
	// instructions and which allowlisted tools to use.
	Factory func(ctx context.Context, b Build) (*kritrim.Agent, error)
	// Tools is the allowlist sub-agents may be given. The team tool itself
	// can never be on it, so a team cannot spawn teams.
	Tools []kritrim.Tool
	// MaxAgents caps agents per team. Default 5.
	MaxAgents int
	// MaxSteps caps agent runs per team: the sequence length, or swarm
	// handoffs plus one. Default 10.
	MaxSteps int
	// Tokens caps the tokens the whole team may use, across all its agents.
	// Default 200000.
	Tokens int
}

var specName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ErrTeamBudget is returned when a team runs out of tokens.
var ErrTeamBudget = errors.New("multiagent: team token budget exceeded")

// TeamTool lets the model assemble agents at run time and run them, as a
// sequence (each agent gets the previous one's answer) or a swarm (agents
// hand the task to each other). The model writes only names, instructions
// and a choice of allowlisted tools; Factory builds every agent, so models,
// keys and policies stay the host's.
func TeamTool(cfg TeamConfig) (kritrim.Tool, error) {
	if cfg.Name == "" {
		cfg.Name = "run_team"
	}
	if cfg.Factory == nil {
		return kritrim.Tool{}, errors.New("multiagent: TeamTool needs a Factory")
	}
	if cfg.MaxAgents <= 0 {
		cfg.MaxAgents = 5
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 10
	}
	if cfg.Tokens <= 0 {
		cfg.Tokens = 200_000
	}
	allowed := map[string]kritrim.Tool{}
	var names []string
	for _, t := range cfg.Tools {
		if t.Name == cfg.Name {
			return kritrim.Tool{}, fmt.Errorf("multiagent: %s cannot be given to its own sub-agents", cfg.Name)
		}
		if _, dup := allowed[t.Name]; dup {
			return kritrim.Tool{}, fmt.Errorf("multiagent: duplicate tool %q", t.Name)
		}
		allowed[t.Name] = t
		names = append(names, t.Name)
	}
	toolList := "none"
	if len(names) > 0 {
		toolList = strings.Join(names, ", ")
	}
	desc := fmt.Sprintf("Assemble a team of up to %d agents and run it on a task. mode \"sequence\" runs the agents "+
		"in order, each getting the previous answer; mode \"swarm\" starts with the first agent and lets them hand off "+
		"to each other. Tools agents may use: %s.", cfg.MaxAgents, toolList)

	return kritrim.NewTool(cfg.Name, desc, func(ctx context.Context, in struct {
		Mode   string      `json:"mode" enum:"sequence,swarm" desc:"how the agents work together"`
		Agents []AgentSpec `json:"agents" desc:"the team, in order; a swarm starts with the first"`
		Task   string      `json:"task" desc:"the task, with all the context it needs"`
	}) (string, error) {
		builds, err := cfg.check(in.Mode, in.Agents, allowed)
		if err != nil {
			return "", err
		}
		budget := &teamBudget{limit: cfg.Tokens}
		agents := make([]*kritrim.Agent, len(builds))
		for i := range builds {
			builds[i].Hooks = budget.hooks()
			a, err := cfg.Factory(ctx, builds[i])
			if err != nil {
				return "", fmt.Errorf("building %s: %w", builds[i].Spec.Name, err)
			}
			if a == nil {
				return "", fmt.Errorf("building %s: factory returned no agent", builds[i].Spec.Name)
			}
			defer a.Close()
			agents[i] = a
		}
		opts := []kritrim.Option{kritrim.User(kritrim.UserFrom(ctx)), kritrim.Roles(kritrim.RolesFrom(ctx)...)}
		var res *kritrim.Result
		switch in.Mode {
		case "sequence":
			next := in.Task
			for i, a := range agents {
				if i >= cfg.MaxSteps {
					return "", fmt.Errorf("team exceeded %d steps", cfg.MaxSteps)
				}
				res, err = a.Run(ctx, next, opts...)
				if err == nil && budget.over() {
					err = ErrTeamBudget
				}
				if err != nil {
					return "", fmt.Errorf("%s: %w", builds[i].Spec.Name, err)
				}
				if res.Stop == kritrim.StopInterrupt {
					return "", fmt.Errorf("%s needs approval; ask the user", builds[i].Spec.Name)
				}
				next = res.Text
			}
		case "swarm":
			members := make([]Member, len(agents))
			for i, a := range agents {
				members[i] = Member{Name: builds[i].Spec.Name, Description: builds[i].Spec.Description, Agent: a}
			}
			sw, err := NewSwarm(members...)
			if err != nil {
				return "", err
			}
			res, err = sw.MaxHandoffs(cfg.MaxSteps-1).Run(ctx, in.Task, opts...)
			if err == nil && budget.over() {
				err = ErrTeamBudget
			}
			if err != nil {
				return "", err
			}
			if res.Stop == kritrim.StopInterrupt {
				return "", errors.New("a team member needs approval; ask the user")
			}
		}
		if res.Stop == kritrim.StopHook && budget.over() {
			return "", ErrTeamBudget
		}
		return res.Text, nil
	}), nil
}

func (cfg TeamConfig) check(mode string, specs []AgentSpec, allowed map[string]kritrim.Tool) ([]Build, error) {
	if mode != "sequence" && mode != "swarm" {
		return nil, errors.New(`mode must be "sequence" or "swarm"`)
	}
	if len(specs) == 0 {
		return nil, errors.New("a team needs at least one agent")
	}
	if len(specs) > cfg.MaxAgents {
		return nil, fmt.Errorf("a team may have at most %d agents", cfg.MaxAgents)
	}
	if mode == "sequence" && len(specs) > cfg.MaxSteps {
		return nil, fmt.Errorf("a sequence may have at most %d agents", cfg.MaxSteps)
	}
	seen := map[string]bool{}
	builds := make([]Build, 0, len(specs))
	for _, s := range specs {
		if !specName.MatchString(s.Name) {
			return nil, fmt.Errorf("agent name %q must be 1-32 letters, digits, '_' or '-'", s.Name)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("duplicate agent %q", s.Name)
		}
		seen[s.Name] = true
		if len(s.Instructions) > 16<<10 || len(s.Description) > 1<<10 {
			return nil, fmt.Errorf("agent %q: instructions or description too long", s.Name)
		}
		b := Build{Spec: s}
		used := map[string]bool{}
		for _, tn := range s.Tools {
			t, ok := allowed[tn]
			if !ok {
				return nil, fmt.Errorf("agent %q: tool %q is not allowed", s.Name, tn)
			}
			if !used[tn] {
				used[tn] = true
				b.Tools = append(b.Tools, t)
			}
		}
		builds = append(builds, b)
	}
	return builds, nil
}

// teamBudget counts tokens across every agent of one team run.
type teamBudget struct {
	mu    sync.Mutex
	used  int
	limit int
}

func (b *teamBudget) over() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used > b.limit
}

func (b *teamBudget) hooks() kritrim.Hooks {
	return kritrim.Hooks{
		BeforeModel: func(ctx context.Context, e *kritrim.ModelEvent) error {
			if b.over() {
				return ErrTeamBudget
			}
			return nil
		},
		AfterModel: func(ctx context.Context, e *kritrim.ModelEvent) {
			if e.Response == nil {
				return
			}
			b.mu.Lock()
			b.used += e.Response.Usage.Total()
			over := b.used > b.limit
			b.mu.Unlock()
			if over {
				e.End = ErrTeamBudget.Error()
			}
		},
	}
}
