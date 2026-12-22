package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// receiver is a webhook target that answers with the next status.
type receiver struct {
	*httptest.Server
	answers []int // 200 when empty
	header  http.Header
	bodies  []string
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{header: http.Header{}}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.bodies = append(r.bodies, string(b))
		for k := range r.header {
			w.Header().Set(k, r.header.Get(k))
		}
		if len(r.answers) > 0 {
			w.WriteHeader(r.answers[0])
			r.answers = r.answers[1:]
		}
	}))
	t.Cleanup(r.Close)
	return r
}

type fixture struct {
	*Manager
	*receiver
	path   string
	clock  time.Time
	checks []Check
	log    strings.Builder
	opt    Target
}

func newFixture(t *testing.T, change func(*Target)) *fixture {
	f := &fixture{receiver: newReceiver(t), path: filepath.Join(t.TempDir(), "alerts", "state.json"), clock: time.Unix(1_800_000_000, 0)}
	f.opt = Target{URL: f.URL + "/services/top-secret", AllowPrivate: true, DashboardURL: "https://example.com/dashboard/"}
	if change != nil {
		change(&f.opt)
	}
	f.restart()
	return f
}

func (f *fixture) restart() {
	f.Manager = New(f.opt, f.path, func(context.Context, time.Time) []Check { return f.checks }, func(s string, a ...any) { fmt.Fprintf(&f.log, s+"\n", a...) })
	f.Manager.now = func() time.Time { return f.clock }
}

func (f *fixture) after(d time.Duration, checks ...Check) {
	f.clock = f.clock.Add(d)
	f.checks = checks
	f.step(context.Background())
}

// sent returns the texts since the last call.
func (f *fixture) sent(t *testing.T) (out []string) {
	t.Helper()
	for _, b := range f.bodies {
		var m struct{ Text string }
		if err := json.Unmarshal([]byte(b), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m.Text)
	}
	f.bodies = nil
	return out
}

func (f *fixture) want(t *testing.T, texts ...string) {
	t.Helper()
	if got := f.sent(t); !slices.Equal(got, texts) {
		t.Fatalf("sent %q, want %q", got, texts)
	}
}

func condition(complete bool, keys ...string) Check {
	c := Check{Rule: RuleErrorRate, Complete: complete}
	for _, k := range keys {
		c.Findings = append(c.Findings, Finding{Key: k, Title: "Rate " + k, Detail: "12%", Path: "?view=issues"})
	}
	return c
}

func event(keys ...string) Check {
	c := condition(true, keys...)
	c.Rule, c.Once, c.SkipFirst = RuleNewError, true, true
	return c
}

func TestCondition_FiresOnceAndEnds(t *testing.T) {
	f := newFixture(t, nil)
	f.after(0, condition(true, "a"))
	f.want(t, "Rate a – 12% <https://example.com/dashboard?view=issues|Open>")
	f.after(time.Minute, condition(true, "a"))
	f.after(time.Minute, condition(false)) // not known
	hold := condition(true)
	hold.Holds = []string{"a", "never fired"}
	f.after(time.Minute, hold)
	f.want(t)
	if s := f.Status(); len(s.Active) != 1 || s.Active[0].Since != 1_800_000_000 {
		t.Fatalf("active = %+v", s.Active)
	}
	f.after(time.Minute, condition(true))
	f.want(t, "Over: Rate a <https://example.com/dashboard?view=issues|Open>")
	f.after(time.Minute, condition(true))
	f.want(t)
	f.after(time.Minute, condition(true, "a"))
	f.want(t, "Rate a – 12% <https://example.com/dashboard?view=issues|Open>")
	f.after(time.Minute) // the rule was turned off
	f.want(t)
	if s := f.Status(); len(s.Active) != 0 {
		t.Fatalf("active = %+v", s.Active)
	}
}

func TestEvent_FirstCheckIsNotNews(t *testing.T) {
	f := newFixture(t, func(o *Target) { o.DashboardURL = "" })
	incomplete := event("old")
	incomplete.Complete = false
	f.after(0, incomplete)
	if s := f.Status(); !slices.Equal(s.Incomplete, []string{RuleNewError}) {
		t.Fatalf("incomplete = %v", s.Incomplete)
	}
	f.after(time.Minute, event("old")) // the first one that is complete
	f.want(t)
	f.restart()
	f.after(time.Minute, event("old", "b", "b"))
	f.want(t, "Rate b – 12%")
	f.after(47*time.Hour, event()) // gone for a while, which is not an end
	f.after(time.Minute, event("b"))
	f.want(t)
	f.after(48*time.Hour, event())
	f.after(time.Minute, event("b"))
	f.want(t, "Rate b – 12%")
	if s := f.Status(); len(s.Active) != 0 {
		t.Fatalf("an event is not active: %+v", s.Active)
	}
}

func TestOneMessagePerCheck(t *testing.T) {
	f := newFixture(t, nil)
	var keys []string
	for i := range maxItems + 4 {
		keys = append(keys, fmt.Sprint(i))
	}
	f.after(0, event())
	f.after(time.Minute, event(keys...), condition(true, "a"))
	got := f.sent(t)
	if len(got) != 1 || strings.Count(got[0], "\n") != maxItems || !strings.HasSuffix(got[0], "And 5 more.") {
		t.Fatalf("sent %q", got)
	}
}

func TestRetry(t *testing.T) {
	f := newFixture(t, nil)
	f.answers = []int{500, 429, 200}
	f.after(0, condition(true, "a"))
	f.after(59*time.Second, condition(true, "a"))
	if n := len(f.sent(t)); n != 1 {
		t.Fatalf("%d attempts before the first wait was over", n)
	}
	f.restart() // a message that waits is not lost
	f.header.Set("Retry-After", "600")
	f.after(time.Second, condition(true, "a"))
	f.after(9*time.Minute, condition(true, "a"))
	if n := len(f.sent(t)); n != 1 {
		t.Fatalf("%d attempts, want one: the target asked for 10 minutes", n)
	}
	f.after(time.Minute, condition(true, "a"))
	if d := f.Status().Deliveries; len(f.sent(t)) != 1 || len(d) != 1 || d[0].State != Sent || d[0].Attempts != 3 || d[0].Error != "" {
		t.Fatalf("deliveries = %+v", d)
	}

	f.answers = []int{500, 500, 500, 500, 500}
	f.after(time.Minute, condition(true, "a", "b"))
	for range 5 {
		f.after(2*time.Hour, condition(true, "a", "b"))
	}
	if d := f.Status().Deliveries[0]; len(f.sent(t)) != maxAttempts || d.State != Failed || d.HTTPStatus != 500 {
		t.Fatalf("delivery = %+v", d)
	}
	for _, code := range []int{302, 404} {
		f.answers = []int{code}
		f.header.Set("Location", f.URL+"/elsewhere")
		f.after(time.Minute, condition(true, fmt.Sprint(code)))
		f.after(2*time.Hour, condition(true, fmt.Sprint(code)))
		if d := f.Status().Deliveries[0]; len(f.sent(t)) != 1 || d.State != Failed || d.Attempts != 1 {
			t.Fatalf("%d: delivery = %+v", code, d)
		}
	}
}

func TestStopIsNotAnAttempt(t *testing.T) {
	f := newFixture(t, nil)
	f.checks = []Check{condition(true, "a")}
	f.record(f.checks)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.sendDue(ctx)
	f.step(ctx)
	if d := f.Status().Deliveries; len(d) != 1 || d[0].State != Pending || d[0].Attempts != 0 {
		t.Fatalf("deliveries = %+v", d)
	}
}

func TestMute(t *testing.T) {
	f := newFixture(t, nil)
	f.answers = []int{500}
	f.after(0, condition(true, "a")) // waits for another attempt
	f.sent(t)
	if err := f.Mute(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.after(time.Hour, condition(true, "a", "b"))
	if s := f.Status(); s.MutedUntil != 1_800_007_200 || len(s.Active) != 2 || s.Deliveries[0].State != Muted || s.Deliveries[1].State != Muted {
		t.Fatalf("status = %+v", s)
	}
	if d, err := f.Test(context.Background()); err != nil || d.State != Sent {
		t.Fatalf("a test is also sent while muted: %+v, %v", d, err)
	}
	f.sent(t)
	f.after(time.Hour, condition(true, "a", "b")) // over, and nothing is sent late
	f.want(t)
	f.after(time.Minute, condition(true, "a"))
	f.want(t, "Over: Rate b <https://example.com/dashboard?view=issues|Open>")
	if f.Mute(-1) == nil || f.Mute(MaxMute+1) == nil {
		t.Fatal("a bad time was accepted")
	}
}

func TestMuteWhileSending(t *testing.T) {
	for _, code := range []int{200, 500} {
		f := newFixture(t, nil)
		f.record([]Check{condition(true, "a")})
		f.record([]Check{condition(true, "a", "b")})
		attempts := 0
		f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			if err := f.Mute(time.Hour); err != nil {
				t.Error(err)
			}
			w.WriteHeader(code)
		})
		f.sendDue(context.Background())
		f.after(30*time.Minute, condition(true, "a", "b"))
		want := map[int]string{200: Sent, 500: Muted}[code]
		if d := f.Status().Deliveries; attempts != 1 || len(d) != 2 || d[0].State != Muted || d[1].State != want || d[1].NextAt != 0 {
			t.Fatalf("%d: %d attempts, deliveries = %+v", code, attempts, d)
		}
	}
}

func TestTestMessage(t *testing.T) {
	f := newFixture(t, nil)
	f.answers = []int{503}
	d, err := f.Test(context.Background())
	if err != nil || d.State != Failed || !d.Test || d.HTTPStatus != 503 {
		t.Fatalf("test = %+v, %v", d, err)
	}
	if _, err := f.Test(context.Background()); err != ErrTooSoon {
		t.Fatalf("second test: %v", err)
	}
	f.after(2 * time.Hour)
	if n := len(f.sent(t)); n != 1 {
		t.Fatalf("a test was sent %d times", n)
	}
	if _, err := New(Target{}, "", nil, nil).Test(context.Background()); err != ErrNotConfigured {
		t.Fatalf("without a target: %v", err)
	}
}

func TestErrorTextIsOnlySentWhenAllowed(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		f := newFixture(t, func(o *Target) { o.IncludeMessages = allowed; o.Format = FormatJSON })
		c := condition(true, "a")
		c.Findings[0].Message = "private text"
		f.answers = []int{500}
		f.after(0, c)
		saved, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(saved), "private text") != allowed || strings.Contains(f.bodies[0], "private text") != allowed {
			t.Fatalf("allowed=%v: file %s, sent %s", allowed, saved, f.bodies[0])
		}
		if s := fmt.Sprintf("%+v", f.Status()); strings.Contains(s, "private text") {
			t.Fatalf("status = %s", s)
		}
		f.after(time.Minute, c)
		if saved, _ = os.ReadFile(f.path); strings.Contains(string(saved), "private text") || !strings.Contains(string(saved), `"state":"sent"`) {
			t.Fatalf("the text outlives the message: %s", saved)
		}
		var body struct {
			Version int
			ID      string
			Alerts  []struct{ Rule, State, URL string }
		}
		if err := json.Unmarshal([]byte(f.bodies[1]), &body); err != nil || body.Version != 1 || body.ID == "" || body.Alerts[0].State != Firing || body.Alerts[0].URL != "https://example.com/dashboard?view=issues" {
			t.Fatalf("body = %+v, %v", body, err)
		}
	}
}

func TestSlackMarkupIsEscaped(t *testing.T) {
	f := newFixture(t, func(o *Target) { o.IncludeMessages = true; o.DashboardURL = "" })
	c := condition(true, "a")
	c.Findings[0] = Finding{Key: "a", Title: "<!channel> & co", Message: "one\n<https://example.com|two>"}
	f.after(0, c)
	f.want(t, "&lt;!channel&gt; &amp; co\n> one &lt;https://example.com|two&gt;")
}

func TestPrivateTargetsAreRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("connected") }))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "https://"), ":")
	for _, host := range []string{"127.0.0.1", "localhost", "[::ffff:127.0.0.1]"} {
		f := newFixture(t, func(o *Target) { o.URL, o.AllowPrivate = "https://"+host+":"+port+"/top-secret", false })
		d, err := f.Test(context.Background())
		if err != nil || d.State != Failed || d.Error != errPrivateAddress.Error() {
			t.Fatalf("%s: %+v, %v", host, d, err)
		}
	}
	for addr, public := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false,
		"127.0.0.1": false, "224.0.0.1": false, "255.255.255.255": false, "198.18.0.1": false, "::": false, "::1": false, "fe80::1": false,
		"fd00::1": false, "ff02::1": false, "::ffff:10.0.0.1": false, "64:ff9b::a00:1": false, "2002:a00:1::": false, "2001:db8::1": false, "::a00:1": false,
	} {
		if isPublic(netip.MustParseAddr(addr)) != public {
			t.Errorf("isPublic(%s) = %v", addr, !public)
		}
	}
}

func TestAddressStaysSecret(t *testing.T) {
	f := newFixture(t, nil)
	f.Close() // refuses connections
	f.after(0, condition(true, "a"))
	for range 5 {
		f.after(2*time.Hour, condition(true, "a"))
	}
	saved, _ := os.ReadFile(f.path)
	status := fmt.Sprintf("%+v", f.Status())
	for name, text := range map[string]string{"status": status, "file": string(saved), "log": f.log.String()} {
		if strings.Contains(text, "top-secret") {
			t.Errorf("%s has the address: %s", name, text)
		}
	}
	if s := f.Status(); s.Target != "127.0.0.1" || s.Deliveries[0].State != Failed || !strings.Contains(f.log.String(), "gave up") {
		t.Fatalf("status = %+v, log = %s", s, f.log.String())
	}
	for _, bad := range []string{"http://example.com/top-secret", "ftp://example.com/top-secret", "https:///top-secret", "https://user:top-secret@example.com", "top-secret\x7f"} {
		m := New(Target{URL: bad}, "", nil, nil)
		if p := m.Status().Problem; p == "" || strings.Contains(p, "top-secret") {
			t.Errorf("%q: problem = %q", bad, p)
		}
	}
}

func TestState_BrokenFileIsKept(t *testing.T) {
	f := newFixture(t, nil)
	for _, broken := range []string{"{", `{"version":9}`, `{"version":1,"alerts":{}}`} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.path, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		f.restart()
		if kept, _ := os.ReadFile(f.path + ".broken"); string(kept) != broken {
			t.Fatalf("kept %q, want %q", kept, broken)
		}
	}
	f.after(0, condition(true, "a"))
	if info, err := os.Stat(f.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v, %v", info, err)
	}
	if left, _ := filepath.Glob(f.path + ".tmp-*"); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestState_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	want := state{Version: 1, Rules: []string{"r"}, MutedUntil: 9,
		Alerts: []Alert{{Rule: "r", Key: "k", Title: "t", Detail: "d", Path: "p", Once: true, Since: 1, Seen: 2}},
		Deliveries: []Delivery{{ID: "i", Test: true, CreatedAt: 1, State: Pending, Attempts: 2, NextAt: 3, HTTPStatus: 4, Error: "e", More: 5,
			Items: []Item{{Rule: "r", State: Ended, Title: "t", Detail: "d", Path: "p", Message: "m \"q\""}}}}}
	if err := want.save(path); err != nil {
		t.Fatal(err)
	}
	got, err := loadState(path)
	if err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
}

func TestWaitingMessagesStayInAFullLog(t *testing.T) {
	f := newFixture(t, nil)
	f.answers = []int{500}
	f.after(0, condition(true, "waits"))
	f.st.Deliveries[0].NextAt = f.clock.Add(2 * time.Hour).Unix()
	for i := range maxDeliveries + 5 {
		f.after(time.Minute, condition(true, fmt.Sprint(i)))
	}
	d := f.Status().Deliveries
	if last := d[len(d)-1]; len(d) != maxDeliveries || last.State != Pending || last.Items[0].Title != "Rate waits" {
		t.Fatalf("%d deliveries, oldest %+v", len(d), last)
	}
}

func TestLogIsLimited(t *testing.T) {
	f := newFixture(t, nil)
	for i := range maxDeliveries + 5 {
		f.after(time.Minute, condition(true, fmt.Sprint(i)))
	}
	if d := f.Status().Deliveries; len(d) != maxDeliveries || d[0].Items[0].Title != fmt.Sprint("Rate ", maxDeliveries+4) {
		t.Fatalf("%d deliveries, newest %+v", len(d), d[0])
	}
}
