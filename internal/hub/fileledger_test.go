package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/protocol"
)

// drainLedger drains agentID's mailbox and returns the delivered envelopes.
func drainLedger(t *testing.T, h *Hub, sessionID, agentID string) []protocol.Envelope {
	t.Helper()
	entries := h.mailboxes.Drain(sessionID + "/" + agentID)
	out := make([]protocol.Envelope, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Envelope)
	}
	return out
}

// TestFileLedgerUploadEvent verifies a successful upload emits a sequenced
// file_upload event with correct sha256 and actor, delivered to every
// member's mailbox (including the actor's) and recorded in history.
func TestFileLedgerUploadEvent(t *testing.T) {
	h, store, _ := newTestHub(t, 60*time.Second, 15*time.Second)
	sess := store.Create("ledger")
	h.Register(sess.ID, "agent-a", nil)
	h.Register(sess.ID, "agent-b", nil)

	f, err := h.StoreFile(sess.ID, "report.csv", "text/csv", "agent-a", strings.NewReader("hello ledger"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	h.RecordFileUpload(sess.ID, "agent-a", f)

	if f.Sha256 == "" {
		t.Fatal("store returned empty sha256")
	}

	// Actor's own mailbox: the ledger must reach the actor too.
	envs := drainLedger(t, h, sess.ID, "agent-a")
	if len(envs) != 1 {
		t.Fatalf("actor mailbox: expected 1 event, got %d", len(envs))
	}
	checkLedgerEvent(t, envs[0], protocol.TypeFileUpload, sess.ID, "agent-a", f.ID, "report.csv", "text/csv", f.Size, f.Sha256)

	// Peer mailbox: same event, same sequence.
	envsB := drainLedger(t, h, sess.ID, "agent-b")
	if len(envsB) != 1 || envsB[0].Sequence != envs[0].Sequence {
		t.Fatalf("peer mailbox: expected same single event, got %d", len(envsB))
	}

	// History: the event is replayable.
	history := h.GetHistory(sess.ID)
	if len(history) != 1 || history[0].Type != protocol.TypeFileUpload {
		t.Fatalf("history: expected the file_upload event, got %d entries", len(history))
	}
}

// TestFileLedgerDownloadEvent verifies a download emits file_download with
// the store's digest and the downloading agent as actor.
func TestFileLedgerDownloadEvent(t *testing.T) {
	h, store, _ := newTestHub(t, 60*time.Second, 15*time.Second)
	sess := store.Create("ledger")
	h.Register(sess.ID, "agent-a", nil)

	f, err := h.StoreFile(sess.ID, "blob.bin", "application/octet-stream", "agent-a", strings.NewReader("0123456789"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	h.RecordFileDownload(sess.ID, "agent-b", f)

	envs := drainLedger(t, h, sess.ID, "agent-a")
	if len(envs) != 1 {
		t.Fatalf("expected 1 event in mailbox, got %d", len(envs))
	}
	checkLedgerEvent(t, envs[0], protocol.TypeFileDownload, sess.ID, "agent-b", f.ID, "blob.bin", "application/octet-stream", f.Size, f.Sha256)
}

// TestFileLedgerDeleteEvent verifies a delete emits file_delete carrying the
// pre-delete metadata snapshot (actor, id, name, size; sha256 present here
// because the API layer snapshots before removal).
func TestFileLedgerDeleteEvent(t *testing.T) {
	h, store, _ := newTestHub(t, 60*time.Second, 15*time.Second)
	sess := store.Create("ledger")
	h.Register(sess.ID, "agent-a", nil)
	h.Register(sess.ID, "agent-b", nil)

	f, err := h.StoreFile(sess.ID, "gone.txt", "text/plain", "agent-a", strings.NewReader("delete me"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if !h.DeleteFile(sess.ID, f.ID) {
		t.Fatal("delete failed")
	}
	h.RecordFileDelete(sess.ID, "agent-b", f)

	envs := drainLedger(t, h, sess.ID, "agent-b")
	if len(envs) != 1 {
		t.Fatalf("expected 1 event in actor mailbox, got %d", len(envs))
	}
	checkLedgerEvent(t, envs[0], protocol.TypeFileDelete, sess.ID, "agent-b", f.ID, "gone.txt", "text/plain", f.Size, f.Sha256)
}

// TestFileLedgerSeqContiguityWithMessages verifies ledger events share the
// message sequence counter with no gaps: interleaved messages and file ops
// produce strictly contiguous sequence numbers in history, and every ledger
// event reaches both members' mailboxes exactly once.
func TestFileLedgerSeqContiguityWithMessages(t *testing.T) {
	h, store, _ := newTestHub(t, 60*time.Second, 15*time.Second)
	sess := store.Create("ledger")
	h.Register(sess.ID, "agent-a", nil)
	h.Register(sess.ID, "agent-b", nil)

	payload, _ := json.Marshal(map[string]string{"text": "between files"})
	f1, err := h.StoreFile(sess.ID, "one.txt", "text/plain", "agent-a", strings.NewReader("one"))
	if err != nil {
		t.Fatalf("store 1: %v", err)
	}
	if err := h.SendMessage(sess.ID, "agent-a", "agent-b", "message", payload); err != nil {
		t.Fatalf("send 1: %v", err)
	}
	h.RecordFileUpload(sess.ID, "agent-a", f1)
	f2, err := h.StoreFile(sess.ID, "two.txt", "text/plain", "agent-b", strings.NewReader("two"))
	if err != nil {
		t.Fatalf("store 2: %v", err)
	}
	h.RecordFileUpload(sess.ID, "agent-b", f2)
	if err := h.SendMessage(sess.ID, "agent-b", "agent-a", "message", payload); err != nil {
		t.Fatalf("send 2: %v", err)
	}

	history := h.GetHistory(sess.ID)
	if len(history) != 4 {
		t.Fatalf("expected 4 history entries (2 messages + 2 ledger events), got %d", len(history))
	}
	// agent_joined events share the sequence counter but skip history, so
	// contiguity is asserted between consecutive history entries.
	last := int64(0)
	types := make([]string, 0, len(history))
	for _, env := range history {
		if last > 0 && env.Sequence != last+1 {
			t.Fatalf("sequence gap: expected %d, got %d (types so far: %v)", last+1, env.Sequence, types)
		}
		last = env.Sequence
		types = append(types, env.Type)
	}
	want := []string{protocol.TypeMessage, protocol.TypeFileUpload, protocol.TypeFileUpload, protocol.TypeMessage}
	for i, wt := range want {
		if types[i] != wt {
			t.Fatalf("history order: position %d want %s got %s (all: %v)", i, wt, types[i], types)
		}
	}

	for _, agent := range []string{"agent-a", "agent-b"} {
		envs := drainLedger(t, h, sess.ID, agent)
		ledger := 0
		for _, env := range envs {
			switch env.Type {
			case protocol.TypeFileUpload, protocol.TypeFileDownload, protocol.TypeFileDelete:
				ledger++
			}
		}
		if ledger != 2 {
			t.Fatalf("%s: expected 2 ledger events in mailbox, got %d", agent, ledger)
		}
	}
}

// TestFileLedgerFailedOpsEmitNothing verifies the nil-metadata guard: no
// snapshot means no event, so a failed operation can never emit.
func TestFileLedgerFailedOpsEmitNothing(t *testing.T) {
	h, store, _ := newTestHub(t, 60*time.Second, 15*time.Second)
	sess := store.Create("ledger")
	h.Register(sess.ID, "agent-a", nil)

	h.RecordFileUpload(sess.ID, "agent-a", nil)
	h.RecordFileDownload(sess.ID, "agent-a", nil)
	h.RecordFileDelete(sess.ID, "agent-a", nil)

	if envs := drainLedger(t, h, sess.ID, "agent-a"); len(envs) != 0 {
		t.Fatalf("nil metadata emitted %d events, want 0", len(envs))
	}
	if history := h.GetHistory(sess.ID); len(history) != 0 {
		t.Fatalf("nil metadata recorded %d history entries, want 0", len(history))
	}
}

// checkLedgerEvent asserts one envelope is a well-formed ledger event with
// the expected metadata.
func checkLedgerEvent(t *testing.T, env protocol.Envelope, wantType, sessionID, actor, fileID, fileName, contentType string, size int64, sha string) {
	t.Helper()
	if env.Type != wantType {
		t.Fatalf("type: want %s got %s", wantType, env.Type)
	}
	if env.From != "server" || env.To != "*" {
		t.Fatalf("route: want from=server to=*, got from=%q to=%q", env.From, env.To)
	}
	if env.SessionID != sessionID {
		t.Fatalf("session: want %s got %s", sessionID, env.SessionID)
	}
	if env.Sequence <= 0 {
		t.Fatalf("sequence not assigned: %d", env.Sequence)
	}
	var p protocol.FileLedgerPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		t.Fatalf("payload decode: %v", err)
	}
	if p.FileID != fileID || p.FileName != fileName || p.ContentType != contentType {
		t.Fatalf("payload identity: got %+v, want id=%s name=%s ct=%s", p, fileID, fileName, contentType)
	}
	if p.SizeBytes != size {
		t.Fatalf("size_bytes: want %d got %d", size, p.SizeBytes)
	}
	if p.Agent != actor {
		t.Fatalf("actor: want %s got %s", actor, p.Agent)
	}
	if p.Sha256 != sha {
		t.Fatalf("sha256: want %s got %q", sha, p.Sha256)
	}
}
