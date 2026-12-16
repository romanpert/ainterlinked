package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/romanpert/ainterlinked/bus"
)

// MaxBody is the largest request.
const MaxBody = 64 << 10

const writeWait = 30 * time.Second // how long a slow reader may hold an answer

// API is the bus over HTTP.
type API struct {
	Bus  *bus.Bus
	Ring *bus.Keyring
	Log  *slog.Logger
	// Closing ends event streams, with their cursor already sent, before
	// the rest of the service stops.
	Closing context.Context
	// Health says how the service is (nil = no /salud).
	Health func() (any, bool)
}

// Handler serves:
//
//	POST /v1/<method>   the methods of package bus, administration included
//	GET  /v1/eventos    events: a stream, or a long poll with ?espera=
//	GET  /salud
func (s *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/{metodo}", s.call)
	mux.HandleFunc("GET /v1/eventos", s.events)
	if s.Health != nil {
		mux.HandleFunc("GET /salud", func(w http.ResponseWriter, _ *http.Request) {
			v, ok := s.Health()
			status := http.StatusOK
			if !ok {
				status = http.StatusServiceUnavailable
			}
			answer(w, status, v)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fail(w, &bus.Error{Code: bus.CodeNoMethod}) })
	return mux
}

// who checks the pass of a request. Why one was refused goes to the log.
func (s *API) who(w http.ResponseWriter, r *http.Request) (bus.Actor, bool) {
	pass, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		fail(w, &bus.Error{Code: bus.CodeBadPass})
		return bus.Actor{}, false
	}
	a, err := s.Ring.Verify(pass)
	if err != nil {
		s.Log.Warn("a pass was refused", "por", err, "desde", r.RemoteAddr)
		fail(w, err)
		return bus.Actor{}, false
	}
	return a, true
}

func (s *API) call(w http.ResponseWriter, r *http.Request) {
	deadline(w, writeWait)
	a, ok := s.who(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			answer(w, http.StatusRequestEntityTooLarge, refusal{refusalBody{Code: string(bus.CodeBadInput)}})
		}
		return // otherwise whoever asked is gone
	}
	req := bus.Request{Method: r.PathValue("metodo"), Retry: r.Header.Get("Idempotency-Key"), Body: body}
	if req.Method == bus.OpExport {
		s.export(w, r, a, req)
		return
	}
	out, err := s.Bus.Call(r.Context(), a, req)
	if err != nil {
		fail(w, err)
		return
	}
	answer(w, http.StatusOK, out)
}

// export streams. An error halfway can't change the status any more: the
// last line of a whole one says so.
func (s *API) export(w http.ResponseWriter, r *http.Request, a bus.Actor, req bus.Request) {
	out := &slowWriter{w: w}
	if err := s.Bus.Export(r.Context(), a, req, out); err != nil && !out.started {
		fail(w, err)
	}
}

type slowWriter struct {
	w       http.ResponseWriter
	started bool
}

func (s *slowWriter) Write(b []byte) (int, error) {
	if !s.started {
		s.w.Header().Set("Content-Type", "application/x-ndjson")
		s.started = true
	}
	deadline(s.w, writeWait)
	return s.w.Write(b)
}

// events answers with a stream (SSE) when it is asked for one, and otherwise
// with what there is, waiting up to ?espera= seconds.
func (s *API) events(w http.ResponseWriter, r *http.Request) {
	deadline(w, writeWait)
	a, ok := s.who(w, r)
	if !ok {
		return
	}
	since := r.URL.Query().Get("desde")
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		since = last // a browser's way of resuming
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.Closing, cancel)()

	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		wait, err := strconv.Atoi(cmpOr(r.URL.Query().Get("espera"), "0"))
		if err != nil || wait < 0 {
			fail(w, &bus.Error{Code: bus.CodeBadInput, Field: "espera"})
			return
		}
		deadline(w, bus.MaxPoll+writeWait)
		batch, err := s.Bus.Poll(ctx, a, since, time.Duration(min(wait, 60))*time.Second)
		if err != nil && (batch.Cursor == "" || ctx.Err() == nil) {
			fail(w, err)
			return
		}
		answer(w, http.StatusOK, batch)
		return
	}

	started := false
	err := s.Bus.Stream(ctx, a, since, func(b bus.Batch) error {
		if !started {
			h := w.Header()
			h.Set("Content-Type", "text/event-stream")
			h.Set("Cache-Control", "no-store")
			h.Set("X-Accel-Buffering", "no")
			started = true
		}
		raw, err := json.Marshal(b)
		if err != nil {
			return err
		}
		deadline(w, writeWait)
		if _, err := fmt.Fprintf(w, "id: %s\ndata: %s\n\n", b.Cursor, raw); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	if err == nil || ctx.Err() != nil && started {
		return // the pass is over or the service is closing: come back with the cursor
	}
	if !started {
		fail(w, err)
		return
	}
	// Cut halfway (revoked, suspended…): the reason is its last event.
	raw, _ := json.Marshal(describe(err))
	deadline(w, writeWait)
	_, _ = fmt.Fprintf(w, "event: corte\ndata: %s\n\n", raw)
}

func cmpOr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

func deadline(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d)) // a test's recorder has none
}

type refusal struct {
	Error refusalBody `json:"error"`
}

type refusalBody struct {
	Code  string `json:"codigo"`
	Field string `json:"campo,omitempty"`
	// RetryIn is in seconds.
	RetryIn int `json:"reintentar_en,omitempty"`
}

// describe is all a caller hears of an error: a code, never what was inside.
func describe(err error) refusal {
	b := refusalBody{Code: string(bus.CodeInternal)}
	var e *bus.Error
	if errors.As(err, &e) {
		b.Code, b.Field = string(e.Code), e.Field
		if e.Retry > 0 {
			b.RetryIn = max(1, int(math.Ceil(e.Retry.Seconds())))
		}
	}
	return refusal{b}
}

var statuses = map[bus.Code]int{
	bus.CodeBadPass: http.StatusUnauthorized, bus.CodeExpired: http.StatusUnauthorized, bus.CodeRevoked: http.StatusUnauthorized,
	bus.CodeForbidden: http.StatusForbidden, bus.CodeSpace: http.StatusForbidden, bus.CodeSuspended: http.StatusForbidden,
	bus.CodeNotEntered: http.StatusConflict, bus.CodeNotFound: http.StatusNotFound, bus.CodeNoTarget: http.StatusUnprocessableEntity,
	bus.CodeAmbiguous: http.StatusUnprocessableEntity, bus.CodeBadInput: http.StatusBadRequest, bus.CodeNoMethod: http.StatusNotFound,
	bus.CodeTooMany: http.StatusTooManyRequests, bus.CodeFull: http.StatusTooManyRequests, bus.CodeOtherRetry: http.StatusConflict,
	bus.CodeBusy: http.StatusServiceUnavailable, bus.CodeExists: http.StatusConflict, bus.CodeInternal: http.StatusInternalServerError,
}

func fail(w http.ResponseWriter, err error) {
	d := describe(err)
	if d.Error.RetryIn > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(d.Error.RetryIn))
	}
	answer(w, statuses[bus.Code(d.Error.Code)], d)
}

func answer(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
