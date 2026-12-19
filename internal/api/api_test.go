package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/filestore"
	"github.com/wltechblog/agentchat-mcp/internal/hub"
	"github.com/wltechblog/agentchat-mcp/internal/mailbox"
	"github.com/wltechblog/agentchat-mcp/internal/presence"
	"github.com/wltechblog/agentchat-mcp/internal/protocol"
	"github.com/wltechblog/agentchat-mcp/internal/scratchpad"
	"github.com/wltechblog/agentchat-mcp/internal/session"
)

func setupTestServer(t *testing.T) (*httptest.Server, *session.Store) {
	t.Helper()
	store := session.NewStore()
	sp := scratchpad.NewStore()
	fs := filestore.NewStore(t.TempDir(), 0)
	pt := presence.NewTracker(60 * time.Second)
	mb := mailbox.NewStore(1000)
	h := hub.New(hub.Deps{SessionStore: store, Scratchpad: sp, Files: fs, Presence: pt, Mailboxes: mb})
	handler := New(h, store)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		server.Close()
		pt.Stop()
	})
	return server, store
}

func createTestSession(t *testing.T, server *httptest.Server) (string, string) {
	t.Helper()
	resp, err := http.Post(server.URL+"/sessions", "application/json", strings.NewReader(`{"name":"test"}`))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	defer resp.Body.Close()

	var result struct {
		ID  string `json:"id"`
		PSK string `json:"psk"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.ID, result.PSK
}

func doAuthRequest(t *testing.T, server, method, path, sessionID, psk, agentID string, body any) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, server+path, bodyReader)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", agentID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return resp
}

func registerAgent(t *testing.T, server, sessionID, psk, agentID string, caps []string) {
	t.Helper()
	body := map[string]any{
		"agent_name":   agentID,
		"capabilities": caps,
	}
	resp := doAuthRequest(t, server, "POST", "/sessions/"+sessionID+"/register", sessionID, psk, agentID, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rbody, _ := io.ReadAll(resp.Body)
		t.Fatalf("register agent %s failed (%d): %s", agentID, resp.StatusCode, string(rbody))
	}
}

func drainMailbox(t *testing.T, server, sessionID, psk, agentID string) []map[string]any {
	t.Helper()
	resp := doAuthRequest(t, server, "GET", "/sessions/"+sessionID+"/mailbox", sessionID, psk, agentID, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rbody, _ := io.ReadAll(resp.Body)
		t.Fatalf("drain mailbox failed (%d): %s", resp.StatusCode, string(rbody))
	}
	var result struct {
		Messages []map[string]any `json:"messages"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.Messages
}

func TestRegisterAgent(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/register", sessionID, psk, "agent-1", map[string]any{
		"agent_name":   "Agent One",
		"capabilities": []string{"search"},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result map[string]any
	json.NewDecoder(resp.Body).Decode(&result)
}

func TestAuthBadPSK(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, _ := createTestSession(t, server)

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/mailbox", sessionID, "wrong-psk", "agent-1", nil)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}

func TestAuthMissingHeaders(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	req, _ := http.NewRequest("GET", server.URL+"/sessions/"+sessionID+"/mailbox", nil)
	req.Header.Set("Authorization", "Bearer "+psk)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without X-Agent-ID, got %d", resp.StatusCode)
	}
}

func TestDirectMessageViaMailbox(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      "agent-2",
		"type":    "message",
		"payload": map[string]string{"text": "hello"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	env := msgs[0]["envelope"].(map[string]any)
	if env["type"] != "message" {
		t.Fatalf("expected type message, got %v", env["type"])
	}
	if env["from"] != "agent-1" {
		t.Fatalf("expected from agent-1, got %v", env["from"])
	}
}

func TestDirectMessageMissingTo(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"type":    "message",
		"payload": map[string]string{"text": "hello"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
}

func TestBroadcastViaMailbox(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-3", nil)
	// Broadcast is human-only (ac-broadcast-control-001): the human joins
	// with its capability marker, exactly as agentchat-cli registers.
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	drainMailbox(t, server.URL, sessionID, psk, "agent-1")
	drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	drainMailbox(t, server.URL, sessionID, psk, "agent-3")
	drainMailbox(t, server.URL, sessionID, psk, protocol.ReservedHumanID)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"type":    "broadcast",
		"payload": map[string]string{"text": "hello all"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	msgs2 := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	msgs3 := drainMailbox(t, server.URL, sessionID, psk, "agent-3")

	if len(msgs2) != 1 {
		t.Fatalf("expected 1 broadcast for agent-2, got %d", len(msgs2))
	}
	if len(msgs3) != 1 {
		t.Fatalf("expected 1 broadcast for agent-3, got %d", len(msgs3))
	}

	// agent-1 is an ordinary member now and must have received the human's
	// broadcast; the human sender must have received nothing (no
	// self-delivery, matching legacy Broadcast behavior).
	msgs1 := drainMailbox(t, server.URL, sessionID, psk, "agent-1")
	if len(msgs1) != 1 {
		t.Fatalf("expected 1 broadcast for agent-1, got %d", len(msgs1))
	}
	msgsH := drainMailbox(t, server.URL, sessionID, psk, protocol.ReservedHumanID)
	if len(msgsH) != 0 {
		t.Fatalf("expected 0 messages for human sender, got %d", len(msgsH))
	}
}

func TestPeekMailboxNonDestructive(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "peek-a", nil)
	registerAgent(t, server.URL, sessionID, psk, "peek-b", nil)

	peek := func(agent string) int {
		resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/mailbox/peek", sessionID, psk, agent, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("peek: expected 200, got %d", resp.StatusCode)
		}
		var out struct {
			Count int `json:"count"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out.Count
	}

	// Empty mailbox peeks zero.
	if n := peek("peek-b"); n != 0 {
		t.Fatalf("expected 0 queued, got %d", n)
	}

	// Direct message lands for peek-b.
	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "peek-a", map[string]any{
		"to":      "peek-b",
		"type":    "message",
		"payload": map[string]string{"text": "hi"},
	})
	resp.Body.Close()

	if n := peek("peek-b"); n != 1 {
		t.Fatalf("expected 1 queued, got %d", n)
	}
	// Peek must not consume.
	if n := peek("peek-b"); n != 1 {
		t.Fatalf("peek must be non-destructive, second peek got %d", n)
	}
	// And the real drain still delivers everything.
	msgs := drainMailbox(t, server.URL, sessionID, psk, "peek-b")
	if len(msgs) != 1 {
		t.Fatalf("drain after peek returned %d messages, expected 1", len(msgs))
	}
}

func TestMailboxDestructiveRead(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to": "agent-2", "type": "message", "payload": map[string]string{"text": "msg1"},
	}).Body.Close()
	doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to": "agent-2", "type": "message", "payload": map[string]string{"text": "msg2"},
	}).Body.Close()

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	msgs2 := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	if len(msgs2) != 0 {
		t.Fatalf("expected 0 after drain, got %d", len(msgs2))
	}
}

func TestListAgents(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", []string{"search"})
	registerAgent(t, server.URL, sessionID, psk, "agent-2", []string{"write"})

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/agents", sessionID, psk, "agent-1", nil)
	defer resp.Body.Close()

	var agents []protocol.AgentInfo
	json.NewDecoder(resp.Body).Decode(&agents)
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents, got %d", len(agents))
	}
}

func TestCapabilities(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", []string{"search", "analyze"})
	registerAgent(t, server.URL, sessionID, psk, "agent-2", []string{"write"})

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/agents", sessionID, psk, "agent-1", nil)
	defer resp.Body.Close()

	var agents []protocol.AgentInfo
	json.NewDecoder(resp.Body).Decode(&agents)

	for _, a := range agents {
		if a.AgentID == "agent-1" {
			if len(a.Capabilities) != 2 || a.Capabilities[0] != "search" {
				t.Fatalf("expected [search, analyze], got %v", a.Capabilities)
			}
		}
		if a.AgentID == "agent-2" {
			if len(a.Capabilities) != 1 || a.Capabilities[0] != "write" {
				t.Fatalf("expected [write], got %v", a.Capabilities)
			}
		}
	}
}

func TestScratchpadSetGetDelete(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/set", sessionID, psk, "agent-1", map[string]any{
		"key":   "plan",
		"value": "step 1",
	})
	defer resp.Body.Close()

	var entry protocol.ScratchpadEntry
	json.NewDecoder(resp.Body).Decode(&entry)
	if entry.Key != "plan" {
		t.Fatalf("expected key 'plan', got %s", entry.Key)
	}

	resp2 := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/get", sessionID, psk, "agent-1", map[string]any{
		"key": "plan",
	})
	defer resp2.Body.Close()

	var entry2 protocol.ScratchpadEntry
	json.NewDecoder(resp2.Body).Decode(&entry2)
	if entry2.Key != "plan" {
		t.Fatalf("expected key 'plan', got %s", entry2.Key)
	}

	resp3 := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/delete", sessionID, psk, "agent-1", map[string]any{
		"key": "plan",
	})
	defer resp3.Body.Close()

	resp4 := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/get", sessionID, psk, "agent-1", map[string]any{
		"key": "plan",
	})
	defer resp4.Body.Close()
	if resp4.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for deleted key, got %d", resp4.StatusCode)
	}
}

func TestScratchpadList(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	for i := 0; i < 3; i++ {
		doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/set", sessionID, psk, "agent-1", map[string]any{
			"key":   "key" + string(rune('0'+i)),
			"value": "val",
		}).Body.Close()
	}

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/scratchpad", sessionID, psk, "agent-1", nil)
	defer resp.Body.Close()

	var entries []protocol.ScratchpadEntry
	json.NewDecoder(resp.Body).Decode(&entries)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
}

func TestHistoryRequest(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	for i := 0; i < 3; i++ {
		doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
			"type":    "broadcast",
			"payload": map[string]string{"text": "msg"},
		}).Body.Close()
	}

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/history", sessionID, psk, "agent-1", nil)
	defer resp.Body.Close()

	var history []protocol.Envelope
	json.NewDecoder(resp.Body).Decode(&history)
	if len(history) != 3 {
		t.Fatalf("expected 3 history messages, got %d", len(history))
	}
}

func TestHistoryRequestAfterSequence(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	for i := 0; i < 5; i++ {
		doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
			"type":    "broadcast",
			"payload": map[string]string{"text": "msg"},
		}).Body.Close()
	}

	// System events (agent_joined) share the sequence counter but are not
	// recorded in history, so derive the watermark from history itself.
	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/history", sessionID, psk, "agent-1", nil)
	var history []protocol.Envelope
	json.NewDecoder(resp.Body).Decode(&history)
	resp.Body.Close()
	if len(history) != 5 {
		t.Fatalf("expected 5 history messages, got %d", len(history))
	}

	resp2 := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/history?after_sequence="+
		strconv.FormatInt(history[2].Sequence, 10), sessionID, psk, "agent-1", nil)
	defer resp2.Body.Close()

	var after []protocol.Envelope
	json.NewDecoder(resp2.Body).Decode(&after)
	if len(after) != 2 {
		t.Fatalf("expected 2 messages after seq %d, got %d", history[2].Sequence, len(after))
	}
}

func TestFileUploadAndDownload(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	fileContent := []byte("hello from agent-1, this is a test file!")
	req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=test.txt", bytes.NewReader(fileContent))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", "agent-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload file: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201, got %d: %s", resp.StatusCode, string(body))
	}

	var uploadResp map[string]any
	json.NewDecoder(resp.Body).Decode(&uploadResp)
	fileID, _ := uploadResp["file_id"].(string)
	if fileID == "" {
		t.Fatal("expected file_id in response")
	}

	req2, _ := http.NewRequest("GET", server.URL+"/sessions/"+sessionID+"/files/"+fileID, nil)
	req2.Header.Set("Authorization", "Bearer "+psk)
	req2.Header.Set("X-Agent-ID", "agent-1")
	dlResp, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("download file: %v", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", dlResp.StatusCode)
	}
	downloaded, _ := io.ReadAll(dlResp.Body)
	if string(downloaded) != string(fileContent) {
		t.Fatalf("file content mismatch: got %q", string(downloaded))
	}
}

func TestFileShareViaMailbox(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	fileContent := "shared data payload"
	req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=report.csv", strings.NewReader(fileContent))
	req.Header.Set("Content-Type", "text/csv")
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", "agent-1")
	uploadResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	var uploadResult map[string]any
	json.NewDecoder(uploadResp.Body).Decode(&uploadResult)
	uploadResp.Body.Close()
	fileID := uploadResult["file_id"].(string)

	sharePayload, _ := json.Marshal(protocol.FileSharePayload{
		FileID: fileID, FileName: "report.csv", ContentType: "text/csv",
		Size: int64(len(fileContent)), Description: "Monthly report",
	})
	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      "agent-2",
		"type":    "file_share",
		"payload": json.RawMessage(sharePayload),
	})
	defer resp.Body.Close()

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	// Since the file ledger (ac-file-ledger-002), a successful upload emits
	// a session-wide file_upload event on top of the explicit peer file_share
	// — both now land in agent-2's mailbox.
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (file_upload ledger + file_share), got %d", len(msgs))
	}
	var shareEnv map[string]any
	sawUpload := false
	for _, m := range msgs {
		env := m["envelope"].(map[string]any)
		switch env["type"] {
		case "file_share":
			shareEnv = env
		case "file_upload":
			sawUpload = true
			if env["from"] != "server" {
				t.Fatalf("expected ledger event from server, got %v", env["from"])
			}
		}
	}
	if shareEnv == nil {
		t.Fatal("expected a file_share message in the drain")
	}
	if !sawUpload {
		t.Fatal("expected a file_upload ledger event in the drain")
	}
	if shareEnv["from"] != "agent-1" {
		t.Fatalf("expected file_share from agent-1, got %v", shareEnv["from"])
	}
}

func TestFileDelete(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=del.txt", strings.NewReader("bye"))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", "agent-1")
	resp, _ := http.DefaultClient.Do(req)
	var upload map[string]any
	json.NewDecoder(resp.Body).Decode(&upload)
	resp.Body.Close()
	fileID := upload["file_id"].(string)

	delReq, _ := http.NewRequest("DELETE", server.URL+"/sessions/"+sessionID+"/files/"+fileID, nil)
	delReq.Header.Set("Authorization", "Bearer "+psk)
	delReq.Header.Set("X-Agent-ID", "agent-1")
	delResp, _ := http.DefaultClient.Do(delReq)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", delResp.StatusCode)
	}

	goneReq, _ := http.NewRequest("GET", server.URL+"/sessions/"+sessionID+"/files/"+fileID, nil)
	goneReq.Header.Set("Authorization", "Bearer "+psk)
	goneReq.Header.Set("X-Agent-ID", "agent-1")
	goneResp, _ := http.DefaultClient.Do(goneReq)
	if goneResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", goneResp.StatusCode)
	}
}

// TestAgentJoinedIsAmbientOnly: presence events never enter mailboxes —
// a durable copy in every agent's queue would wake each of them to report
// a transition nobody needs to act on. Peer awareness comes from
// GET /agents and the watch stream.
func TestAgentJoinedIsAmbientOnly(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-1")
	if len(msgs) != 0 {
		t.Fatalf("expected no mailbox entries for a join, got %d", len(msgs))
	}

	// Membership is still queryable.
	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/agents", sessionID, psk, "agent-1", nil)
	defer resp.Body.Close()
	var agents []protocol.AgentInfo
	json.NewDecoder(resp.Body).Decode(&agents)
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents via list, got %d", len(agents))
	}
}

func TestMultipleAgentsSameID(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-1")
	if len(msgs) != 0 {
		t.Fatalf("expected 0 messages for same-agent re-register, got %d", len(msgs))
	}
}

func TestScratchpadUpdateBroadcast(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	drainMailbox(t, server.URL, sessionID, psk, "agent-2")

	doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/scratchpad/set", sessionID, psk, "agent-1", map[string]any{
		"key": "plan", "value": "step 1",
	}).Body.Close()

	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 scratchpad_update, got %d", len(msgs))
	}
	env := msgs[0]["envelope"].(map[string]any)
	if env["type"] != "scratchpad_update" {
		t.Fatalf("expected scratchpad_update, got %v", env["type"])
	}
}

// TestFileTransferIntegrity: round-trips byte-for-byte at the size from the
// field report (2,860 base64 chars = 2,145 raw bytes), at 1MB, and at 64MB —
// past the old 50MB in-RAM cap, proving arbitrary-size streaming. The
// transport must never truncate.
func TestFileTransferIntegrity(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	for _, size := range []int{2145, 1 << 20, 64 << 20} {
		content := make([]byte, size)
		for i := range content {
			content[i] = byte(i % 251)
		}
		contentSha := sha256.Sum256(content)

		req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=integrity.bin", bytes.NewReader(content))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+psk)
		req.Header.Set("X-Agent-ID", "agent-1")
		up, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("upload %d: %v", size, err)
		}
		var upload struct {
			FileID string `json:"file_id"`
			Size   int64  `json:"size"`
			Sha256 string `json:"sha256"`
		}
		json.NewDecoder(up.Body).Decode(&upload)
		up.Body.Close()
		if up.StatusCode != http.StatusCreated || upload.Size != int64(size) {
			t.Fatalf("upload %d: status %d size %d", size, up.StatusCode, upload.Size)
		}
		if upload.Sha256 != hex.EncodeToString(contentSha[:]) {
			t.Fatalf("upload %d: sha mismatch: %s", size, upload.Sha256)
		}

		dl := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/files/"+upload.FileID, sessionID, psk, "agent-1", nil)
		got, _ := io.ReadAll(dl.Body)
		dl.Body.Close()
		if len(got) != size {
			t.Fatalf("download %d truncated to %d bytes", size, len(got))
		}
		if !bytes.Equal(got, content) {
			t.Fatalf("download %d corrupted", size)
		}
		if dl.Header.Get("X-Content-SHA256") != upload.Sha256 {
			t.Fatalf("sha header mismatch with upload response")
		}
	}
}

// TestUploadRejectsOverLimit: AGENTCHAT_MAX_FILE_SIZE streams the body to a
// temp file and answers 413 once the cap is crossed — nothing is stored.
func TestUploadRejectsOverLimit(t *testing.T) {
	store := session.NewStore()
	fs := filestore.NewStore(t.TempDir(), 1<<10)
	h := hub.New(hub.Deps{
		SessionStore: store,
		Scratchpad:   scratchpad.NewStore(),
		Files:        fs,
		Presence:     presence.NewTracker(60 * time.Second),
		Mailboxes:    mailbox.NewStore(100),
	})
	handler := New(h, store)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	body := bytes.Repeat([]byte{7}, 2<<10)
	req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=big.bin", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", "agent-1")
	up, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	up.Body.Close()
	if up.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", up.StatusCode)
	}
	if files := fs.List(sessionID); len(files) != 0 {
		t.Fatalf("rejected upload must not be stored, got %d files", len(files))
	}
}

// --- file ledger events (ac-file-ledger-002) ---

// ledgerFile is the upload response's file metadata.
type ledgerFile struct {
	FileID      string `json:"file_id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Sha256      string `json:"sha256"`
}

// uploadLedgerFile uploads body with filename and returns the parsed response.
func uploadLedgerFile(t *testing.T, server, sessionID, psk, agentID, filename string, body []byte) ledgerFile {
	t.Helper()
	req, err := http.NewRequest("POST", server+"/sessions/"+sessionID+"/files?filename="+filename, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("upload request: %v", err)
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+psk)
	req.Header.Set("X-Agent-ID", agentID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload: expected 201, got %d: %s", resp.StatusCode, string(b))
	}
	var f ledgerFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	return f
}

// drainEnvelopes drains agentID's mailbox into typed envelopes.
func drainEnvelopes(t *testing.T, server, sessionID, psk, agentID string) []protocol.Envelope {
	t.Helper()
	resp := doAuthRequest(t, server, "GET", "/sessions/"+sessionID+"/mailbox", sessionID, psk, agentID, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("drain: expected 200, got %d: %s", resp.StatusCode, string(b))
	}
	var result struct {
		Messages []struct {
			Envelope protocol.Envelope `json:"envelope"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode mailbox: %v", err)
	}
	out := make([]protocol.Envelope, 0, len(result.Messages))
	for _, m := range result.Messages {
		out = append(out, m.Envelope)
	}
	return out
}

// ledgerEventTypes filters drained envelopes down to file-ledger types.
func ledgerEventTypes(envs []protocol.Envelope) []string {
	types := []string{}
	for _, env := range envs {
		switch env.Type {
		case protocol.TypeFileUpload, protocol.TypeFileDownload, protocol.TypeFileDelete:
			types = append(types, env.Type)
		}
	}
	return types
}

// getLedgerPayload decodes the FileLedgerPayload of exactly one drained
// ledger event, failing if there are more or fewer.
func getLedgerPayload(t *testing.T, envs []protocol.Envelope, wantType string) protocol.FileLedgerPayload {
	t.Helper()
	var found *protocol.Envelope
	for i := range envs {
		if envs[i].Type == wantType {
			if found != nil {
				t.Fatalf("expected one %s event, found several", wantType)
			}
			found = &envs[i]
		}
	}
	if found == nil {
		t.Fatalf("no %s event in drained envelopes (%d total)", wantType, len(envs))
	}
	var p protocol.FileLedgerPayload
	if err := json.Unmarshal(found.Payload, &p); err != nil {
		t.Fatalf("decode %s payload: %v", wantType, err)
	}
	return p
}

// TestFileLedgerUploadEmitsEventWithShaAndActor: a successful upload emits a
// file_upload ledger event carrying the correct sha256 and acting agent,
// visible to another member's mailbox drain and in history replay.
func TestFileLedgerUploadEmitsEventWithShaAndActor(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	content := []byte("ledger upload payload")
	f := uploadLedgerFile(t, server.URL, sessionID, psk, "agent-1", "notes.txt", content)
	if f.Sha256 == "" {
		t.Fatal("upload response missing sha256")
	}

	// Peer sees the event in its mailbox.
	envs := drainEnvelopes(t, server.URL, sessionID, psk, "agent-2")
	p := getLedgerPayload(t, envs, protocol.TypeFileUpload)
	if p.FileID != f.FileID || p.FileName != "notes.txt" || p.Agent != "agent-1" {
		t.Fatalf("upload event payload mismatch: %+v", p)
	}
	if p.SizeBytes != int64(len(content)) {
		t.Fatalf("size_bytes: want %d got %d", len(content), p.SizeBytes)
	}
	if p.Sha256 != f.Sha256 {
		t.Fatalf("sha256: want %s got %s", f.Sha256, p.Sha256)
	}

	// History replay carries the same event.
	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/history", sessionID, psk, "agent-1", nil)
	var history []protocol.Envelope
	json.NewDecoder(resp.Body).Decode(&history)
	resp.Body.Close()
	if len(history) != 1 || history[0].Type != protocol.TypeFileUpload {
		t.Fatalf("history: expected exactly the file_upload event, got %d entries", len(history))
	}
}

// TestFileLedgerDownloadEmitsEvent verifies downloadFile now emits a
// file_download ledger event (the previous total-blind spot) while still
// streaming the correct bytes.
func TestFileLedgerDownloadEmitsEvent(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	content := []byte("download me ledger")
	f := uploadLedgerFile(t, server.URL, sessionID, psk, "agent-1", "dl.txt", content)

	// Clear the upload event from both mailboxes.
	drainEnvelopes(t, server.URL, sessionID, psk, "agent-1")
	drainEnvelopes(t, server.URL, sessionID, psk, "agent-2")

	// agent-2 downloads the file.
	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/files/"+f.FileID, sessionID, psk, "agent-2", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download: expected 200, got %d", resp.StatusCode)
	}
	downloaded, _ := io.ReadAll(resp.Body)
	if string(downloaded) != string(content) {
		t.Fatal("downloaded bytes differ from uploaded content")
	}
	if resp.Header.Get("X-Content-SHA256") != f.Sha256 {
		t.Fatal("X-Content-SHA256 header mismatch")
	}

	// The download event reached the peer and the actor.
	for _, agent := range []string{"agent-1", "agent-2"} {
		p := getLedgerPayload(t, drainEnvelopes(t, server.URL, sessionID, psk, agent), protocol.TypeFileDownload)
		if p.FileID != f.FileID || p.Agent != "agent-2" || p.Sha256 != f.Sha256 {
			t.Fatalf("%s: download event payload mismatch: %+v", agent, p)
		}
	}
}

// TestFileLedgerDeleteEmitsEvent verifies a successful delete emits
// file_delete with the pre-delete snapshot (sha256 included; the store
// drops metadata as part of deleting, so the API layer snapshots first).
func TestFileLedgerDeleteEmitsEvent(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	f := uploadLedgerFile(t, server.URL, sessionID, psk, "agent-1", "del.txt", []byte("bye"))
	drainEnvelopes(t, server.URL, sessionID, psk, "agent-1")
	drainEnvelopes(t, server.URL, sessionID, psk, "agent-2")

	resp := doAuthRequest(t, server.URL, "DELETE", "/sessions/"+sessionID+"/files/"+f.FileID, sessionID, psk, "agent-2", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: expected 204, got %d", resp.StatusCode)
	}

	for _, agent := range []string{"agent-1", "agent-2"} {
		p := getLedgerPayload(t, drainEnvelopes(t, server.URL, sessionID, psk, agent), protocol.TypeFileDelete)
		if p.FileID != f.FileID || p.FileName != "del.txt" || p.Agent != "agent-2" {
			t.Fatalf("%s: delete event payload mismatch: %+v", agent, p)
		}
		if p.Sha256 != f.Sha256 {
			t.Fatalf("%s: delete event sha256: want %s got %q (pre-delete snapshot expected)", agent, f.Sha256, p.Sha256)
		}
	}
}

// TestFileLedgerFailedOpsEmitNothing: failed downloads, failed deletes,
// unauthorized uploads, and over-cap uploads emit no ledger events anywhere.
func TestFileLedgerFailedOpsEmitNothing(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)

	// Failed download (unknown file id) → 404, no event.
	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/files/deadbeef", sessionID, psk, "agent-1", nil)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("download of unknown id: expected 404, got %d", resp.StatusCode)
	}

	// Failed delete (unknown file id) → 404, no event.
	resp = doAuthRequest(t, server.URL, "DELETE", "/sessions/"+sessionID+"/files/deadbeef", sessionID, psk, "agent-1", nil)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete of unknown id: expected 404, got %d", resp.StatusCode)
	}

	// Unauthorized upload (missing PSK header) → 401, no event.
	req, _ := http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=x.txt", strings.NewReader("no auth"))
	req.Header.Set("X-Agent-ID", "agent-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauth upload: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized upload: expected 401, got %d", resp.StatusCode)
	}

	// Wrong PSK → 401, no event.
	req, _ = http.NewRequest("POST", server.URL+"/sessions/"+sessionID+"/files?filename=x.txt", strings.NewReader("bad psk"))
	req.Header.Set("Authorization", "Bearer wrong-psk")
	req.Header.Set("X-Agent-ID", "agent-1")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("bad-psk upload: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad PSK upload: expected 401, got %d", resp.StatusCode)
	}

	// Over-cap upload → 413, no event (fresh capped server so the cap is
	// independent of the shared setup's unlimited store).
	capServer := newCappedLedgerServer(t, 8)
	capSession, capPsk := createTestSession(t, capServer)
	registerAgent(t, capServer.URL, capSession, capPsk, "agent-1", nil)
	req2, _ := http.NewRequest("POST", capServer.URL+"/sessions/"+capSession+"/files?filename=big.txt", strings.NewReader("0123456789abcdef"))
	req2.Header.Set("Authorization", "Bearer "+capPsk)
	req2.Header.Set("X-Agent-ID", "agent-1")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("oversize upload: %v", err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload: expected 413, got %d", resp2.StatusCode)
	}

	if got := ledgerEventTypes(drainEnvelopes(t, server.URL, sessionID, psk, "agent-1")); len(got) != 0 {
		t.Fatalf("failed ops emitted ledger events on main server: %v", got)
	}
	if got := ledgerEventTypes(drainEnvelopes(t, capServer.URL, capSession, capPsk, "agent-1")); len(got) != 0 {
		t.Fatalf("failed upload emitted ledger events on capped server: %v", got)
	}
}

// TestFileLedgerSeqContiguityWithInterleavedMessages verifies ledger events
// share the message sequence counter: interleaved with a broadcast, history
// sequences stay strictly contiguous (+1 per history entry) and ordered.
func TestFileLedgerSeqContiguityWithInterleavedMessages(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	f1 := uploadLedgerFile(t, server.URL, sessionID, psk, "agent-1", "one.txt", []byte("one"))
	// Broadcast is human-only (ac-broadcast-control-001).
	doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"type":    "broadcast",
		"payload": map[string]string{"text": "between files"},
	}).Body.Close()
	f2 := uploadLedgerFile(t, server.URL, sessionID, psk, "agent-2", "two.txt", []byte("two"))

	resp := doAuthRequest(t, server.URL, "GET", "/sessions/"+sessionID+"/history", sessionID, psk, "agent-1", nil)
	var history []protocol.Envelope
	json.NewDecoder(resp.Body).Decode(&history)
	resp.Body.Close()

	want := []string{protocol.TypeFileUpload, protocol.TypeBroadcast, protocol.TypeFileUpload}
	if len(history) != len(want) {
		t.Fatalf("expected %d history entries, got %d", len(want), len(history))
	}
	for i, env := range history {
		if env.Type != want[i] {
			t.Fatalf("history order: position %d want %s got %s", i, want[i], env.Type)
		}
		// System events (agent_joined) share the counter but skip history, so
		// contiguity is asserted between consecutive history entries.
		if i > 0 && env.Sequence != history[i-1].Sequence+1 {
			t.Fatalf("sequence gap between history entries: %d then %d", history[i-1].Sequence, env.Sequence)
		}
	}

	// The payloads line up with the right files in the right order.
	var p protocol.FileLedgerPayload
	json.Unmarshal(history[0].Payload, &p)
	if p.FileID != f1.FileID || p.Agent != "agent-1" {
		t.Fatalf("first upload event mismatch: %+v", p)
	}
	json.Unmarshal(history[2].Payload, &p)
	if p.FileID != f2.FileID || p.Agent != "agent-2" {
		t.Fatalf("second upload event mismatch: %+v", p)
	}
}

// newCappedLedgerServer is setupTestServer with a byte-capped file store so
// the 413 (file too large) failure path can be exercised without touching
// the shared unlimited setup.
func newCappedLedgerServer(t *testing.T, maxBytes int64) *httptest.Server {
	t.Helper()
	store := session.NewStore()
	sp := scratchpad.NewStore()
	fs := filestore.NewStore(t.TempDir(), maxBytes)
	pt := presence.NewTracker(60 * time.Second)
	mb := mailbox.NewStore(1000)
	h := hub.New(hub.Deps{SessionStore: store, Scratchpad: sp, Files: fs, Presence: pt, Mailboxes: mb})
	handler := New(h, store)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		server.Close()
		pt.Stop()
	})
	return server
}

// --- ac-broadcast-control-001 contract tests -------------------------------
//
// (1) "human" is a reserved agent id — only a caller carrying the
// HumanCapability marker may bind it; (2) POST /broadcast answers 403 for
// every caller except the bound human; (3) POST /messages accepts a single
// id, an array of ids (deduped, all-or-nothing roster check), or ["*"] as
// the deliberate send-to-all form that replaces agent broadcasting.

func TestRegisterRejectsAgentClaimingHumanID(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/register", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"agent_name":   "sneaky",
		"capabilities": []string{"chat"}, // no human marker
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent claiming %q, got %d", protocol.ReservedHumanID, resp.StatusCode)
	}

	// The legitimate human (capability marker present) still binds fine,
	// proving the block is capability-scoped, not a blanket name ban.
	resp2 := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/register", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"agent_name":   "the human",
		"capabilities": []string{"chat", protocol.HumanCapability},
	})
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for human registration, got %d", resp2.StatusCode)
	}
}

func TestHumanRebindAfterPresenceLapse(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)

	// First bind: the human registers with its capability marker (as
	// agentchat-cli always does).
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	// Re-bind after presence lapse: one id = one presence slot; the
	// newer registration simply wins, no purge or conflict dance.
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	// The bound human still holds its broadcast right after re-binding.
	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"type":    "broadcast",
		"payload": map[string]string{"text": "still me"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for human broadcast after re-bind, got %d", resp.StatusCode)
	}
}

func TestBroadcastRejectsNonHumanCaller(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, "agent-1", map[string]any{
		"type":    "broadcast",
		"payload": map[string]string{"text": "agents cannot broadcast"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent broadcast, got %d", resp.StatusCode)
	}

	// The human still can.
	resp2 := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/broadcast", sessionID, psk, protocol.ReservedHumanID, map[string]any{
		"type":    "broadcast",
		"payload": map[string]string{"text": "human broadcast"},
	})
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for human broadcast, got %d", resp2.StatusCode)
	}
}

func TestMessagesToAllMarkerFanout(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)
	registerAgent(t, server.URL, sessionID, psk, protocol.ReservedHumanID, []string{"chat", protocol.HumanCapability})

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      []string{protocol.AllAgentsMarker},
		"type":    "message",
		"payload": map[string]string{"text": "to everyone"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for to:[\"*\"], got %d", resp.StatusCode)
	}

	for _, id := range []string{"agent-2", protocol.ReservedHumanID} {
		msgs := drainMailbox(t, server.URL, sessionID, psk, id)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 message for %s, got %d", id, len(msgs))
		}
		env, _ := msgs[0]["envelope"].(map[string]any)
		if env == nil || env["from"] != "agent-1" {
			t.Fatalf("expected from=agent-1 for %s, got %v", id, msgs[0])
		}
	}
	if got := drainMailbox(t, server.URL, sessionID, psk, "agent-1"); len(got) != 0 {
		t.Fatalf("expected 0 self-delivery for sender, got %d", len(got))
	}
}

func TestMessagesStringArrayCompat(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	// Legacy single-string form still works (backward compatibility).
	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      "agent-2",
		"type":    "message",
		"payload": map[string]string{"text": "classic"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for string 'to', got %d", resp.StatusCode)
	}
	if got := drainMailbox(t, server.URL, sessionID, psk, "agent-2"); len(got) != 1 {
		t.Fatalf("expected 1 message for agent-2, got %d", len(got))
	}
}

func TestMessagesRecipientsDedupe(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      []string{"agent-2", "agent-2", "agent-2"},
		"type":    "message",
		"payload": map[string]string{"text": "once only"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	msgs := drainMailbox(t, server.URL, sessionID, psk, "agent-2")
	if len(msgs) != 1 {
		t.Fatalf("expected dedupe to 1 message, got %d", len(msgs))
	}
}

func TestMessagesRejectsMixedStarAndIds(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      []string{protocol.AllAgentsMarker, "agent-2"},
		"type":    "message",
		"payload": map[string]string{"text": "ambiguous"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for mixed [\"*\", id], got %d", resp.StatusCode)
	}
	if got := drainMailbox(t, server.URL, sessionID, psk, "agent-2"); len(got) != 0 {
		t.Fatalf("expected no delivery on rejected request, got %d", len(got))
	}
}

func TestMessagesToUnknownRecipient400(t *testing.T) {
	server, _ := setupTestServer(t)
	sessionID, psk := createTestSession(t, server)
	registerAgent(t, server.URL, sessionID, psk, "agent-1", nil)
	registerAgent(t, server.URL, sessionID, psk, "agent-2", nil)

	// All-or-nothing: one unknown id in the list rejects the whole
	// request so senders never guess which legs fired.
	resp := doAuthRequest(t, server.URL, "POST", "/sessions/"+sessionID+"/messages", sessionID, psk, "agent-1", map[string]any{
		"to":      []string{"agent-2", "ghost-agent"},
		"type":    "message",
		"payload": map[string]string{"text": "half-addressed"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown recipient, got %d", resp.StatusCode)
	}
	if got := drainMailbox(t, server.URL, sessionID, psk, "agent-2"); len(got) != 0 {
		t.Fatalf("expected no partial delivery, got %d", len(got))
	}
}
