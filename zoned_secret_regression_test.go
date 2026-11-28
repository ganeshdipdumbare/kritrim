package kritrim

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A zoned IPv6 literal such as ::1%.example.com ends in ".example.com", but
// it is an address, not a name under that domain.
func TestWildcardRulesIgnoreIPLiterals(t *testing.T) {
	rules := []string{"*.example.com"}
	for _, h := range []string{"::1%.example.com", "fe80::1%.example.com", "[::1%.example.com]"} {
		if _, ok := hostAllowed(h, rules); ok {
			t.Errorf("hostAllowed(%q) matched a wildcard rule", h)
		}
		if hostListed(h, rules) {
			t.Errorf("hostListed(%q) matched a wildcard rule", h)
		}
	}
	if _, ok := hostAllowed("api.example.com", rules); !ok {
		t.Fatal("a real subdomain no longer matches")
	}
	if !hostListed("api.example.com", rules) {
		t.Fatal("a real subdomain no longer matches hostListed")
	}
}

func TestWildcardEgressRefusesZonedLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("internal"))
	})}}
	srv.Start()
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	a := &Agent{redactor: &redactor{}}
	a.env = newHostEnv(a)
	_, err = a.env.HTTP(context.Background(), httpRequest{
		Method:     http.MethodGet,
		URL:        "http://[::1%25.example.com]:" + port + "/",
		AllowHosts: []string{"*.example.com"},
	})
	if err == nil {
		t.Fatal("zoned loopback literal passed a wildcard egress rule")
	}
}

// The Gemini key must travel in a header: net/http quotes the full URL in
// transport errors, which reach logs, audit entries and sealed boxes.
func TestGeminiKeyNotInURL(t *testing.T) {
	const key = "DUMMY-GEMINI-KEY-0001"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, key) || r.URL.Query().Has("key") {
			t.Errorf("key in query %q", r.URL.RawQuery)
		}
		if got := r.Header.Get("x-goog-api-key"); got != key {
			t.Errorf("x-goog-api-key = %q", got)
		}
		if strings.Contains(r.URL.Path, "stream") {
			w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
			return
		}
		w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()
	m := Gemini("g", ModelConfig{BaseURL: srv.URL, APIKey: key})
	req := Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stream(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	// A transport failure must not quote the key either.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.Stream(ctx, req, nil)
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("transport error leaks key: %v", err)
	}
}

// Errors from brokered HTTP quote the URL after placeholders are replaced
// with secret values; the box must only ever see them redacted.
func TestSealedHTTPErrorsAreRedacted(t *testing.T) {
	// Spaces, quotes, backslashes, % and non-ASCII text are escaped in
	// error strings, so the secret never appears there verbatim.
	const secret = `DUMMY sec"ret\é%7788`
	t.Setenv("KRITRIM_TEST_SEALED_SECRET", secret)
	b := testBoxHost(t, Config{}, Sealed{Secrets: map[string][]string{"KRITRIM_TEST_SEALED_SECRET": {"127.0.0.1", "api.example.test"}}})
	b.cur = newActiveRun(context.Background(), "", "", "r1", nil)
	raw, _ := json.Marshal(map[string]string{"name": "KRITRIM_TEST_SEALED_SECRET"})
	ph, err := b.redacted(b.secret)(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{
		"ftp://api.example.test/" + ph.(string), // rejected scheme
		"http://127.0.0.1:1/" + ph.(string),     // dial failure, path
		"http://127.0.0.1:1/x?q=" + ph.(string), // dial failure, query
	} {
		raw, _ := json.Marshal(httpRequest{Method: http.MethodGet, URL: u})
		_, err := b.redacted(b.http)(context.Background(), raw)
		if err == nil {
			t.Fatalf("%s: expected an error", u)
		}
		if strings.Contains(err.Error(), "DUMMY") {
			t.Fatalf("%s: box saw the secret: %v", u, err)
		}
	}
}

func TestRedactorCoversEncodedForms(t *testing.T) {
	const secret = `DUMMY sec"ret\é%7788`
	r := &redactor{}
	r.add(secret)
	for _, s := range []string{
		secret,
		`DUMMY%20sec%22ret%5C%C3%A9w88`, // parsed and re-encoded path
		`DUMMY sec\"ret\\é%7788`,        // %q
		`DUMMY+sec%22ret%5C%C3%A9%257788`,
	} {
		if got := r.redact("x " + s + " y"); strings.Contains(got, "DUMMY") {
			t.Errorf("not redacted: %q", got)
		}
	}
}
