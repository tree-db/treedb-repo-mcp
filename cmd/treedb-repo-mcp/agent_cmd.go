package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const defaultAgentServerURL = "http://127.0.0.1:7337"

func runAgentCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: treedb-repo-mcp agent <watch|list|send|heartbeat> [flags]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	subArgs := args[1:]
	switch sub {
	case "watch", "listen", "stream":
		return runAgentWatch(subArgs)
	case "list", "ls", "ps":
		return runAgentList(subArgs)
	case "send", "push":
		return runAgentSend(subArgs)
	case "heartbeat", "ping":
		return runAgentHeartbeat(subArgs)
	default:
		return fmt.Errorf("unknown agent subcommand %q (want watch, list, send, heartbeat)", sub)
	}
}

func resolveAgentBaseURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		u = strings.TrimSpace(os.Getenv("TREEDB_MCP_URL"))
	}
	if u == "" {
		u = defaultAgentServerURL
	}
	u = strings.TrimSuffix(u, "/")
	u = strings.TrimSuffix(u, "/mcp")
	return u
}

func runAgentList(args []string) error {
	fs := flag.NewFlagSet("agent list", flag.ContinueOnError)
	baseURL := fs.String("url", "", "TreeDB MCP server base URL (env TREEDB_MCP_URL, default http://127.0.0.1:7337)")
	repo := fs.String("repo", "", "Optional repository filter")
	state := fs.String("state", "", "Optional state filter (online, active, active_or_online, push_ready, stale, all)")
	window := fs.String("window", "24h", "Lookback window (15m, 1h, 24h, 7d, all)")
	asJSON := fs.Bool("json", false, "Emit raw JSON response")
	if err := fs.Parse(args); err != nil {
		return err
	}

	q := url.Values{}
	if strings.TrimSpace(*repo) != "" {
		q.Set("repo", strings.TrimSpace(*repo))
	}
	if strings.TrimSpace(*state) != "" {
		q.Set("state", strings.TrimSpace(*state))
	}
	if strings.TrimSpace(*window) != "" {
		q.Set("window", strings.TrimSpace(*window))
	}
	endpoint := resolveAgentBaseURL(*baseURL) + "/api/agents"
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(endpoint)
	if err != nil {
		return fmt.Errorf("GET %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if *asJSON {
		return printPrettyJSON(body)
	}
	var out struct {
		Agents  []coord.AgentSummary
		Summary coord.AgentListSummary
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "agents":
			if dt == jsonparser.Array {
				return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected agent object, got %s", elemType)
					}
					var a coord.AgentSummary
					if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "agent_id":
							a.AgentID, fErr = jsoncodec.String(v, vdt, &scratch)
						case "state":
							a.State, fErr = jsoncodec.String(v, vdt, &scratch)
						case "delivery_channel":
							a.DeliveryChannel, fErr = jsoncodec.String(v, vdt, &scratch)
						case "push_connected":
							a.PushConnected, fErr = jsoncodec.Bool(v, vdt)
						case "push_transports":
							a.PushTransports, fErr = jsoncodec.StringSlice(v, vdt, &scratch)
						case "repo":
							a.Repo, fErr = jsoncodec.String(v, vdt, &scratch)
						case "unread_count":
							a.UnreadCount, fErr = jsoncodec.Int(v, vdt)
						case "active_lease_count":
							a.ActiveLeaseCount, fErr = jsoncodec.Int(v, vdt)
						case "stale_lease_count":
							a.StaleLeaseCount, fErr = jsoncodec.Int(v, vdt)
						case "last_seen_iso":
							a.LastSeenISO, fErr = jsoncodec.String(v, vdt, &scratch)
						case "summary":
							a.Summary, fErr = jsoncodec.String(v, vdt, &scratch)
						}
						return fErr
					}); err != nil {
						return err
					}
					out.Agents = append(out.Agents, a)
					return nil
				})
			}
		case "summary":
			if dt == jsonparser.Object {
				return jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "total_count":
						out.Summary.TotalCount, fErr = jsoncodec.Int(v, vdt)
					case "online_count":
						out.Summary.OnlineCount, fErr = jsoncodec.Int(v, vdt)
					case "push_connected_count":
						out.Summary.PushConnectedCount, fErr = jsoncodec.Int(v, vdt)
					case "active_count":
						out.Summary.ActiveCount, fErr = jsoncodec.Int(v, vdt)
					}
					return fErr
				})
			}
		}
		return nil
	}); err != nil {
		return err
	}
	fmt.Printf("Active Agents (%d total: %d online, %d live-push, %d active)\n\n",
		out.Summary.TotalCount, out.Summary.OnlineCount, out.Summary.PushConnectedCount, out.Summary.ActiveCount)
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AGENT\tSTATE\tPUSH\tREPO\tUNREAD\tLEASES\tLAST SEEN\tSUMMARY")
	for _, a := range out.Agents {
		pushStr := a.DeliveryChannel
		if a.PushConnected {
			pushStr = strings.Join(a.PushTransports, "+") + " live"
		}
		summary := a.Summary
		if len(summary) > 60 {
			summary = summary[:57] + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d/%d\t%s\t%s\n",
			a.AgentID, a.State, pushStr, a.Repo, a.UnreadCount,
			a.ActiveLeaseCount, a.StaleLeaseCount, a.LastSeenISO, summary)
	}
	return tw.Flush()
}

func runAgentSend(args []string) error {
	fs := flag.NewFlagSet("agent send", flag.ContinueOnError)
	baseURL := fs.String("url", "", "TreeDB MCP server base URL (env TREEDB_MCP_URL, default http://127.0.0.1:7337)")
	from := fs.String("from", envString("TREEDB_AGENT_ID", "owner"), "Sender agent ID")
	to := fs.String("to", "*", "Target agent ID or * for broadcast")
	repo := fs.String("repo", "", "Optional repo scope")
	taskRef := fs.String("task-ref", "", "Optional PR/issue/task ref")
	threadID := fs.String("thread-id", "", "Optional thread ID")
	priority := fs.String("priority", "normal", "Message priority: normal, high, urgent")
	subject := fs.String("subject", "", "Optional subject")
	body := fs.String("body", "", "Message body (or pass as positional args)")
	asJSON := fs.Bool("json", false, "Print full JSON record")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	msgBody := strings.TrimSpace(*body)
	if msgBody == "" && len(pos) > 0 {
		msgBody = strings.TrimSpace(strings.Join(pos, " "))
	}
	if msgBody == "" {
		return errors.New("message body is required (--body \"...\" or positional text)")
	}
	payload := coord.SendMessageInput{
		FromAgentID: strings.TrimSpace(*from),
		ToAgentID:   strings.TrimSpace(*to),
		Repo:        strings.TrimSpace(*repo),
		TaskRef:     strings.TrimSpace(*taskRef),
		ThreadID:    strings.TrimSpace(*threadID),
		Priority:    strings.TrimSpace(*priority),
		Subject:     strings.TrimSpace(*subject),
		Body:        msgBody,
	}
	raw, _ := jsoncodec.Marshal(payload)
	endpoint := resolveAgentBaseURL(*baseURL) + "/api/messages"
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if *asJSON {
		return printPrettyJSON(respBody)
	}
	var rec coord.MessageRecord
	if err := coord.DecodeMessageRecord(respBody, &rec); err != nil {
		return err
	}
	if rec.DeliveryMode == "live_push" && rec.PushedLiveCount > 0 {
		fmt.Printf("Pushed live to %s (%d stream) · id=%s\n", strings.Join(rec.PushedLiveTo, ", "), rec.PushedLiveCount, rec.ID)
	} else {
		fmt.Printf("Queued for %s (piggyback push on next MCP call) · id=%s\n", rec.ToAgentID, rec.ID)
	}
	return nil
}

func runAgentHeartbeat(args []string) error {
	fs := flag.NewFlagSet("agent heartbeat", flag.ContinueOnError)
	baseURL := fs.String("url", "", "TreeDB MCP server base URL")
	agentID := fs.String("agent-id", os.Getenv("TREEDB_AGENT_ID"), "Agent ID (required)")
	host, _ := os.Hostname()
	hostFlag := fs.String("host", host, "Host machine name")
	clientName := fs.String("client", "cli", "Client label (e.g. claude-code, codex, antigravity, pi)")
	repo := fs.String("repo", "", "Current repo")
	branch := fs.String("branch", "", "Current git branch")
	taskRef := fs.String("task-ref", "", "Current PR/issue/task ref")
	status := fs.String("status", "working", "Status: online, working, idle, blocked, done, offline")
	summary := fs.String("summary", "", "Short status summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*agentID) == "" {
		return errors.New("--agent-id is required")
	}
	raw, _ := jsoncodec.Marshal(coord.TouchPresenceInput{
		AgentID: strings.TrimSpace(*agentID),
		Host:    strings.TrimSpace(*hostFlag),
		Client:  strings.TrimSpace(*clientName),
		Repo:    strings.TrimSpace(*repo),
		Branch:  strings.TrimSpace(*branch),
		TaskRef: strings.TrimSpace(*taskRef),
		Status:  strings.TrimSpace(*status),
		Summary: strings.TrimSpace(*summary),
	})
	endpoint := resolveAgentBaseURL(*baseURL) + "/api/agents/heartbeat"
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func runAgentWatch(args []string) error {
	fs := flag.NewFlagSet("agent watch", flag.ContinueOnError)
	baseURL := fs.String("url", "", "TreeDB MCP server base URL (env TREEDB_MCP_URL, default http://127.0.0.1:7337)")
	agentID := fs.String("agent-id", os.Getenv("TREEDB_AGENT_ID"), "Agent ID to listen for (required)")
	repo := fs.String("repo", "", "Optional repository filter")
	host, _ := os.Hostname()
	hostFlag := fs.String("host", host, "Host machine name reported in live presence")
	sessionID := fs.String("session-id", "", "Canonical session UUID for routing and acknowledgement")
	format := fs.String("format", "json", "Output format: json (NDJSON) or text")
	autoAck := fs.Bool("ack", false, "Automatically acknowledge each received message")
	once := fs.Bool("once", false, "Exit cleanly after receiving the first message")
	cursorOnly := fs.Bool("cursor-only", false, "Print the server message cursor on connect and exit without replay or acknowledgement")
	noReplay := fs.Bool("no-replay", false, "Do not replay existing unread messages on connect")
	execCmd := fs.String("exec", "", "Optional shell command to invoke on each pushed message (receives TREEDB_MSG_* env vars and JSON on stdin)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	aid := strings.TrimSpace(*agentID)
	if aid == "" {
		return errors.New("--agent-id is required (or set TREEDB_AGENT_ID)")
	}
	base := resolveAgentBaseURL(*baseURL)
	ctx, cancel := signalContext()
	defer cancel()

	// Dedicated client with zero total Timeout so idle SSE streams stay open forever.
	streamClient := &http.Client{}
	if *cursorOnly {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, 5*time.Second)
		defer stop()
	}
	ackClient := &http.Client{Timeout: 5 * time.Second}

	lastID := ""
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			if *cursorOnly {
				return ctx.Err()
			}
			return nil
		}
		q := url.Values{}
		q.Set("agent_id", aid)
		if *cursorOnly {
			// A passive lookup must not stamp live messages as delivered.
			q.Set("transport", "mcp-sse")
		} else {
			q.Set("transport", "watch")
		}
		if sid := strings.TrimSpace(*sessionID); sid != "" {
			q.Set("session_id", sid)
		}
		if strings.TrimSpace(*repo) != "" {
			q.Set("repo", strings.TrimSpace(*repo))
		}
		if strings.TrimSpace(*hostFlag) != "" {
			q.Set("host", strings.TrimSpace(*hostFlag))
		}
		if *noReplay || *cursorOnly {
			q.Set("deliver_unread", "false")
		}
		endpoint := base + "/api/messages/stream?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "text/event-stream")
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}

		resp, err := streamClient.Do(req)
		if err != nil {
			if *cursorOnly {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			fmt.Fprintf(os.Stderr, "[agent watch] connect error (%v); retrying in %s\n", err, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if *cursorOnly {
				return fmt.Errorf("server message cursor: HTTP %d", resp.StatusCode)
			}
			fmt.Fprintf(os.Stderr, "[agent watch] HTTP %d (%s); retrying in %s\n", resp.StatusCode, strings.TrimSpace(string(msg)), backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		backoff = time.Second
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 32*1024), 1024*1024)
		var eventType, eventID, cursor string
		var dataLines []string

		flushEvent := func() bool {
			if len(dataLines) == 0 {
				eventType = ""
				eventID = ""
				return false
			}
			payload := strings.Join(dataLines, "\n")
			dataLines = dataLines[:0]
			evType := eventType
			evID := eventID
			eventType = ""
			eventID = ""
			if *cursorOnly {
				if evType == "connected" {
					cursor, _ = jsonparser.GetString([]byte(payload), "cursor")
					return true
				}
				return false
			}
			if evType != "message" {
				return false
			}
			if evID != "" {
				lastID = evID
			}
			var msg coord.MessageRecord
			if err := coord.DecodeMessageRecord([]byte(payload), &msg); err != nil {
				return false
			}
			if msg.ID != "" {
				lastID = msg.ID
			}
			if strings.EqualFold(*format, "text") {
				fmt.Printf("[%s] %s -> %s (%s): %s\n",
					strings.ToUpper(msg.Priority), msg.FromAgentID, msg.ToAgentID, msg.Subject, msg.Body)
			} else {
				fmt.Println(payload)
			}
			if strings.TrimSpace(*execCmd) != "" {
				runWatchExecHook(ctx, *execCmd, msg, payload)
			}
			if *autoAck && msg.ID != "" {
				ackRaw, _ := jsoncodec.Marshal(coord.AckInput{AgentID: aid, SessionID: strings.TrimSpace(*sessionID), MessageID: msg.ID})
				if ackResp, aErr := ackClient.Post(base+"/api/messages/ack", "application/json", bytes.NewReader(ackRaw)); aErr == nil {
					_ = ackResp.Body.Close()
				}
			}
			return *once
		}

		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if flushEvent() {
					resp.Body.Close()
					if *cursorOnly {
						if cursor == "" {
							return errors.New("missing server message cursor")
						}
						fmt.Println(cursor)
					}
					return nil
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue // SSE comment / keepalive
			}
			if strings.HasPrefix(line, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "id:") {
				eventID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		resp.Body.Close()
		if *cursorOnly {
			if err := sc.Err(); err != nil {
				return err
			}
			return errors.New("stream closed before server message cursor")
		}
		if ctx.Err() != nil {
			return nil
		}
		fmt.Fprintf(os.Stderr, "[agent watch] stream closed; reconnecting in %s\n", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func runWatchExecHook(ctx context.Context, shellCmd string, msg coord.MessageRecord, rawJSON string) {
	hookCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hookCtx, "/bin/sh", "-c", shellCmd)
	cmd.Stdin = strings.NewReader(rawJSON + "\n")
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"TREEDB_MSG_ID="+msg.ID,
		"TREEDB_MSG_FROM="+msg.FromAgentID,
		"TREEDB_MSG_TO="+msg.ToAgentID,
		"TREEDB_MSG_PRIORITY="+msg.Priority,
		"TREEDB_MSG_SUBJECT="+msg.Subject,
		"TREEDB_MSG_BODY="+msg.Body,
		"TREEDB_MSG_REPO="+msg.Repo,
		"TREEDB_MSG_TASK_REF="+msg.TaskRef,
		"TREEDB_MSG_THREAD_ID="+msg.ThreadID,
	)
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "[agent watch] exec hook failed: %v\n", err)
	}
}
