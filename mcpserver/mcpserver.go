// Package mcpserver serves an agent's tools over the Model Context Protocol,
// so Claude Code, an IDE or another agent can call them.
//
// Every call goes through Agent.CallTool, so argument validation,
// authorization, hooks, approval and the audit log apply exactly as they do
// inside a run. To offer the agent itself, give it a tool made with AsTool:
//
//	a, _ := kritrim.New(kritrim.Config{Model: m, Tools: []kritrim.Tool{search}})
//	front, _ := kritrim.New(kritrim.Config{Model: m, Tools: []kritrim.Tool{a.AsTool("researcher", "Research a topic")}})
//	srv, _ := mcpserver.New(front, mcpserver.Config{Name: "research"})
//	srv.ServeStdio(ctx, os.Stdin, os.Stdout)
//
// Both transports are supported: stdio (newline-delimited JSON-RPC) and
// Streamable HTTP in its stateless form (one JSON response per POST).
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ganeshdipdumbare/kritrim"
)

// MaxMessage caps one JSON-RPC message in either direction of a request.
const MaxMessage = 4 << 20

// Config shapes a Server.
type Config struct {
	// Name and Version are reported to clients in initialize.
	Name    string
	Version string
	// Instructions, if set, are returned in initialize for the client's
	// model.
	Instructions string
	// Tools lists the tool names to expose. Nil exposes every tool on the
	// agent that is not Risky.
	Tools []string
	// AllowRisky exposes Risky tools too. Their calls still need
	// Config.Approve on the agent to say yes, since a remote client cannot
	// answer an approval; without it they fail with a clear error.
	AllowRisky bool
	// Options are applied to every call, e.g. kritrim.User("mcp").
	Options []kritrim.Option
	// Auth authenticates an HTTP request and returns identity options
	// (kritrim.User, kritrim.Roles) for its calls. When nil, HTTP accepts
	// only loopback clients; behind a reverse proxy every client looks
	// local, so set Auth there. Return a kritrim.User per caller: it is
	// what keeps callers' background jobs apart, since stateless HTTP has
	// no connection to scope them by. Not used for stdio, whose client is
	// the parent process.
	Auth func(r *http.Request) ([]kritrim.Option, error)
	// AllowOrigins lists browser origins ("https://app.example.com") that
	// may call over HTTP. A request with any other Origin header is refused,
	// which blocks DNS rebinding. Requests without Origin are not from a
	// browser and are allowed. Loopback origins are allowed when Auth is
	// nil.
	AllowOrigins []string
	// Timeout bounds each tool call. Default 10 minutes.
	Timeout time.Duration
	// Concurrency caps tool calls in flight on one stdio connection.
	// Default 8.
	Concurrency int
	// Grace is how long, after stdin closes, calls in flight may finish and
	// reply before they are cancelled. Default 5 seconds.
	Grace time.Duration
}

// Server is an MCP server for one agent.
type Server struct {
	agent *kritrim.Agent
	cfg   Config
	tools []kritrim.Tool
	// httpScope is the JobScope of this server\'s HTTP calls.
	httpScope string
	byName    map[string]bool
}

// New checks cfg against the agent's tools.
func New(a *kritrim.Agent, cfg Config) (*Server, error) {
	if a == nil {
		return nil, errors.New("mcpserver: nil agent")
	}
	if cfg.Name == "" {
		cfg.Name = "kritrim"
	}
	if cfg.Version == "" {
		cfg.Version = "1"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 8
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 5 * time.Second
	}
	all := map[string]kritrim.Tool{}
	for _, t := range a.Tools() {
		all[t.Name] = t
	}
	s := &Server{agent: a, cfg: cfg, byName: map[string]bool{}, httpScope: "mcp-http-" + randomID()}
	add := func(t kritrim.Tool) error {
		if t.IsRisky() && !cfg.AllowRisky {
			return fmt.Errorf("mcpserver: tool %q is Risky; set AllowRisky to expose it", t.Name)
		}
		if !s.byName[t.Name] {
			s.byName[t.Name] = true
			s.tools = append(s.tools, t)
		}
		return nil
	}
	if cfg.Tools == nil {
		for _, t := range a.Tools() {
			if !t.IsRisky() || cfg.AllowRisky {
				_ = add(t)
			}
		}
	} else {
		for _, name := range cfg.Tools {
			t, ok := all[name]
			if !ok {
				return nil, fmt.Errorf("mcpserver: agent has no tool %q", name)
			}
			if err := add(t); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	errParse          = -32700
	errInvalidRequest = -32600
	errNoMethod       = -32601
	errInvalidParams  = -32602
)

var versions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// isRequest reports whether m expects a reply: it carries a non-null id.
func (m *message) isRequest() bool {
	return len(m.ID) > 0 && !bytes.Equal(m.ID, []byte("null"))
}

func reply(id json.RawMessage, result any) *message {
	return &message{JSONRPC: "2.0", ID: id, Result: result}
}

func fail(id json.RawMessage, code int, msg string) *message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &message{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

// decode parses one message. A batch or malformed message is an error reply.
func decode(b []byte) (*message, *message) {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '[' {
		return nil, fail(nil, errInvalidRequest, "batches are not supported")
	}
	var m message
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fail(nil, errParse, "parse error")
	}
	if m.JSONRPC != "2.0" || m.Method == "" {
		if m.Method == "" && (m.Result != nil || m.Error != nil) {
			return nil, nil // a response to nothing we sent: ignore
		}
		return nil, fail(m.ID, errInvalidRequest, "invalid request")
	}
	if len(m.ID) > 0 && m.ID[0] != '"' && m.ID[0] != '-' && (m.ID[0] < '0' || m.ID[0] > '9') && !bytes.Equal(m.ID, []byte("null")) {
		return nil, fail(nil, errInvalidRequest, "invalid id")
	}
	return &m, nil
}

// handle runs one request and returns its reply, or nil for a notification.
//
// opts are Auth's identity options, applied after Config.Options so
// nothing overrides them.
func (s *Server) handle(ctx context.Context, m *message, opts []kritrim.Option) *message {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		v := versions[0]
		for _, known := range versions {
			if p.ProtocolVersion == known {
				v = known
			}
		}
		res := map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.cfg.Name, "version": s.cfg.Version},
		}
		if s.cfg.Instructions != "" {
			res["instructions"] = s.cfg.Instructions
		}
		return reply(m.ID, res)
	case "ping":
		return reply(m.ID, map[string]any{})
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
		}
		return reply(m.ID, map[string]any{"tools": list})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
			return fail(m.ID, errInvalidParams, "tools/call needs a name")
		}
		if !s.byName[p.Name] {
			return fail(m.ID, errInvalidParams, fmt.Sprintf("unknown tool %q", p.Name))
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
		defer cancel()
		all := append(append([]kritrim.Option(nil), s.cfg.Options...), opts...)
		out, err := s.agent.CallTool(ctx, p.Name, p.Arguments, all...)
		if err != nil {
			text := err.Error()
			if out != "" {
				text = out
			}
			return reply(m.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": true})
		}
		return reply(m.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": out}}})
	default:
		if strings.HasPrefix(m.Method, "notifications/") {
			return nil
		}
		if !m.isRequest() {
			return nil
		}
		return fail(m.ID, errNoMethod, "method not found: "+m.Method)
	}
}

// ServeStdio serves newline-delimited JSON-RPC on r and w until r ends or
// ctx is done. When r ends, calls in flight get Config.Grace to finish and
// reply, then are cancelled; when ctx is done they are cancelled at once.
// Tool calls run concurrently, up to Config.Concurrency, a
// notifications/cancelled from the client cancels its call (which then gets
// no reply), and a call reusing the id of one in flight is refused.
//
// Each connection gets its own kritrim.JobScope, so background jobs a client
// starts stay visible to it and to no other connection. No Thread is set:
// calls stay thread-less, so AsTool sub-agents never share a session.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx = kritrim.JobScope(ctx, "mcp-stdio-"+randomID())
	ctx, stop := context.WithCancel(ctx)
	var wmu sync.Mutex
	enc := json.NewEncoder(w)
	send := func(m *message) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = enc.Encode(m)
	}
	var (
		cmu     sync.Mutex
		cancels = map[string]*inflight{}
		wg      sync.WaitGroup
		sem     = make(chan struct{}, s.cfg.Concurrency)
	)
	// Closing stdin is how MCP clients shut a stdio server down, and also
	// how a one-shot script says it has nothing more to send: give calls in
	// flight a grace period to answer, then cancel the rest, so the server
	// neither drops fresh results nor hangs on a slow tool.
	defer func() {
		idle := make(chan struct{})
		go func() { wg.Wait(); close(idle) }()
		grace := time.NewTimer(s.cfg.Grace)
		defer grace.Stop()
		select {
		case <-idle:
		case <-grace.C:
		case <-ctx.Done():
		}
		stop()
		<-idle
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), MaxMessage)
	lines := make(chan []byte)
	errc := make(chan error, 1)
	go func() {
		defer close(lines)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- b:
			case <-ctx.Done():
				return
			}
		}
		errc <- sc.Err()
	}()
	for {
		var line []byte
		var ok bool
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok = <-lines:
		}
		if !ok {
			if err := <-errc; err != nil {
				return fmt.Errorf("mcpserver: reading stdin: %w", err)
			}
			return nil
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		m, bad := decode(line)
		if bad != nil {
			send(bad)
			continue
		}
		if m == nil {
			continue
		}
		if m.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			cmu.Lock()
			if c := cancels[string(p.RequestID)]; c != nil {
				c.byClient = true
				c.cancel()
			}
			cmu.Unlock()
			continue
		}
		if m.Method != "tools/call" {
			if out := s.handle(ctx, m, nil); out != nil && m.isRequest() {
				send(out)
			}
			continue
		}
		key := string(m.ID)
		cmu.Lock()
		_, busy := cancels[key]
		cmu.Unlock()
		if busy {
			// Reusing an in-flight id would make the first call uncancellable.
			send(fail(m.ID, errInvalidRequest, "id is already in use by a call in flight"))
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		cctx, cancel := context.WithCancel(ctx)
		call := &inflight{cancel: cancel}
		cmu.Lock()
		cancels[key] = call
		cmu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer cancel()
			out := s.handle(cctx, m, nil)
			cmu.Lock()
			delete(cancels, key)
			// Only a call the client itself cancelled goes unanswered, per
			// the spec; one cut short by shutdown still reports what happened.
			byClient := call.byClient
			cmu.Unlock()
			if out != nil && m.isRequest() && !byClient {
				send(out)
			}
		}()
	}
}

// ServeHTTP is the Streamable HTTP transport, stateless: each POST carries
// one JSON-RPC message and gets one JSON response. GET (server-sent
// notifications) is not offered.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originOK(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	var opts []kritrim.Option
	if s.cfg.Auth != nil {
		o, err := s.cfg.Auth(r)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		opts = o
	} else if !loopback(r.RemoteAddr) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxMessage+1))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(body) > MaxMessage {
		http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
		return
	}
	m, bad := decode(body)
	if bad != nil {
		writeJSON(w, http.StatusBadRequest, bad)
		return
	}
	if m == nil || !m.isRequest() {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// Stateless HTTP has no connection to scope by: background jobs are
	// scoped to this server and Auth's User. Callers with distinct Users
	// never see each other's jobs; callers without one (no Auth, or an Auth
	// that returns no User) share them and their JobsConfig.Max.
	writeJSON(w, http.StatusOK, s.handle(kritrim.JobScope(r.Context(), s.httpScope), m, opts))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) originOK(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	for _, o := range s.cfg.AllowOrigins {
		if strings.EqualFold(o, origin) {
			return true
		}
	}
	if s.cfg.Auth == nil {
		if u, err := url.Parse(origin); err == nil && isLoopbackHost(u.Hostname()) {
			return true
		}
	}
	return false
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// inflight is one stdio tools/call still running.
type inflight struct {
	cancel   context.CancelFunc
	byClient bool // cancelled by notifications/cancelled; guarded by cmu
}

func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
