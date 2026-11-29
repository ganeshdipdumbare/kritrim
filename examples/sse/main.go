// SSE: stream a run to a browser. Open http://127.0.0.1:8080 and type a
// prompt. Runs offline with a word-by-word echo model; set
// ANTHROPIC_API_KEY to use Claude instead.
package main

import (
	"context"
	_ "embed"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ganeshdipdumbare/kritrim"
)

//go:embed index.html
var page []byte

func main() {
	var model kritrim.Model = echo{}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		model = kritrim.Anthropic("claude-sonnet-4-5")
	}
	a, err := kritrim.New(kritrim.Config{Model: model, Instructions: "You are concise."})
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	// The prompt travels in the POST body, never in the URL.
	mux.Handle("POST /run", kritrim.StreamHandler(a, func(r *http.Request) (string, []kritrim.Option, error) {
		b, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
		if err != nil || strings.TrimSpace(string(b)) == "" {
			return "", nil, errors.New("empty prompt")
		}
		return string(b), nil, nil
	}))
	log.Println("listening on http://127.0.0.1:8080")
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", mux))
}

// echo streams the prompt back one word at a time.
type echo struct{}

func (echo) Generate(ctx context.Context, req kritrim.Request) (*kritrim.Response, error) {
	return echo{}.Stream(ctx, req, nil)
}

func (echo) Stream(ctx context.Context, req kritrim.Request, emit func(kritrim.Delta)) (*kritrim.Response, error) {
	last := req.Messages[len(req.Messages)-1].Content
	var out strings.Builder
	for _, w := range strings.Fields("You said: " + last) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
		out.WriteString(w + " ")
		if emit != nil {
			emit(kritrim.Delta{Text: w + " "})
		}
	}
	return &kritrim.Response{Text: out.String(), Stop: kritrim.StopDone}, nil
}
