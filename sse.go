package kritrim

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// StreamHandler serves one run per request as Server-Sent Events, for a
// browser's EventSource or any SSE client. Each Event is written as
//
//	event: <Event.Type>
//	data: <Event as JSON>
//
// and flushed at once. When the client goes away the run's context is
// cancelled.
//
// parse turns the request into a prompt and run options. It owns
// authentication and the mapping from caller to Thread and User; kritrim
// reads nothing from the request itself, so a prompt never has to travel in
// a URL. If parse fails the handler answers before streaming: with the
// error's StatusCode() when it has one, else 400, and the error's text.
//
// A failed run ends the stream with an "error" event whose data is
// {"type":"error","error":"run failed"}; the cause stays on the server,
// since provider errors can echo request details. Every event, tool calls
// and results included, reaches the client, so wrap tools whose output the
// caller must not see, or filter in OnEvent.
func StreamHandler(a *Agent, parse func(r *http.Request) (prompt string, opts []Option, err error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		prompt, opts, err := parse(r)
		if err != nil {
			code := http.StatusBadRequest
			var sc interface{ StatusCode() int }
			if errors.As(err, &sc) && sc.StatusCode() >= 400 {
				code = sc.StatusCode()
			}
			http.Error(w, err.Error(), code)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		for e, err := range a.Stream(r.Context(), prompt, opts...) {
			if err != nil {
				if r.Context().Err() == nil {
					fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"error\":\"run failed\"}\n\n")
					fl.Flush()
				}
				return
			}
			b, merr := json.Marshal(e)
			if merr != nil {
				continue
			}
			if _, werr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, b); werr != nil {
				return
			}
			fl.Flush()
		}
	})
}
