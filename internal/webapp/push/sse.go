package push

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PrincipalExtractor extracts the caller's Principal from an incoming HTTP request.
// Returning a non-nil error rejects the stream before subscribing.
type PrincipalExtractor func(r *http.Request) (Principal, error)

// TopicExtractor returns the topic filter list for an incoming HTTP request.
type TopicExtractor func(r *http.Request) []string

// SSEOptions configures an SSEHandler.
type SSEOptions struct {
	ExtractPrincipal  PrincipalExtractor
	ExtractTopics     TopicExtractor
	OnSubscribed      func(r *http.Request, principal Principal) error
	HeartbeatInterval time.Duration
	RetryInterval     time.Duration
	OnError           func(w http.ResponseWriter, r *http.Request, status int, err error)
}

// SSEHandler serves text/event-stream subscriptions backed by a Hub.
type SSEHandler struct {
	hub  *Hub
	opts SSEOptions
}

// NewSSEHandler constructs an http.Handler serving SSE streams from hub.
func NewSSEHandler(hub *Hub, opts SSEOptions) *SSEHandler {
	if opts.HeartbeatInterval == 0 {
		opts.HeartbeatInterval = hub.HeartbeatInterval()
	}
	if opts.RetryInterval == 0 {
		opts.RetryInterval = hub.RetryInterval()
	}
	if opts.OnError == nil {
		opts.OnError = func(w http.ResponseWriter, _ *http.Request, status int, err error) {
			http.Error(w, err.Error(), status)
		}
	}
	return &SSEHandler{
		hub:  hub,
		opts: opts,
	}
}

func (h *SSEHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		h.opts.OnError(w, r, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}

	flusher, ok := newFlushFunc(w)
	if !ok {
		h.opts.OnError(w, r, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}

	var principal Principal
	if h.opts.ExtractPrincipal != nil {
		var err error
		principal, err = h.opts.ExtractPrincipal(r)
		if err != nil {
			h.opts.OnError(w, r, http.StatusUnauthorized, err)
			return
		}
	}

	var topics []string
	if h.opts.ExtractTopics != nil {
		topics = h.opts.ExtractTopics(r)
	} else {
		topics = parseQueryTopics(r)
	}

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(r.URL.Query().Get("after_id"))
	}

	sub, replay, unsub, err := h.hub.SubscribeWithReplay(SubscribeOptions{
		Principal:   principal,
		Topics:      topics,
		LastEventID: lastEventID,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrHubClosed):
			status = http.StatusServiceUnavailable
		case errors.Is(err, ErrTooManySubscribers):
			status = http.StatusTooManyRequests
		}
		h.opts.OnError(w, r, status, err)
		return
	}
	defer unsub()

	if h.opts.OnSubscribed != nil {
		if err := h.opts.OnSubscribed(r, principal); err != nil {
			h.opts.OnError(w, r, http.StatusUnauthorized, err)
			return
		}
	}

	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if h.opts.RetryInterval > 0 {
		if _, err := fmt.Fprintf(w, "retry: %d\n\n", h.opts.RetryInterval.Milliseconds()); err != nil {
			return
		}
	}
	if err := flusher(); err != nil {
		return
	}

	for _, ev := range replay {
		if r.Context().Err() != nil || isSubDone(sub) {
			return
		}
		if err := writeSSEEvent(w, ev); err != nil {
			return
		}
		if err := flusher(); err != nil {
			return
		}
	}

	var hbCh <-chan time.Time
	if h.opts.HeartbeatInterval > 0 {
		ticker := time.NewTicker(h.opts.HeartbeatInterval)
		defer ticker.Stop()
		hbCh = ticker.C
	}

	for {
		if r.Context().Err() != nil || isSubDone(sub) {
			return
		}
		select {
		case ev, open := <-sub.Ch:
			if !open || isSubDone(sub) {
				return
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			if err := flusher(); err != nil {
				return
			}
		case <-sub.Done():
			return
		case <-hbCh:
			if isSubDone(sub) {
				return
			}
			if _, err := fmt.Fprintf(w, ": keepalive %d\n\n", time.Now().UTC().Unix()); err != nil {
				return
			}
			if err := flusher(); err != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func isSubDone(sub *Subscriber) bool {
	select {
	case <-sub.Done():
		return true
	default:
		return false
	}
}

func writeSSEEvent(w io.Writer, ev Event) error {
	var buf bytes.Buffer
	if ev.ID != "" {
		buf.WriteString("id: ")
		buf.WriteString(sanitizeHeaderValue(ev.ID))
		buf.WriteByte('\n')
	}
	if ev.Type != "" {
		buf.WriteString("event: ")
		buf.WriteString(sanitizeHeaderValue(ev.Type))
		buf.WriteByte('\n')
	}
	if len(ev.Data) == 0 {
		buf.WriteString("data:\n")
	} else {
		lines := bytes.Split(ev.Data, []byte{'\n'})
		for _, line := range lines {
			line = bytes.TrimSuffix(line, []byte{'\r'})
			buf.WriteString("data: ")
			buf.Write(line)
			buf.WriteByte('\n')
		}
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

func parseQueryTopics(r *http.Request) []string {
	q := r.URL.Query()
	var out []string
	for _, key := range []string{"topic", "topics"} {
		for _, raw := range q[key] {
			for _, part := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

func newFlushFunc(w http.ResponseWriter) (func() error, bool) {
	if ef, ok := w.(interface{ Flush() error }); ok {
		return ef.Flush, true
	}
	flusher, hasFlusher := w.(http.Flusher)
	rc := http.NewResponseController(w)
	if !hasFlusher {
		if err := rc.Flush(); errors.Is(err, http.ErrNotSupported) {
			return nil, false
		}
	}
	return func() error {
		if err := rc.Flush(); err != nil {
			if errors.Is(err, http.ErrNotSupported) && flusher != nil {
				flusher.Flush()
				return nil
			}
			return err
		}
		return nil
	}, true
}
