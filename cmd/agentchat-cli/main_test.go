package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/protocol"
)

func TestSSEParser(t *testing.T) {
	var p sseParser
	lines := []string{
		"retry: 3000", // advisory field: consumed, no frame
		"",
		": ping", // keepalive comment
		"",
		"event: connected",
		`data: {"session":"s1"}`,
		"",
		"event: message",
		`data: {"a":`,
		`data: 2}`, // multi-line data joins with \n per the SSE spec
		"",
		"event: message\r",
		"data: {\"crlf\":true}\r", // CRLF line endings
		"data:no-space",           // space after colon is optional
		"",
	}

	var frames []sseFrame
	for _, l := range lines {
		if f, ok := p.feed(l); ok {
			frames = append(frames, f)
		}
	}

	if len(frames) != 3 {
		t.Fatalf("expected 3 frames, got %d: %+v", len(frames), frames)
	}
	if frames[0].Event != "connected" || frames[0].Data != `{"session":"s1"}` {
		t.Fatalf("frame 0 wrong: %+v", frames[0])
	}
	if frames[1].Event != "message" || frames[1].Data != "{\"a\":\n2}" {
		t.Fatalf("frame 1 wrong: %+v", frames[1])
	}
	if frames[2].Event != "message" || frames[2].Data != "{\"crlf\":true}\nno-space" {
		t.Fatalf("frame 2 wrong: %q / %q", frames[2].Event, frames[2].Data)
	}
}

func TestTranscriptAppendNotTruncate(t *testing.T) {
	path := t.TempDir() + "/nested/dir/transcript.jsonl"

	tw, err := openTranscript(path)
	if err != nil {
		t.Fatalf("openTranscript: %v", err)
	}
	tw.writeOut("agentA", "*", "message", "first line")
	tw.Close()

	// Reopening an existing transcript must continue it, never overwrite.
	tw2, err := openTranscript(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	env := protocol.Envelope{
		Type:      protocol.TypeMessage,
		From:      "agentB",
		To:        "agentA",
		Payload:   json.RawMessage(`{"text":"second line"}`),
		Sequence:  7,
		Timestamp: time.Now().UTC(),
	}
	tw2.writeIn(env)
	tw2.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (append, not overwrite), got %d: %q", len(lines), string(data))
	}
	if !strings.Contains(lines[0], `"first line"`) {
		t.Fatalf("first line lost after reopen: %q", lines[0])
	}
}

func TestTranscriptRecordFields(t *testing.T) {
	path := t.TempDir() + "/t.jsonl"
	tw, err := openTranscript(path)
	if err != nil {
		t.Fatalf("openTranscript: %v", err)
	}
	defer tw.Close()

	ts := time.Now().UTC()
	env := protocol.Envelope{
		Type:      protocol.TypeTaskAssign,
		From:      "lead",
		To:        "worker",
		Payload:   json.RawMessage(`{"text":"do the thing"}`),
		Sequence:  42,
		Timestamp: ts,
	}
	tw.writeIn(env)
	tw.writeOut("human", "lead", "message", "outgoing")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}

	var in map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &in); err != nil {
		t.Fatalf("line 0 not valid JSON: %v", err)
	}
	if in["direction"] != "in" || in["seq"] != float64(42) || in["from"] != "lead" ||
		in["to"] != "worker" || in["type"] != "task_assign" || in["text"] != "do the thing" {
		t.Fatalf("in-record fields wrong: %v", in)
	}
	if _, err := time.Parse(time.RFC3339, in["timestamp"].(string)); err != nil {
		t.Fatalf("timestamp not RFC3339: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &out); err != nil {
		t.Fatalf("line 1 not valid JSON: %v", err)
	}
	if out["direction"] != "out" || out["from"] != "human" || out["to"] != "lead" ||
		out["type"] != "message" || out["text"] != "outgoing" {
		t.Fatalf("out-record fields wrong: %v", out)
	}
	if seq, ok := out["seq"]; ok && seq != float64(0) {
		t.Fatalf("out-record seq must be 0 (server assigns later), got %v", seq)
	}
}

func TestTranscriptNilAndClosedWriterSafe(t *testing.T) {
	// A nil writer (flag unset) must be a no-op everywhere...
	var nilW *transcriptWriter
	nilW.writeIn(protocol.Envelope{Type: protocol.TypeMessage})
	nilW.writeOut("a", "b", "message", "c")
	if err := nilW.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}

	// ...and a closed writer must log-and-continue, never panic: a
	// transcript failure must not kill the watch loop.
	path := t.TempDir() + "/t.jsonl"
	tw, err := openTranscript(path)
	if err != nil {
		t.Fatalf("openTranscript: %v", err)
	}
	tw.Close()
	tw.writeOut("a", "b", "message", "after close") // must not panic
}

func TestTranscriptOpenErrorIsClear(t *testing.T) {
	// A directory in place of the file must surface a clear open error,
	// not silently produce an empty transcript.
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/occupied.jsonl", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := openTranscript(dir + "/occupied.jsonl"); err == nil {
		t.Fatal("expected error opening a directory as transcript file")
	}
	// Parent directories of a missing file are created automatically.
	tw, err := openTranscript(dir + "/nested/dir/t.jsonl")
	if err != nil {
		t.Fatalf("nested path should be created: %v", err)
	}
	tw.Close()
}

// TestWatchdogForcesReconnectOnDeadStream: after a network change or
// wake-from-sleep the old TCP connection dies silently and the SSE read
// blocks forever — the watchdog must abandon it so watchLoop reconnects.
// Before this fix the CLI hung until the user exited and restarted.
func TestWatchdogForcesReconnectOnDeadStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/watch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		fmt.Fprint(w, "event: connected\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // then go silent forever
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &CLI{serverURL: srv.URL, sessionID: "s", psk: "p", client: &http.Client{Timeout: 5 * time.Second}, WatchdogTimeout: 150 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- c.watchSSE(make(chan struct{})) }()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "forcing reconnect") {
			t.Fatalf("expected watchdog reconnect error, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchSSE hung on a dead stream — watchdog did not fire")
	}
}

// TestWatchdogToleratesHealthyStream: a stream with keepalive traffic must
// never trip the watchdog, and quit must still end it promptly.
func TestWatchdogToleratesHealthyStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/watch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fl.Flush()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
				fmt.Fprint(w, ": ping\n\n")
				fl.Flush()
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &CLI{serverURL: srv.URL, sessionID: "s", psk: "p", client: &http.Client{Timeout: 5 * time.Second}, WatchdogTimeout: 250 * time.Millisecond}
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- c.watchSSE(quit) }()

	select {
	case err := <-done:
		t.Fatalf("healthy stream must stay up, got %v", err)
	case <-time.After(700 * time.Millisecond):
		// 14 keepalives, zero watchdog trips — good.
	}

	close(quit)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("quit should end the stream cleanly, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchSSE did not exit on quit")
	}
}

// --- file-ledger transcript rendering (ac-file-ledger-002) ---

// ledgerTestEnv builds a minimal CLI carrying a transcript writer over an
// in-memory buffer, mirroring the harness pattern of the transcript tests
// above.
type ledgerTestEnv struct {
	path string
	tw   *transcriptWriter
}

func newLedgerTestEnv(t *testing.T) *ledgerTestEnv {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	tw, err := openTranscript(path)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	t.Cleanup(func() { tw.Close() })
	return &ledgerTestEnv{tw: tw, path: path}
}

func ledgerEnvelope(seq int64, envType string, p protocol.FileLedgerPayload) protocol.Envelope {
	raw, _ := json.Marshal(p)
	return protocol.Envelope{
		Type:      envType,
		SessionID: "sess",
		From:      "server",
		To:        "*",
		Payload:   raw,
		Sequence:  seq,
		Timestamp: time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC),
	}
}

// TestTranscriptRendersFileLedgerEvents: upload/download/delete events land
// in the transcript as normal "in" records with a readable metadata line in
// the text field — no file contents, same record shape.
func TestTranscriptRendersFileLedgerEvents(t *testing.T) {
	env := newLedgerTestEnv(t)

	p := protocol.FileLedgerPayload{
		FileID: "abc123", FileName: "report.csv", ContentType: "text/csv",
		SizeBytes: 813, Sha256: "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b", Agent: "agentA",
	}
	env.tw.writeIn(ledgerEnvelope(43, protocol.TypeFileUpload, p))
	env.tw.writeIn(ledgerEnvelope(44, protocol.TypeFileDownload, p))
	env.tw.writeIn(ledgerEnvelope(45, protocol.TypeFileDelete, p))
	env.tw.Close()

	data, err := os.ReadFile(env.path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSONL lines, got %d", len(lines))
	}

	var recs []transcriptRecord
	for i, line := range lines {
		var r transcriptRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("line %d not valid JSON: %v", i, err)
		}
		recs = append(recs, r)
	}

	wantTypes := []string{protocol.TypeFileUpload, protocol.TypeFileDownload, protocol.TypeFileDelete}
	for i, r := range recs {
		if r.Direction != "in" || r.Seq != int64(43+i) || r.Type != wantTypes[i] {
			t.Fatalf("record %d shape: %+v", i, r)
		}
		if r.From != "server" || r.To != "*" {
			t.Fatalf("record %d route: %+v", i, r)
		}
	}

	for i, r := range recs {
		for _, want := range []string{"report.csv", "text/csv", "813 bytes", "agentA", "abc123"} {
			if !strings.Contains(r.Text, want) {
				t.Fatalf("record %d text %q missing %q", i, r.Text, want)
			}
		}
	}

	// Digest is truncated for readability but present.
	if !strings.Contains(recs[0].Text, "sha256:1a2b3c4d5e6f...") {
		t.Fatalf("record 0 text missing truncated digest: %q", recs[0].Text)
	}
}

// TestFileLedgerTextNonLedgerPassthrough: non-ledger events get no special
// rendering (empty string → generic payload path applies).
func TestFileLedgerTextNonLedgerPassthrough(t *testing.T) {
	raw, _ := json.Marshal(map[string]string{"text": "hi"})
	if got := fileLedgerText("message", raw); got != "" {
		t.Fatalf("message: want empty, got %q", got)
	}
	if got := fileLedgerText("agent_joined", nil); got != "" {
		t.Fatalf("agent_joined: want empty, got %q", got)
	}

	// Malformed payload on a ledger type degrades to "" (generic path),
	// never panics.
	if got := fileLedgerText(protocol.TypeFileUpload, json.RawMessage("{not json")); got != "" {
		t.Fatalf("malformed: want empty, got %q", got)
	}
}
