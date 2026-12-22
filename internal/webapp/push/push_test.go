package push

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type parsedSSEEvent struct {
	ID    string
	Event string
	Data  string
}

func readSSEEvents(t *testing.T, r *bufio.Reader, want int, timeout time.Duration) []parsedSSEEvent {
	t.Helper()
	out := make([]parsedSSEEvent, 0, want)
	var cur parsedSSEEvent
	var dataLines []string
	hasField := false
	deadline := time.Now().Add(timeout)

	for len(out) < want {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for SSE events: got %d/%d", len(out), want)
		}
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("readSSEEvents failed after %d/%d events: %v", len(out), want, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if hasField {
				cur.Data = strings.Join(dataLines, "\n")
				out = append(out, cur)
				cur = parsedSSEEvent{}
				dataLines = nil
				hasField = false
			}
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "retry:") {
			continue
		}
		hasField = true
		if v, ok := strings.CutPrefix(line, "id: "); ok {
			cur.ID = v
		} else if v, ok := strings.CutPrefix(line, "event: "); ok {
			cur.Event = v
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			dataLines = append(dataLines, v)
		} else if line == "data:" {
			dataLines = append(dataLines, "")
		}
	}
	return out
}

func TestLiveFanout(t *testing.T) {
	hub := NewHub(Config{QueueSize: 16, ReplaySize: 32})
	defer hub.Close()

	sub1, unsub1, err := hub.Subscribe(SubscribeOptions{Principal: Principal{Subject: "alice"}})
	if err != nil {
		t.Fatalf("sub1: %v", err)
	}
	defer unsub1()

	sub2, unsub2, err := hub.Subscribe(SubscribeOptions{Principal: Principal{Subject: "bob"}})
	if err != nil {
		t.Fatalf("sub2: %v", err)
	}
	defer unsub2()

	payload := []byte(`{"k":"v"}`)
	ev := hub.Publish(Event{Type: "change", Topic: "docs", Data: payload})
	// Mutating caller slice must not affect delivered event.
	payload[0] = 'X'

	for i, sub := range []*Subscriber{sub1, sub2} {
		select {
		case got := <-sub.Ch:
			if got.ID != ev.ID || got.Seq != 1 || got.Type != "change" || got.Topic != "docs" {
				t.Fatalf("sub%d unexpected metadata: %+v", i+1, got)
			}
			if string(got.Data) != `{"k":"v"}` {
				t.Fatalf("sub%d payload mutated: %q", i+1, string(got.Data))
			}
		case <-time.After(time.Second):
			t.Fatalf("sub%d timed out", i+1)
		}
	}

	st := hub.Stats()
	if st.Published != 1 || st.Delivered != 2 || st.ActiveSubscribers != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestLastEventIDResumeNoMissedOrDuplicate(t *testing.T) {
	hub := NewHub(Config{QueueSize: 32, ReplaySize: 64})
	defer hub.Close()

	for i := 1; i <= 5; i++ {
		hub.Publish(Event{
			Type: "msg",
			Data: []byte(fmt.Sprintf("ev-%d", i)),
		})
	}

	sub, replay, unsub, err := hub.SubscribeWithReplay(SubscribeOptions{
		Principal:   Principal{Subject: "alice"},
		LastEventID: "2",
	})
	if err != nil {
		t.Fatalf("SubscribeWithReplay: %v", err)
	}
	defer unsub()

	// Publish more concurrently while consumer drains replay.
	for i := 6; i <= 10; i++ {
		hub.Publish(Event{
			Type: "msg",
			Data: []byte(fmt.Sprintf("ev-%d", i)),
		})
	}

	var got []string
	for _, ev := range replay {
		got = append(got, ev.ID)
	}
	for len(got) < 8 {
		select {
		case ev := <-sub.Ch:
			got = append(got, ev.ID)
		case <-time.After(time.Second):
			t.Fatalf("timed out; got %v", got)
		}
	}

	want := []string{"3", "4", "5", "6", "7", "8", "9", "10"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("resume mismatch: got %v want %v", got, want)
	}

	// Ensure no extra duplicate arrived.
	select {
	case extra := <-sub.Ch:
		t.Fatalf("unexpected duplicate event: %+v", extra)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestLastEventIDResumeLargerThanQueueSize(t *testing.T) {
	hub := NewHub(Config{QueueSize: 2, ReplaySize: 16})
	defer hub.Close()

	for i := 1; i <= 6; i++ {
		hub.Publish(Event{Data: []byte(fmt.Sprintf("%d", i))})
	}

	// Direct Subscribe overflows QueueSize=2 and evicts.
	if _, _, err := hub.Subscribe(SubscribeOptions{LastEventID: "1"}); !errors.Is(err, ErrEvicted) {
		t.Fatalf("expected ErrEvicted on oversized replay, got %v", err)
	}

	// SubscribeWithReplay streams all 5 events cleanly without eviction.
	sub, replay, unsub, err := hub.SubscribeWithReplay(SubscribeOptions{LastEventID: "1"})
	if err != nil {
		t.Fatalf("SubscribeWithReplay: %v", err)
	}
	defer unsub()
	if len(replay) != 5 {
		t.Fatalf("expected 5 replay events, got %d", len(replay))
	}
	if sub.Evicted() {
		t.Fatalf("subscriber should not be evicted on SubscribeWithReplay")
	}
}

func TestLastEventIDResumeViaSSE(t *testing.T) {
	hub := NewHub(Config{
		QueueSize:         16,
		ReplaySize:        32,
		HeartbeatInterval: -1,
	})
	defer hub.Close()

	for i := 1; i <= 4; i++ {
		hub.Publish(Event{Type: "item", Data: []byte(fmt.Sprintf(`{"n":%d}`, i))})
	}

	srv := httptest.NewServer(NewSSEHandler(hub, SSEOptions{}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	req.Header.Set("Last-Event-ID", "2")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected content-type: %q", ct)
	}

	reader := bufio.NewReader(resp.Body)
	replayed := readSSEEvents(t, reader, 2, 2*time.Second)
	if replayed[0].ID != "3" || replayed[1].ID != "4" {
		t.Fatalf("unexpected replay: %+v", replayed)
	}

	hub.Publish(Event{Type: "item", Data: []byte(`{"n":5}`)})
	live := readSSEEvents(t, reader, 1, 2*time.Second)
	if live[0].ID != "5" || live[0].Data != `{"n":5}` {
		t.Fatalf("unexpected live event: %+v", live)
	}
}

func TestRLSCrossTenantFiltering(t *testing.T) {
	hub := NewHub(Config{
		QueueSize:  16,
		ReplaySize: 32,
		Filter:     TenantRLSFilter,
	})
	defer hub.Close()

	// Seed replay buffer with mixed tenants.
	hub.Publish(Event{Tenant: "tenant-a", Data: []byte("a-1")})
	hub.Publish(Event{Tenant: "tenant-b", Data: []byte("b-1")})
	hub.Publish(Event{Tenant: "", Data: []byte("no-tenant")})

	subA, replayA, unsubA, err := hub.SubscribeWithReplay(SubscribeOptions{
		Principal:   Principal{Subject: "user-a", Tenant: "tenant-a"},
		LastEventID: "0",
	})
	if err != nil {
		t.Fatalf("subA: %v", err)
	}
	defer unsubA()

	if len(replayA) != 1 || string(replayA[0].Data) != "a-1" {
		t.Fatalf("tenant-a replay leaked: %+v", replayA)
	}

	subB, unsubB, err := hub.Subscribe(SubscribeOptions{
		Principal: Principal{Subject: "user-b", Tenant: "tenant-b"},
	})
	if err != nil {
		t.Fatalf("subB: %v", err)
	}
	defer unsubB()

	hub.Publish(Event{Tenant: "tenant-a", Data: []byte("a-2")})
	hub.Publish(Event{Tenant: "tenant-b", Data: []byte("b-2")})
	hub.Publish(Event{Tenant: "", Data: []byte("orphan")})

	gotA := <-subA.Ch
	if string(gotA.Data) != "a-2" {
		t.Fatalf("tenant-a got unexpected event: %q", string(gotA.Data))
	}
	gotB := <-subB.Ch
	if string(gotB.Data) != "b-2" {
		t.Fatalf("tenant-b got unexpected event: %q", string(gotB.Data))
	}

	select {
	case leak := <-subA.Ch:
		t.Fatalf("cross-tenant leak to A: %+v", leak)
	case leak := <-subB.Ch:
		t.Fatalf("cross-tenant leak to B: %+v", leak)
	case <-time.After(30 * time.Millisecond):
	}

	if hub.Stats().Filtered == 0 {
		t.Fatalf("expected non-zero Filtered count")
	}
}

func TestSlowConsumerBoundedEviction(t *testing.T) {
	hub := NewHub(Config{QueueSize: 4, ReplaySize: 32})
	defer hub.Close()

	slow, unsubSlow, err := hub.Subscribe(SubscribeOptions{Principal: Principal{Subject: "slow"}})
	if err != nil {
		t.Fatalf("slow: %v", err)
	}
	defer unsubSlow()

	fast, unsubFast, err := hub.Subscribe(SubscribeOptions{Principal: Principal{Subject: "fast"}})
	if err != nil {
		t.Fatalf("fast: %v", err)
	}
	defer unsubFast()

	fastGot := 0
	for i := 0; i < 20; i++ {
		hub.Publish(Event{Data: []byte(strconv.Itoa(i))})
		select {
		case _, ok := <-fast.Ch:
			if !ok {
				t.Fatalf("fast consumer closed early at event %d", i)
			}
			fastGot++
		case <-time.After(time.Second):
			t.Fatalf("fast consumer timed out at event %d", i)
		}
	}

	if !slow.Evicted() {
		t.Fatalf("expected slow consumer to be evicted")
	}
	select {
	case <-slow.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected slow.Done() to be closed")
	}
	if fastGot != 20 {
		t.Fatalf("expected fast consumer to receive 20 events, got %d", fastGot)
	}
	if st := hub.Stats(); st.Evicted != 1 || st.ActiveSubscribers != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestDisconnectSubjectRevocation(t *testing.T) {
	hub := NewHub(Config{
		QueueSize:         16,
		ReplaySize:        32,
		HeartbeatInterval: -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(NewSSEHandler(hub, SSEOptions{
		ExtractPrincipal: func(r *http.Request) (Principal, error) {
			return Principal{Subject: r.URL.Query().Get("sub")}, nil
		},
	}))
	defer srv.Close()

	openStream := func(subject string) (*http.Response, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"?sub="+subject, nil)
		resp, err := srv.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatalf("openStream(%s): %v", subject, err)
		}
		return resp, cancel
	}

	aliceResp1, aliceCancel1 := openStream("alice")
	defer aliceCancel1()
	defer aliceResp1.Body.Close()

	aliceResp2, aliceCancel2 := openStream("Alice")
	defer aliceCancel2()
	defer aliceResp2.Body.Close()

	bobResp, bobCancel := openStream("bob")
	defer bobCancel()
	defer bobResp.Body.Close()

	// Wait until all 3 streams are registered.
	deadline := time.Now().Add(2 * time.Second)
	for hub.Stats().ActiveSubscribers < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := hub.Stats().ActiveSubscribers; got != 3 {
		t.Fatalf("expected 3 active subscribers, got %d", got)
	}

	revoked := hub.DisconnectSubject("ALICE")
	if revoked != 2 {
		t.Fatalf("expected 2 revoked streams for alice, got %d", revoked)
	}

	// Alice's HTTP streams must close cleanly.
	for idx, resp := range []*http.Response{aliceResp1, aliceResp2} {
		buf := make([]byte, 256)
		done := make(chan error, 1)
		go func() {
			for {
				if _, err := resp.Body.Read(buf); err != nil {
					done <- err
					return
				}
			}
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("alice stream %d did not close after revocation", idx+1)
		}
	}

	// Bob continues receiving events.
	hub.Publish(Event{Data: []byte("still-alive")})
	ev := readSSEEvents(t, bufio.NewReader(bobResp.Body), 1, 2*time.Second)
	if ev[0].Data != "still-alive" {
		t.Fatalf("bob got unexpected event: %+v", ev[0])
	}
}

func TestHeartbeatAndRetryDirectiveAndMultilineData(t *testing.T) {
	hub := NewHub(Config{
		QueueSize:         8,
		ReplaySize:        8,
		HeartbeatInterval: 25 * time.Millisecond,
		RetryInterval:     500 * time.Millisecond,
	})
	defer hub.Close()

	srv := httptest.NewServer(NewSSEHandler(hub, SSEOptions{}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)

	var sawRetry, sawKeepalive bool
	deadline := time.Now().Add(2 * time.Second)
	for (!sawRetry || !sawKeepalive) && time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "retry: 500" {
			sawRetry = true
		}
		if strings.HasPrefix(line, ": keepalive ") {
			sawKeepalive = true
		}
	}
	if !sawRetry {
		t.Fatalf("missing retry directive")
	}
	if !sawKeepalive {
		t.Fatalf("missing keepalive heartbeat")
	}

	hub.Publish(Event{Type: "multi", Data: []byte("line1\nline2\r\nline3")})
	evs := readSSEEvents(t, reader, 1, 2*time.Second)
	if evs[0].Event != "multi" || evs[0].Data != "line1\nline2\nline3" {
		t.Fatalf("unexpected multiline event: %+v", evs[0])
	}
}

func TestSSEHandlerAuthAndLimits(t *testing.T) {
	hub := NewHub(Config{QueueSize: 4, ReplaySize: 4, MaxSubscribers: 1})
	defer hub.Close()

	handler := NewSSEHandler(hub, SSEOptions{
		ExtractPrincipal: func(r *http.Request) (Principal, error) {
			if r.Header.Get("X-Auth") != "ok" {
				return Principal{}, errors.New("unauthorized")
			}
			return Principal{Subject: "u1"}, nil
		},
	})

	// POST -> 405
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rr.Code)
	}

	// Missing auth -> 401
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}

	// Occupy sole subscriber slot.
	_, unsub, err := hub.Subscribe(SubscribeOptions{Principal: Principal{Subject: "existing"}})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Auth", "ok")
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rr.Code)
	}
	unsub()

	// Closed hub -> 503
	hub.Close()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Auth", "ok")
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rr.Code)
	}
}

func TestTopicFiltering(t *testing.T) {
	hub := NewHub(Config{QueueSize: 8, ReplaySize: 8, HeartbeatInterval: -1})
	defer hub.Close()

	srv := httptest.NewServer(NewSSEHandler(hub, SSEOptions{}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"?topic=alpha,beta", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	deadline := time.Now().Add(time.Second)
	for hub.Stats().ActiveSubscribers < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	hub.Publish(Event{Topic: "gamma", Data: []byte("skip")})
	hub.Publish(Event{Topic: "alpha", Data: []byte("keep-a")})
	hub.Publish(Event{Topic: "BETA", Data: []byte("keep-b")})

	evs := readSSEEvents(t, bufio.NewReader(resp.Body), 2, 2*time.Second)
	if evs[0].Data != "keep-a" || evs[1].Data != "keep-b" {
		t.Fatalf("unexpected filtered events: %+v", evs)
	}
}

func TestConcurrentPublishSubscribeStress(t *testing.T) {
	hub := NewHub(Config{
		QueueSize:  16,
		ReplaySize: 64,
		Filter:     TenantRLSFilter,
	})

	var wg sync.WaitGroup
	// Publishers
	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenant := "t1"
			if id%2 == 1 {
				tenant = "t2"
			}
			for i := 0; i < 200; i++ {
				hub.Publish(Event{
					Tenant: tenant,
					Topic:  "stream",
					Data:   []byte(fmt.Sprintf("%d-%d", id, i)),
				})
			}
		}(p)
	}

	// Subscribers (including resume and early unsub)
	for s := 0; s < 8; s++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenant := "t1"
			if id%2 == 1 {
				tenant = "t2"
			}
			subj := fmt.Sprintf("u-%d", id)
			for round := 0; round < 5; round++ {
				sub, replay, unsub, err := hub.SubscribeWithReplay(SubscribeOptions{
					Principal:   Principal{Subject: subj, Tenant: tenant},
					Topics:      []string{"stream"},
					LastEventID: strconv.Itoa(round * 10),
				})
				if err != nil {
					return
				}
				for _, ev := range replay {
					if ev.Tenant != tenant {
						t.Errorf("replay tenant leak: got %s want %s", ev.Tenant, tenant)
					}
				}
				deadline := time.After(20 * time.Millisecond)
			drain:
				for {
					select {
					case ev, ok := <-sub.Ch:
						if !ok {
							break drain
						}
						if ev.Tenant != tenant {
							t.Errorf("live tenant leak: got %s want %s", ev.Tenant, tenant)
						}
					case <-sub.Done():
						break drain
					case <-deadline:
						break drain
					}
				}
				unsub()
			}
		}(s)
	}

	// Revoker
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			hub.DisconnectSubject(fmt.Sprintf("u-%d", i%8))
			time.Sleep(2 * time.Millisecond)
		}
	}()

	wg.Wait()
	hub.Close()

	if st := hub.Stats(); st.ActiveSubscribers != 0 {
		t.Fatalf("expected 0 active subscribers after close, got %d", st.ActiveSubscribers)
	}
}

type flushHookResponseWriter struct {
	*httptest.ResponseRecorder
	flushes int
	onFlush func(flushNum int)
}

func (w *flushHookResponseWriter) Flush() error {
	w.flushes++
	if w.onFlush != nil {
		w.onFlush(w.flushes)
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestDisconnectSubjectStopsReplayAndBufferedLiveEvents(t *testing.T) {
	t.Run("replay_backlog_and_buffered_live", func(t *testing.T) {
		hub := NewHub(Config{
			QueueSize:         16,
			ReplaySize:        32,
			HeartbeatInterval: -1,
			RetryInterval:     100 * time.Millisecond,
		})
		defer hub.Close()

		hub.Publish(Event{Type: "msg", Data: []byte("replay-1")})
		hub.Publish(Event{Type: "msg", Data: []byte("replay-2")})

		rec := httptest.NewRecorder()
		w := &flushHookResponseWriter{
			ResponseRecorder: rec,
			onFlush: func(flushNum int) {
				if flushNum == 1 {
					// Fires right after retry directive, before replay loop writes events.
					// Buffer a live event on sub.Ch and revoke the subject immediately.
					hub.Publish(Event{Type: "msg", Data: []byte("live-after-revoke")})
					if got := hub.DisconnectSubject("alice"); got != 1 {
						t.Errorf("expected 1 revoked subscriber, got %d", got)
					}
				}
			},
		}

		req := httptest.NewRequest(http.MethodGet, "/stream", nil)
		req.Header.Set("Last-Event-ID", "0")
		handler := NewSSEHandler(hub, SSEOptions{
			ExtractPrincipal: func(r *http.Request) (Principal, error) {
				return Principal{Subject: "alice"}, nil
			},
		})
		handler.ServeHTTP(w, req)

		body := rec.Body.String()
		for _, forbidden := range []string{"replay-1", "replay-2", "live-after-revoke"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("revoked subscriber received %q in SSE body:\n%s", forbidden, body)
			}
		}
	})

	t.Run("buffered_live_after_replay", func(t *testing.T) {
		hub := NewHub(Config{
			QueueSize:         16,
			ReplaySize:        32,
			HeartbeatInterval: -1,
			RetryInterval:     -1,
		})
		defer hub.Close()

		hub.Publish(Event{Type: "msg", Data: []byte("replay-ok")})

		rec := httptest.NewRecorder()
		w := &flushHookResponseWriter{
			ResponseRecorder: rec,
			onFlush: func(flushNum int) {
				if flushNum == 2 {
					// flushNum 1 is initial header flush; flushNum 2 is right after replay-ok.
					// Buffer a live event on sub.Ch and revoke before entering live select.
					hub.Publish(Event{Type: "msg", Data: []byte("live-after-revoke")})
					if got := hub.DisconnectSubject("alice"); got != 1 {
						t.Errorf("expected 1 revoked subscriber, got %d", got)
					}
				}
			},
		}

		req := httptest.NewRequest(http.MethodGet, "/stream", nil)
		req.Header.Set("Last-Event-ID", "0")
		handler := NewSSEHandler(hub, SSEOptions{
			ExtractPrincipal: func(r *http.Request) (Principal, error) {
				return Principal{Subject: "alice"}, nil
			},
		})
		handler.ServeHTTP(w, req)

		body := rec.Body.String()
		if !strings.Contains(body, "replay-ok") {
			t.Fatalf("expected replay-ok before revocation, got:\n%s", body)
		}
		if strings.Contains(body, "live-after-revoke") {
			t.Fatalf("revoked subscriber received buffered live event in SSE body:\n%s", body)
		}
	})
}
