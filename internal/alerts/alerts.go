// Package alerts tells the owner of a server about errors, cost and quiet agents
// through Slack or another webhook.
//
// A source reports what each rule sees. The manager compares that with what it saw
// before, writes one message for everything that began or ended, and sends it.
package alerts

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// The rules.
const (
	RuleNewError  = "new_error"
	RuleErrorRate = "error_rate"
	RuleDailyCost = "daily_cost"
	RuleQuietRun  = "quiet_run"
)

// Item and delivery states.
const (
	Firing = "firing"
	Ended  = "ended"

	Pending = "pending"
	Sent    = "sent"
	Failed  = "failed"
	Muted   = "muted"
)

const (
	checkEvery    = time.Minute
	forgetAfter   = 48 * time.Hour // longer than any period that a rule looks at
	maxItems      = 10             // in one message
	maxDeliveries = 50             // in the log, or more while they wait to be sent
	maxAttempts   = 5
	testEvery     = 10 * time.Second
)

// MaxMute is the longest time for which alerts can be muted.
const MaxMute = 7 * 24 * time.Hour

// retryAfter is the wait after each failed attempt, about 80 minutes in all.
var retryAfter = [maxAttempts - 1]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

var (
	// ErrNotConfigured is returned when there is no usable target.
	ErrNotConfigured = errors.New("alerts are not set up")
	// ErrTooSoon is returned for a test right after another one.
	ErrTooSoon = errors.New("wait 10 seconds before the next test")
)

// Finding is one thing that a rule sees.
type Finding struct {
	Key     string // what it is about, unique for the rule
	Title   string
	Detail  string
	Path    string // the query of its dashboard page, such as "?view=runs"
	Message string // text of an error, sent only if the owner allows it
}

// Check is what one rule sees now.
type Check struct {
	Rule string
	// Complete is false when the data could not be read in full. Then nothing
	// begins or ends.
	Complete bool
	// Once is set for a rule that reports an event. It never ends. Without it a
	// finding is a condition, which ends when it is no longer reported.
	Once bool
	// SkipFirst is set when the findings of the first check are not news.
	SkipFirst bool
	Findings  []Finding
	// Holds has the keys of conditions that do not begin but do not end either.
	Holds []string
}

// Source runs all rules that are turned on.
type Source func(ctx context.Context, now time.Time) []Check

// Alert is a finding that was reported and that is remembered.
type Alert struct {
	Rule   string `json:"rule"`
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Path   string `json:"path,omitempty"`
	Once   bool   `json:"once,omitempty"`
	Since  int64  `json:"since"`     // unix seconds
	Seen   int64  `json:"last_seen"` // unix seconds
}

// Item is one line of a message.
type Item struct {
	Rule    string `json:"rule"`
	State   string `json:"state"` // firing or ended
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message,omitempty"`
}

// Delivery is one message and what became of it.
type Delivery struct {
	ID         string `json:"id"`
	Test       bool   `json:"test,omitempty"`
	CreatedAt  int64  `json:"created_at"` // unix seconds
	State      string `json:"state"`
	Attempts   int    `json:"attempts"`
	NextAt     int64  `json:"next_at,omitempty"` // unix seconds, only while pending
	HTTPStatus int    `json:"http_status,omitempty"`
	Error      string `json:"error,omitempty"`
	Items      []Item `json:"items"`
	More       int    `json:"more,omitempty"` // items that did not fit
}

// dropText removes the error text, which would otherwise outlive its trace.
func (d *Delivery) dropText() {
	d.Items = slices.Clone(d.Items)
	for i := range d.Items {
		d.Items[i].Message = ""
	}
}

// Status is what the dashboard shows. It never holds the address of the target.
type Status struct {
	Target     string     `json:"target,omitempty"`  // host name
	Problem    string     `json:"problem,omitempty"` // why nothing can be sent
	Format     string     `json:"format,omitempty"`
	MutedUntil int64      `json:"muted_until,omitempty"` // unix seconds
	CheckedAt  int64      `json:"checked_at,omitempty"`  // unix seconds
	Incomplete []string   `json:"incomplete"`            // rules whose data could not be read in the last check
	Active     []Alert    `json:"active"`                // conditions that have not ended
	Deliveries []Delivery `json:"deliveries"`            // newest first
}

// Manager checks the rules and sends the messages.
type Manager struct {
	target  *target
	problem string
	source  Source
	path    string
	logf    func(string, ...any)
	now     func() time.Time

	mu         sync.Mutex
	st         state
	checkedAt  time.Time
	incomplete []string
	lastTest   time.Time
}

// New returns a manager that keeps its state in the file at path. A target that
// cannot be used is not an error: the manager then only says so in its status.
func New(opt Target, path string, source Source, logf func(string, ...any)) *Manager {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	m := &Manager{source: source, path: path, logf: logf, now: time.Now}
	var err error
	if m.target, err = newTarget(opt); err != nil {
		m.problem = err.Error()
		if !errors.Is(err, ErrNotConfigured) {
			logf("[alerts] %s", m.problem)
		}
	}
	if m.st, err = loadState(path); err != nil {
		logf("[alerts] starting without the earlier state: %v", err)
	}
	return m
}

// Run checks the rules until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	if m.target == nil {
		return
	}
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		m.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Manager) step(ctx context.Context) {
	checks := m.source(ctx, m.now())
	if ctx.Err() != nil {
		return // the answers may be cut short
	}
	m.record(checks)
	m.sendDue(ctx)
}

// record updates what is remembered, and queues a message for what began or ended.
func (m *Manager) record(checks []Check) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.checkedAt = now
	m.incomplete = nil
	muted := now.Unix() < m.st.MutedUntil
	var items []Item
	alerts := make(map[string]*Alert, len(m.st.Alerts))
	for i := range m.st.Alerts {
		a := &m.st.Alerts[i]
		alerts[a.Rule+"\n"+a.Key] = a
	}
	var kept []Alert
	known := make(map[string]bool)
	for _, c := range checks {
		first := !slices.Contains(m.st.Rules, c.Rule)
		if !c.Complete {
			m.incomplete = append(m.incomplete, c.Rule)
			for _, a := range m.st.Alerts {
				if a.Rule == c.Rule {
					kept = append(kept, a)
				}
			}
			if !first {
				known[c.Rule] = true
			}
			continue
		}
		known[c.Rule] = true
		seen := make(map[string]bool, len(c.Findings))
		for _, f := range c.Findings {
			if seen[f.Key] {
				continue
			}
			seen[f.Key] = true
			a := Alert{Rule: c.Rule, Key: f.Key, Title: f.Title, Detail: f.Detail, Path: f.Path, Once: c.Once, Since: now.Unix(), Seen: now.Unix()}
			if old := alerts[c.Rule+"\n"+f.Key]; old != nil {
				a.Since = old.Since
			} else if !first || !c.SkipFirst {
				it := Item{Rule: c.Rule, State: Firing, Title: f.Title, Detail: f.Detail, Path: f.Path}
				if !muted && m.target.IncludeMessages {
					it.Message = f.Message
				}
				items = append(items, it)
			}
			kept = append(kept, a)
		}
		for _, a := range m.st.Alerts {
			switch {
			case a.Rule != c.Rule || seen[a.Key]:
			case c.Once:
				if now.Sub(time.Unix(a.Seen, 0)) < forgetAfter {
					kept = append(kept, a)
				}
			case slices.Contains(c.Holds, a.Key):
				a.Seen = now.Unix()
				kept = append(kept, a)
			default:
				items = append(items, Item{Rule: a.Rule, State: Ended, Title: a.Title, Path: a.Path})
			}
		}
	}
	m.st.Alerts = kept
	m.st.Rules = m.st.Rules[:0]
	for rule := range known {
		m.st.Rules = append(m.st.Rules, rule)
	}
	slices.Sort(m.st.Rules)
	if len(items) > 0 {
		d := Delivery{ID: rand.Text(), CreatedAt: now.Unix(), State: Pending, NextAt: now.Unix(), Items: items}
		if muted {
			d.State, d.NextAt = Muted, 0
		}
		if len(items) > maxItems {
			d.More, d.Items = len(items)-maxItems, items[:maxItems]
		}
		m.addDelivery(d)
	}
	m.save()
}

// addDelivery drops the oldest messages that are done from a full log. The others
// are done after a few hours at most.
func (m *Manager) addDelivery(d Delivery) {
	m.st.Deliveries = append(m.st.Deliveries, d)
	n := len(m.st.Deliveries) - maxDeliveries
	m.st.Deliveries = slices.DeleteFunc(m.st.Deliveries, func(old Delivery) bool {
		drop := n > 0 && old.State != Pending && old.ID != d.ID
		if drop {
			n--
		}
		return drop
	})
}

func (m *Manager) save() error {
	err := m.st.save(m.path)
	if err != nil {
		m.logf("[alerts] could not save the state: %v", err)
	}
	return err
}

// sendDue tries every message whose time has come. The state is saved before and
// after, so that a crash repeats a message and does not lose it.
func (m *Manager) sendDue(ctx context.Context) {
	m.mu.Lock()
	now := m.now().Unix()
	var due []Delivery
	for _, d := range m.st.Deliveries {
		if d.State == Pending && d.NextAt <= now {
			due = append(due, d)
		}
	}
	m.mu.Unlock()
	for _, d := range due {
		if !m.isPending(d.ID) {
			continue // muted since then
		}
		res := m.target.send(ctx, d)
		if ctx.Err() != nil {
			return // stopping is not a failed attempt
		}
		m.mu.Lock()
		if i := slices.IndexFunc(m.st.Deliveries, func(x Delivery) bool { return x.ID == d.ID }); i >= 0 {
			sent := &m.st.Deliveries[i]
			muted := sent.State == Muted
			res.apply(sent, m.now())
			if muted && sent.State != Sent {
				sent.State, sent.NextAt = Muted, 0 // no other attempt
			}
			if sent.State != Pending {
				sent.dropText()
			}
			if sent.State == Failed {
				m.logf("[alerts] gave up on a message after attempt %d: %s", sent.Attempts, res.problem)
			}
			m.save()
		}
		m.mu.Unlock()
	}
}

func (m *Manager) isPending(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.st.Deliveries, func(d Delivery) bool { return d.ID == id && d.State == Pending })
}

// Test sends a message now, also while alerts are muted. It is not repeated.
func (m *Manager) Test(ctx context.Context) (Delivery, error) {
	if m.target == nil {
		return Delivery{}, ErrNotConfigured
	}
	m.mu.Lock()
	now := m.now()
	if now.Sub(m.lastTest) < testEvery {
		m.mu.Unlock()
		return Delivery{}, ErrTooSoon
	}
	m.lastTest = now
	m.mu.Unlock()
	d := Delivery{ID: rand.Text(), Test: true, CreatedAt: now.Unix(), Items: []Item{}}
	res := m.target.send(ctx, d)
	res.retry = false
	res.apply(&d, m.now())
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addDelivery(d)
	m.save()
	return d, nil
}

// Mute stops messages for a time, or starts them again when it is 0. What happens
// meanwhile is in the log, and is not sent later. Messages that are waiting for
// another attempt are not sent either.
func (m *Manager) Mute(d time.Duration) error {
	if d < 0 || d > MaxMute {
		return fmt.Errorf("alerts can be muted for at most %d hours", int(MaxMute.Hours()))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st.MutedUntil = 0
	if d > 0 {
		m.st.MutedUntil = m.now().Add(d).Unix()
		for i := range m.st.Deliveries {
			if x := &m.st.Deliveries[i]; x.State == Pending {
				x.State, x.NextAt = Muted, 0
				x.dropText()
			}
		}
	}
	return m.save()
}

// Status returns what the dashboard shows.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Status{Problem: m.problem, Incomplete: append([]string{}, m.incomplete...), Active: []Alert{}, Deliveries: append([]Delivery{}, m.st.Deliveries...)}
	slices.Reverse(s.Deliveries)
	for i := range s.Deliveries {
		s.Deliveries[i].dropText()
	}
	if m.target != nil {
		s.Target, s.Format = m.target.url.Hostname(), m.target.Format
	}
	if m.st.MutedUntil > m.now().Unix() {
		s.MutedUntil = m.st.MutedUntil
	}
	if !m.checkedAt.IsZero() {
		s.CheckedAt = m.checkedAt.Unix()
	}
	for _, a := range m.st.Alerts {
		if !a.Once {
			s.Active = append(s.Active, a)
		}
	}
	slices.SortFunc(s.Active, func(a, b Alert) int { return cmp.Or(cmp.Compare(b.Since, a.Since), cmp.Compare(a.Key, b.Key)) })
	return s
}
