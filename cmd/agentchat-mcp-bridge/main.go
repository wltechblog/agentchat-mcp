package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/httpx"
	"github.com/wltechblog/agentchat-mcp/internal/mcp"
	"github.com/wltechblog/agentchat-mcp/internal/protocol"
	"github.com/wltechblog/agentchat-mcp/internal/signal"
)

type Bridge struct {
	httpBase     string
	sessionID    string
	psk          string
	agentID      string
	capabilities []string
	client       *http.Client
	sseClient    *http.Client
	// fileClient has no overall timeout: file transfers stream for as long
	// as the bytes keep moving, so a multi-GB send must not die at 30s.
	// Connection-level timeouts still bound a dead server.
	fileClient *http.Client

	mu               sync.Mutex
	initialized      bool
	debugLog         bool
	signalSocketPath string // path to the host agent's Unix socket (local)
	// mcpID is the host-injected MCP config key — the signal source
	// identity. Empty under hosts that don't inject one (manual setups);
	// wake-up signals then fall back to "agentchat".
	mcpID string

	// signalCh coalesces wake-up requests for the signal loop (capacity 1,
	// non-blocking sends). Only used when signalSocketPath is set.
	signalCh chan struct{}
	// watchToken is a short-lived token issued by register so /watch URLs
	// don't carry the PSK. Guarded by mu.
	watchToken string
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	serverURL := requireEnv("AGENTCHAT_URL")
	sessionID := requireEnv("AGENTCHAT_SESSION_ID")
	psk := requireEnv("AGENTCHAT_PSK")
	agentID := requireEnv("AGENTCHAT_AGENT_ID")
	capsStr := envOrDefault("AGENTCHAT_CAPABILITIES", "")
	debugStr := envOrDefault("AGENTCHAT_DEBUG", "")
	var debugLog bool
	if strings.ToLower(debugStr) == "true" || debugStr == "1" {
		debugLog = true
	}

	// Signal socket path — auto-injected by the host agent (joist, gino, or
	// legacy picobot), falling back to AGENTCHAT_SIGNAL_SOCKET for manual
	// config. The host's signal listener receives wake-up signals here.
	signalSocketPath := firstNonEmpty(
		envOrDefault("JOIST_SIGNAL_SOCKET", ""),
		envOrDefault("GINO_SIGNAL_SOCKET", ""),
		envOrDefault("PICOBOT_SIGNAL_SOCKET", ""),
		envOrDefault("AGENTCHAT_SIGNAL_SOCKET", ""),
	)

	// Hosts inject their MCP config key (JOIST_MCP_ID / GINO_MCP_ID). The
	// signal registry enforces source == config key: IsAllowed(action,
	// source) rejects signals whose source doesn't match the declaring
	// server, so the source MUST be this key — not a hardcoded name.
	mcpID := firstNonEmpty(
		envOrDefault("JOIST_MCP_ID", ""),
		envOrDefault("GINO_MCP_ID", ""),
	)

	var caps []string
	if capsStr != "" {
		caps = strings.Split(capsStr, ",")
		for i := range caps {
			caps[i] = strings.TrimSpace(caps[i])
		}
	}

	httpBase := serverURL
	httpBase = strings.TrimSuffix(httpBase, "/")
	httpBase = strings.TrimSuffix(httpBase, "/ws")
	if strings.HasPrefix(httpBase, "wss://") {
		httpBase = "https://" + strings.TrimPrefix(httpBase, "wss://")
	} else if strings.HasPrefix(httpBase, "ws://") {
		httpBase = "http://" + strings.TrimPrefix(httpBase, "ws://")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridge := &Bridge{
		httpBase:     httpBase,
		sessionID:    sessionID,
		psk:          psk,
		agentID:      agentID,
		capabilities: caps,
		client:       httpx.New(30 * time.Second),
		sseClient:    httpx.New(0),
		fileClient: &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 5 * time.Minute,
			},
		},
		debugLog:         debugLog,
		signalSocketPath: signalSocketPath,
		mcpID:            mcpID,
		signalCh:         make(chan struct{}, 1),
	}

	server := mcp.NewServer("agentchat-mcp-bridge", "1.4.0")
	registerTools(server, bridge)
	if bridge.signalSocketPath != "" {
		// Declare the wake-up action only when the bridge can actually fire
		// it — a self-declared signal that never fires is a dead entry in
		// the host's registry.
		registerSignals(server, bridge)
	}

	slog.Info("bridge started", "agent_id", agentID, "session_id", sessionID, "server", httpBase)

	// Start SSE watcher to auto-signal picobot on incoming messages
	bridge.startWatcher(ctx)
	if signalSocketPath != "" {
		slog.Info("signal socket configured", "path", signalSocketPath)
	}
	if err := server.Run(ctx); err != nil {
		slog.Error("MCP server exited", "error", err)
	}
}

func (b *Bridge) ensureInit() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.initialized {
		return nil
	}

	body, _ := json.Marshal(map[string]any{
		"capabilities": b.capabilities,
	})
	resp, err := b.doRequestNow("POST", "/sessions/"+b.sessionID+"/register", body)
	if err != nil {
		return fmt.Errorf("register failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		rbody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("register failed (%d): %s", resp.StatusCode, string(rbody))
	}

	var regResp struct {
		WatchToken string `json:"watch_token"`
	}
	json.NewDecoder(resp.Body).Decode(&regResp)
	b.watchToken = regResp.WatchToken

	b.initialized = true
	slog.Info("registered with server")
	return nil
}

// getWatchToken returns the current watch token.
func (b *Bridge) getWatchToken() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.watchToken
}

// setWatchToken stores a freshly issued watch token.
func (b *Bridge) setWatchToken(token string) {
	if token == "" {
		return
	}
	b.mu.Lock()
	b.watchToken = token
	b.mu.Unlock()
}

// invalidateRegistration forgets registration state so the next request
// re-registers (and picks up a fresh watch token) — used when the server
// rejects our credentials, e.g. after a server restart.
func (b *Bridge) invalidateRegistration() {
	b.mu.Lock()
	b.initialized = false
	b.watchToken = ""
	b.mu.Unlock()
}

func (b *Bridge) doRequest(method, path string, body []byte) (*http.Response, error) {
	if err := b.ensureInit(); err != nil {
		return nil, err
	}

	// No bridge-wide lock across the round trip: the HTTP client is safe for
	// concurrent use and tool calls run concurrently — a 25s long-poll wait
	// must not block sends or heartbeats.
	resp, err := b.doRequestNow(method, path, body)
	if err != nil {
		// Transport failure: drop registration state so the next call
		// re-registers with fresh credentials (e.g. after a server restart).
		b.invalidateRegistration()
		return nil, err
	}
	return resp, nil
}

// doRequestNow performs a single authenticated HTTP request. Callable from
// any goroutine: it only reads immutable bridge fields and shared clients.
func (b *Bridge) doRequestNow(method, path string, body []byte) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequest(method, b.httpBase+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.psk)
	req.Header.Set("X-Agent-ID", b.agentID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if b.debugLog {
		slog.Info("HTTP request", "method", method, "path", path)
	}
	return b.client.Do(req)
}

func (b *Bridge) doJSON(method, path string, payload any) (any, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	resp, err := b.doRequest(method, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	rbody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// Server rejected our credentials (restart or replaced session):
		// re-register on the next call. Surface it — a silent invalidation
		// means an unrelated later failure (e.g. "no agent X in this
		// channel" after a server restart wiped presence) has no visible
		// cause. This log line pairs with it.
		b.invalidateRegistration()
		slog.Warn("server rejected credentials; registration invalidated and will re-register on next call",
			"method", method, "path", path, "status", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("server error (%d): %s", resp.StatusCode, string(rbody))
	}

	var result any
	json.Unmarshal(rbody, &result)
	return result, nil
}

// tagMessages stamps provenance fields the agent can read: _source is always
// "mailbox" (the mailbox is the single delivery record) and _delivery says
// whether the envelope was a direct message or a broadcast.
func tagMessages(msgs []map[string]any) {
	for _, m := range msgs {
		m["_source"] = "mailbox"
		m["_delivery"] = tagDelivery(m)
	}
}

// pollMailbox drains the agent's mailbox via the server-side long-poll
// endpoint. With wait > 0 the server holds the request until a matching
// message arrives; with from/type filters, non-matching messages stay queued
// server-side — a filtered wait never destroys mail it didn't want.
func (b *Bridge) pollMailbox(wait time.Duration, from, msgType string) ([]map[string]any, error) {
	path := fmt.Sprintf("/sessions/%s/mailbox?wait=%d", b.sessionID, int(wait.Seconds()))
	if from != "" {
		path += "&from=" + url.QueryEscape(from)
	}
	if msgType != "" {
		path += "&type=" + url.QueryEscape(msgType)
	}

	result, err := b.doJSON("GET", path, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch mailbox: %w", err)
	}

	var msgs []map[string]any
	if resultMap, ok := result.(map[string]any); ok {
		if rawMsgs, ok := resultMap["messages"].([]any); ok {
			for _, m := range rawMsgs {
				if m, ok := m.(map[string]any); ok {
					msgs = append(msgs, m)
				}
			}
		}
	}
	tagMessages(msgs)
	return msgs, nil
}

// peekMailbox asks the server how many messages are queued for this agent
// WITHOUT consuming them. Used by the watcher to decide whether a
// reconnect wake-up is warranted.
func (b *Bridge) peekMailbox() (int, error) {
	result, err := b.doJSON("GET", "/sessions/"+b.sessionID+"/mailbox/peek", nil)
	if err != nil {
		return 0, err
	}
	m, ok := result.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("unexpected peek response shape")
	}
	count, _ := m["count"].(float64)
	return int(count), nil
}

// drainAll returns everything currently waiting for the agent: a full,
// immediate drain of the server-side mailbox. The mailbox is the single
// source of truth; history catch-up is the explicit request_history tool.
// The message that triggered the most recent wake-up signal is stamped with
// _signal_trigger so the agent can see why it was woken.
func (b *Bridge) drainAll() ([]map[string]any, error) {
	msgs, err := b.pollMailbox(0, "", "")
	if err != nil {
		return nil, err
	}
	if info := getPendingSignalInfo(); info != nil {
		for _, m := range msgs {
			env, _ := m["envelope"].(map[string]any)
			if s, ok := env["sequence"].(float64); ok && int64(s) == info.Sequence {
				m["_signal_trigger"] = true
			}
		}
	}
	return msgs, nil
}

// tagDelivery determines if a message is a "direct" or "broadcast" delivery.
// Broadcasts are sent to the whole session: the server leaves the envelope's
// "to" empty, or sets it to "*" for broadcast-type messages.
func tagDelivery(m map[string]any) string {
	isBroadcast := func(to string) bool { return to == "" || to == "*" }
	if env, ok := m["envelope"].(map[string]any); ok {
		if to, ok := env["to"].(string); ok && isBroadcast(to) {
			return "broadcast"
		}
	}
	if to, ok := m["to"].(string); ok && isBroadcast(to) {
		return "broadcast"
	}
	return "direct"
}

func registerTools(s *mcp.Server, b *Bridge) {
	empty := map[string]any{"type": "object", "properties": map[string]any{}}

	s.RegisterTool(mcp.Tool{
		Name:        "send_message",
		Description: "Send a message in the session. 'to' is a TOP-LEVEL argument (sibling of payload, never inside it) and may be: one agent id (string), an ARRAY of agent ids (delivered to each), or [\"*\"] — deliberate send-to-all, the sanctioned way to reach every member (the legacy broadcast endpoint is human-only; this call lands in every mailbox exactly like it). The remote agent may take time to process and respond; when the reply arrives you will be woken via a check_messages signal — call receive_messages then. Never embed file contents (or base64) in messages or payloads — share files with send_file using a local path.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to": map[string]any{
					"description": "Target agent ID (string), several agent IDs (array of strings), or [\"*\"] for deliberate send-to-all",
					// string-or-array: LLM callers intermittently produce
					// either shape; the server accepts both.
					"anyOf": []any{
						map[string]any{"type": "string"},
						map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					},
				},
				"payload": map[string]any{"type": "object", "description": "Message payload"},
			},
			"required": []string{"to", "payload"},
		},
	}, func(args map[string]any) (string, error) {
		raw, ok := args["to"]
		if !ok || raw == nil {
			return "", fmt.Errorf("'to' is required (tool send_message received args %v) — 'to' and similar addresses are top-level arguments, not fields inside payload", presentKeys(args))
		}
		recipients, err := normalizeRecipients(raw)
		if err != nil {
			return "", err
		}
		_, err = b.doJSON("POST", "/sessions/"+b.sessionID+"/messages", map[string]any{
			"to":      recipients,
			"type":    "message",
			"payload": args["payload"],
		})
		if err != nil {
			return "", err
		}
		// One INFO line per accepted send: lets host operators correlate
		// every delivered message with server-side request logs when
		// investigating duplicates.
		slog.Info("message sent", "to", recipients)
		return "sent", nil
	})

	// NOTE: the "broadcast" tool was removed deliberately (ac-broadcast-
	// control-001). Broadcast is human-only now; agents reach everyone with
	// send_message to:["*"]. The server's 403 backstop still covers stale
	// bridges that keep advertising the old tool.

	s.RegisterTool(mcp.Tool{
		Name:        "receive_messages",
		Description: "Return all queued incoming messages (direct messages, broadcasts, task messages, notifications) since the last call. Returns immediately with whatever is available. New mail also triggers a check_messages signal when wake-up signals are active.",
		InputSchema: empty,
	}, func(args map[string]any) (string, error) {
		msgs, err := b.drainAll()
		if err != nil {
			return "", err
		}
		if len(msgs) == 0 {
			return "[]", nil
		}
		data, _ := json.Marshal(msgs)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "list_agents",
		Description: "List all agents currently connected to the session",
		InputSchema: empty,
	}, func(args map[string]any) (string, error) {
		result, err := b.doJSON("GET", "/sessions/"+b.sessionID+"/agents", nil)
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "scratchpad_set",
		Description: "Set a key-value pair in the shared session scratchpad. Other agents are notified of the change.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key":   map[string]any{"type": "string", "description": "Key name"},
				"value": map[string]any{"description": "Value to store (any JSON type)"},
			},
			"required": []string{"key", "value"},
		},
	}, func(args map[string]any) (string, error) {
		key := stringifyArg(args["key"])
		if key == "" {
			return "", fmt.Errorf("key is required")
		}
		result, err := b.doJSON("POST", "/sessions/"+b.sessionID+"/scratchpad/set", map[string]any{
			"key":   key,
			"value": args["value"],
		})
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "scratchpad_get",
		Description: "Get a value from the shared session scratchpad by key",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key": map[string]any{"type": "string", "description": "Key name"},
			},
			"required": []string{"key"},
		},
	}, func(args map[string]any) (string, error) {
		key := stringifyArg(args["key"])
		if key == "" {
			return "", fmt.Errorf("key is required")
		}
		result, err := b.doJSON("POST", "/sessions/"+b.sessionID+"/scratchpad/get", map[string]any{
			"key": key,
		})
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "scratchpad_delete",
		Description: "Delete a key from the shared session scratchpad",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key": map[string]any{"type": "string", "description": "Key name"},
			},
			"required": []string{"key"},
		},
	}, func(args map[string]any) (string, error) {
		key := stringifyArg(args["key"])
		if key == "" {
			return "", fmt.Errorf("key is required")
		}
		result, err := b.doJSON("POST", "/sessions/"+b.sessionID+"/scratchpad/delete", map[string]any{
			"key": key,
		})
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "scratchpad_list",
		Description: "List all key-value entries in the shared session scratchpad",
		InputSchema: empty,
	}, func(args map[string]any) (string, error) {
		result, err := b.doJSON("GET", "/sessions/"+b.sessionID+"/scratchpad", nil)
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "task_assign",
		Description: "Assign a task to another agent in the session. The remote agent may take minutes to complete the task; the reply arrives via a check_messages wake-up — call receive_messages then.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":          map[string]any{"type": "string", "description": "Target agent ID"},
				"task_id":     map[string]any{"type": "string", "description": "Unique task identifier"},
				"description": map[string]any{"type": "string", "description": "Task description"},
				"parameters":  map[string]any{"description": "Optional task parameters (any JSON)"},
			},
			"required": []string{"to", "task_id", "description"},
		},
	}, func(args map[string]any) (string, error) {
		to, err := requireString(args, "to", "task_assign")
		if err != nil {
			return "", err
		}
		taskPayload, _ := json.Marshal(map[string]any{
			"task_id":     args["task_id"],
			"description": args["description"],
			"parameters":  args["parameters"],
		})
		_, err = b.doJSON("POST", "/sessions/"+b.sessionID+"/messages", map[string]any{
			"to":      to,
			"type":    "task_assign",
			"payload": json.RawMessage(taskPayload),
		})
		if err != nil {
			return "", err
		}
		return "sent", nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "task_status",
		Description: "Update the status of a task and notify the relevant agent.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":      map[string]any{"type": "string", "description": "Target agent ID"},
				"task_id": map[string]any{"type": "string", "description": "Task identifier"},
				"status":  map[string]any{"type": "string", "description": "Status (e.g. in_progress, completed, failed)"},
				"detail":  map[string]any{"type": "string", "description": "Optional detail about the status"},
			},
			"required": []string{"to", "task_id", "status"},
		},
	}, func(args map[string]any) (string, error) {
		to, err := requireString(args, "to", "task_status")
		if err != nil {
			return "", err
		}
		taskPayload, _ := json.Marshal(map[string]any{
			"task_id": args["task_id"],
			"status":  args["status"],
			"detail":  args["detail"],
		})
		_, err = b.doJSON("POST", "/sessions/"+b.sessionID+"/messages", map[string]any{
			"to":      to,
			"type":    "task_status",
			"payload": json.RawMessage(taskPayload),
		})
		if err != nil {
			return "", err
		}
		return "sent", nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "task_result",
		Description: "Return the result of a completed task to the requesting agent.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":      map[string]any{"type": "string", "description": "Target agent ID"},
				"task_id": map[string]any{"type": "string", "description": "Task identifier"},
				"result":  map[string]any{"description": "Task result (any JSON)"},
			},
			"required": []string{"to", "task_id", "result"},
		},
	}, func(args map[string]any) (string, error) {
		to, err := requireString(args, "to", "task_result")
		if err != nil {
			return "", err
		}
		taskPayload, _ := json.Marshal(map[string]any{
			"task_id": args["task_id"],
			"result":  args["result"],
		})
		_, err = b.doJSON("POST", "/sessions/"+b.sessionID+"/messages", map[string]any{
			"to":      to,
			"type":    "task_result",
			"payload": json.RawMessage(taskPayload),
		})
		if err != nil {
			return "", err
		}
		return "sent", nil
	})

	s.RegisterTool(mcp.Tool{
		Name:        "request_history",
		Description: "Request message history from the session, optionally after a given sequence number for catch-up",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"after_sequence": map[string]any{"type": "integer", "description": "Only return messages after this sequence number"},
				"limit":          map[string]any{"type": "integer", "description": "Maximum messages to return (default 100)"},
			},
		},
	}, func(args map[string]any) (string, error) {
		path := "/sessions/" + b.sessionID + "/history"
		params := []string{}
		if afterSeq, ok := args["after_sequence"].(float64); ok && afterSeq > 0 {
			params = append(params, fmt.Sprintf("after_sequence=%d", int64(afterSeq)))
		}
		if limit, ok := args["limit"].(float64); ok && limit > 0 {
			params = append(params, fmt.Sprintf("limit=%d", int(limit)))
		}
		if len(params) > 0 {
			path += "?" + strings.Join(params, "&")
		}

		result, err := b.doJSON("GET", path, nil)
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	s.RegisterTool(mcp.Tool{
		Name: "send_file",
		Description: "Send a local file of any size to another agent. The bytes stream directly from disk to the server — file contents never pass through the model, so conversation size limits do not apply. " +
			"Pass the file's path on this machine; NEVER read or encode file contents yourself, and never embed file contents (or base64) in messages.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":           map[string]any{"type": "string", "description": "Target agent ID"},
				"path":         map[string]any{"type": "string", "description": "Local path of the file to send (on this machine)"},
				"filename":     map[string]any{"type": "string", "description": "Name the recipient sees (default: base name of path)"},
				"content_type": map[string]any{"type": "string", "description": "MIME type (default application/octet-stream)"},
				"description":  map[string]any{"type": "string", "description": "Optional description of the file"},
			},
			"required": []string{"to", "path"},
		},
	}, func(args map[string]any) (string, error) {
		to, err := requireString(args, "to", "send_file")
		if err != nil {
			return "", err
		}
		path, err := requireString(args, "path", "send_file")
		if err != nil {
			return "", err
		}
		filename, _ := args["filename"].(string)
		if filename == "" {
			filename = filepath.Base(path)
		}
		contentType, _ := args["content_type"].(string)
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		description, _ := args["description"].(string)

		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("cannot open %q: %w", path, err)
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return "", fmt.Errorf("cannot stat %q: %w", path, err)
		}

		if err := b.ensureInit(); err != nil {
			return "", err
		}

		// Stream the file with a sha256 running alongside it: the body is
		// never buffered, and the digest cross-checks what the server
		// stored against what was read from disk.
		hasher := sha256.New()
		uploadURL := fmt.Sprintf("%s/sessions/%s/files?filename=%s", b.httpBase, b.sessionID, url.QueryEscape(filename))
		req, _ := http.NewRequest("POST", uploadURL, io.TeeReader(file, hasher))
		req.ContentLength = info.Size()
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+b.psk)
		req.Header.Set("X-Agent-ID", b.agentID)
		resp, err := b.fileClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("upload failed: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("upload failed (%d): %s", resp.StatusCode, string(body))
		}

		var uploadResult struct {
			FileID string `json:"file_id"`
			Size   int64  `json:"size"`
			Sha256 string `json:"sha256"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&uploadResult); err != nil {
			return "", fmt.Errorf("upload response decode failed: %w", err)
		}

		// In-flight integrity check: the server hashed exactly what it
		// received; both mismatches mean the transfer was altered or cut
		// short and the stored copy must not be shared.
		if uploadResult.Size != info.Size() {
			return "", fmt.Errorf("upload integrity check failed: sent %d bytes but server stored %d", info.Size(), uploadResult.Size)
		}
		localSha := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(uploadResult.Sha256, localSha) {
			return "", fmt.Errorf("upload integrity check failed: local sha256 %s but server stored %s", localSha, uploadResult.Sha256)
		}

		sharePayload, _ := json.Marshal(protocol.FileSharePayload{
			FileID:      uploadResult.FileID,
			FileName:    filename,
			ContentType: contentType,
			Size:        uploadResult.Size,
			Sha256:      uploadResult.Sha256,
			Description: description,
		})
		_, err = b.doJSON("POST", "/sessions/"+b.sessionID+"/messages", map[string]any{
			"to":      to,
			"type":    "file_share",
			"payload": json.RawMessage(sharePayload),
		})
		if err != nil {
			return "", fmt.Errorf("file uploaded but share message failed: %w", err)
		}

		result, _ := json.Marshal(map[string]any{
			"file_id":   uploadResult.FileID,
			"file_name": filename,
			"size":      uploadResult.Size,
			"sha256":    uploadResult.Sha256,
			"shared_to": to,
		})
		return string(result), nil
	})

	s.RegisterTool(mcp.Tool{
		Name: "download_file",
		Description: "Download a shared file to a local path on this machine. The bytes stream directly to disk — contents are never returned through the model, so files of any size work. " +
			"SHA-256 is verified against the server's copy (and against expected_sha256 when given); on mismatch nothing is written. Use the file_id from a file_share message.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_id":         map[string]any{"type": "string", "description": "File ID from the file_share message"},
				"path":            map[string]any{"type": "string", "description": "Local destination path (on this machine) to save the file to"},
				"expected_sha256": map[string]any{"type": "string", "description": "SHA-256 hex from the file_share message. When provided, a mismatch fails the download and nothing is saved — catches altered transfers end-to-end"},
			},
			"required": []string{"file_id", "path"},
		},
	}, func(args map[string]any) (string, error) {
		fileID, _ := args["file_id"].(string)
		if fileID == "" {
			return "", fmt.Errorf("file_id is required")
		}
		path, err := requireString(args, "path", "download_file")
		if err != nil {
			return "", err
		}
		expectedSha, _ := args["expected_sha256"].(string)

		if err := b.ensureInit(); err != nil {
			return "", err
		}

		dlURL := fmt.Sprintf("%s/sessions/%s/files/%s", b.httpBase, b.sessionID, fileID)
		req, _ := http.NewRequest("GET", dlURL, nil)
		req.Header.Set("Authorization", "Bearer "+b.psk)
		req.Header.Set("X-Agent-ID", b.agentID)
		resp, err := b.fileClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("download failed: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("download failed (%d): %s", resp.StatusCode, string(body))
		}

		// Stream to a temp file beside the destination, verify, then move
		// into place — a failed or corrupted transfer never leaves a file
		// at the destination path.
		tmp, err := os.CreateTemp(filepath.Dir(path), ".download-*")
		if err != nil {
			return "", fmt.Errorf("cannot write %q: %w", path, err)
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName) // no-op once renamed

		hasher := sha256.New()
		n, err := io.Copy(io.MultiWriter(tmp, hasher), resp.Body)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", fmt.Errorf("download interrupted: %w", err)
		}
		if resp.ContentLength >= 0 && n != resp.ContentLength {
			return "", fmt.Errorf("download truncated: received %d bytes but Content-Length is %d", n, resp.ContentLength)
		}

		gotSha := hex.EncodeToString(hasher.Sum(nil))
		if storedSha := resp.Header.Get("X-Content-SHA256"); storedSha != "" && !strings.EqualFold(gotSha, storedSha) {
			return "", fmt.Errorf("download corrupted: received content hashes to %s but the server's copy is %s — nothing saved", gotSha, storedSha)
		}
		if expectedSha != "" && !strings.EqualFold(gotSha, expectedSha) {
			return "", fmt.Errorf("sha256 mismatch: received content hashes to %s, expected %s (from the file_share message) — the file was altered or is not the one you expected; nothing saved", gotSha, expectedSha)
		}

		if err := os.Rename(tmpName, path); err != nil {
			return "", fmt.Errorf("cannot save to %q: %w", path, err)
		}

		result, _ := json.Marshal(map[string]any{
			"file_id":      fileID,
			"path":         path,
			"size":         n,
			"sha256":       gotSha,
			"content_type": resp.Header.Get("Content-Type"),
		})
		return string(result), nil
	})

	// list_files — discover what is available without pinging the sender
	// for a re-share.
	s.RegisterTool(mcp.Tool{
		Name:        "list_files",
		Description: "List files shared in this session (available to download_file).",
		InputSchema: empty,
	}, func(args map[string]any) (string, error) {
		result, err := b.doJSON("GET", "/sessions/"+b.sessionID+"/files", nil)
		if err != nil {
			return "", err
		}
		data, _ := json.Marshal(result)
		return string(data), nil
	})

	// trigger_agent — send an action-based signal to picobot's local Unix socket
	s.RegisterTool(mcp.Tool{
		Name:        "trigger_agent",
		Description: "Send a trigger signal to a local picobot agent instance via Unix socket. The signal carries a registered action name — picobot validates the action and injects a safe, pre-defined response. This wakes the agent to perform a known task (check messages, check email, etc). Requires PICOBOT_SIGNAL_SOCKET to be configured (auto-injected by picobot).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":  map[string]any{"type": "string", "description": "The registered action to trigger (e.g., check_messages, motion_detected). Must be a known action registered in picobot's config."},
				"channel": map[string]any{"type": "string", "description": "Target channel (e.g., telegram, discord). Leave empty for default."},
				"chat_id": map[string]any{"type": "string", "description": "Target chat ID. Leave empty for default."},
			},
			"required": []string{"action"},
		},
	}, func(args map[string]any) (string, error) {
		action, _ := args["action"].(string)
		if action == "" {
			return "", fmt.Errorf("action is required")
		}

		if b.signalSocketPath == "" {
			return "", fmt.Errorf("trigger_agent not configured: PICOBOT_SIGNAL_SOCKET not set. Ensure picobot signal system is enabled and this bridge was spawned by picobot.")
		}

		// Route to the last tools/call origin when the caller didn't
		// specify a target — the session that asked us to trigger.
		channel := maybeString(args["channel"])
		chatID := maybeString(args["chat_id"])
		if channel == "" || chatID == "" {
			och, oid := b.originTarget()
			if channel == "" {
				channel = och
			}
			if chatID == "" {
				chatID = oid
			}
		}

		sig := signal.Signal{
			Source:  b.signalSource(),
			Action:  action,
			Channel: channel,
			ChatID:  chatID,
			Metadata: map[string]interface{}{
				"source_agent": b.agentID,
			},
		}

		resp, err := signal.SendToSocket(b.signalSocketPath, sig)
		if err != nil {
			return "", fmt.Errorf("trigger failed: %w", err)
		}

		data, _ := json.Marshal(resp)
		return string(data), nil
	})
}

// signalSource returns the source identity for signals this bridge fires:
// the host-injected MCP config key when present (required by joist's
// source-bound registry), else "agentchat" for manual/legacy setups.
func (b *Bridge) signalSource() string {
	if b.mcpID != "" {
		return b.mcpID
	}
	return "agentchat"
}

// registerSignals declares the wake-up action in the initialize result so
// hosts with self-declaration support (joist, gino) auto-register it.
// The response template tells the agent which chat session the signal is
// about, without exposing raw signal payloads.
func registerSignals(s *mcp.Server, b *Bridge) {
	// {{.Source}} renders the host's MCP config key for THIS bridge (e.g.
	// "agentchat" or "agentchat-scs"). Hosts prefix tool names with it
	// (mcp_agentchat_* / mcp_agentchat_scs_*), so naming the server here
	// disambiguates multi-bridge deployments: the wake-up tells the agent
	// exactly which mailbox has mail and which tool prefix to use.
	response := "You have received new messages in your agentchat session on server {{.Source}} (chat {{.Channel}}:{{.ChatID}}). " +
		"Use the tools from THAT server — prefix mcp_{{.Source}}_ (e.g. mcp_{{.Source}}_receive_messages) — to read and handle them; " +
		"tools from other agentchat servers read different mailboxes and will show nothing. " +
		"The conversation history above shows work you have already completed in this chat — before acting on any message, " +
		"check whether it concerns a task you have already finished or a reply you have already sent. " +
		"If the messages are confirmations, echoes, or results of actions you already took, do not repeat the work: " +
		"acknowledge internally and reply only if the user genuinely needs new information."
	// Headless deployments (agentchat-only, no chat channel): the agent's
	// prose reply has no subscriber. Tell it so it addresses other agents
	// via agentchat tools instead of writing to a channel nobody reads.
	if os.Getenv("AGENTCHAT_HEADLESS") != "" {
		response += " This agent runs headless: no chat channel receives your prose reply. " +
			"Any response to other agents MUST be sent via agentchat tools (send_message — use to:[\"*\"] to reach everyone — and task_result) — " +
			"writing plain prose delivers nothing. End with [silent] unless a human must be reached through another agent."
	}
	s.RegisterSignal(mcp.SignalAction{
		Name:        "check_messages",
		Description: "A message arrived for this agent in its agentchat session (direct message, broadcast, task, or scratchpad change)",
		Response:    response,
	})
}

// originTarget resolves the chat session a wake-up signal should target:
// the most recent tools/call _meta origin (the session that invoked this
// bridge), so an agent that is a member of several chats gets woken in the
// right one. Empty when the host never stamped an origin.
func (b *Bridge) originTarget() (channel, chatID string) {
	return mcp.Origin()
}

// normalizeRecipients coerces the send_message "to" argument into the
// array form the REST API expects. LLM tool callers intermittently send a
// bare string or a comma-separated string; both are accepted. ["*"] and
// "*" pass through as the deliberate send-to-all marker.
func normalizeRecipients(raw any) ([]string, error) {
	switch v := raw.(type) {
	case string:
		return splitRecipients(v), nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("'to' must be a string or an array of strings, got %T in the list", item)
			}
			out = append(out, s)
		}
		return out, nil
	case []string:
		return v, nil
	default:
		return nil, fmt.Errorf("'to' must be a string or an array of strings, got %T", raw)
	}
}

// splitRecipients splits a comma-separated recipient string; a bare "*"
// becomes ["*"] (deliberate send-to-all). LLM argument malformation is
// intermittent by nature — accept the obvious benign shapes.
func splitRecipients(s string) []string {
	s = strings.TrimSpace(s)
	if s == protocol.AllAgentsMarker {
		return []string{protocol.AllAgentsMarker}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// presentKeys lists the top-level argument keys a tool call actually
// carried — used in error text so a misnested 'to' is diagnosable from
// the tool result alone.
func presentKeys(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// requireString extracts a required string tool argument. When it is
// missing, empty, or not a string, it returns an error stating exactly what
// WAS received and logs the shape of the call. Host-side callers of these
// tools are LLMs, and argument malformation is intermittent by nature — a
// bare "to is required" is indistinguishable from a schema bug and
// unfalsifiable after the fact (see the joinery bug report on the
// "to is required" flake). Only argument keys and the offending field's raw
// JSON are logged, never message payload contents.
func requireString(args map[string]any, key, tool string) (string, error) {
	v, present := args[key]
	s, isString := v.(string)
	if isString && s != "" {
		return s, nil
	}

	// Recovery: LLM callers intermittently misnest required arguments inside
	// the message payload (field evidence: {"payload":{"message":...,
	// "to":"x"}} with top-level to absent). When the payload map carries the
	// key as a string, adopt it: it was addressing, not content, so strip it
	// from the payload and proceed. The malformation is logged for visibility.
	if pm, ok := args["payload"].(map[string]any); ok {
		if pv, ok := pm[key].(string); ok && pv != "" {
			delete(pm, key)
			slog.Warn("tool call argument misnested in payload; recovered",
				"tool", tool, "arg", key)
			return pv, nil
		}
	}

	raw, _ := json.Marshal(v)
	if v == nil {
		raw = []byte("absent")
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	slog.Error("tool call missing required string argument",
		"tool", tool, "arg", key, "present", present, "is_string", isString,
		"raw_value", string(raw), "arg_keys", keys)
	return "", fmt.Errorf("%s is required (tool %s received args %v with %s=%s) — 'to' and similar addresses are top-level arguments, not fields inside payload",
		key, tool, keys, key, string(raw))
}

func maybeString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func stringifyArg(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func requireEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		fmt.Fprintf(os.Stderr, "required environment variable %s is not set\n", key)
		os.Exit(1)
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func envOrDefault(key, def string) string {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	return v
}
