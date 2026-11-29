package kritrim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"strings"
	"sync"
	"time"
)

// Run runs the agent to completion on a prompt. To resume a paused thread,
// pass an empty prompt, the thread, and Decisions.
func (a *Agent) Run(ctx context.Context, prompt string, opts ...Option) (*Result, error) {
	return a.run(ctx, prompt, nil, opts...)
}

// Stream runs the agent and yields every event. Breaking out early is safe:
// the run is cancelled and cleaned up.
func (a *Agent) Stream(ctx context.Context, prompt string, opts ...Option) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		ch := make(chan Event, 64)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := a.run(ctx, prompt, func(e Event) {
				select {
				case ch <- e:
				case <-ctx.Done():
				}
			}, opts...)
			done <- err
			close(ch)
		}()
		for e := range ch {
			if !yield(e, nil) {
				cancel()
				for range ch {
				}
				return
			}
		}
		if err := <-done; err != nil {
			yield(Event{Type: EventError, Err: err}, err)
		}
	}
}

func (a *Agent) run(ctx context.Context, prompt string, emit func(Event), opts ...Option) (res *Result, err error) {
	if emit == nil {
		emit = func(Event) {}
	}
	if a.toolErr != nil {
		return nil, a.toolErr
	}
	if a.box != nil {
		return a.box.run(ctx, prompt, emit, resolveOptions(opts))
	}
	o := resolveOptions(opts)
	if o.onEvent != nil {
		emit = o.onEvent
	}
	a.identity(&o)
	o.model = a.model
	if a.cfg.Route != nil {
		if m := a.cfg.Route(ctx, prompt); m != nil {
			o.model = m
		}
	}
	if o.output != nil && reflect.TypeOf(o.output).Kind() != reflect.Pointer {
		return nil, errors.New("kritrim: Output needs a pointer")
	}
	if o.idemKey != "" {
		// The key is scoped to the caller's identity and thread, so one
		// caller's key can never hand back another caller's Result.
		key := o.user + "\x00" + o.thread + "\x00" + o.idemKey
		e, leader := a.idemBegin(key)
		if !leader {
			select {
			case <-e.done:
				return e.res, e.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		defer func() { a.idemFinish(key, e, res, err) }()
	}

	runID := o.runID
	if runID == "" {
		runID = newID()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.registerRun(runID, cancel)
	defer a.unregisterRun(runID)
	o.runID = runID
	o.end = &hookEnd{}
	ctx = a.runContext(ctx, o, runID, nil)

	var sess *Session
	if o.thread != "" {
		sess, err = a.session.Load(ctx, o.thread)
		if err != nil {
			return nil, err
		}
	}
	if sess == nil {
		sess = &Session{ID: o.thread}
	}
	ctx = context.WithValue(ctx, keyState, newState(sess.Values))

	ev := &RunEvent{Prompt: prompt, Thread: o.thread, User: o.user}
	if herr := a.cfg.Hooks.beforeRun(ctx, ev); herr != nil {
		return nil, herr
	}
	defer func() {
		ev.Result, ev.Err = res, err
		a.cfg.Hooks.afterRun(ctx, ev)
	}()

	paused := sess.Paused != nil || len(sess.Pending) > 0
	if paused {
		if prompt != "" || len(o.images) > 0 {
			return nil, fmt.Errorf("kritrim: thread %s is paused; resume with Decisions and no prompt", o.thread)
		}
		if !allDecided(sess, o.decisions) {
			return a.interruptResult(sess, o), nil
		}
	} else if prompt == "" && len(o.images) == 0 {
		return nil, errors.New("kritrim: nothing to run")
	}

	var msgs []Message
	var ps *PausedStep
	if paused {
		msgs = append([]Message(nil), sess.Messages...)
		ps = sess.Paused
	} else {
		msgs = append(append([]Message(nil), sess.Messages...),
			Message{Role: RoleUser, Content: prompt, Images: o.images})
	}
	a.audit(ctx, o, "run", "", "start")
	// Copy the decisions: the run consumes them, and the caller's map is theirs.
	o.decisions = copyDecisions(o.decisions)
	o.decMu = &sync.Mutex{}
	o.pending = map[string]Interrupt{}
	for _, in := range sess.Pending {
		o.pending[in.CallID] = in
	}
	res, err = a.loop(ctx, sess, msgs, ps, o, emit)
	return res, err
}

func (a *Agent) runContext(ctx context.Context, o runOptions, runID string, st *State) context.Context {
	ctx = context.WithValue(ctx, keyRun, runID)
	ctx = context.WithValue(ctx, keyThread, o.thread)
	ctx = context.WithValue(ctx, keyUser, o.user)
	ctx = context.WithValue(ctx, keyRoles, o.roles)
	ctx = context.WithValue(ctx, keyEnv, a.env)
	ctx = context.WithValue(ctx, keyState, st)
	// A run nested under a CallTool (an AsTool sub-agent) is a real run of
	// its own: only the outermost CallTool is one-shot.
	ctx = context.WithValue(ctx, keyOneShot, false)
	return ctx
}

func allDecided(sess *Session, decisions map[string]Decision) bool {
	if len(sess.Pending) == 0 {
		return true
	}
	for _, in := range sess.Pending {
		if _, ok := decisions[in.ID]; !ok {
			return false
		}
	}
	return true
}

func (a *Agent) interruptResult(sess *Session, o runOptions) *Result {
	text := ""
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if sess.Messages[i].Role == RoleAssistant {
			text = sess.Messages[i].Content
			break
		}
	}
	return &Result{Text: text, Stop: StopInterrupt, Interrupts: append([]Interrupt(nil), sess.Pending...),
		Messages: append([]Message(nil), sess.Messages...), Thread: o.thread, RunID: o.runID}
}

func (a *Agent) loop(ctx context.Context, sess *Session, msgs []Message, ps *PausedStep, o runOptions, emit func(Event)) (*Result, error) {
	if err := a.auditGate(); err != nil {
		return nil, err
	}
	schema, wrapped, err := outputSchema(o.output)
	if err != nil {
		return nil, err
	}
	if o.schema != nil {
		schema, wrapped = o.schema, false
	}

	var usage Usage
	var steps []Step
	var text string
	stop := StopDone

	if ps != nil {
		for i := ps.Index; i < len(ps.Calls); i++ {
			call := ps.Calls[i]
			res, pause := a.executeCall(ctx, o, call, emit)
			if pause != nil {
				return a.pause(ctx, sess, msgs, ps, i, o, emit, usage, steps, text)
			}
			ps.Results = append(ps.Results, res)
			msgs = append(msgs, toolMessage(call, res))
			// Checkpoint after each call: if the run fails later, a retry
			// resumes after the calls that already ran, not before them.
			ps.Index = i + 1
			sess.Paused = ps
			sess.Pending = withoutInterrupt(sess.Pending, call.ID)
			if err := a.saveSession(ctx, sess, msgs, o); err != nil {
				return nil, err
			}
			r := res
			emit(Event{Type: EventToolResult, ToolResult: &r, Step: 0})
		}
		steps = append(steps, Step{Text: ps.Assistant.Content, ToolCalls: ps.Calls, ToolResults: ps.Results})
		sess.Pending, sess.Paused = nil, nil
		if err := a.saveSession(ctx, sess, msgs, o); err != nil {
			return nil, err
		}
	}

	toolCalls := 0
	for step := 0; ; step++ {
		if err := a.auditGate(); err != nil {
			return nil, err
		}
		if reason := o.end.get(); reason != "" {
			stop = a.endByHook(ctx, o, reason)
			break
		}
		if step >= a.cfg.Limits.Steps {
			stop = StopMaxSteps
			break
		}
		emit(Event{Type: EventStepStart, Step: step})
		req := Request{
			Model:       modelName(o.model),
			System:      a.cfg.Instructions,
			Tools:       a.cfg.Tools,
			MaxTokens:   a.cfg.maxTokens(),
			Temperature: a.cfg.Temperature,
			ToolChoice:  a.cfg.ToolChoice,
			Schema:      schema,
			SchemaName:  "output",
			Cache:       a.cfg.PromptCache,
			Reasoning:   a.cfg.Reasoning,
		}
		req.Messages, err = trimContext(ctx, msgs, a.cfg.Context)
		if err != nil {
			return nil, err
		}
		if herr := a.cfg.Hooks.beforeModel(ctx, &req); herr != nil {
			return nil, herr
		}
		var resp *Response
		var me *ModelEvent
		for retries := 0; ; retries++ {
			if err := fitBudget(&req, usage.Total(), a.cfg.Limits.Tokens); err != nil {
				return nil, err
			}
			resp, err = a.modelStream(ctx, o, &req, emit)
			if err != nil {
				a.audit(ctx, o, "model", modelName(o.model), "error: "+err.Error())
				return nil, err
			}
			me = a.cfg.Hooks.afterModel(ctx, &req, resp)
			resp = me.Response
			usage = usage.Add(resp.Usage)
			if limit := a.cfg.Limits.Tokens; limit > 0 && usage.Total() > limit {
				return nil, fmt.Errorf("kritrim: token budget %d exceeded (%d used)", limit, usage.Total())
			}
			a.auditModel(ctx, o, usage, resp)
			if !me.Retry || me.End != "" || retries >= a.cfg.Retry.max() {
				break
			}
			a.audit(ctx, o, "hook", "retry", fmt.Sprintf("attempt=%d", retries+1))
		}
		text = resp.Text
		guarded := resp.Stop == StopGuardrail
		if me.End != "" || guarded {
			resp.ToolCalls = nil
		}

		for i := range resp.ToolCalls {
			if resp.ToolCalls[i].ID == "" {
				resp.ToolCalls[i].ID = "call_" + resp.ToolCalls[i].Name + "_" + newID()[:6]
			}
		}
		assistant := Message{Role: RoleAssistant, Content: resp.Text, ToolCalls: resp.ToolCalls,
			Reasoning: resp.Reasoning, ReasoningSig: resp.ReasoningSig}
		msgs = append(msgs, assistant)
		stepRec := Step{Text: resp.Text, ToolCalls: resp.ToolCalls, Usage: resp.Usage}

		if len(resp.ToolCalls) == 0 {
			steps = append(steps, stepRec)
			emit(Event{Type: EventStepEnd, Step: step, Usage: &resp.Usage})
			if me.End != "" {
				stop = a.endByHook(ctx, o, me.End)
			} else if guarded {
				stop = StopGuardrail
			}
			break
		}
		emit(Event{Type: EventStepEnd, Step: step, Usage: &resp.Usage})
		if toolCalls+len(resp.ToolCalls) > a.cfg.Limits.ToolCalls {
			return nil, fmt.Errorf("kritrim: tool call limit %d exceeded", a.cfg.Limits.ToolCalls)
		}
		toolCalls += len(resp.ToolCalls)
		if a.cfg.ToolConcurrency > 1 && len(resp.ToolCalls) > 1 && !a.anyRisky(resp.ToolCalls) {
			for _, call := range resp.ToolCalls {
				c := call
				emit(Event{Type: EventToolCall, ToolCall: &c, Step: step})
			}
			results := a.executeParallel(ctx, o, resp.ToolCalls)
			for i, call := range resp.ToolCalls {
				res := results[i]
				stepRec.ToolResults = append(stepRec.ToolResults, res)
				msgs = append(msgs, toolMessage(call, res))
				// Checkpoint each result, so a failed run never re-runs a call
				// that already has its result in the history.
				if err := a.saveSession(ctx, sess, msgs, o); err != nil {
					return nil, err
				}
				r := res
				emit(Event{Type: EventToolResult, ToolResult: &r, Step: step})
			}
		} else {
			for i, call := range resp.ToolCalls {
				c := call
				emit(Event{Type: EventToolCall, ToolCall: &c, Step: step})
				res, pause := a.executeCall(ctx, o, call, emit)
				if pause != nil {
					ps := &PausedStep{Assistant: assistant, Calls: resp.ToolCalls, Results: stepRec.ToolResults, Index: i}
					return a.pause(ctx, sess, msgs, ps, i, o, emit, usage, steps, text)
				}
				stepRec.ToolResults = append(stepRec.ToolResults, res)
				msgs = append(msgs, toolMessage(call, res))
				// Checkpoint each result, so a failed run never re-runs a call
				// that already has its result in the history.
				if err := a.saveSession(ctx, sess, msgs, o); err != nil {
					return nil, err
				}
				r := res
				emit(Event{Type: EventToolResult, ToolResult: &r, Step: step})
			}
		}
		steps = append(steps, stepRec)
		if st := StateFrom(ctx); st != nil && st.Get("stop") != nil {
			stop = StopStopped
			break
		}
	}

	if o.output != nil {
		if derr := decodeOutput(o.output, text, wrapped); derr != nil {
			fix := fmt.Sprintf("Your reply was not valid JSON for the required schema (%v). Reply with only the JSON object.", derr)
			req := Request{
				Model:       modelName(o.model),
				System:      a.cfg.Instructions,
				Messages:    append(append([]Message(nil), msgs...), Message{Role: RoleUser, Content: fix}),
				MaxTokens:   a.cfg.maxTokens(),
				Temperature: a.cfg.Temperature,
				ToolChoice:  "none",
				Schema:      schema,
				SchemaName:  "output",
				Cache:       a.cfg.PromptCache,
			}
			rerr := fitBudget(&req, usage.Total(), a.cfg.Limits.Tokens)
			var resp *Response
			if rerr == nil {
				resp, rerr = a.modelGenerate(ctx, o, &req)
			}
			if rerr == nil {
				usage = usage.Add(resp.Usage)
				text = resp.Text
				msgs = append(msgs, Message{Role: RoleAssistant, Content: resp.Text})
			}
			if derr := decodeOutput(o.output, text, wrapped); derr != nil {
				_ = a.saveSession(ctx, sess, msgs, o)
				return nil, fmt.Errorf("%w: %v", ErrOutput, derr)
			}
		}
	}

	if err := a.saveSession(ctx, sess, msgs, o); err != nil {
		return nil, err
	}
	res := &Result{Text: text, Steps: steps, Usage: usage, Stop: stop, Messages: msgs, Thread: o.thread, RunID: o.runID}
	emit(Event{Type: EventFinish, Usage: &usage})
	a.audit(ctx, o, "run", "", "stop="+stop)
	return res, nil
}

func (a *Agent) endByHook(ctx context.Context, o runOptions, reason string) string {
	a.audit(ctx, o, "hook", "end", reason)
	return StopHook
}

func (a *Agent) pause(ctx context.Context, sess *Session, msgs []Message, ps *PausedStep, index int, o runOptions, emit func(Event), usage Usage, steps []Step, text string) (*Result, error) {
	if o.thread == "" {
		return nil, errors.New("kritrim: a durable pause needs a thread; pass kritrim.Thread(id)")
	}
	ps.Index = index
	ps.Interrupts = a.pendingInterrupts(ps.Calls[index:], o.decisions)
	if len(ps.Interrupts) == 0 {
		// The call that asked to pause is no longer pending (already
		// decided); continue instead of returning an empty interrupt set.
		return nil, errors.New("kritrim: pause requested with no pending approval")
	}
	sess.Pending = ps.Interrupts
	sess.Paused = ps
	sess.Messages = msgs
	sess.Values = StateFrom(ctx).Snapshot()
	if err := a.session.Save(ctx, sess); err != nil {
		return nil, err
	}
	a.audit(ctx, o, "interrupt", "", fmt.Sprintf("pending=%d", len(ps.Interrupts)))
	res := &Result{Text: text, Steps: steps, Usage: usage, Stop: StopInterrupt,
		Interrupts: append([]Interrupt(nil), ps.Interrupts...), Paused: ps, Messages: msgs, Thread: o.thread, RunID: o.runID}
	emit(Event{Type: EventInterrupt, Interrupts: res.Interrupts})
	emit(Event{Type: EventFinish, Usage: &usage})
	return res, nil
}

func (a *Agent) pendingInterrupts(calls []ToolCall, decisions map[string]Decision) []Interrupt {
	var out []Interrupt
	for i := range calls {
		c := &calls[i]
		if c.ID == "" {
			c.ID = "call_" + c.Name + "_" + newID()[:6]
		}
		if _, ok := decisions[c.ID]; ok {
			continue
		}
		t, ok := a.tool(c.Name)
		if !ok || !t.risky() {
			continue
		}
		out = append(out, Interrupt{ID: c.ID, Name: "approval", Tool: c.Name, CallID: c.ID,
			Args: c.Args, Message: fmt.Sprintf("Approve %s with %s?", c.Name, jsonString(c.Args))})
	}
	return out
}

func (a *Agent) anyRisky(calls []ToolCall) bool {
	for _, c := range calls {
		if t, ok := a.tool(c.Name); ok && t.risky() {
			return true
		}
	}
	return false
}

func (a *Agent) executeParallel(ctx context.Context, o runOptions, calls []ToolCall) []ToolResult {
	n := a.cfg.ToolConcurrency
	if n > len(calls) {
		n = len(calls)
	}
	out := make([]ToolResult, len(calls))
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(i int, call ToolCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res, _ := a.executeCall(ctx, o, call, func(Event) {})
			out[i] = res
		}(i, call)
	}
	wg.Wait()
	return out
}

func (a *Agent) executeCall(ctx context.Context, o runOptions, call ToolCall, emit func(Event)) (ToolResult, *Decision) {
	return a.execute(ctx, o, call, emit, false)
}

// takeDecision returns the decision for a call, if it is for this call, and
// consumes it: one approval authorizes one call.
func (a *Agent) takeDecision(o runOptions, call ToolCall) *Decision {
	if o.decMu != nil {
		o.decMu.Lock()
		defer o.decMu.Unlock()
	}
	d, ok := o.decisions[call.ID]
	if !ok || !a.decisionFits(o, call) {
		return nil
	}
	delete(o.decisions, call.ID)
	return &d
}

// decisionFits reports whether the call is the one a decision was given
// for: the same tool with the same arguments as the pending interrupt. A
// model-chosen call ID that repeats an old one gets no approval from it.
func (a *Agent) decisionFits(o runOptions, call ToolCall) bool {
	in, ok := o.pending[call.ID]
	return ok && in.Tool == call.Name && canonicalArgs(in.Args) == canonicalArgs(call.Args)
}

func copyDecisions(in map[string]Decision) map[string]Decision {
	out := make(map[string]Decision, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// execute runs one call. swapped is true for a call a BeforeTool hook
// rerouted: decisions recorded for the original tool do not apply to it.
func (a *Agent) execute(ctx context.Context, o runOptions, call ToolCall, emit func(Event), swapped bool) (ToolResult, *Decision) {
	tool, ok := a.tool(call.Name)
	if !ok {
		return ToolResult{CallID: call.ID, Name: call.Name, Content: "unknown tool " + call.Name, IsError: true}, nil
	}
	var dec *Decision
	if !swapped {
		dec = a.takeDecision(o, call)
	}
	if dec == nil && tool.risky() {
		ap := &Approval{Tool: tool.Name, CallID: call.ID, Args: call.Args,
			Message: fmt.Sprintf("Approve %s with %s?", tool.Name, jsonString(call.Args))}
		emit(Event{Type: EventApproval, Approval: ap})
		if a.cfg.Approve == nil {
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: "rejected: approval required and Config.Approve is nil", IsError: true}, nil
		}
		d, err := a.cfg.Approve(ctx, *ap)
		if err != nil {
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: "approval error: " + err.Error(), IsError: true}, nil
		}
		if d.Pause {
			if swapped {
				return ToolResult{CallID: call.ID, Name: tool.Name, Content: "rejected: a swapped call to " + tool.Name + " cannot pause for approval", IsError: true}, nil
			}
			return ToolResult{}, &d
		}
		dec = &d
	}
	if dec != nil {
		a.audit(ctx, o, "decision", call.Name, fmt.Sprintf("approve=%v reason=%s", dec.Approve, dec.Reason))
		if dec.Respond != "" {
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: a.redactor.redact(dec.Respond)}, nil
		}
		// Only an approval runs the call. A rejection that also carries
		// replacement arguments is still a rejection.
		if !dec.Approve {
			why := dec.Reason
			if why == "" {
				why = "rejected"
			}
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: "rejected: " + why, IsError: true}, nil
		}
		if dec.Args != nil {
			call.Args = dec.Args
		}
	}

	te := &ToolEvent{Call: &call, Args: call.Args}
	approvedArgs := canonicalArgs(call.Args)
	if a.cfg.Hooks.BeforeTool != nil {
		if err := a.cfg.Hooks.BeforeTool(ctx, te); err != nil {
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: "blocked: " + err.Error(), IsError: true}, nil
		}
		o.end.set(te.End)
		if te.Deny != "" {
			return ToolResult{CallID: call.ID, Name: tool.Name, Content: "blocked: " + te.Deny, IsError: true}, nil
		}
		if te.Args != nil {
			call.Args = te.Args
		}
		if te.Swap != "" && te.Swap != call.Name {
			if swapped {
				return ToolResult{CallID: call.ID, Name: tool.Name, Content: "blocked: a swapped call cannot swap again", IsError: true}, nil
			}
			a.audit(ctx, o, "hook", call.Name, "swap to "+te.Swap)
			return a.execute(ctx, o, ToolCall{ID: call.ID, Name: te.Swap, Args: call.Args}, emit, true)
		}
	}

	// A risky call runs with the arguments that were approved. A hook that
	// changed them, in place or by replacement, stops the call here.
	if tool.risky() && canonicalArgs(call.Args) != approvedArgs {
		return ToolResult{CallID: call.ID, Name: tool.Name, Content: "blocked: a hook changed the arguments of a call that needs approval", IsError: true}, nil
	}
	if err := tool.checkArgs(call.Args); err != nil {
		return ToolResult{CallID: call.ID, Name: tool.Name, Content: "error: " + err.Error(), IsError: true}, nil
	}
	// The tool's own timeout governs; this is only a backstop, so it must be
	// longer than any timeout a tool can be configured with.
	tctx, cancel := context.WithTimeout(context.WithValue(ctx, keyCall, call.ID), 15*time.Minute)
	defer cancel()
	content, err := runTool(tctx, tool, call.Args)
	res := ToolResult{CallID: call.ID, Name: tool.Name, Content: content}
	if err != nil {
		res.Content = "error: " + err.Error()
		res.IsError = true
	}
	res.Content = a.redactor.redact(res.Content)
	a.audit(ctx, o, "tool", tool.Name, "args="+a.redactor.redact(jsonString(call.Args))+" result="+truncate(res.Content, 2000))
	if a.cfg.Hooks.AfterTool != nil {
		te := &ToolEvent{Call: &call, Result: &res}
		a.cfg.Hooks.AfterTool(ctx, te)
		o.end.set(te.End)
	}
	return res, nil
}

func (a *Agent) modelStream(ctx context.Context, o runOptions, req *Request, emit func(Event)) (*Response, error) {
	var last error
	models := a.models(o)
	for i, m := range models {
		emitted := false
		for attempt := 0; ; attempt++ {
			resp, err := m.Stream(ctx, *req, func(d Delta) {
				emitted = true
				if d.Text != "" {
					emit(Event{Type: EventText, Text: d.Text})
				}
				if d.Reasoning != "" {
					emit(Event{Type: EventReasoning, Text: d.Reasoning})
				}
			})
			if err == nil {
				if resp != nil && resp.Model == "" {
					resp.Model = modelName(m)
				}
				return resp, nil
			}
			if ctx.Err() != nil || emitted || !a.cfg.Retry.retryable(err) {
				return nil, err
			}
			if attempt >= a.cfg.Retry.max()-1 {
				last = err
				break
			}
			logf(a.cfg, "model retry %d after %v", attempt+1, err)
			a.cfg.Retry.wait(attempt)
		}
		if i < len(models)-1 {
			logf(a.cfg, "falling back to the next model after %v", last)
		}
	}
	return nil, last
}

func (a *Agent) modelGenerate(ctx context.Context, o runOptions, req *Request) (*Response, error) {
	var last error
	for _, m := range a.models(o) {
		for attempt := 0; ; attempt++ {
			resp, err := m.Generate(ctx, *req)
			if err == nil {
				if resp != nil && resp.Model == "" {
					resp.Model = modelName(m)
				}
				return resp, nil
			}
			if ctx.Err() != nil || !a.cfg.Retry.retryable(err) {
				return nil, err
			}
			if attempt >= a.cfg.Retry.max()-1 {
				last = err
				break
			}
			logf(a.cfg, "model retry %d after %v", attempt+1, err)
			a.cfg.Retry.wait(attempt)
		}
	}
	return nil, last
}

// models is the routed model first, then the fallbacks.
func (a *Agent) models(o runOptions) []Model {
	first := o.model
	if first == nil {
		first = a.model
	}
	out := []Model{first}
	for _, m := range a.cfg.Fallback {
		if m != nil {
			out = append(out, m)
		}
	}
	return out
}

// withoutInterrupt drops the interrupt for a call that has now run.
func withoutInterrupt(in []Interrupt, callID string) []Interrupt {
	out := in[:0:0]
	for _, x := range in {
		if x.CallID != callID {
			out = append(out, x)
		}
	}
	return out
}

func (a *Agent) saveSession(ctx context.Context, sess *Session, msgs []Message, o runOptions) error {
	if o.thread == "" {
		return nil
	}
	sess.Messages = msgs
	sess.Values = StateFrom(ctx).Snapshot()
	return a.session.Save(ctx, sess)
}

func runTool(ctx context.Context, t Tool, args map[string]any) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool panicked: %v", r)
		}
	}()
	return t.run(ctx, args)
}

func toolMessage(call ToolCall, res ToolResult) Message {
	return Message{Role: RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: res.Content}
}

func (a *Agent) tool(name string) (Tool, bool) {
	for _, t := range a.cfg.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

func (a *Agent) audit(ctx context.Context, o runOptions, kind, name, detail string) {
	if a.cfg.Audit == nil {
		return
	}
	e := Entry{Time: now().UnixMilli(), Kind: kind, Name: name, Detail: a.redactor.redact(detail),
		Run: RunIDFrom(ctx), Thread: o.thread, User: o.user}
	a.auditMu.Lock()
	err := a.cfg.Audit.Write(ctx, e)
	a.auditMu.Unlock()
	if err != nil {
		logf(a.cfg, "audit: %v", err)
		a.auditMu.Lock()
		if a.auditErr == nil {
			a.auditErr = err
		}
		a.auditMu.Unlock()
	}
}

// auditGate stops the run once the audit log has failed. An action that
// cannot be recorded must not happen, and a log that stops taking entries
// cannot prove what the agent did.
func (a *Agent) auditGate() error {
	a.auditMu.Lock()
	defer a.auditMu.Unlock()
	if a.auditErr != nil {
		return fmt.Errorf("kritrim: audit log failed, run stopped: %w", a.auditErr)
	}
	return nil
}

func (a *Agent) auditModel(ctx context.Context, o runOptions, total Usage, resp *Response) {
	a.audit(ctx, o, "model", modelName(o.model), fmt.Sprintf("stop=%s in=%d out=%d total=%d", resp.Stop, resp.Usage.In, resp.Usage.Out, total.Total()))
}

func (c Config) maxTokens() int { return c.MaxOutputTokens }

// fitBudget runs before every model call. With a token limit it refuses a
// call whose estimated input does not fit in what is left, and caps the
// output so input plus output stay within the limit. limit <= 0 means none.
func fitBudget(req *Request, used, limit int) error {
	if limit <= 0 {
		return nil
	}
	left := limit - used
	in := estimateRequest(req)
	if left <= 0 || in >= left {
		return fmt.Errorf("kritrim: token budget %d exceeded (%d used, about %d needed for the input)", limit, used, in)
	}
	out := left - in
	// Reasoning tokens are output tokens: refuse rather than silently cap
	// the output below the thinking budget, which providers reject.
	if b := req.Reasoning.budget(); b > 0 && out < b+512 {
		return fmt.Errorf("kritrim: token budget %d exceeded (%d used, about %d for the input, %d reserved for reasoning)", limit, used, in, b)
	}
	// Only cap an unset output limit when it is small: provider defaults
	// are lower than most budgets, and huge values are rejected.
	if (req.MaxTokens > 0 && req.MaxTokens > out) || (req.MaxTokens <= 0 && out < 4096) {
		req.MaxTokens = out
	}
	return nil
}

// estimateRequest is a coarse input-token estimate for a request.
func estimateRequest(req *Request) int {
	n := EstimateTokens(req.Messages) + len(req.System)/4
	for _, t := range req.Tools {
		n += (len(t.Name) + len(t.Description) + len(jsonString(t.Schema))) / 4
	}
	return n
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func outputSchema(v any) (schema map[string]any, wrapped bool, err error) {
	if v == nil {
		return nil, false, nil
	}
	t := reflect.TypeOf(v)
	if t.Kind() != reflect.Pointer {
		return nil, false, errors.New("kritrim: Output needs a pointer")
	}
	elem := t.Elem()
	s := schemaOf(reflect.New(elem).Interface())
	if s["type"] != "object" {
		return map[string]any{"type": "object", "properties": map[string]any{"value": s},
			"required": []any{"value"}, "additionalProperties": false}, true, nil
	}
	return s, false, nil
}

func decodeOutput(v any, text string, wrapped bool) error {
	s := strings.TrimSpace(text)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		s = strings.TrimPrefix(s, "json")
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
	}
	if i := strings.IndexAny(s, "{["); i > 0 {
		s = s[i:]
	}
	s = strings.TrimSpace(s)
	if wrapped {
		var w struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal([]byte(s), &w); err != nil {
			return err
		}
		s = string(w.Value)
	}
	return json.Unmarshal([]byte(s), v)
}
