package kritrim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ganeshdipdumbare/kritrim/internal/boxutil"
	"github.com/ganeshdipdumbare/kritrim/internal/netguard"
)

// env is the one way tools reach the outside world. The host implements it
// directly; a sealed box implements it over RPC to the host.
type env interface {
	HTTP(ctx context.Context, req httpRequest) (*httpResponse, error)
	Exec(ctx context.Context, req execRequest) (execResult, error)
	ReadFile(ctx context.Context, req fsRequest) ([]byte, error)
	WriteFile(ctx context.Context, req fsRequest) error
	Secret(ctx context.Context, name string) (string, error)
	// sandboxed reports whether Exec and the file calls land somewhere
	// other than the host: a Config.Sandbox machine, or a sealed box.
	sandboxed() bool
}

type httpRequest struct {
	Method     string
	URL        string
	Headers    map[string]string
	Body       []byte
	AllowHosts []string
	// Endpoints are port, method and path rules; a request is allowed when
	// AllowHosts lists its host or an Endpoint matches it in full.
	Endpoints []Endpoint
	Timeout   time.Duration
	// sensitive is set when a secret was placed in the request; such a
	// request never follows a redirect to a different host.
	sensitive bool
}

type httpResponse struct {
	Status int
	Header map[string][]string
	Body   []byte
}

type execRequest struct {
	Command []string
	Dir     string
	Env     []string
	Stdin   []byte
	Timeout time.Duration
	Allow   []string // allowed command words; empty = deny on the host
}

type execResult struct {
	Stdout string
	Stderr string
	Exit   int
}

type fsRequest struct {
	Path     string
	Root     string
	Data     []byte
	Mode     fs.FileMode
	ReadOnly bool
}

// ---- host env ----

type hostEnv struct{ a *Agent }

func newHostEnv(a *Agent) env { return &hostEnv{a: a} }

func (e *hostEnv) HTTP(ctx context.Context, r httpRequest) (*httpResponse, error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("kritrim: invalid URL %q", r.URL)
	}
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	if !validMethod(method) {
		return nil, fmt.Errorf("kritrim: HTTP method %q is not allowed", r.Method)
	}
	exact, err := e.egressAllowed(method, u, r.AllowHosts, r.Endpoints)
	if err != nil {
		return nil, err
	}
	if !exact {
		if err := checkPublic(ctx, u.Hostname()); err != nil {
			return nil, err
		}
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, u.String(), bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	sensitive := r.sensitive
	for k, v := range r.Headers {
		name, ok := strings.CutPrefix(v, "secret://")
		if !ok {
			req.Header.Set(k, v)
			continue
		}
		// A secret goes only to the hosts it is bound to (Config.SecretHosts),
		// or, unbound, only to hosts named exactly: never to whatever host a
		// "*." rule lets the model pick.
		if err := e.secretAllowed(name, u.Hostname(), exact); err != nil {
			return nil, err
		}
		val, err := e.Secret(ctx, name)
		if err != nil {
			return nil, err
		}
		sensitive = true
		req.Header.Set(k, val)
	}
	rules := append(append([]string{}, r.AllowHosts...), endpointHosts(r.Endpoints)...)
	client, err := egressClient(e.a.cfg.httpClient(), rules)
	if err != nil {
		return nil, err
	}
	origin := strings.ToLower(u.Host)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if sensitive && (strings.ToLower(req.URL.Host) != origin || downgrade(via[0].URL, req.URL)) {
			// Never carry a secret to another host or over plaintext; hand
			// back the 3xx.
			return http.ErrUseLastResponse
		}
		exact, err := e.egressAllowed(req.Method, req.URL, r.AllowHosts, r.Endpoints)
		if err != nil {
			return fmt.Errorf("kritrim: redirect refused: %w", err)
		}
		if !exact {
			return checkPublic(req.Context(), req.URL.Hostname())
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return &httpResponse{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// egressAllowed checks one request (or redirect) against the host list and
// the endpoint rules. exact reports whether the allowing rule names the host
// exactly, which lets it be a private address.
func (e *hostEnv) egressAllowed(method string, u *url.URL, hosts []string, eps []Endpoint) (exact bool, err error) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, fmt.Errorf("kritrim: scheme %q is not allowed", u.Scheme)
	}
	hExact, hOK := hostAllowed(u.Hostname(), hosts)
	m := matchEndpoints(method, u, eps)
	if !hOK && !m.ok {
		if m.why != "" {
			return false, errors.New("kritrim: " + m.why)
		}
		return false, fmt.Errorf("kritrim: host %q is not allowed", u.Hostname())
	}
	if m.audit && !hOK {
		logf(e.a.cfg, "egress audit: %s %s%s allowed by audit rule: %s", method, hostPort(u), u.EscapedPath(), m.why)
	}
	return (hOK && hExact) || (m.ok && m.exact), nil
}

// secretAllowed enforces where a secret:// header may be sent.
func (e *hostEnv) secretAllowed(name, host string, exact bool) error {
	host = strings.ToLower(host)
	if hosts, ok := e.a.cfg.SecretHosts[name]; ok {
		if hostListed(host, hosts) {
			return nil
		}
		return fmt.Errorf("kritrim: secret %q may not be sent to %q", name, host)
	}
	if exact {
		return nil
	}
	return fmt.Errorf("kritrim: secret %q may only be sent to an exact allowed host, not %q (bind it with Config.SecretHosts)", name, host)
}

func validMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// egressClient returns a client for one brokered request. When the rules
// contain a wildcard, the dialer re-checks every connected IP so DNS
// rebinding cannot reach a private address; exact hosts are trusted.
//
// A Config.Client whose Transport is not an *http.Transport cannot be
// guarded; requests to wildcard rules are then refused rather than sent
// unguarded.
func egressClient(base *http.Client, rules []string) (*http.Client, error) {
	if !hasWildcard(rules) {
		cp := *base
		return &cp, nil
	}
	c, ok := netguard.Client(base, func(host string) bool {
		exact, ok := hostAllowed(host, rules)
		return ok && exact
	})
	if !ok {
		return nil, errors.New("kritrim: wildcard egress needs Config.Client to use an *http.Transport so connections can be checked")
	}
	return c, nil
}

// downgrade reports a redirect from https to plain http.
func downgrade(from, to *url.URL) bool {
	return strings.EqualFold(from.Scheme, "https") && !strings.EqualFold(to.Scheme, "https")
}

func hasWildcard(rules []string) bool {
	for _, r := range rules {
		if strings.HasPrefix(strings.TrimSpace(r), "*.") {
			return true
		}
	}
	return false
}

// httpClient returns the configured client or a default one.
func (c Config) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

func (e *hostEnv) Exec(ctx context.Context, r execRequest) (execResult, error) {
	if err := checkCommand(r); err != nil {
		return execResult{}, err
	}
	if e.a.machine != nil {
		res, err := e.a.machine.Exec(ctx, ExecRequest(r))
		return execResult(res), err
	}
	return localExec(ctx, r, true)
}

// checkCommand enforces the allowlist. It runs on the host and inside a
// box, whatever executes the command.
func checkCommand(r execRequest) error {
	if len(r.Allow) == 0 {
		return errors.New("kritrim: exec denied: no allowed commands configured")
	}
	if len(r.Command) == 0 {
		return errors.New("kritrim: empty command")
	}
	if !commandAllowed(r.Command[0], r.Allow) {
		return fmt.Errorf("kritrim: command %q is not allowed", r.Command[0])
	}
	return nil
}

func localExec(ctx context.Context, r execRequest, check bool) (execResult, error) {
	return (&localMachine{}).run(ctx, r, check)
}

// run executes one command on the host, confined when the machine is.
func (m *localMachine) run(ctx context.Context, r execRequest, check bool) (execResult, error) {
	if check {
		if err := checkCommand(r); err != nil {
			return execResult{}, err
		}
	}
	if len(r.Command) == 0 {
		return execResult{}, errors.New("kritrim: empty command")
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := m.command(cctx, r.Command, r.Dir, r.Env)
	if err != nil {
		return execResult{}, err
	}
	cmd.Stdin = strings.NewReader(string(r.Stdin))
	out, errb := boxutil.NewCapped(), boxutil.NewCapped()
	cmd.Stdout, cmd.Stderr = out, errb
	err = cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			return execResult{}, err
		}
	}
	return execResult{Stdout: out.String(), Stderr: errb.String(), Exit: code}, nil
}

func (e *hostEnv) ReadFile(ctx context.Context, r fsRequest) ([]byte, error) {
	if e.sandboxed() {
		p, err := boxPath(r.Path, r.Root)
		if err != nil {
			return nil, err
		}
		return e.a.machine.Read(ctx, p)
	}
	return localRead(r)
}

func localRead(r fsRequest) ([]byte, error) {
	root, rel, err := openUnder(r.Path, r.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(rel)
}

func (e *hostEnv) WriteFile(ctx context.Context, r fsRequest) error {
	if e.sandboxed() {
		if r.ReadOnly {
			return errors.New("kritrim: files tool is read-only")
		}
		p, err := boxPath(r.Path, r.Root)
		if err != nil {
			return err
		}
		return e.a.machine.Write(ctx, p, r.Data, r.Mode)
	}
	return localWrite(r)
}

func localWrite(r fsRequest) error {
	if r.ReadOnly {
		return errors.New("kritrim: files tool is read-only")
	}
	root, rel, err := openUnder(r.Path, r.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	if rel == "." {
		return fmt.Errorf("kritrim: %q is the root directory", r.Path)
	}
	mode := r.Mode
	if mode == 0 {
		mode = 0o644
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return root.WriteFile(rel, r.Data, mode)
}

// openUnder opens root as an os.Root and returns path relative to it. The
// os.Root resolves symlinks itself and refuses any that leave the root.
func openUnder(path, root string) (*os.Root, string, error) {
	abs, err := underRoot(path, root)
	if err != nil {
		return nil, "", err
	}
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil {
		return nil, "", err
	}
	rt, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, "", err
	}
	return rt, rel, nil
}

func (e *hostEnv) Secret(ctx context.Context, name string) (string, error) {
	v, ok := e.a.cfg.Secrets[name]
	if !ok {
		v, ok = os.LookupEnv(name)
	}
	if !ok || v == "" {
		return "", fmt.Errorf("kritrim: secret %q is not set", name)
	}
	e.a.redactor.add(v)
	return v, nil
}

// ---- shared checks ----

// boxPath resolves a path inside a sandbox, where the host's absolute paths
// mean nothing. It is only used for isolated machines: a machine that shares
// the host filesystem goes through openUnder instead (see sandboxed).
func boxPath(p, root string) (string, error) {
	if root == "" {
		root = "/"
	}
	if !path.IsAbs(root) {
		return "", fmt.Errorf("kritrim: sandbox root %q must be an absolute path", root)
	}
	if !path.IsAbs(p) {
		p = path.Join(root, p)
	}
	p = path.Clean(p)
	if root != "/" && p != root && !strings.HasPrefix(p, root+"/") {
		return "", fmt.Errorf("kritrim: path %q escapes %q", p, root)
	}
	return p, nil
}

func underRoot(path, root string) (string, error) {
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	p := path
	if !filepath.IsAbs(p) {
		p = filepath.Join(absRoot, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("kritrim: path %q escapes %q", path, root)
	}
	return abs, nil
}

// hostAllowed reports whether host matches rules and whether the match was
// exact (an exact host may be private).
func hostAllowed(host string, rules []string) (exact, ok bool) {
	host = strings.ToLower(host)
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		if r == host {
			return true, true
		}
		if strings.HasPrefix(r, "*.") && strings.HasSuffix(host, r[1:]) && host != r[2:] && !ipLiteral(host) {
			return false, true
		}
	}
	return false, false
}

// ipLiteral reports whether host is an IP address rather than a DNS name.
// A wildcard rule names DNS names only; an IPv6 literal with a zone such as
// "::1%.example.com" must not satisfy "*.example.com".
func ipLiteral(host string) bool {
	if strings.ContainsAny(host, ":%") {
		return true
	}
	_, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil
}

func commandAllowed(name string, allow []string) bool {
	for _, a := range allow {
		if name == a {
			return true
		}
	}
	return false
}

func checkPublic(ctx context.Context, host string) error {
	if err := netguard.CheckHost(ctx, host); err != nil {
		return fmt.Errorf("kritrim: %w", err)
	}
	return nil
}

// childEnv is the environment of a command the agent starts: a small set of
// harmless variables from the host plus extra. The host's API keys and
// credentials are never inherited.
func childEnv(extra []string) []string {
	var env []string
	for _, k := range inheritedEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, extra...)
}

var inheritedEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LC_CTYPE",
	"TZ", "TERM", "TMPDIR", "TMP", "TEMP", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT"}

// sandboxed reports whether this agent runs its commands and file calls in
// an isolation boundary rather than on the host. Local() runs on the host,
// so it does not count: the python tool's AllowUnsafeHost guard depends on it.
func (e *hostEnv) sandboxed() bool {
	if e.a.machine == nil {
		return false
	}
	_, local := e.a.machine.(*localMachine)
	return !local
}
