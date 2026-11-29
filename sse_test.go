package kritrim

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func readSSE(t *testing.T, body io.Reader) (types []string, data []string) {
	t.Helper()
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			types = append(types, strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			data = append(data, strings.TrimPrefix(line, "data: "))
		}
	}
	return types, data
}

func TestStreamHandler(t *testing.T) {
	a := newAgent(t, Config{Model: Mock(Turn{Text: "hello"})})
	var gotThread string
	srv := httptest.NewServer(StreamHandler(a, func(r *http.Request) (string, []Option, error) {
		b, _ := io.ReadAll(r.Body)
		gotThread = r.Header.Get("X-Thread")
		return string(b), []Option{Thread(gotThread)}, nil
	}))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL, strings.NewReader("hi"))
	req.Header.Set("X-Thread", "t1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	types, data := readSSE(t, resp.Body)
	joined := strings.Join(types, ",")
	if !strings.Contains(joined, EventText) || types[len(types)-1] != EventFinish {
		t.Fatalf("events %v", types)
	}
	if !strings.Contains(strings.Join(data, ""), `"text":"hello"`) {
		t.Fatalf("data %v", data)
	}
	if gotThread != "t1" {
		t.Fatalf("thread %q", gotThread)
	}
	if s, _ := a.Session(context.Background(), "t1"); s == nil {
		t.Fatal("thread option not applied")
	}
}

type statusErr int

func (s statusErr) Error() string   { return "denied" }
func (s statusErr) StatusCode() int { return int(s) }

func TestStreamHandlerParseError(t *testing.T) {
	a := newAgent(t, Config{Model: Mock(Turn{Text: "x"})})
	srv := httptest.NewServer(StreamHandler(a, func(r *http.Request) (string, []Option, error) {
		if r.Header.Get("Authorization") == "" {
			return "", nil, statusErr(http.StatusUnauthorized)
		}
		return "", nil, errors.New("no prompt")
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("Authorization", "x")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestStreamHandlerRunErrorHidesCause(t *testing.T) {
	a := newAgent(t, Config{Model: Mock(Turn{Err: errors.New("secret upstream detail")}), Retry: &Retry{Max: 1}})
	srv := httptest.NewServer(StreamHandler(a, func(r *http.Request) (string, []Option, error) { return "hi", nil, nil }))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "secret") || !strings.Contains(string(b), "event: error") {
		t.Fatalf("body %s", b)
	}
}

// blockModel streams one delta and then waits for its context.
type blockModel struct{ cancelled chan struct{} }

func (m *blockModel) Generate(ctx context.Context, req Request) (*Response, error) {
	return m.Stream(ctx, req, nil)
}

func (m *blockModel) Stream(ctx context.Context, req Request, emit func(Delta)) (*Response, error) {
	if emit != nil {
		emit(Delta{Text: "partial"})
	}
	<-ctx.Done()
	close(m.cancelled)
	return nil, ctx.Err()
}

func TestStreamHandlerClientDisconnectCancelsRun(t *testing.T) {
	m := &blockModel{cancelled: make(chan struct{})}
	a := newAgent(t, Config{Model: m})
	srv := httptest.NewServer(StreamHandler(a, func(r *http.Request) (string, []Option, error) { return "hi", nil, nil }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(resp.Body)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "partial") {
			break
		}
	}
	cancel()
	resp.Body.Close()
	select {
	case <-m.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("run not cancelled after client disconnect")
	}
}
