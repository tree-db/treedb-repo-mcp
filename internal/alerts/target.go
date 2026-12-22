package alerts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// Message formats.
const (
	FormatSlack = "slack"
	FormatJSON  = "json"
)

const (
	sendTimeout   = 10 * time.Second
	maxRetryAfter = time.Hour
)

// Target says where messages go and what is in them.
type Target struct {
	URL             string // a secret
	Format          string // slack or json
	DashboardURL    string // for links, optional
	AllowPrivate    bool   // allow private networks and plain HTTP
	IncludeMessages bool   // send the text of errors
}

type target struct {
	Target
	url    *url.URL
	client *http.Client
}

var errPrivateAddress = errors.New("the target is in a private or reserved network; allow_private_targets permits that")

// newTarget checks the address. Its errors do not repeat it.
func newTarget(opt Target) (*target, error) {
	if opt.URL == "" {
		return nil, ErrNotConfigured
	}
	u, err := url.Parse(opt.URL)
	switch {
	case err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http"):
		return nil, errors.New("the webhook address is not a valid URL")
	case u.User != nil:
		return nil, errors.New("the webhook address must not have a user name")
	case u.Scheme != "https" && !opt.AllowPrivate:
		return nil, errors.New("the webhook address must start with https://")
	}
	if opt.Format == "" {
		opt.Format = FormatSlack
	}
	dialer := &net.Dialer{Timeout: sendTimeout}
	if !opt.AllowPrivate {
		// This runs after the name was looked up, for each address that is tried.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !isPublic(ap.Addr()) {
				return errPrivateAddress
			}
			return nil
		}
	}
	return &target{Target: opt, url: u, client: &http.Client{
		Timeout: sendTimeout,
		// No proxy: it would connect to addresses that are not checked here.
		Transport:     &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: sendTimeout, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Ranges that are not on the public internet, besides those that netip knows, and
// ranges that carry an IPv4 address inside.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var publicIPv6 = netip.MustParsePrefix("2000::/3")

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !publicIPv6.Contains(ip)) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type result struct {
	status  int
	problem string // empty when the message was accepted
	retry   bool
	wait    time.Duration // asked for by the target
}

// apply notes one attempt.
func (r result) apply(d *Delivery, now time.Time) {
	d.Attempts++
	d.HTTPStatus, d.Error, d.NextAt = r.status, r.problem, 0
	switch {
	case r.problem == "":
		d.State = Sent
	case r.retry && d.Attempts < maxAttempts:
		d.State = Pending
		d.NextAt = now.Add(max(r.wait, retryAfter[d.Attempts-1])).Unix()
	default:
		d.State = Failed
	}
}

func (t *target) send(ctx context.Context, d Delivery) result {
	body, err := t.body(d)
	if err != nil {
		return result{problem: "the message could not be written"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url.String(), bytes.NewReader(body))
	if err != nil {
		return result{problem: "the request could not be written"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "treedb-repo-mcp-alerts")
	resp, err := t.client.Do(req)
	if err != nil {
		// The text of err has the address, so it is not used.
		var timeout net.Error
		switch {
		case errors.Is(err, errPrivateAddress):
			return result{problem: errPrivateAddress.Error()}
		case errors.As(err, &timeout) && timeout.Timeout():
			return result{problem: "no answer in time", retry: true}
		}
		return result{problem: "the connection failed", retry: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	res := result{status: resp.StatusCode}
	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
	case code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500:
		res.problem, res.retry = fmt.Sprintf("the target answered %d", code), true
		if sec, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && sec > 0 {
			res.wait = min(time.Duration(min(sec, 1<<20))*time.Second, maxRetryAfter)
		}
	case code >= 300 && code < 400:
		res.problem = fmt.Sprintf("the target answered %d, and redirects are not followed", code)
	default:
		res.problem = fmt.Sprintf("the target answered %d", code)
	}
	return res
}

type jsonItem struct {
	Rule    string `json:"rule"`
	State   string `json:"state"`
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	Message string `json:"message,omitempty"`
	URL     string `json:"url,omitempty"`
}

func (t *target) body(d Delivery) ([]byte, error) {
	items := make([]jsonItem, len(d.Items))
	for i, it := range d.Items {
		items[i] = jsonItem{Rule: it.Rule, State: it.State, Title: it.Title, Detail: it.Detail, URL: t.link(it.Path)}
		if t.IncludeMessages {
			items[i].Message = it.Message
		}
	}
	if t.Format == FormatSlack {
		return jsoncodec.Marshal(struct {
			Text string `json:"text"`
		}{slackText(d, items)})
	}
	return jsoncodec.Marshal(struct {
		Version   int        `json:"version"`
		ID        string     `json:"id"`
		Test      bool       `json:"test"`
		CreatedAt string     `json:"created_at"`
		Alerts    []jsonItem `json:"alerts"`
		More      int        `json:"more"`
	}{1, d.ID, d.Test, time.Unix(d.CreatedAt, 0).UTC().Format(time.RFC3339), items, d.More})
}

func (t *target) link(path string) string {
	if t.DashboardURL == "" || path == "" {
		return ""
	}
	return strings.TrimRight(t.DashboardURL, "/?") + path
}

// Slack reads these three characters as markup.
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func slackText(d Delivery, items []jsonItem) string {
	if d.Test {
		return "Test message from TreeDB. Alerts reach this channel."
	}
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		if it.State == Ended {
			b.WriteString("Over: ")
		}
		b.WriteString(slackEscaper.Replace(it.Title))
		if it.Detail != "" {
			b.WriteString(" – " + slackEscaper.Replace(it.Detail))
		}
		if it.URL != "" {
			b.WriteString(" <" + slackEscaper.Replace(it.URL) + "|Open>")
		}
		if it.Message != "" {
			b.WriteString("\n> " + slackEscaper.Replace(strings.Join(strings.Fields(it.Message), " ")))
		}
	}
	if d.More > 0 {
		fmt.Fprintf(&b, "\nAnd %d more.", d.More)
	}
	return b.String()
}
