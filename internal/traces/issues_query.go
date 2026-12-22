package traces

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	DefaultIssueLimit = 50
	MaxIssueLimit     = 100

	issueListNames  = 3  // agents, repos and clients listed for each issue
	issueNames      = 20 // the same for one issue
	issueSamples    = 5  // traces listed for one issue
	maxSampleReads  = 20
	maxListMessage  = 500 // bytes
	issueAutoHourly = 48 * time.Hour
)

// States of an issue.
const (
	IssueNew      = "new"      // first seen in the period
	IssueOpen     = "open"     // neither of the others
	IssueResolved = "resolved" // not seen since it was resolved
	IssueReturned = "returned" // seen again after it was resolved

	issueUnresolved = "unresolved" // filter for every state but IssueResolved
)

// IssueQuery asks for the error groups of a period.
type IssueQuery struct {
	RollupQuery
	Step   string // "hour" or "day", in UTC. Empty picks one that suits the period.
	State  string // one of the states, "unresolved", or empty for all
	Limit  int    // default 50, at most 100
	Offset int
}

// IssueName is an agent, repo or client. The name is empty when none was recorded.
type IssueName struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// IssueNames lists the largest names. Total counts all that are not empty.
type IssueNames struct {
	Total int         `json:"total"`
	Top   []IssueName `json:"top"`
}

// Issue is one group of errors that ErrorGroup describes, over time.
type Issue struct {
	Fingerprint string   `json:"fingerprint"`
	ErrorType   string   `json:"error_type"` // empty when the period has no error of it
	ErrorTypes  []string `json:"error_types"`
	Count       int64    `json:"count"`
	FirstSeen   string   `json:"first_seen"`
	LastSeen    string   `json:"last_seen"`
	// FirstSeenPartial means that older errors were not looked at, or not all of
	// them. Such an issue is never called new.
	FirstSeenPartial bool       `json:"first_seen_partial,omitempty"`
	State            string     `json:"state"`
	ResolvedAt       string     `json:"resolved_at,omitempty"`
	Trend            []int64    `json:"trend"` // errors in each of the steps
	Agents           IssueNames `json:"agents"`
	Repos            IssueNames `json:"repos"`
	Clients          IssueNames `json:"clients"`
	SampleTraceID    string     `json:"sample_trace_id,omitempty"` // empty when the trace was deleted
	SampleMessage    string     `json:"sample_message,omitempty"`

	acc   *issueAcc
	times issueRecord
}

// IssuePeriod says what the numbers of an answer cover.
type IssuePeriod struct {
	Step              string   `json:"step"`
	Steps             []string `json:"steps"` // the start of each step
	CoveredFrom       string   `json:"covered_from"`
	CoveredTo         string   `json:"covered_to"`
	Complete          bool     `json:"complete"`
	FirstSeenComplete bool     `json:"first_seen_complete"` // no issue has FirstSeenPartial
	GroupedBy         string   `json:"grouped_by"`          // "message", or "error_type" for a redacted caller
	CanResolve        bool     `json:"can_resolve"`
	Other             int64    `json:"other"` // errors past the group limit, which are in no issue
}

// IssueList is a page of issues, largest first.
type IssueList struct {
	IssuePeriod
	Total  int            `json:"total"`  // issues that match the state filter
	Counts map[string]int `json:"counts"` // issues in each state, before that filter
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
	Issues []Issue        `json:"issues"`
}

// IssueSample is a recent trace with an error.
type IssueSample struct {
	TraceID string `json:"trace_id"`
	Seen    string `json:"seen"`
	Message string `json:"message,omitempty"`
}

// IssueDetail is one issue.
type IssueDetail struct {
	IssuePeriod
	Issue   Issue         `json:"issue"`
	Samples []IssueSample `json:"samples"`
}

// issueAcc adds up the errors of one group.
type issueAcc struct {
	issueRecord  // the times of all errors that the caller may see
	count        int64
	types        map[string]int
	trend        []int64
	names        [3]map[string]int64 // agents, repos, clients
	newest       int64               // the newest error in count
	newestStarts []int64             // for one issue, the newest of each block and row
}

func (q *IssueQuery) step(f spanScanFilter) (name string, step int64, err error) {
	name = q.Step
	if name == "" {
		name = "day"
		if f.untilNs-f.sinceNs <= int64(issueAutoHourly+time.Hour) {
			name = "hour"
		}
	}
	maxSteps := int64(maxHourlySteps)
	switch name {
	case "hour":
		step = hourNs
	case "day":
		step, maxSteps = 24*hourNs, maxDailySteps
	default:
		return name, 0, fmt.Errorf("%w: step must be hour or day", ErrInvalidQuery)
	}
	if f.sinceNs <= 0 || f.sinceNs > f.untilNs {
		return name, 0, fmt.Errorf("%w: since must be before until", ErrInvalidQuery)
	}
	if f.untilNs-f.sinceNs > maxSteps*step {
		return name, 0, fmt.Errorf("%w: at most %d days with step=%s", ErrInvalidQuery, maxSteps*step/(24*hourNs), name)
	}
	return name, step, nil
}

// computeIssues returns the issues of the period without samples, in no fixed
// order. With only set, it looks at that group alone.
func (s *TraceStore) computeIssues(ctx context.Context, q *IssueQuery, only uint64) (IssuePeriod, []Issue, spanScanFilter, error) {
	period := IssuePeriod{Steps: []string{}, GroupedBy: "message", CanResolve: s.canResolveIssues(ctx, q.Scope)}
	now := time.Now()
	f := q.filter(now)
	if q.AlignHour {
		f.alignSince(q.RollupQuery)
	}
	if f.untilNs <= 0 || f.untilNs > now.UnixNano() {
		f.untilNs = now.UnixNano()
	}
	var step int64
	var err error
	if period.Step, step, err = q.step(f); err != nil {
		return period, nil, f, err
	}
	redact := q.Scope != nil && q.Scope.RedactPayloads
	if redact {
		period.GroupedBy = "error_type"
	}

	// Blocks know nothing about sessions.
	useBlocks := s.totals.inUse.Load() && !s.engineScoped(ctx, f.scope) && f.sessionID == ""
	read, err := s.readTotals(ctx, f, useBlocks)
	if err != nil {
		return period, nil, f, err
	}
	if read.truncated && useBlocks && (f.repo != "" || f.model != "" || f.agentID != "") {
		// As in rollups: while blocks are missing, the index of a filter may still
		// find every match.
		matches, err := s.readTotals(ctx, f, false)
		if err != nil {
			return period, nil, f, err
		}
		if !matches.truncated {
			read, useBlocks = matches, false
		}
	}
	coveredFrom := min(read.coveredFrom, f.untilNs)
	period.CoveredFrom, period.CoveredTo, period.Complete = formatNs(coveredFrom), formatNs(f.untilNs), !read.truncated
	if read.coveredFrom > f.untilNs {
		return period, nil, f, nil // nothing is covered
	}
	firstStep := coveredFrom / step
	for i := firstStep; i <= f.untilNs/step; i++ {
		period.Steps = append(period.Steps, formatNs(i*step))
	}

	// scoped lets every row through that the caller may see. counted applies the
	// filters, too.
	scoped, counted := spanScanFilter{scope: f.scope}, f
	counted.sessionID = "" // the scan has applied it
	groupOf := func(e *totalsError) uint64 {
		if redact {
			_, group, _ := errorGroupOf(e.errorType, "", "", "", true)
			return group
		}
		return e.group
	}
	newest := make(map[uint64]int64)
	errs := visibleErrors(read.blocks, &scoped, &counted)
	for _, e := range errs {
		if group := groupOf(e.totalsError); !e.counts {
			continue
		} else if group == 0 {
			period.Other += e.count
		} else if only == 0 || group == only {
			newest[group] = max(newest[group], e.newestNs)
		}
	}
	// As in rollups, only the newest groups are kept apart.
	groups := make([]uint64, 0, len(newest))
	for g := range newest {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b uint64) int {
		return cmp.Or(cmp.Compare(newest[b], newest[a]), cmp.Compare(a, b))
	})
	accs := make(map[uint64]*issueAcc, min(len(groups), maxDistinctErrorGroups))
	for _, g := range groups[:min(len(groups), maxDistinctErrorGroups)] {
		accs[g] = &issueAcc{types: make(map[string]int, 1), trend: make([]int64, len(period.Steps)),
			names: [3]map[string]int64{make(map[string]int64), make(map[string]int64), make(map[string]int64)}}
	}
	for _, e := range errs {
		group := groupOf(e.totalsError)
		acc := accs[group]
		if acc == nil {
			if e.counts && group != 0 && only == 0 {
				period.Other += e.count
			}
			continue
		}
		acc.widen(e.oldestNs, e.newestNs)
		if !e.counts {
			continue
		}
		acc.count += e.count
		acc.newest = max(acc.newest, e.newestNs)
		acc.types[e.errorType] += int(e.count)
		acc.trend[e.hour/step-firstStep] += e.count
		for i, name := range [3]string{e.row.key.agent, e.row.key.repo, e.row.key.client} {
			acc.names[i][name] += e.count
		}
		if only != 0 {
			acc.newestStarts = append(acc.newestStarts, e.newestNs)
		}
	}

	// What is known from before the period.
	everything := s.seesEverySpan(ctx, q.Scope) && !redact
	period.FirstSeenComplete = s.issues.filled.Load()
	if !everything {
		if period.FirstSeenComplete, err = s.widenFromBlocks(ctx, &scoped, coveredFrom, useBlocks, groupOf, accs); err != nil {
			return period, nil, f, err
		}
	}
	var recs map[uint64]issueRecord
	var damaged map[uint64]error
	if !redact { // the groups of a redacted caller are not the stored ones
		if only != 0 {
			groups = []uint64{only}
		}
		if recs, damaged, err = s.readIssues(ctx, groups[:min(len(groups), maxDistinctErrorGroups)]); err != nil {
			return period, nil, f, err
		}
		if _, found := recs[only]; found && everything && accs[only] == nil {
			accs[only] = &issueAcc{trend: make([]int64, len(period.Steps))} // not seen in the period
		}
	}

	issues := make([]Issue, 0, len(accs))
	historyComplete := period.FirstSeenComplete
	for group, acc := range accs {
		rec := recs[group]
		if everything && rec.Last > 0 {
			acc.widen(rec.First, rec.Last)
		}
		acc.Resolved = rec.Resolved
		partial := !historyComplete || damaged[group] != nil
		issue := Issue{
			Fingerprint: fingerprint(group), ErrorTypes: []string{}, Count: acc.count,
			FirstSeen: formatNs(acc.First), LastSeen: formatNs(acc.Last), FirstSeenPartial: partial,
			State: IssueOpen, Trend: acc.trend, acc: acc, times: acc.issueRecord,
		}
		switch {
		case acc.Resolved > 0:
			issue.ResolvedAt = formatNs(acc.Resolved)
			issue.State = IssueResolved
			if acc.Last > acc.Resolved {
				issue.State = IssueReturned
			}
		case !partial && acc.First >= f.sinceNs:
			issue.State = IssueNew
		}
		period.FirstSeenComplete = period.FirstSeenComplete && !partial
		for et := range acc.types {
			issue.ErrorTypes = append(issue.ErrorTypes, et)
		}
		slices.SortFunc(issue.ErrorTypes, func(a, b string) int {
			return cmp.Or(cmp.Compare(acc.types[b], acc.types[a]), cmp.Compare(a, b))
		})
		issue.ErrorTypes = issue.ErrorTypes[:min(len(issue.ErrorTypes), maxErrorTypesPerGroup)]
		if len(issue.ErrorTypes) > 0 {
			issue.ErrorType = issue.ErrorTypes[0]
		}
		issues = append(issues, issue)
	}
	return period, issues, f, nil
}

// visibleError is an error row that the caller may see.
type visibleError struct {
	*totalsError
	hour   int64 // start of its block, ns
	counts bool  // it passes the filters of the query, too
}

// visibleErrors returns the error rows that pass scoped. A nil counted passes none.
func visibleErrors(blocks []*totalsBlock, scoped, counted *spanScanFilter) []visibleError {
	// One copy for all rows: there can be many, and these are large.
	var rec SpanRecord
	inScope := *scoped
	inScope.sinceNs, inScope.untilNs = 0, 0
	var filter spanScanFilter
	if counted != nil {
		filter = *counted
		filter.sinceNs, filter.untilNs = 0, 0
	}
	total := 0
	for _, b := range blocks {
		total += len(b.errs)
	}
	out := make([]visibleError, 0, total)
	for _, b := range blocks {
		var row *totalsRow // the error rows of one row follow each other
		var visible, counts bool
		for i := range b.errs {
			e := &b.errs[i]
			if e.row != row {
				row = e.row
				row.describe(&rec)
				visible = inScope.matchesStructured(&rec)
				counts = visible && counted != nil && filter.matchesStructured(&rec)
			}
			if visible {
				out = append(out, visibleError{e, b.startNs, counts})
			}
		}
	}
	return out
}

// widenFromBlocks looks for older errors of the groups in accs, in the blocks from
// before coveredFrom. It is for callers who may not see the stored records. complete
// is false when there are older hours without a block.
func (s *TraceStore) widenFromBlocks(ctx context.Context, scoped *spanScanFilter, coveredFrom int64, useBlocks bool, groupOf func(*totalsError) uint64, accs map[uint64]*issueAcc) (complete bool, err error) {
	if !useBlocks {
		return false, nil
	}
	// The hour of coveredFrom can have spans from before it.
	blocks, err := s.storedTotals(ctx, 1, (coveredFrom+hourNs-1)/hourNs*hourNs)
	if err != nil {
		return false, err
	}
	for _, e := range visibleErrors(blocks, scoped, nil) {
		if acc := accs[groupOf(e.totalsError)]; acc != nil {
			acc.First = min(acc.First, e.oldestNs)
		}
	}
	gapEnd := coveredFrom
	for i := len(blocks) - 1; i >= 0 && blocks[i].untilNs >= gapEnd; i-- {
		gapEnd = blocks[i].startNs
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false, errors.New("traces: store is closed")
	}
	oldest, err := s.oldestSpan(ctx, max(1, time.Now().Add(-s.opts.MetadataTTL).UnixNano()))
	return oldest >= gapEnd, err
}

// ListIssues returns the error groups of a period with their history.
func (s *TraceStore) ListIssues(ctx context.Context, q IssueQuery) (IssueList, error) {
	list := IssueList{Issues: []Issue{}, Counts: map[string]int{IssueNew: 0, IssueOpen: 0, IssueResolved: 0, IssueReturned: 0}}
	if s == nil {
		return list, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, known := list.Counts[q.State]; !known && q.State != "" && q.State != issueUnresolved {
		return list, fmt.Errorf("%w: state must be new, open, resolved, returned or unresolved", ErrInvalidQuery)
	}
	if list.Limit, list.Offset = q.Limit, q.Offset; list.Limit == 0 {
		list.Limit = DefaultIssueLimit
	}
	if list.Limit < 0 || list.Limit > MaxIssueLimit || list.Offset < 0 {
		return list, fmt.Errorf("%w: limit must be 1 to %d and offset 0 or more", ErrInvalidQuery, MaxIssueLimit)
	}
	period, issues, f, err := s.computeIssues(ctx, &q, 0)
	list.IssuePeriod = period
	if err != nil {
		return list, err
	}
	for i := range issues {
		list.Counts[issues[i].State]++
	}
	issues = slices.DeleteFunc(issues, func(i Issue) bool {
		return q.State != "" && i.State != q.State && (q.State != issueUnresolved || i.State == IssueResolved)
	})
	list.Total = len(issues)
	slices.SortFunc(issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.ErrorType, b.ErrorType), cmp.Compare(a.Fingerprint, b.Fingerprint))
	})
	issues = issues[min(len(issues), list.Offset):]
	issues = issues[:min(len(issues), list.Limit)]
	list.Issues = append(list.Issues, issues...)
	for i := range list.Issues {
		issue := &list.Issues[i]
		issue.setNames(issueListNames)
		// The newest error that the filters let through.
		if issue.SampleTraceID, issue.SampleMessage, err = s.issueSample(ctx, f, issue.Fingerprint, issue.acc.newest); err != nil {
			return list, err
		}
		if len(issue.SampleMessage) > maxListMessage {
			issue.SampleMessage = truncateUTF8Bytes(issue.SampleMessage, maxListMessage) + "…"
		}
	}
	return list, nil
}

// GetIssue returns one issue. A caller who sees every span also gets one that was
// not seen in the period. The error is ErrIssueNotFound when nothing is known that
// the caller may see.
func (s *TraceStore) GetIssue(ctx context.Context, q IssueQuery, group uint64) (IssueDetail, error) {
	out := IssueDetail{Samples: []IssueSample{}}
	if s == nil {
		return out, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if group == 0 {
		return out, ErrIssueNotFound
	}
	period, issues, f, err := s.computeIssues(ctx, &q, group)
	out.IssuePeriod = period
	if err != nil {
		return out, err
	}
	if len(issues) == 0 {
		return out, ErrIssueNotFound
	}
	out.Issue = issues[0]
	out.Issue.setNames(issueNames)

	starts := out.Issue.acc.newestStarts
	slices.Sort(starts)
	starts = slices.Compact(starts)
	slices.Reverse(starts)
	for _, at := range starts[:min(len(starts), maxSampleReads)] {
		traceID, message, err := s.issueSample(ctx, f, out.Issue.Fingerprint, at)
		if err != nil {
			return out, err
		}
		if traceID == "" || slices.ContainsFunc(out.Samples, func(s IssueSample) bool { return s.TraceID == traceID }) {
			continue
		}
		out.Samples = append(out.Samples, IssueSample{TraceID: traceID, Seen: formatNs(at), Message: message})
		if len(out.Samples) == issueSamples {
			break
		}
	}
	if len(out.Samples) > 0 {
		out.Issue.SampleTraceID, out.Issue.SampleMessage = out.Samples[0].TraceID, out.Samples[0].Message
	}
	return out, nil
}

// issueSample returns a trace with an error of the group that starts at startNs.
// The trace ID is empty when it was deleted meanwhile.
func (s *TraceStore) issueSample(ctx context.Context, f spanScanFilter, fp string, startNs int64) (traceID, message string, err error) {
	group, _ := ParseFingerprint(fp)
	traceID, message, _, err = s.newestErrorSample(ctx, f, errorSpan{group: group, startNs: startNs})
	return traceID, strings.TrimSpace(message), err
}

func (i *Issue) setNames(limit int) {
	for j, out := range [3]*IssueNames{&i.Agents, &i.Repos, &i.Clients} {
		out.Top = []IssueName{}
		for name, n := range i.acc.names[j] {
			out.Top = append(out.Top, IssueName{name, n})
			if name != "" {
				out.Total++
			}
		}
		slices.SortFunc(out.Top, func(a, b IssueName) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
		})
		out.Top = out.Top[:min(len(out.Top), limit)]
	}
}
