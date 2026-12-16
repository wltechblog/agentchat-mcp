package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/filestore"
	"github.com/wltechblog/agentchat-mcp/internal/mailbox"
	"github.com/wltechblog/agentchat-mcp/internal/presence"
	"github.com/wltechblog/agentchat-mcp/internal/protocol"
	"github.com/wltechblog/agentchat-mcp/internal/scratchpad"
	"github.com/wltechblog/agentchat-mcp/internal/session"
)

const maxHistory = 100

type Hub struct {
	mu            sync.RWMutex
	sessionStore  *session.Store
	scratchpad    *scratchpad.Store
	files         *filestore.Store
	presence      *presence.Tracker
	mailboxes     *mailbox.Store
	history       map[string][]protocol.Envelope
	maxHistory    int
	sweepInterval time.Duration
	seqNums       map[string]int64
	debugLog      bool
	notifier      Notifier
}

// Notifier receives every event envelope for fan-out to real-time watchers
// (the API layer's SSE hub). It must be non-blocking. The hub emits each
// event exactly once through this path — there is no second fan-out.
type Notifier func(sessionID string, env protocol.Envelope)

// SetNotifier wires the real-time fan-out. Call before serving traffic.
func (h *Hub) SetNotifier(n Notifier) { h.notifier = n }

func (h *Hub) notifyWatchers(sessionID string, env protocol.Envelope) {
	if h.notifier != nil {
		h.notifier(sessionID, env)
	}
}

type Option func(*Hub)

func WithMaxHistory(n int) Option {
	return func(h *Hub) { h.maxHistory = n }
}

func WithDebugLog(debug bool) Option {
	return func(h *Hub) { h.debugLog = debug }
}

// WithSweepInterval sets how often expired agents are detected. The default
// is 15s; tests use a much shorter interval.
func WithSweepInterval(d time.Duration) Option {
	return func(h *Hub) { h.sweepInterval = d }
}

// Deps bundles Hub's collaborators. Named fields exist because the previous
// six-argument positional constructor kept getting its stores swapped at
// call sites.
type Deps struct {
	SessionStore *session.Store
	Scratchpad   *scratchpad.Store
	Files        *filestore.Store
	Presence     *presence.Tracker
	Mailboxes    *mailbox.Store
}

func New(d Deps, opts ...Option) *Hub {
	h := &Hub{
		sessionStore:  d.SessionStore,
		scratchpad:    d.Scratchpad,
		files:         d.Files,
		presence:      d.Presence,
		mailboxes:     d.Mailboxes,
		history:       make(map[string][]protocol.Envelope),
		maxHistory:    maxHistory,
		sweepInterval: 15 * time.Second,
		seqNums:       make(map[string]int64),
	}
	for _, opt := range opts {
		opt(h)
	}

	h.presence.StartSweep(h.sweepInterval, func(sessionID, agentID string, capabilities []string) {
		h.onAgentWentOffline(sessionID, agentID, capabilities)
	}, func(sessionID, agentID string, capabilities []string) {
		// True departure: the agent has been offline past the presence
		// tracker's forget horizon. Announce it on the watch stream — never
		// in mailboxes — and reclaim its mailbox.
		h.emitAmbientEvent(sessionID, protocol.Envelope{
			Type:      protocol.TypeAgentLeft,
			SessionID: sessionID,
			From:      "server",
			To:        "*",
			Payload:   mustMarshal(protocol.AgentInfo{AgentID: agentID, Capabilities: capabilities, Online: false}),
			Timestamp: time.Now().UTC(),
		})
		h.mailboxes.DeleteBox(sessionID + "/" + agentID)
	})

	return h
}

// recordEnvelope assigns the next sequence number and appends the envelope to
// the session history atomically, so history order always matches sequence
// order. seqNums and history share h.mu; the counter must never be bumped
// without the lock (concurrent map writes are a fatal runtime error).
func (h *Hub) recordEnvelope(sessionID string, env *protocol.Envelope) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.seqNums[sessionID]++
	env.Sequence = h.seqNums[sessionID]
	h.history[sessionID] = append(h.history[sessionID], *env)
	if len(h.history[sessionID]) > h.maxHistory {
		h.history[sessionID] = h.history[sessionID][len(h.history[sessionID])-h.maxHistory:]
	}
}

// sequenceEnvelope assigns the next sequence number without recording the
// envelope in history. System events (joins, leaves, and scratchpad
// changes) share the message counter so clients can hold one high-water
// mark, but history stays a message catch-up log.
func (h *Hub) sequenceEnvelope(sessionID string, env *protocol.Envelope) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seqNums[sessionID]++
	env.Sequence = h.seqNums[sessionID]
}

// emitSystemEvent sequences a system event, delivers it to session mailboxes,
// and notifies real-time watchers — the single fan-out for actionable server
// events (scratchpad updates).
func (h *Hub) emitSystemEvent(sessionID string, env protocol.Envelope, excludeAgent string) {
	h.sequenceEnvelope(sessionID, &env)
	h.deliverToSessionMailboxes(sessionID, env, excludeAgent)
	h.notifyWatchers(sessionID, env)
}

// emitAmbientEvent sequences a purely observational event and notifies
// real-time watchers — it never enters mailboxes. Presence is ephemeral
// state, not mail: a durable copy in every agent's queue makes each agent
// wake and report transitions nobody needs to act on. Peer awareness comes
// from GetSessionAgents (list_agents); the watch stream carries live
// transitions for anyone actively watching.
func (h *Hub) emitAmbientEvent(sessionID string, env protocol.Envelope) {
	h.sequenceEnvelope(sessionID, &env)
	h.notifyWatchers(sessionID, env)
}

// emitFileLedgerEvent sequences a file-ledger event (file_upload,
// file_download, file_delete) through the full persist+notify path used for
// messages: history + sequence counter, every session member's mailbox
// (including the actor's — the actor may be stateless and needs the same
// audit trail as its peers), and the real-time watch stream. Unlike the
// ephemeral system/ambient events, the ledger is deliberately part of
// history so a late or reconnecting member replays every past file
// operation; metadata only, no wake-up semantics (the bridge filters it).
func (h *Hub) emitFileLedgerEvent(sessionID string, env protocol.Envelope) {
	h.recordEnvelope(sessionID, &env)
	h.deliverToSessionMailboxes(sessionID, env, "")
	h.notifyWatchers(sessionID, env)
}

func (h *Hub) Register(sessionID, agentID string, capabilities []string) bool {
	// Snapshot pre-Touch presence: known (in roster) but not live (past
	// TTL) = lapsed member whose heartbeat just landed. Must read BEFORE
	// Touch — Touch refreshes LastSeen, making IsPresent vacuously true.
	known := h.presence.WasPresent(sessionID, agentID)
	live := h.presence.IsPresent(sessionID, agentID)
	isNew := h.presence.Touch(sessionID, agentID, capabilities)

	// Re-announce: a known agent whose presence had lapsed past the TTL
	// just came back. Broadcast through the normal event fan-out (watchers
	// + mailboxes, sequenced) so peers see the roster heal immediately
	// instead of waiting for the next list_agents call. Without this, the
	// 30s/60s heartbeat-vs-TTL race makes every mid-turn agent look
	// offline to its peers between heartbeats. Steady-state heartbeats
	// (still live pre-Touch) and brand new joins announce via their own
	// paths — never here.
	if known && !live {
		slog.Info("agent re-announced presence", "session", sessionID, "agent", agentID)
		h.sessionStore.TouchActivity(sessionID, time.Now())
		h.emitAmbientEvent(sessionID, protocol.Envelope{
			Type:      protocol.TypeAgentReconnected,
			SessionID: sessionID,
			From:      "server",
			To:        "*",
			Payload:   mustMarshal(protocol.AgentInfo{AgentID: agentID, Capabilities: capabilities, Online: true}),
			Timestamp: time.Now().UTC(),
		})
	}

	if isNew {
		slog.Info("agent joined", "session", sessionID, "agent", agentID)
		h.sessionStore.TouchActivity(sessionID, time.Now())
		h.emitAmbientEvent(sessionID, protocol.Envelope{
			Type:      protocol.TypeAgentJoined,
			SessionID: sessionID,
			From:      "server",
			To:        "*",
			Payload:   mustMarshal(protocol.AgentInfo{AgentID: agentID, Capabilities: capabilities, Online: true}),
			Timestamp: time.Now().UTC(),
		})
	}

	return isNew
}

func (h *Hub) RefreshPresence(sessionID, agentID string) {
	h.presence.Touch(sessionID, agentID, nil)
	// Every authenticated request lands here via the auth middleware, so
	// this is the channel-activity signal the janitor sweeps on.
	h.sessionStore.TouchActivity(sessionID, time.Now())
}

// onAgentWentOffline runs when an agent lapses past the presence TTL. It is
// deliberately silent: going quiet is not leaving, and announcing it made
// every peer wake and report a transition that never mattered. The online
// flag flips in GetSessionAgents; agent_left is announced only on true
// departure (the forget horizon, see the onForget hook).
func (h *Hub) onAgentWentOffline(sessionID, agentID string, capabilities []string) {
	slog.Info("agent offline", "session", sessionID, "agent", agentID)

	// The agent's mailbox is intentionally kept: messages sent while it is
	// offline must still be there when it returns. The mailbox is only
	// reclaimed when the agent is forgotten entirely (see the onForget hook).
}

// PeekMailbox returns the number of queued entries for an agent WITHOUT
// consuming them — a non-destructive count for wake-up decisions.
func (h *Hub) PeekMailbox(sessionID, agentID string) int {
	h.presence.Touch(sessionID, agentID, nil)
	return h.mailboxes.Len(sessionID + "/" + agentID)
}

func (h *Hub) DrainMailbox(sessionID, agentID string) []mailbox.Entry {
	h.presence.Touch(sessionID, agentID, nil)
	return h.mailboxes.Drain(sessionID + "/" + agentID)
}

// DrainMailboxFiltered drains entries matching from/type; with wait > 0 it
// long-polls server-side until a match arrives or the wait elapses.
// Non-matching entries stay queued — a filtered wait never destroys mail it
// didn't want.
func (h *Hub) DrainMailboxFiltered(sessionID, agentID string, wait time.Duration, from, msgType string) []mailbox.Entry {
	h.presence.Touch(sessionID, agentID, nil)
	key := sessionID + "/" + agentID
	if wait <= 0 && from == "" && msgType == "" {
		return h.mailboxes.Drain(key)
	}
	return h.mailboxes.DrainMatchingWait(key, from, msgType, wait)
}

func (h *Hub) SendMessage(sessionID, from, to, msgType string, payload json.RawMessage) error {
	if to == "" {
		return fmt.Errorf("'to' is required")
	}
	// Known members are deliverable, online or not: the presence tracker
	// keeps an offline agent's mailbox (onAgentWentOffline's own comment
	// promises "messages sent while it is offline must still be there when
	// it returns"), so refusing the send contradicted the storage contract
	// and created the fixqueue incident class — task_assigns/replies 400
	// "offline" against a recipient that was alive and reachable. Only a
	// genuinely unknown recipient errors (typo, wrong channel).
	var known protocol.AgentInfo
	var found bool
	for _, a := range h.presence.GetAgents(sessionID) {
		if a.AgentID == to {
			known = a
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no agent %q in this channel — they may be in a different channel; call list_agents to see current members", to)
	}

	env := protocol.Envelope{
		Type:      msgType,
		SessionID: sessionID,
		From:      from,
		To:        to,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
	h.recordEnvelope(sessionID, &env)
	h.deliverToAgentMailbox(sessionID, to, env)
	h.notifyWatchers(sessionID, env)
	// Delivery surfacing: one log line per direct delivery with the exact
	// mailbox state the recipient will see — turns "did it land?" support
	// questions into a log grep. Queue count is AFTER this delivery, so 1
	// means this message is waiting for the recipient's next drain.
	if known.Online {
		slog.Info("direct message delivered", "session", sessionID, "from", from, "to", to,
			"type", msgType, "recipient_online", true, "recipient_queue", h.mailboxes.Len(sessionID+"/"+to))
	} else {
		// Recipient offline (TTL lapsed, e.g. mid-turn): the mailbox holds
		// the message until it returns. Surfaced, not silently queued.
		slog.Warn("direct message queued for offline recipient", "session", sessionID, "from", from, "to", to,
			"type", msgType, "recipient_queue", h.mailboxes.Len(sessionID+"/"+to))
	}
	return nil
}

func (h *Hub) Broadcast(sessionID, from, msgType string, payload json.RawMessage) int {
	env := protocol.Envelope{
		Type:      msgType,
		SessionID: sessionID,
		From:      from,
		To:        "*",
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
	h.recordEnvelope(sessionID, &env)
	n := h.deliverToSessionMailboxes(sessionID, env, from)
	h.notifyWatchers(sessionID, env)
	// Delivery surfacing: "sent" for a broadcast only means "accepted";
	// report how many mailboxes it actually landed in so a fan-out of 0
	// (no known members, e.g. during a roster gap) is diagnosable from
	// logs instead of being indistinguishable from success.
	slog.Info("broadcast delivered", "session", sessionID, "from", from, "type", msgType,
		"recipients", n)
	return n
}

func (h *Hub) deliverToAgentMailbox(sessionID, agentID string, env protocol.Envelope) {
	key := sessionID + "/" + agentID
	h.mailboxes.Deliver(key, env)
	if h.debugLog {
		slog.Info("delivered to mailbox", "agent", agentID, "type", env.Type)
	}
}

// deliverToSessionMailboxes fans the envelope out to every known session
// member's mailbox (except the sender) and returns the delivery count.
func (h *Hub) deliverToSessionMailboxes(sessionID string, env protocol.Envelope, excludeAgent string) int {
	agents := h.presence.GetAgents(sessionID)
	delivered := 0
	for _, a := range agents {
		if a.AgentID != excludeAgent {
			h.deliverToAgentMailbox(sessionID, a.AgentID, env)
			delivered++
		}
	}
	return delivered
}

func (h *Hub) ScratchpadSet(sessionID, agentID, key string, value json.RawMessage) (protocol.ScratchpadEntry, error) {
	if key == "" {
		return protocol.ScratchpadEntry{}, fmt.Errorf("key is required")
	}
	entry := h.scratchpad.Set(sessionID, key, value, agentID)

	h.emitSystemEvent(sessionID, protocol.Envelope{
		Type:      protocol.TypeScratchpadUpdate,
		SessionID: sessionID,
		From:      agentID,
		To:        "*",
		Payload:   mustMarshal(entry),
		Timestamp: time.Now().UTC(),
	}, agentID)

	return entry, nil
}

func (h *Hub) ScratchpadGet(sessionID, key string) (protocol.ScratchpadEntry, error) {
	entry, ok := h.scratchpad.Get(sessionID, key)
	if !ok {
		return protocol.ScratchpadEntry{}, fmt.Errorf("key not found: %s", key)
	}
	return entry, nil
}

func (h *Hub) ScratchpadDelete(sessionID, agentID, key string) error {
	if !h.scratchpad.Delete(sessionID, key) {
		return fmt.Errorf("key not found: %s", key)
	}
	h.emitSystemEvent(sessionID, protocol.Envelope{
		Type:      protocol.TypeScratchpadUpdate,
		SessionID: sessionID,
		From:      agentID,
		To:        "*",
		Payload:   mustMarshal(map[string]string{"key": key, "deleted": "true"}),
		Timestamp: time.Now().UTC(),
	}, agentID)
	return nil
}

func (h *Hub) ScratchpadList(sessionID string) []protocol.ScratchpadEntry {
	return h.scratchpad.List(sessionID)
}

func (h *Hub) GetFiles(sessionID string) []*filestore.File {
	return h.files.List(sessionID)
}

// StoreFile streams the upload body straight to disk — the hub never holds
// file bytes in memory.
func (h *Hub) StoreFile(sessionID, filename, contentType, uploadedBy string, r io.Reader) (*filestore.File, error) {
	return h.files.Store(sessionID, filename, contentType, uploadedBy, r)
}

func (h *Hub) GetFile(sessionID, fileID string) (*filestore.File, bool) {
	return h.files.Get(sessionID, fileID)
}

// OpenFile returns an open handle on the stored blob for streaming downloads.
func (h *Hub) OpenFile(sessionID, fileID string) (*os.File, *filestore.File, error) {
	return h.files.Open(sessionID, fileID)
}

func (h *Hub) DeleteFile(sessionID, fileID string) bool {
	return h.files.Delete(sessionID, fileID)
}

// emitFileEvent builds and emits one file-ledger envelope after a
// successful file operation. op is file_upload / file_download /
// file_delete; fh may be nil for deletes (the store no longer has the
// metadata, so sha256 is omitted — the ledger still records actor, id,
// name, type, and size).
func (h *Hub) emitFileEvent(op, sessionID, agentID string, fh *filestore.File) {
	env := protocol.Envelope{
		Type:      op,
		SessionID: sessionID,
		From:      "server",
		To:        "*",
		Payload: mustMarshal(protocol.FileLedgerPayload{
			FileID:      fh.ID,
			FileName:    fh.Name,
			ContentType: fh.ContentType,
			SizeBytes:   fh.Size,
			Sha256:      fh.Sha256,
			Agent:       agentID,
		}),
		Timestamp: time.Now().UTC(),
	}
	h.emitFileLedgerEvent(sessionID, env)
	slog.Info("file ledger event", "session", sessionID, "type", op, "file_id", fh.ID, "file", fh.Name, "agent", agentID)
}

// RecordFileUpload emits the file_upload ledger event after a successful
// store. Failed uploads emit nothing — the API layer only calls this on
// the success path.
func (h *Hub) RecordFileUpload(sessionID, agentID string, f *filestore.File) {
	if f == nil {
		return
	}
	h.emitFileEvent(protocol.TypeFileUpload, sessionID, agentID, f)
}

// RecordFileDownload emits the file_download ledger event after a
// successful download. This closes the previous total-blind spot: a
// download used to produce no server log at all. Failed downloads emit
// nothing.
func (h *Hub) RecordFileDownload(sessionID, agentID string, f *filestore.File) {
	if f == nil {
		return
	}
	h.emitFileEvent(protocol.TypeFileDownload, sessionID, agentID, f)
}

// RecordFileDelete emits the file_delete ledger event after a successful
// delete, from the metadata snapshot captured before removal (the store
// drops metadata as part of deleting, so the digest is not recoverable
// afterwards). Failed deletes emit nothing.
func (h *Hub) RecordFileDelete(sessionID, agentID string, f *filestore.File) {
	if f == nil {
		return
	}
	h.emitFileEvent(protocol.TypeFileDelete, sessionID, agentID, f)
}

func (h *Hub) GetSessionAgents(sessionID string) []protocol.AgentInfo {
	return h.presence.GetAgents(sessionID)
}

func (h *Hub) GetHistory(sessionID string) []protocol.Envelope {
	h.mu.RLock()
	defer h.mu.RUnlock()
	history := h.history[sessionID]
	out := make([]protocol.Envelope, len(history))
	copy(out, history)
	return out
}

func (h *Hub) GetHistoryAfter(sessionID string, afterSeq int64, limit int) []protocol.Envelope {
	if limit <= 0 {
		limit = h.maxHistory
	}

	// Copy the matching slice under the lock: iterating the live slice after
	// releasing it races with concurrent appends into the same backing array.
	h.mu.RLock()
	out := make([]protocol.Envelope, 0, limit)
	for _, e := range h.history[sessionID] {
		if e.Sequence > afterSeq {
			out = append(out, e)
		}
		if len(out) >= limit {
			break
		}
	}
	h.mu.RUnlock()
	return out
}

func (h *Hub) GetScratchpad(sessionID string) []protocol.ScratchpadEntry {
	return h.scratchpad.List(sessionID)
}

// HistorySnapshot copies all session history for persistence.
func (h *Hub) HistorySnapshot() map[string][]protocol.Envelope {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string][]protocol.Envelope, len(h.history))
	for sid, envs := range h.history {
		out[sid] = append([]protocol.Envelope(nil), envs...)
	}
	return out
}

// SeqSnapshot copies per-session sequence counters for persistence.
func (h *Hub) SeqSnapshot() map[string]int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]int64, len(h.seqNums))
	for sid, seq := range h.seqNums {
		out[sid] = seq
	}
	return out
}

// RestoreState restores persisted history and sequence counters (startup
// only). Counters must be restored together with history or new messages
// would reuse sequence numbers that client watermarks already passed.
func (h *Hub) RestoreState(history map[string][]protocol.Envelope, seqNums map[string]int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sid, envs := range history {
		h.history[sid] = append([]protocol.Envelope(nil), envs...)
	}
	for sid, seq := range seqNums {
		if seq > h.seqNums[sid] {
			h.seqNums[sid] = seq
		}
	}
}

func (h *Hub) CloseSession(sessionID string) {
	h.mu.Lock()
	delete(h.history, sessionID)
	delete(h.seqNums, sessionID)
	h.mu.Unlock()

	h.presence.ClearSession(sessionID)
	h.scratchpad.ClearSession(sessionID)
	h.files.ClearSession(sessionID)
	h.mailboxes.DeleteSession(sessionID)
}

// StartJanitor reaps channels that have had no agent activity for longer
// than the retention horizon, on a fixed interval. Retention <= 0 disables
// the janitor. It runs for the lifetime of the process.
func (h *Hub) StartJanitor(retention, interval time.Duration) {
	if retention <= 0 {
		slog.Info("janitor: disabled (retention <= 0)")
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			h.reapStaleSessions(retention)
		}
	}()
}

// reapStaleSessions deletes sessions whose LastActive is older than the
// retention horizon. Everything session-scoped goes with them: credentials,
// mailboxes, history, scratchpad, files, and presence.
func (h *Hub) reapStaleSessions(retention time.Duration) {
	cutoff := time.Now().Add(-retention)
	for _, sess := range h.sessionStore.Snapshot() {
		if sess.LastActive.After(cutoff) {
			continue
		}
		idle := time.Since(sess.LastActive).Round(time.Hour)
		if !h.sessionStore.Delete(sess.ID) {
			continue
		}
		h.CloseSession(sess.ID)
		slog.Info("janitor: reaped idle session", "session", sess.ID, "name", sess.Name, "idle", idle.String())
	}
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
