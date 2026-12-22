package push

import (
	"bytes"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultQueueSize         = 64
	defaultReplaySize        = 1024
	defaultHeartbeatInterval = 25 * time.Second
	defaultRetryInterval     = 3 * time.Second
)

var (
	// ErrHubClosed is returned when subscribing to a closed Hub.
	ErrHubClosed = errors.New("push: hub closed")
	// ErrTooManySubscribers is returned when MaxSubscribers is reached.
	ErrTooManySubscribers = errors.New("push: max subscribers reached")
	// ErrEvicted is returned when a subscriber falls behind its bounded queue.
	ErrEvicted = errors.New("push: subscriber evicted")
)

// Principal identifies an authenticated caller subscribed to a push stream.
type Principal struct {
	Subject string
	Tenant  string
	Roles   []string
	Attrs   map[string]string
}

// Event is a single realtime message published through a Hub.
// It mirrors the resumable, RLS-filtered event model of collections/change_stream.go.
type Event struct {
	ID        string            `json:"id"`
	Seq       uint64            `json:"seq"`
	Type      string            `json:"type,omitempty"`
	Topic     string            `json:"topic,omitempty"`
	Tenant    string            `json:"tenant,omitempty"`
	Data      []byte            `json:"data,omitempty"`
	Timestamp time.Time         `json:"timestamp"`
	Meta      map[string]string `json:"meta,omitempty"`
}

func (e Event) clone() Event {
	out := e
	if e.Data != nil {
		out.Data = bytes.Clone(e.Data)
	}
	if e.Meta != nil {
		out.Meta = maps.Clone(e.Meta)
	}
	return out
}

// PrincipalFilter is an RLS predicate hook matching the semantics of
// collections/change_stream.go filterRLSEvent. Return true to allow delivery.
type PrincipalFilter func(p Principal, ev Event) bool

// TenantRLSFilter is a strict default RLS filter that requires matching non-empty
// tenant identifiers on both the principal and the event.
func TenantRLSFilter(p Principal, ev Event) bool {
	if p.Tenant == "" || ev.Tenant == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(p.Tenant), strings.TrimSpace(ev.Tenant))
}

// Config configures a Hub. Zero values select safe bounded defaults.
type Config struct {
	QueueSize         int
	ReplaySize        int
	HeartbeatInterval time.Duration
	RetryInterval     time.Duration
	Filter            PrincipalFilter
	MaxSubscribers    int
}

// SubscribeOptions configures a single subscription.
type SubscribeOptions struct {
	Principal   Principal
	Topics      []string
	LastEventID string
}

// Stats captures a point-in-time snapshot of Hub activity.
type Stats struct {
	ActiveSubscribers int
	Published         int64
	Delivered         int64
	Evicted           int64
	Revoked           int64
	Filtered          int64
	LastSeq           uint64
	ReplayCount       int
}

// Subscriber represents an active bounded subscription on a Hub.
type Subscriber struct {
	ID        uint64
	Principal Principal
	Ch        <-chan Event

	ch          chan Event
	done        chan struct{}
	closeOnce   sync.Once
	subjectKey  string
	topics      map[string]struct{}
	evicted     atomic.Bool
	revoked     atomic.Bool
}

// Done is closed when the subscriber is unsubscribed, evicted, revoked, or the hub closes.
func (s *Subscriber) Done() <-chan struct{} {
	return s.done
}

// Evicted reports whether the subscriber was terminated due to slow-consumer backpressure.
func (s *Subscriber) Evicted() bool {
	return s.evicted.Load()
}

// Revoked reports whether the subscriber was terminated by DisconnectSubject.
func (s *Subscriber) Revoked() bool {
	return s.revoked.Load()
}

func (s *Subscriber) matchesTopic(topic string) bool {
	if len(s.topics) == 0 {
		return true
	}
	_, ok := s.topics[strings.ToLower(strings.TrimSpace(topic))]
	return ok
}

func (s *Subscriber) closeChannels() {
	s.closeOnce.Do(func() {
		close(s.done)
		close(s.ch)
	})
}

// Hub is a generic, concurrency-safe realtime fanout hub with bounded
// per-subscriber queues, slow-consumer eviction, a Last-Event-ID replay ring
// buffer, RLS principal filtering, and subject revocation.
type Hub struct {
	cfg Config

	mu        sync.RWMutex
	nextSubID uint64
	nextSeq   uint64
	closed    bool
	closeCh   chan struct{}
	subs      map[uint64]*Subscriber
	bySubject map[string]map[uint64]*Subscriber

	ring      []Event
	ringHead  int
	ringCount int

	published atomic.Int64
	delivered atomic.Int64
	evicted   atomic.Int64
	revoked   atomic.Int64
	filtered  atomic.Int64
}

// NewHub constructs a Hub with bounded defaults applied to zero-valued fields.
func NewHub(cfg Config) *Hub {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.ReplaySize <= 0 {
		cfg.ReplaySize = defaultReplaySize
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.RetryInterval == 0 {
		cfg.RetryInterval = defaultRetryInterval
	}
	return &Hub{
		cfg:       cfg,
		closeCh:   make(chan struct{}),
		subs:      make(map[uint64]*Subscriber),
		bySubject: make(map[string]map[uint64]*Subscriber),
		ring:      make([]Event, cfg.ReplaySize),
	}
}

// HeartbeatInterval returns the configured heartbeat keepalive interval.
// Values <= 0 mean heartbeats are disabled.
func (h *Hub) HeartbeatInterval() time.Duration {
	return h.cfg.HeartbeatInterval
}

// RetryInterval returns the configured SSE retry directive interval.
// Values <= 0 mean no retry directive is emitted.
func (h *Hub) RetryInterval() time.Duration {
	return h.cfg.RetryInterval
}

// ClosedCh is closed when the hub shuts down.
func (h *Hub) ClosedCh() <-chan struct{} {
	return h.closeCh
}

// Publish appends ev to the replay ring buffer and fans it out to all eligible
// active subscribers. Slow subscribers whose bounded queues are full are evicted
// without blocking publishers or other subscribers.
func (h *Hub) Publish(ev Event) Event {
	cloned := ev.clone()
	if cloned.Timestamp.IsZero() {
		cloned.Timestamp = time.Now().UTC()
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return cloned
	}
	h.nextSeq++
	cloned.Seq = h.nextSeq
	if cloned.ID == "" {
		cloned.ID = strconv.FormatUint(cloned.Seq, 10)
	}
	h.appendRingLocked(cloned)
	h.published.Add(1)

	for _, sub := range h.subs {
		if !h.allowLocked(sub, cloned) {
			continue
		}
		select {
		case sub.ch <- cloned:
			h.delivered.Add(1)
		default:
			sub.evicted.Store(true)
			h.evicted.Add(1)
			h.removeLocked(sub)
		}
	}
	h.mu.Unlock()
	return cloned
}

// Subscribe registers a new subscriber and enqueues any matching replay events
// into sub.Ch. If replay exceeds QueueSize, the subscriber is evicted and
// ErrEvicted is returned. Use SubscribeWithReplay when streaming large replays.
func (h *Hub) Subscribe(opts SubscribeOptions) (*Subscriber, func(), error) {
	sub, replay, unsub, err := h.SubscribeWithReplay(opts)
	if err != nil {
		return nil, nil, err
	}
	if len(replay) == 0 {
		return sub, unsub, nil
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		unsub()
		return nil, nil, ErrHubClosed
	}
	if _, ok := h.subs[sub.ID]; !ok {
		h.mu.Unlock()
		unsub()
		return nil, nil, ErrEvicted
	}
	if len(replay) > cap(sub.ch)-len(sub.ch) {
		sub.evicted.Store(true)
		h.evicted.Add(1)
		h.removeLocked(sub)
		h.mu.Unlock()
		return nil, nil, ErrEvicted
	}
	for _, ev := range replay {
		sub.ch <- ev
		h.delivered.Add(1)
	}
	h.mu.Unlock()
	return sub, unsub, nil
}

// SubscribeWithReplay atomically snapshots matching Last-Event-ID replay events
// and registers the subscriber for live events strictly after the snapshot.
// Callers must drain the returned replay slice before reading from sub.Ch to
// preserve FIFO ordering with zero missed or duplicate events.
func (h *Hub) SubscribeWithReplay(opts SubscribeOptions) (*Subscriber, []Event, func(), error) {
	var topicSet map[string]struct{}
	if len(opts.Topics) > 0 {
		topicSet = make(map[string]struct{}, len(opts.Topics))
		for _, t := range opts.Topics {
			norm := strings.ToLower(strings.TrimSpace(t))
			if norm != "" {
				topicSet[norm] = struct{}{}
			}
		}
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, nil, nil, ErrHubClosed
	}
	if h.cfg.MaxSubscribers > 0 && len(h.subs) >= h.cfg.MaxSubscribers {
		h.mu.Unlock()
		return nil, nil, nil, ErrTooManySubscribers
	}

	h.nextSubID++
	ch := make(chan Event, h.cfg.QueueSize)
	sub := &Subscriber{
		ID:         h.nextSubID,
		Principal:  opts.Principal,
		Ch:         ch,
		ch:         ch,
		done:       make(chan struct{}),
		subjectKey: normalizeSubject(opts.Principal.Subject),
		topics:     topicSet,
	}

	var replay []Event
	if lastID := strings.TrimSpace(opts.LastEventID); lastID != "" {
		replay = h.replayLocked(sub, lastID)
	}

	h.subs[sub.ID] = sub
	if sub.subjectKey != "" {
		group := h.bySubject[sub.subjectKey]
		if group == nil {
			group = make(map[uint64]*Subscriber, 1)
			h.bySubject[sub.subjectKey] = group
		}
		group[sub.ID] = sub
	}
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[sub.ID]; ok {
				h.removeLocked(sub)
			}
			h.mu.Unlock()
		})
	}
	return sub, replay, unsub, nil
}

// DisconnectSubject immediately revokes and disconnects all active subscribers
// matching subject (case-insensitive). Returns the number of streams closed.
func (h *Hub) DisconnectSubject(subject string) int {
	key := normalizeSubject(subject)
	if key == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	group := h.bySubject[key]
	if len(group) == 0 {
		return 0
	}
	count := 0
	for _, sub := range group {
		sub.revoked.Store(true)
		h.revoked.Add(1)
		h.removeLocked(sub)
		count++
	}
	return count
}

// Close shuts down the hub and disconnects all active subscribers.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	close(h.closeCh)
	for _, sub := range h.subs {
		h.removeLocked(sub)
	}
}

// Stats returns a point-in-time snapshot of hub counters and state.
func (h *Hub) Stats() Stats {
	h.mu.RLock()
	active := len(h.subs)
	lastSeq := h.nextSeq
	replayCount := h.ringCount
	h.mu.RUnlock()
	return Stats{
		ActiveSubscribers: active,
		Published:         h.published.Load(),
		Delivered:         h.delivered.Load(),
		Evicted:           h.evicted.Load(),
		Revoked:           h.revoked.Load(),
		Filtered:          h.filtered.Load(),
		LastSeq:           lastSeq,
		ReplayCount:       replayCount,
	}
}

func (h *Hub) allowLocked(sub *Subscriber, ev Event) bool {
	if !sub.matchesTopic(ev.Topic) {
		return false
	}
	if h.cfg.Filter != nil && !h.cfg.Filter(sub.Principal, ev) {
		h.filtered.Add(1)
		return false
	}
	return true
}

func (h *Hub) removeLocked(sub *Subscriber) {
	delete(h.subs, sub.ID)
	if sub.subjectKey != "" {
		if group, ok := h.bySubject[sub.subjectKey]; ok {
			delete(group, sub.ID)
			if len(group) == 0 {
				delete(h.bySubject, sub.subjectKey)
			}
		}
	}
	sub.closeChannels()
}

func (h *Hub) appendRingLocked(ev Event) {
	if len(h.ring) == 0 {
		return
	}
	h.ring[h.ringHead] = ev
	h.ringHead = (h.ringHead + 1) % len(h.ring)
	if h.ringCount < len(h.ring) {
		h.ringCount++
	}
}

func (h *Hub) replayLocked(sub *Subscriber, lastID string) []Event {
	if h.ringCount == 0 {
		return nil
	}
	start := (h.ringHead - h.ringCount + len(h.ring)) % len(h.ring)

	// Find exact Last-Event-ID match in chronological order.
	foundIdx := -1
	for i := 0; i < h.ringCount; i++ {
		ev := h.ring[(start+i)%len(h.ring)]
		if ev.ID == lastID {
			foundIdx = i
			break
		}
	}

	replayFrom := -1
	if foundIdx >= 0 {
		replayFrom = foundIdx + 1
	} else if parsed, err := strconv.ParseUint(lastID, 10, 64); err == nil {
		oldest := h.ring[start]
		if parsed < oldest.Seq {
			replayFrom = 0
		}
	}

	if replayFrom < 0 || replayFrom >= h.ringCount {
		return nil
	}

	out := make([]Event, 0, h.ringCount-replayFrom)
	for i := replayFrom; i < h.ringCount; i++ {
		ev := h.ring[(start+i)%len(h.ring)]
		if h.allowLocked(sub, ev) {
			out = append(out, ev)
		}
	}
	return out
}

func normalizeSubject(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
