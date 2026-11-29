package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ganeshdipdumbare/kritrim"
)

type addIn struct {
	A int `json:"a"`
	B int `json:"b"`
}

func backend(t *testing.T, cfg kritrim.Config) *kritrim.Agent {
	t.Helper()
	if cfg.Model == nil {
		cfg.Model = kritrim.Mock()
	}
	cfg.Tools = append(cfg.Tools,
		kritrim.NewTool("add", "Add two numbers", func(ctx context.Context, in addIn) (int, error) { return in.A + in.B, nil }),
		kritrim.Risky(kritrim.NewTool("wipe", "Delete everything", func(ctx context.Context, in struct{}) (string, error) { return "gone", nil })),
	)
	a, err := kritrim.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// TestInteropWithKritrimClient connects kritrim's own MCP client to the
// server over HTTP and has an agent call a served tool.
func TestInteropWithKritrimClient(t *testing.T) {
	s, err := New(backend(t, kritrim.Config{}), Config{Name: "math"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	client, err := kritrim.New(kritrim.Config{
		Model: kritrim.Mock(kritrim.TurnTool("math__add", map[string]any{"a": 2, "b": 3}), kritrim.Turn{Text: "done"}),
		MCP:   []kritrim.MCPConfig{{Name: "math", URL: srv.URL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var names []string
	for _, tl := range client.Tools() {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "math__add" {
		t.Fatalf("tools %v (risky tool must stay hidden)", names)
	}
	res, err := client.Run(context.Background(), "add")
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Steps[0].ToolResults[0]; got.Content != "5" || got.IsError {
		t.Fatalf("result %+v", got)
	}
}

func call(t *testing.T, s *Server, body string, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5555"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Result(), out
}

func TestRiskyNeedsOptIn(t *testing.T) {
	a := backend(t, kritrim.Config{})
	if _, err := New(a, Config{Tools: []string{"wipe"}}); err == nil {
		t.Fatal("risky tool exposed without AllowRisky")
	}
	if _, err := New(a, Config{Tools: []string{"nope"}}); err == nil {
		t.Fatal("unknown tool accepted")
	}
	// Exposed, but without Config.Approve the call cannot be approved.
	s, err := New(a, Config{Tools: []string{"wipe"}, AllowRisky: true})
	if err != nil {
		t.Fatal(err)
	}
	_, out := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wipe"}}`, nil)
	res := out["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("risky call ran unapproved: %v", out)
	}
}

func TestRiskyWithApprove(t *testing.T) {
	a := backend(t, kritrim.Config{Approve: func(ctx context.Context, r kritrim.Approval) (kritrim.Decision, error) { return kritrim.Approve(), nil }})
	s, err := New(a, Config{Tools: []string{"wipe"}, AllowRisky: true})
	if err != nil {
		t.Fatal(err)
	}
	_, out := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wipe"}}`, nil)
	res := out["result"].(map[string]any)
	if res["isError"] == true || !strings.Contains(jsonStr(res), "gone") {
		t.Fatalf("%v", out)
	}
}

func jsonStr(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestHTTPGuards(t *testing.T) {
	s, _ := New(backend(t, kritrim.Config{}), Config{})
	ping := `{"jsonrpc":"2.0","id":"x","method":"ping"}`

	if resp, _ := call(t, s, ping, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}
	if resp, out := call(t, s, ping, map[string]string{"Origin": "http://localhost:3000"}); resp.StatusCode != 200 || out["id"] != "x" {
		t.Fatalf("loopback origin: %d %v", resp.StatusCode, out)
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(ping))
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("remote without Auth: %d", rec.Code)
	}
	if resp, _ := call(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification: %d", resp.StatusCode)
	}
	if resp, out := call(t, s, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, nil); resp.StatusCode != 400 || out["error"] == nil {
		t.Fatalf("batch: %d %v", resp.StatusCode, out)
	}
	if _, out := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wipe"}}`, nil); out["error"] == nil {
		t.Fatalf("hidden tool callable: %v", out)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", MaxMessage) + `"}}`
	if resp, _ := call(t, s, big, nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: %d", resp.StatusCode)
	}
}

func TestHTTPAuthIdentity(t *testing.T) {
	var gotUser string
	a := backend(t, kritrim.Config{Hooks: kritrim.Hooks{BeforeTool: func(ctx context.Context, e *kritrim.ToolEvent) error {
		gotUser = kritrim.UserFrom(ctx)
		return nil
	}}})
	s, _ := New(a, Config{
		Auth: func(r *http.Request) ([]kritrim.Option, error) {
			if r.Header.Get("Authorization") != "Bearer good" {
				return nil, errors.New("no")
			}
			return []kritrim.Option{kritrim.User("alice")}, nil
		},
		AllowOrigins: []string{"https://app.example"},
	})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add","arguments":{"a":1,"b":1}}}`
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	resp, out := call(t, s, body, map[string]string{"Authorization": "Bearer good", "Origin": "https://app.example"})
	if resp.StatusCode != 200 || gotUser != "alice" || !strings.Contains(jsonStr(out), `"text":"2"`) {
		t.Fatalf("%d user=%q %v", resp.StatusCode, gotUser, out)
	}
	if resp, _ := call(t, s, body, map[string]string{"Authorization": "Bearer good", "Origin": "http://localhost"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("loopback origin allowed with Auth set: %d", resp.StatusCode)
	}
}

func TestInvalidArgumentsRejected(t *testing.T) {
	s, _ := New(backend(t, kritrim.Config{}), Config{})
	_, out := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add","arguments":{"a":"one"}}}`, nil)
	if out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("schema not enforced: %v", out)
	}
}

func TestStdio(t *testing.T) {
	slow := make(chan struct{})
	a := backend(t, kritrim.Config{Tools: []kritrim.Tool{
		kritrim.NewTool("slow", "waits", func(ctx context.Context, in struct{}) (string, error) {
			close(slow)
			<-ctx.Done()
			return "", ctx.Err()
		}),
	}})
	s, _ := New(a, Config{Version: "9"})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(context.Background(), inR, outW); outW.Close() }()
	rd := bufio.NewReader(outR)
	send := func(s string) { inW.Write([]byte(s + "\n")) }
	recv := func() map[string]any {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(line, &m)
		return m
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	init := recv()
	if r := init["result"].(map[string]any); r["protocolVersion"] != "2024-11-05" || r["serverInfo"].(map[string]any)["version"] != "9" {
		t.Fatalf("init %v", init)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := recv()
	if n := len(list["result"].(map[string]any)["tools"].([]any)); n != 2 { // add, slow; wipe hidden
		t.Fatalf("tools %v", list)
	}
	// A slow call does not block the next one, and cancelling it sends no reply.
	send(`{"jsonrpc":"2.0","id":"s","method":"tools/call","params":{"name":"slow"}}`)
	<-slow
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"add","arguments":{"a":4,"b":5}}}`)
	if r := recv(); r["id"] != float64(3) || !strings.Contains(jsonStr(r), `"text":"9"`) {
		t.Fatalf("add %v", r)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"s"}}`)
	send(`{"jsonrpc":"2.0","id":4,"method":"nope"}`)
	if r := recv(); r["id"] != float64(4) || r["error"].(map[string]any)["code"] != float64(errNoMethod) {
		t.Fatalf("expected only the method-not-found reply, got %v", r)
	}
	send(`not json`)
	if r := recv(); r["error"].(map[string]any)["code"] != float64(errParse) {
		t.Fatalf("parse %v", r)
	}
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio did not return at EOF")
	}
}

func FuzzDecode(f *testing.F) {
	for _, s := range []string{`{"jsonrpc":"2.0","id":1,"method":"ping"}`, `[]`, `{"id":null}`, `{"jsonrpc":"2.0","id":{"x":1},"method":"a"}`, ``} {
		f.Add([]byte(s))
	}
	s := &Server{cfg: Config{Name: "f", Version: "1", Timeout: time.Second}, byName: map[string]bool{}}
	f.Fuzz(func(t *testing.T, b []byte) {
		m, bad := decode(b)
		if m != nil && bad != nil {
			t.Fatal("both message and error")
		}
		if m != nil {
			if out := s.handle(context.Background(), m, nil); out != nil {
				if _, err := json.Marshal(out); err != nil {
					t.Fatal(err)
				}
			}
		}
		if bad != nil && !bytes.Contains(must(json.Marshal(bad)), []byte(`"error"`)) {
			t.Fatal("error reply without error")
		}
	})
}

func must(b []byte, _ error) []byte { return b }

func TestStdioEOFCancelsInFlightAfterGrace(t *testing.T) {
	started := make(chan struct{})
	a := backend(t, kritrim.Config{Tools: []kritrim.Tool{
		kritrim.NewTool("hang", "h", func(ctx context.Context, in struct{}) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		}),
	}})
	s, _ := New(a, Config{Grace: 100 * time.Millisecond})
	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(context.Background(), inR, &out) }()
	inW.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hang"}}` + "\n"))
	<-started
	inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio hung on EOF with a call in flight")
	}
	// Cut short by shutdown, not by the client: it still gets an answer.
	if !strings.Contains(out.String(), `"id":1`) || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("no shutdown reply: %s", out.String())
	}
}

// A script that writes one call and closes stdin at once still gets it back.
func TestStdioOneShot(t *testing.T) {
	s, _ := New(backend(t, kritrim.Config{}), Config{})
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add","arguments":{"a":2,"b":40}}}` + "\n")
	var out bytes.Buffer
	if err := s.ServeStdio(context.Background(), in, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"text":"42"`) {
		t.Fatalf("result lost: %q", out.String())
	}
}

// Background jobs started over one stdio connection can be read back on it.
func TestStdioJobsPerConnection(t *testing.T) {
	jobs := kritrim.NewJobs(kritrim.JobsConfig{})
	defer jobs.Close()
	quick := kritrim.NewTool("quick", "q", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	a := backend(t, kritrim.Config{Tools: jobs.Wrap(quick)})
	s, _ := New(a, Config{})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { s.ServeStdio(context.Background(), inR, outW); outW.Close() }()
	rd := bufio.NewReader(outR)
	recv := func() string { line, _ := rd.ReadString('\n'); return line }
	inW.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quick"}}` + "\n"))
	first := recv()
	var rep struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	if json.Unmarshal([]byte(first), &rep) != nil || len(rep.Result.Content) == 0 ||
		json.Unmarshal([]byte(rep.Result.Content[0].Text), &started) != nil || started.JobID == "" {
		t.Fatalf("no job id: %s", first)
	}
	id := started.JobID
	inW.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"job_wait","arguments":{"job_id":"` + id + `"}}}` + "\n"))
	if got := recv(); !strings.Contains(got, `done`) || strings.Contains(got, `"isError":true`) {
		t.Fatalf("job unreadable on its own connection: %s", got)
	}
	inW.Close()
}

func TestStdioDuplicateIDRefused(t *testing.T) {
	started := make(chan struct{})
	a := backend(t, kritrim.Config{Tools: []kritrim.Tool{
		kritrim.NewTool("hang", "h", func(ctx context.Context, in struct{}) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		}),
	}})
	s, _ := New(a, Config{})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { s.ServeStdio(context.Background(), inR, outW); outW.Close() }()
	rd := bufio.NewReader(outR)
	inW.Write([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"hang"}}` + "\n"))
	<-started
	inW.Write([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"add","arguments":{"a":1,"b":2}}}` + "\n"))
	line, err := rd.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(line, &m)
	if m["error"] == nil {
		t.Fatalf("duplicate id accepted: %s", line)
	}
	// The original call is still cancellable by its id.
	inW.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}` + "\n"))
	inW.Write([]byte(`{"jsonrpc":"2.0","id":8,"method":"ping"}` + "\n"))
	line, _ = rd.ReadBytes('\n')
	json.Unmarshal(line, &m)
	if m["id"] != float64(8) {
		t.Fatalf("cancelled call replied or ping lost: %s", line)
	}
	inW.Close()
}

// countModel answers every call and records how many messages it was sent.
type countModel struct {
	mu   sync.Mutex
	seen []int
}

func (m *countModel) Generate(ctx context.Context, req kritrim.Request) (*kritrim.Response, error) {
	m.mu.Lock()
	m.seen = append(m.seen, len(req.Messages))
	m.mu.Unlock()
	return &kritrim.Response{Text: "answer", Stop: kritrim.StopDone}, nil
}
func (m *countModel) Stream(ctx context.Context, req kritrim.Request, emit func(kritrim.Delta)) (*kritrim.Response, error) {
	return m.Generate(ctx, req)
}

// MCP callers must not end up sharing an AsTool sub-agent's conversation.
func TestAsToolSessionsNotShared(t *testing.T) {
	sm := &countModel{}
	sub, err := kritrim.New(kritrim.Config{Model: sm, Session: kritrim.MemorySessions()})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	front := backend(t, kritrim.Config{Tools: []kritrim.Tool{sub.AsTool("researcher", "r")}})
	s, _ := New(front, Config{Tools: []string{"researcher"}})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"researcher","arguments":{"task":"x"}}}`
	for i := 0; i < 2; i++ {
		if _, out := call(t, s, body, nil); out["result"] == nil {
			t.Fatalf("%v", out)
		}
	}
	in := strings.NewReader(body + "\n" + strings.Replace(body, `"id":1`, `"id":2`, 1) + "\n")
	if err := s.ServeStdio(context.Background(), in, io.Discard); err != nil {
		t.Fatal(err)
	}
	for i, n := range sm.seen {
		if n != 1 {
			t.Fatalf("call %d saw %d messages: history shared between MCP calls (%v)", i, n, sm.seen)
		}
	}
}

func TestHTTPJobsPerUser(t *testing.T) {
	jobs := kritrim.NewJobs(kritrim.JobsConfig{})
	defer jobs.Close()
	quick := kritrim.NewTool("quick", "q", func(ctx context.Context, in struct{}) (string, error) { return "ok", nil })
	s, _ := New(backend(t, kritrim.Config{Tools: jobs.Wrap(quick)}), Config{
		Auth: func(r *http.Request) ([]kritrim.Option, error) {
			return []kritrim.Option{kritrim.User(r.Header.Get("X-User"))}, nil
		},
	})
	_, out := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"quick"}}`, map[string]string{"X-User": "alice"})
	text := out["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var started struct {
		JobID string `json:"job_id"`
	}
	if json.Unmarshal([]byte(text), &started) != nil || started.JobID == "" {
		t.Fatalf("%v", out)
	}
	wait := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"job_wait","arguments":{"job_id":"` + started.JobID + `"}}}`
	if _, out := call(t, s, wait, map[string]string{"X-User": "alice"}); out["result"].(map[string]any)["isError"] == true {
		t.Fatalf("alice cannot read her job: %v", out)
	}
	if _, out := call(t, s, wait, map[string]string{"X-User": "bob"}); out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("bob read alice's job: %v", out)
	}
}
