package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/protocol"
)

// transcriptRecord is one JSONL line of the -transcript file. Seq is the
// hub-assigned session sequence carried by the envelope for received events;
// it is 0 for lines the CLI writes for its own sends, because the server
// assigns the sequence only after accepting — the CLI's own echo arrives
// later on the watch stream as a normal "in" line carrying that number.
// Gaps in the "in" seq sequence are how hub fan-out drops become visible
// during transcript review.
type transcriptRecord struct {
	Direction string `json:"direction"`
	Seq       int64  `json:"seq"`
	Timestamp string `json:"timestamp"`
	From      string `json:"from"`
	To        string `json:"to"`
	Type      string `json:"type"`
	Text      string `json:"text"`
}

// transcriptWriter appends one JSON object per line to the transcript file.
// Append-only: an existing transcript is continued, never truncated or
// overwritten. Lines are written unbuffered so `tail -f` tracks a live
// session. Records are serialized across the watch and input goroutines,
// and write errors are logged and dropped — a transcript problem must never
// take down the watch loop.
type transcriptWriter struct {
	mu sync.Mutex
	f  *os.File
}

func openTranscript(path string) (*transcriptWriter, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create transcript directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open transcript file: %w", err)
	}
	return &transcriptWriter{f: f}, nil
}

// writeRecord marshals and appends one line. Nil receivers and closed
// writers are no-ops; I/O errors go to stderr and processing continues.
func (t *transcriptWriter) writeRecord(rec transcriptRecord) {
	if t == nil {
		return
	}
	data, err := json.Marshal(rec)
	if err != nil {
		logTranscriptError(fmt.Errorf("encode: %w", err))
		return
	}
	data = append(data, '\n')

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return
	}
	if _, err := t.f.Write(data); err != nil {
		logTranscriptError(err)
	}
}

// writeIn records an event received via the watch stream (history replay or
// live SSE) or the mailbox drain — everything hub-sequenced. Called from
// showEnvelope after its sequence dedupe, so reconnect replays are not
// double-recorded.
func (t *transcriptWriter) writeIn(env protocol.Envelope) {
	ts := env.Timestamp.Format(time.RFC3339)
	if env.Timestamp.IsZero() {
		ts = time.Now().UTC().Format(time.RFC3339)
	}
	text := fileLedgerText(env.Type, env.Payload)
	if text == "" {
		text = parsePayloadText(env.Payload)
	}
	t.writeRecord(transcriptRecord{
		Direction: "in",
		Seq:       env.Sequence,
		Timestamp: ts,
		From:      env.From,
		To:        env.To,
		Type:      env.Type,
		Text:      text,
	})
}

// fileLedgerText renders file_upload / file_download / file_delete ledger
// payloads as one readable summary line for the transcript's text field.
// Returns "" for anything else so the generic payload rendering applies.
// Metadata only — blob bytes never appear in envelopes.
func fileLedgerText(envType string, payload json.RawMessage) string {
	switch envType {
	case protocol.TypeFileUpload, protocol.TypeFileDownload, protocol.TypeFileDelete:
		var p protocol.FileLedgerPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return ""
		}
		digest := ""
		if p.Sha256 != "" {
			sha := p.Sha256
			if len(sha) > 12 {
				sha = sha[:12] + "..."
			}
			digest = ", sha256:" + sha
		}
		return fmt.Sprintf("%s (%s, %d bytes%s) by %s [file_id %s]",
			p.FileName, p.ContentType, p.SizeBytes, digest, p.Agent, p.FileID)
	default:
		return ""
	}
}

// writeOut records a message this CLI sent, called only after the server
// accepted the send.
func (t *transcriptWriter) writeOut(from, to, msgType, text string) {
	t.writeRecord(transcriptRecord{
		Direction: "out",
		Seq:       0,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		From:      from,
		To:        to,
		Type:      msgType,
		Text:      text,
	})
}

// Close releases the transcript file. Safe on nil receivers and reusable
// after close (writes become no-ops).
func (t *transcriptWriter) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return nil
	}
	err := t.f.Close()
	t.f = nil
	return err
}

func logTranscriptError(err error) {
	fmt.Fprintf(os.Stderr, "transcript: write failed, continuing: %v\n", err)
}
