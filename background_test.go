package kritrim

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func jobField(t *testing.T, s, key string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	v, _ := m[key].(string)
	return v
}

func TestJobsStartWaitStatus(t *testing.T) {
	release := make(chan struct{})
	slow := NewTool("crawl", "Crawl a site", func(ctx context.Context, in struct {
		URL string `json:"url"`
	}) (string, error) {
		<-release
		return "crawled " + in.URL, nil
	})
	jobs := NewJobs(JobsConfig{MaxWait: 2 * time.Second})
	defer jobs.Close()
	a := newAgent(t, Config{Model: Mock(), Tools: jobs.Wrap(slow)})

	ctx := context.Background()
	out, err := a.CallTool(ctx, "crawl", map[string]any{"url": "x.test"}, Thread("t1"))
	if err != nil {
		t.Fatal(err)
	}
	id := jobField(t, out, "job_id")
	if !strings.HasPrefix(id, "job_") {
		t.Fatalf("start %q", out)
	}
	st, err := a.CallTool(ctx, "job_status", map[string]any{"job_id": id}, Thread("t1"))
	if err != nil || jobField(t, st, "status") != "running" {
		t.Fatalf("%q %v", st, err)
	}
	// Another thread cannot see it.
	if _, err := a.CallTool(ctx, "job_status", map[string]any{"job_id": id}, Thread("t2")); err == nil {
		t.Fatal("job visible to another thread")
	}
	close(release)
	w, err := a.CallTool(ctx, "job_wait", map[string]any{"job_id": id, "seconds": 2}, Thread("t1"))
	if err != nil || jobField(t, w, "status") != "done" || jobField(t, w, "result") != "crawled x.test" {
		t.Fatalf("%q %v", w, err)
	}
}

func TestJobsValidateArgsBeforeStart(t *testing.T) {
	ran := false
	tool := NewTool("work", "w", func(ctx context.Context, in struct {
		N int `json:"n"`
	}) (string, error) {
		ran = true
		return "", nil
	})
	jobs := NewJobs(JobsConfig{})
	defer jobs.Close()
	a := newAgent(t, Config{Model: Mock(), Tools: jobs.Wrap(tool)})
	if _, err := a.CallTool(context.Background(), "work", map[string]any{"n": "nope"}); err == nil {
		t.Fatal("invalid args started a job")
	}
	time.Sleep(20 * time.Millisecond)
	if ran {
		t.Fatal("tool ran")
	}
}

func TestJobsKeepRisky(t *testing.T) {
	jobs := NewJobs(JobsConfig{})
	defer jobs.Close()
	wrapped := jobs.Wrap(Risky(NewTool("deploy", "d", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })))
	if !wrapped[0].IsRisky() {
		t.Fatal("risky mark lost")
	}
	a := newAgent(t, Config{Model: Mock(), Tools: wrapped})
	if _, err := a.CallTool(context.Background(), "deploy", map[string]any{}); err == nil {
		t.Fatal("risky background tool started without approval")
	}
}

func TestJobsCloseAndCancel(t *testing.T) {
	stopped := make(chan string, 2)
	tool := NewTool("wait", "w", func(ctx context.Context, in struct{}) (string, error) {
		<-ctx.Done()
		stopped <- "stopped"
		return "", ctx.Err()
	})
	jobs := NewJobs(JobsConfig{})
	a := newAgent(t, Config{Model: Mock(), Tools: jobs.Wrap(tool)})
	ctx := context.Background()
	out1, _ := a.CallTool(ctx, "wait", map[string]any{}, Thread("t"))
	out2, _ := a.CallTool(ctx, "wait", map[string]any{}, Thread("t"))
	c, err := a.CallTool(ctx, "job_cancel", map[string]any{"job_id": jobField(t, out1, "job_id")}, Thread("t"))
	if err != nil || jobField(t, c, "status") != "error" {
		t.Fatalf("cancel %q %v", c, err)
	}
	jobs.Close()
	for i := 0; i < 2; i++ {
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("job not stopped")
		}
	}
	_ = out2
	if _, err := a.CallTool(ctx, "wait", map[string]any{}, Thread("t")); err == nil {
		t.Fatal("started a job after Close")
	}
}

func TestJobsOutliveRunAndMax(t *testing.T) {
	release := make(chan struct{})
	tool := NewTool("slow", "s", func(ctx context.Context, in struct{}) (string, error) {
		select {
		case <-release:
			return "finished", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	jobs := NewJobs(JobsConfig{Max: 1})
	defer jobs.Close()
	a := newAgent(t, Config{
		Model: Mock(TurnTool("slow", map[string]any{}), Turn{Text: "started"},
			TurnTool("slow", map[string]any{}), Turn{Text: "again"}),
		Tools: jobs.Wrap(tool),
	})
	res, err := a.Run(context.Background(), "go", Thread("th"))
	if err != nil {
		t.Fatal(err)
	}
	id := jobField(t, res.Steps[0].ToolResults[0].Content, "job_id")
	// The run is over; the job keeps going and the same thread can read it.
	res2, err := a.Run(context.Background(), "go again", Thread("th"))
	if err != nil {
		t.Fatal(err)
	}
	if r := res2.Steps[0].ToolResults[0]; !r.IsError || !strings.Contains(r.Content, "already running") {
		t.Fatalf("max not enforced: %+v", r)
	}
	close(release)
	w, err := a.CallTool(context.Background(), "job_wait", map[string]any{"job_id": id}, Thread("th"))
	if err != nil || jobField(t, w, "result") != "finished" {
		t.Fatalf("%q %v", w, err)
	}
}

// CallTool (and so mcpserver) gives every call a fresh run ID; jobs without a
// thread must still be readable by the same user, and only by them.
func TestJobsWithoutThread(t *testing.T) {
	tool := NewTool("quick", "q", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	jobs := NewJobs(JobsConfig{})
	defer jobs.Close()
	a := newAgent(t, Config{Model: Mock(), Tools: jobs.Wrap(tool)})
	ctx := context.Background()
	out, err := a.CallTool(ctx, "quick", map[string]any{}, User("u1"))
	if err != nil {
		t.Fatal(err)
	}
	id := jobField(t, out, "job_id")
	w, err := a.CallTool(ctx, "job_wait", map[string]any{"job_id": id}, User("u1"))
	if err != nil || jobField(t, w, "result") != "ok" {
		t.Fatalf("%q %v", w, err)
	}
	if _, err := a.CallTool(ctx, "job_status", map[string]any{"job_id": id}, User("u2")); err == nil {
		t.Fatal("another user read the job")
	}
}

// Runs with neither thread nor user each get their own scope: no shared
// quota, no reading another run's job.
func TestJobsAnonymousRunsIsolated(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	tool := NewTool("slow", "s", func(ctx context.Context, in struct{}) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", nil
	})
	jobs := NewJobs(JobsConfig{Max: 1})
	defer jobs.Close()
	a := newAgent(t, Config{
		Model: Mock(TurnTool("slow", map[string]any{}), Turn{Text: "a"}, TurnTool("slow", map[string]any{}), Turn{Text: "b"}),
		Tools: jobs.Wrap(tool),
	})
	r1, err := a.Run(context.Background(), "one")
	if err != nil {
		t.Fatal(err)
	}
	id := jobField(t, r1.Steps[0].ToolResults[0].Content, "job_id")
	r2, err := a.Run(context.Background(), "two")
	if err != nil {
		t.Fatal(err)
	}
	if r := r2.Steps[0].ToolResults[0]; r.IsError {
		t.Fatalf("one anonymous run's jobs used up another's quota: %+v", r)
	}
	if _, err := a.CallTool(context.Background(), "job_cancel", map[string]any{"job_id": id}); err == nil {
		t.Fatal("anonymous caller reached another run's job")
	}
}

func TestJobsDirectCallNeedsScope(t *testing.T) {
	tool := NewTool("quick", "q", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	jobs := NewJobs(JobsConfig{})
	defer jobs.Close()
	a := newAgent(t, Config{Model: Mock(), Tools: jobs.Wrap(tool)})
	// No thread, user or scope: the job could never be read back, so refuse.
	if _, err := a.CallTool(context.Background(), "quick", map[string]any{}); err == nil {
		t.Fatal("unreachable job started")
	}
	// A JobScope makes it reachable, per user.
	ctx := JobScope(context.Background(), "conn-1")
	out, err := a.CallTool(ctx, "quick", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	id := jobField(t, out, "job_id")
	if w, err := a.CallTool(ctx, "job_wait", map[string]any{"job_id": id}); err != nil || jobField(t, w, "result") != "ok" {
		t.Fatalf("%q %v", w, err)
	}
	if _, err := a.CallTool(ctx, "job_status", map[string]any{"job_id": id}, User("someone-else")); err == nil {
		t.Fatal("another user in the same scope read the job")
	}
	if _, err := a.CallTool(JobScope(context.Background(), "conn-2"), "job_status", map[string]any{"job_id": id}); err == nil {
		t.Fatal("another scope read the job")
	}
}

// A sub-agent reached through a bare CallTool is a run of its own, so its
// background tools work there exactly as they do under Run.
func TestJobsInsideSubAgentUnderCallTool(t *testing.T) {
	quick := NewTool("quick", "q", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	jobs := NewJobs(JobsConfig{})
	defer jobs.Close()
	var result *ToolResult
	sub := newAgent(t, Config{
		Model: Mock(TurnTool("quick", map[string]any{}), Turn{Text: "started"}),
		Tools: jobs.Wrap(quick),
		Hooks: Hooks{AfterTool: func(ctx context.Context, e *ToolEvent) { result = e.Result }},
	})
	front := newAgent(t, Config{Model: Mock(), Tools: []Tool{sub.AsTool("worker", "w")}})
	if _, err := front.CallTool(context.Background(), "worker", map[string]any{"task": "go"}); err != nil {
		t.Fatal(err)
	}
	if result == nil || result.IsError || !strings.Contains(result.Content, "job_") {
		t.Fatalf("background tool refused inside a nested run: %+v", result)
	}
}
