package kritrim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// JobsConfig bounds background tool calls.
type JobsConfig struct {
	// Timeout caps one job's run time. Default 30 minutes.
	Timeout time.Duration
	// MaxWait caps how long one job_wait call blocks. Default 60 seconds.
	MaxWait time.Duration
	// Keep is how long a finished job's result stays readable. Default 1h.
	Keep time.Duration
	// Max caps the jobs running at once for one thread. Default 8.
	Max int
}

// Jobs runs tool calls in the background, so the model can start slow work,
// keep going, and collect the result in a later step or a later run on the
// same thread. Wrap the slow tools once and add what it returns to
// Config.Tools:
//
//	jobs := kritrim.NewJobs(kritrim.JobsConfig{})
//	defer jobs.Close()
//	a, _ := kritrim.New(kritrim.Config{Model: m, Tools: jobs.Wrap(crawl, build)})
//
// A wrapped tool keeps its name, schema and Risky mark, so argument
// validation, authorization, hooks and approval apply to the call that
// starts the job, which returns {"job_id": ...} at once. Wrap also adds
// job_status, job_wait and job_cancel. A job is visible only to the scope
// that started it: its thread and user, else its JobScope and user, else its
// user, else its run (see JobScope; mcpserver sets one per stdio connection
// and one per server over HTTP, where only the caller's User separates). A
// direct CallTool with none of these is refused. The running-job cap,
// JobsConfig.Max, is per scope too. A job is not stopped
// when that run ends: Close, the job's Timeout or job_cancel stops it. Jobs
// live in this process; they do not survive a restart.
type Jobs struct {
	cfg    JobsConfig
	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	jobs map[string]*job
}

type job struct {
	scope    string
	tool     string
	cancel   context.CancelFunc
	done     chan struct{}
	result   string
	err      error
	finished time.Time
}

// NewJobs returns an empty job set.
func NewJobs(cfg JobsConfig) *Jobs {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Minute
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = 60 * time.Second
	}
	if cfg.Keep <= 0 {
		cfg.Keep = time.Hour
	}
	if cfg.Max <= 0 {
		cfg.Max = 8
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Jobs{cfg: cfg, ctx: ctx, cancel: cancel, jobs: map[string]*job{}}
}

// Close cancels every running job. Safe to call twice.
func (j *Jobs) Close() { j.cancel() }

// JobScope returns ctx with a key that scopes background jobs for calls that
// have no Thread. It affects job visibility and the JobsConfig.Max count
// only, never sessions, so it is safe to set where a Thread would make
// callers share a conversation. mcpserver sets one per stdio connection.
func JobScope(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, keyJobScope, key)
}

// jobScope keys a job to whoever may see it, in order: the thread and
// user; a JobScope key and the user; a named user; the run. A direct
// CallTool with none of these is its own run, so no later call could read
// its job: ok is false and the job is refused.
func jobScope(ctx context.Context) (key string, ok bool) {
	user := UserFrom(ctx)
	if t := ThreadFrom(ctx); t != "" {
		return "thread:" + t + "\x00" + user, true
	}
	if k, _ := ctx.Value(keyJobScope).(string); k != "" {
		return "scope:" + k + "\x00" + user, true
	}
	if user != "" {
		return "user:" + user, true
	}
	if one, _ := ctx.Value(keyOneShot).(bool); one {
		return "", false
	}
	return "run:" + RunIDFrom(ctx), true
}

// Wrap returns tools that start each of tools in the background, followed by
// job_status, job_wait and job_cancel. Call it once per agent: the job tools
// share their names.
func (j *Jobs) Wrap(tools ...Tool) []Tool {
	out := make([]Tool, 0, len(tools)+3)
	for _, t := range tools {
		w := t
		inner := t.run
		name := t.Name
		w.Description = t.Description + " Runs in the background: returns a job_id at once; " +
			"call job_wait or job_status with it for the result."
		if inner != nil {
			w.run = func(ctx context.Context, args map[string]any) (string, error) {
				id, err := j.start(ctx, name, func(jctx context.Context) (string, error) { return inner(jctx, args) })
				if err != nil {
					return "", err
				}
				return fmt.Sprintf(`{"job_id":%q,"status":"running"}`, id), nil
			}
		}
		out = append(out, w)
	}
	idSchema := map[string]any{"type": "string", "description": "the job_id a background tool returned"}
	out = append(out,
		Tool{Name: "job_status", Description: "Report a background job: running, done with its result, or error.",
			Schema: objectSchema(map[string]any{"job_id": idSchema}, "job_id"),
			run: func(ctx context.Context, args map[string]any) (string, error) {
				jb, err := j.lookup(ctx, args)
				if err != nil {
					return "", err
				}
				return j.report(jb), nil
			}},
		Tool{Name: "job_wait", Description: "Wait for a background job to finish, up to seconds, and report it.",
			Schema: objectSchema(map[string]any{
				"job_id":  idSchema,
				"seconds": map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("how long to wait, at most %d", int(j.cfg.MaxWait.Seconds()))},
			}, "job_id"),
			run: func(ctx context.Context, args map[string]any) (string, error) {
				jb, err := j.lookup(ctx, args)
				if err != nil {
					return "", err
				}
				wait := j.cfg.MaxWait
				var secs float64
				switch v := args["seconds"].(type) {
				case float64:
					secs = v
				case int:
					secs = float64(v)
				}
				if d := time.Duration(secs * float64(time.Second)); d > 0 && d < wait {
					wait = d
				}
				timer := time.NewTimer(wait)
				defer timer.Stop()
				select {
				case <-jb.done:
				case <-timer.C:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				return j.report(jb), nil
			}},
		Tool{Name: "job_cancel", Description: "Cancel a running background job.",
			Schema: objectSchema(map[string]any{"job_id": idSchema}, "job_id"),
			run: func(ctx context.Context, args map[string]any) (string, error) {
				jb, err := j.lookup(ctx, args)
				if err != nil {
					return "", err
				}
				jb.cancel()
				// A tool that ignores its context may not stop at once.
				timer := time.NewTimer(min(j.cfg.MaxWait, 5*time.Second))
				defer timer.Stop()
				select {
				case <-jb.done:
				case <-timer.C:
				case <-ctx.Done():
				}
				return j.report(jb), nil
			}},
	)
	return out
}

func (j *Jobs) start(ctx context.Context, tool string, fn func(context.Context) (string, error)) (string, error) {
	if j.ctx.Err() != nil {
		return "", errors.New("background jobs are closed")
	}
	scope, ok := jobScope(ctx)
	if !ok {
		return "", errors.New("background jobs need a Thread, a User or a JobScope; this direct call has none, so its job could never be read back")
	}
	j.mu.Lock()
	j.pruneLocked()
	running := 0
	for _, jb := range j.jobs {
		if jb.scope == scope && jb.finished.IsZero() {
			running++
		}
	}
	if running >= j.cfg.Max {
		j.mu.Unlock()
		return "", fmt.Errorf("%d background jobs already running; wait for one first", running)
	}
	// The job keeps the run's values (identity, sandbox, state) but not its
	// cancellation, and is bounded by Close and its own timeout instead.
	jctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), j.cfg.Timeout)
	stop := context.AfterFunc(j.ctx, cancel)
	id := "job_" + newID()
	jb := &job{scope: scope, tool: tool, cancel: cancel, done: make(chan struct{})}
	j.jobs[id] = jb
	j.mu.Unlock()
	go func() {
		defer stop()
		defer cancel()
		res, err := runJob(jctx, fn)
		j.mu.Lock()
		jb.result, jb.err, jb.finished = res, err, now()
		j.mu.Unlock()
		close(jb.done)
	}()
	return id, nil
}

func runJob(ctx context.Context, fn func(context.Context) (string, error)) (res string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("background job panicked: %v", r)
		}
	}()
	return fn(ctx)
}

// lookup finds a job the caller's scope may see. Another thread's job is
// reported as unknown, the same as one that never existed.
func (j *Jobs) lookup(ctx context.Context, args map[string]any) (*job, error) {
	id, _ := args["job_id"].(string)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.pruneLocked()
	jb := j.jobs[id]
	scope, ok := jobScope(ctx)
	if jb == nil || !ok || jb.scope != scope {
		return nil, fmt.Errorf("unknown job %q", id)
	}
	return jb, nil
}

func (j *Jobs) report(jb *job) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := map[string]any{"tool": jb.tool}
	switch {
	case jb.finished.IsZero():
		out["status"] = "running"
	case jb.err != nil:
		out["status"] = "error"
		out["error"] = jb.err.Error()
	default:
		out["status"] = "done"
		out["result"] = jb.result
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (j *Jobs) pruneLocked() {
	cutoff := now().Add(-j.cfg.Keep)
	for id, jb := range j.jobs {
		if !jb.finished.IsZero() && jb.finished.Before(cutoff) {
			delete(j.jobs, id)
		}
	}
}
