package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wltechblog/agentchat-mcp/internal/filestore"
	"github.com/wltechblog/agentchat-mcp/internal/hub"
	"github.com/wltechblog/agentchat-mcp/internal/mailbox"
	"github.com/wltechblog/agentchat-mcp/internal/protocol"
	"github.com/wltechblog/agentchat-mcp/internal/session"
)

type contextKey string

const (
	ctxKeyAgentID  contextKey = "agent_id"
	ctxKeySession  contextKey = "session"
	ctxKeyAgentKey contextKey = "agent_key"
)

type Handler struct {
	hub             *hub.Hub
	sessionStore    *session.Store
	watcher         *Watcher
	tokens          *watchTokenStore
	ssePingInterval time.Duration
	// maxWatchersPerSession caps concurrent SSE streams per session so a
	// misbehaving client can't pin unbounded server resources.
	maxWatchersPerSession int
}

func New(h *hub.Hub, store *session.Store) *Handler {
	w := NewWatcher()
	// The hub emits every event once and fans out to the SSE watcher here —
	// API handlers never notify watchers directly.
	h.SetNotifier(w.Notify)
	return &Handler{
		hub:          h,
		sessionStore: store,
		watcher:      w,
		tokens:       newWatchTokenStore(time.Hour),
		// Keepalive pings every 15s. The gino unit's SSE watcher force-
		// reconnects after 45s of stream silence, and intermediary
		// proxies/LBs reap idle connections even sooner — a ping cadence
		// well under both keeps live-but-idle streams healthy. Keep this
		// well below any client's idle watchdog.
		ssePingInterval:       15 * time.Second,
		maxWatchersPerSession: 64,
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Sessions are never enumerable: there is deliberately no GET /sessions
	// listing (channels are provisioned via POST /sessions and the id+PSK are
	// distributed out-of-band). Only the exact-session lookup below exists.
	mux.HandleFunc("POST /sessions", h.createSession)
	mux.HandleFunc("GET /sessions/{id}", h.getSession)
	mux.HandleFunc("DELETE /sessions/{id}", h.deleteSession)
	mux.HandleFunc("GET /healthz", h.healthz)

	mux.HandleFunc("POST /sessions/{id}/register", h.registerAgent)
	mux.HandleFunc("POST /sessions/{id}/messages", h.auth(h.sendMessage))
	mux.HandleFunc("POST /sessions/{id}/broadcast", h.auth(h.broadcastMessage))
	mux.HandleFunc("GET /sessions/{id}/mailbox", h.auth(h.drainMailbox))
	mux.HandleFunc("GET /sessions/{id}/mailbox/peek", h.auth(h.peekMailbox))
	mux.HandleFunc("GET /sessions/{id}/agents", h.auth(h.listAgents))
	mux.HandleFunc("GET /sessions/{id}/history", h.auth(h.getHistory))
	mux.HandleFunc("GET /sessions/{id}/scratchpad", h.auth(h.getScratchpad))
	mux.HandleFunc("POST /sessions/{id}/scratchpad/set", h.auth(h.scratchpadSet))
	mux.HandleFunc("POST /sessions/{id}/scratchpad/get", h.auth(h.scratchpadGet))
	mux.HandleFunc("POST /sessions/{id}/scratchpad/delete", h.auth(h.scratchpadDelete))
	mux.HandleFunc("POST /sessions/{id}/files", h.auth(h.uploadFile))
	mux.HandleFunc("GET /sessions/{id}/files", h.auth(h.listFiles))
	mux.HandleFunc("GET /sessions/{id}/files/{fileID}", h.auth(h.downloadFile))
	mux.HandleFunc("DELETE /sessions/{id}/files/{fileID}", h.auth(h.deleteFile))

	// SSE watch endpoint. Preferred auth: short-lived watch token issued by
	// register (PSKs must not travel in URLs). Header-auth PSK still accepted
	// for backward compatibility.
	mux.HandleFunc("GET /watch", h.authQuery(handleSSE(h)))

	// Embedded web UI. Root redirects to /ui (the UI is a single page under
	// one path so its relative fetches resolve predictably); /ui and /ui/
	// both serve it. The UI is the human's client: it connects with agent id
	// "human" and is the sanctioned broadcast front-end now that broadcast
	// is human-only.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /ui", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /ui/", handleUI)
}

// healthz is an unauthenticated liveness probe.
func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// authQuery validates watch credentials from query parameters (SSE
// connections cannot always set headers). A `token` issued by register is
// preferred; a PSK is accepted for backward compatibility. Sessions are
// never created here — authentication only ever validates.
func (h *Handler) authQuery(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.URL.Query().Get("session")
		if sessionID == "" {
			http.Error(w, "session query parameter required", http.StatusUnauthorized)
			return
		}

		if token := r.URL.Query().Get("token"); token != "" {
			if !h.tokens.Validate(token, sessionID) {
				http.Error(w, "invalid or expired watch token", http.StatusUnauthorized)
				return
			}
			ctx := context.WithValue(r.Context(), ctxKeySession, sessionID)
			next(w, r.WithContext(ctx))
			return
		}

		psk := r.URL.Query().Get("psk")
		sess, ok := h.sessionStore.ValidatePSK(sessionID, psk)
		if !ok {
			http.Error(w, "invalid session or PSK", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeySession, sess.ID)
		next(w, r.WithContext(ctx))
	}
}

func (h *Handler) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if sessionID == "" {
			http.Error(w, "session id required", http.StatusBadRequest)
			return
		}

		authHeader := r.Header.Get("Authorization")
		psk := strings.TrimPrefix(authHeader, "Bearer ")
		if psk == authHeader || psk == "" {
			http.Error(w, "Authorization: Bearer <psk> required", http.StatusUnauthorized)
			return
		}

		agentID := r.Header.Get("X-Agent-ID")
		if agentID == "" {
			http.Error(w, "X-Agent-ID header required", http.StatusUnauthorized)
			return
		}

		sess, ok := h.sessionStore.ValidatePSK(sessionID, psk)
		if !ok {
			// No auto-create here: authentication only validates. Sessions
			// are created by POST /sessions or explicitly via
			// POST /sessions/{id}/register, which checks the PSK it creates
			// with. Accepting any caller-supplied PSK on every request would
			// let anyone claim any session ID that isn't currently in memory.
			http.Error(w, "invalid session or PSK", http.StatusUnauthorized)
			return
		}

		h.hub.RefreshPresence(sessionID, agentID)

		ctx := context.WithValue(r.Context(), ctxKeyAgentID, agentID)
		ctx = context.WithValue(ctx, ctxKeySession, sess)
		next(w, r.WithContext(ctx))
	}
}

func getAgentID(r *http.Request) string {
	v, _ := r.Context().Value(ctxKeyAgentID).(string)
	return v
}

func getSessionID(r *http.Request) string {
	return r.PathValue("id")
}

func (h *Handler) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}

	sess := h.sessionStore.Create(req.Name)
	slog.Info("session created", "id", sess.ID, "name", sess.Name)

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         sess.ID,
		"name":       sess.Name,
		"psk":        sess.PSK,
		"created_at": sess.CreatedAt,
	})
}

func (h *Handler) getSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok := h.sessionStore.Get(id)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":          sess.ID,
		"name":        sess.Name,
		"created_at":  sess.CreatedAt,
		"agent_count": len(h.hub.GetSessionAgents(sess.ID)),
	})
}

func (h *Handler) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.sessionStore.Delete(id) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	h.hub.CloseSession(id)
	slog.Info("session deleted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) registerAgent(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if sessionID == "" {
		http.Error(w, "session id required", http.StatusBadRequest)
		return
	}

	authHeader := r.Header.Get("Authorization")
	psk := strings.TrimPrefix(authHeader, "Bearer ")
	if psk == authHeader || psk == "" {
		http.Error(w, "Authorization: Bearer <psk> required", http.StatusUnauthorized)
		return
	}

	agentID := r.Header.Get("X-Agent-ID")
	if agentID == "" {
		http.Error(w, "X-Agent-ID header required", http.StatusUnauthorized)
		return
	}

	var req struct {
		Capabilities []string `json:"capabilities"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	// The human identity is reserved: agent ids collide with it constantly
	// (LLM agents defaulting to "human", "Human", or picking the first
	// roster entry), and broadcast authorization keys off it — an agent
	// registered as "human" would be a broadcast-capable impostor. Only
	// the human's own client may bind this id, and it proves that with the
	// capability marker "human" (agentchat-cli registers exactly so).
	// Re-binding is a plain presence Touch — one id, one slot, latest
	// registrant wins (a reconnecting human client just refreshes).
	if agentID == protocol.ReservedHumanID && !hasHumanCapability(req.Capabilities) {
		http.Error(w, "agent id \""+protocol.ReservedHumanID+"\" is reserved for the session's human — register with a distinct agent id (broadcast is human-only; use send_message with to:[\"*\"] to reach everyone)", http.StatusForbidden)
		return
	}

	sess, created, err := h.sessionStore.GetOrCreate(sessionID, psk, "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if sess == nil {
		http.Error(w, "invalid PSK", http.StatusUnauthorized)
		return
	}
	if created {
		slog.Info("session auto-created", "id", sess.ID, "name", sess.Name)
	}

	caps := req.Capabilities
	if caps == nil {
		caps = []string{}
	}

	// agent_joined fan-out (mailboxes + watchers) is handled by the hub
	h.hub.Register(sessionID, agentID, caps)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "registered",
		"agents":      h.hub.GetSessionAgents(sessionID),
		"watch_token": h.tokens.Issue(sessionID),
	})
}

// resolveRecipients normalizes the "to" field of POST /messages, which
// accepts a single agent-id string (backward compatible with every
// pre-existing client) or an array of agent ids for deliberate multi-send.
// The "*" marker means deliberate send-to-all; it must appear alone or
// first — mixing it with explicit ids is a 400 so "who gets this?" never
// depends on set-intersection semantics. Output: ids deduplicated
// (first occurrence wins, order preserved), allAgents flag for "*".
func resolveRecipients(raw json.RawMessage) (ids []string, allAgents bool, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false, fmt.Errorf("'to' is required")
	}

	// Attempt array first; on shape mismatch fall back to the legacy
	// single-string form. A quoted empty string is an error either way.
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		if len(list) == 0 {
			return nil, false, fmt.Errorf("'to' must name at least one recipient")
		}
		seen := make(map[string]bool, len(list))
		for i, item := range list {
			var id string
			if json.Unmarshal(item, &id) != nil {
				return nil, false, fmt.Errorf("'to' must be a string or an array of strings")
			}
			if id == protocol.AllAgentsMarker {
				if i != 0 {
					return nil, false, fmt.Errorf("%q is deliberate send-to-all and must appear alone or first in 'to'", protocol.AllAgentsMarker)
				}
				if len(list) > 1 {
					return nil, false, fmt.Errorf("%q cannot be mixed with explicit recipients — it already means everyone", protocol.AllAgentsMarker)
				}
				return nil, true, nil
			}
			if id == "" {
				return nil, false, fmt.Errorf("'to' contains an empty recipient")
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return nil, false, fmt.Errorf("'to' must name at least one recipient")
		}
		return ids, false, nil
	}

	var single string
	if json.Unmarshal(raw, &single) != nil {
		return nil, false, fmt.Errorf("'to' must be a string or an array of strings")
	}
	if single == "" {
		return nil, false, fmt.Errorf("'to' is required")
	}
	if single == protocol.AllAgentsMarker {
		return nil, true, nil
	}
	return []string{single}, false, nil
}

// hasHumanCapability reports whether the capability list carries the
// "human" marker — the discriminator that lets a client bind the reserved
// human agent id. agentchat-cli registers with ["chat","human"].
func hasHumanCapability(caps []string) bool {
	for _, c := range caps {
		if c == protocol.HumanCapability {
			return true
		}
	}
	return false
}

func (h *Handler) sendMessage(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	var req struct {
		To      json.RawMessage `json:"to"`
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Multi-recipient send: "to" is a single agent id or an array of ids
	// (["*"] = deliberate send-to-all). Delivery fans out per recipient;
	// the whole request 400s if any id is not in the session roster.
	recipients, allAgents, err := resolveRecipients(req.To)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	msgType := req.Type
	if msgType == "" {
		msgType = protocol.TypeMessage
	}

	// All-or-nothing: every recipient must be in the session roster
	// BEFORE any delivery leg fires. Without this, the loop below would
	// deliver the known legs and then 400 on the first unknown one,
	// silently half-delivering a multi-recipient message.
	if !allAgents {
		roster := map[string]bool{}
		for _, a := range h.hub.GetSessionAgents(sessionID) {
			roster[a.AgentID] = true
		}
		for _, to := range recipients {
			if !roster[to] {
				http.Error(w, "unknown recipient \""+to+"\"", http.StatusBadRequest)
				return
			}
		}
	}

	if allAgents {
		n := h.hub.Broadcast(sessionID, agentID, msgType, req.Payload)
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "sent",
			"recipients": n,
			"mode":       "all",
		})
		return
	}

	for _, to := range recipients {
		if err := h.hub.SendMessage(sessionID, agentID, to, msgType, req.Payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "sent",
		"recipients": len(recipients),
		"mode":       "direct",
	})
}

func (h *Handler) broadcastMessage(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	// Broadcast is human-only. Agents reach everyone deliberately with
	// POST /messages and to:["*"] — that lands in every mailbox exactly
	// like a broadcast and carries no special privilege. 403 (not 401):
	// the caller authenticated fine, it just may not do this. Stale
	// bridges get a redeploy hint in the message.
	if agentID != protocol.ReservedHumanID {
		http.Error(w, "broadcast is human-only (caller \""+agentID+"\" is not the human) — redeploy agents with an updated bridge that uses send_message to:[\"*\"] for all-agent fan-out", http.StatusForbidden)
		return
	}

	var req struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	msgType := req.Type
	if msgType == "" {
		msgType = protocol.TypeBroadcast
	}

	n := h.hub.Broadcast(sessionID, agentID, msgType, req.Payload)

	writeJSON(w, http.StatusOK, map[string]any{"status": "sent", "recipients": n})
}

func (h *Handler) drainMailbox(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	// Optional server-side long-poll: wait=N (seconds, capped) holds the
	// request until a matching message arrives. from/type filter the drain —
	// non-matching messages stay queued instead of being destroyed.
	q := r.URL.Query()
	waitSec, _ := strconv.Atoi(q.Get("wait"))
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > 30 {
		waitSec = 30
	}
	from := q.Get("from")
	msgType := q.Get("type")

	var wait time.Duration
	if waitSec > 0 || from != "" || msgType != "" {
		wait = time.Duration(waitSec) * time.Second
	}
	entries := h.hub.DrainMailboxFiltered(sessionID, agentID, wait, from, msgType)

	if entries == nil {
		entries = []mailbox.Entry{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"messages": entries,
		"count":    len(entries),
	})
}

// peekMailbox is a non-destructive mailbox count: how many entries are
// queued for the calling agent right now. Used by bridges to decide whether
// a wake-up signal is worth sending (e.g. after an SSE reconnect) without
// draining mail that a later receive_messages call should deliver.
func (h *Handler) peekMailbox(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"count": h.hub.PeekMailbox(sessionID, agentID),
	})
}

func (h *Handler) listAgents(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agents := h.hub.GetSessionAgents(sessionID)
	if agents == nil {
		agents = []protocol.AgentInfo{}
	}
	writeJSON(w, http.StatusOK, agents)
}

func (h *Handler) getHistory(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)

	afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after_sequence"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	if afterSeq > 0 || limit > 0 {
		history := h.hub.GetHistoryAfter(sessionID, afterSeq, limit)
		writeJSON(w, http.StatusOK, history)
		return
	}

	history := h.hub.GetHistory(sessionID)
	writeJSON(w, http.StatusOK, history)
}

func (h *Handler) getScratchpad(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	entries := h.hub.GetScratchpad(sessionID)
	writeJSON(w, http.StatusOK, entries)
}

func (h *Handler) scratchpadSet(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	var req struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Key == "" {
		http.Error(w, "key is required", http.StatusBadRequest)
		return
	}

	entry, err := h.hub.ScratchpadSet(sessionID, agentID, req.Key, req.Value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (h *Handler) scratchpadGet(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)

	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Key == "" {
		http.Error(w, "key is required", http.StatusBadRequest)
		return
	}

	entry, err := h.hub.ScratchpadGet(sessionID, req.Key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (h *Handler) scratchpadDelete(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Key == "" {
		http.Error(w, "key is required", http.StatusBadRequest)
		return
	}

	if err := h.hub.ScratchpadDelete(sessionID, agentID, req.Key); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"key": req.Key, "deleted": "true"})
}

func (h *Handler) uploadFile(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	agentID := getAgentID(r)

	filename := r.URL.Query().Get("filename")
	if filename == "" {
		filename = r.URL.Query().Get("name")
	}
	if filename == "" {
		filename = "unnamed"
	}
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// The body streams straight to disk — no size limit is imposed here,
	// so files of arbitrary size transfer without buffering in memory.
	f, err := h.hub.StoreFile(sessionID, filename, contentType, agentID, r.Body)
	if err != nil {
		if errors.Is(err, filestore.ErrFileTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "upload failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.Info("file uploaded", "session", sessionID, "file", f.Name, "file_id", f.ID, "size", f.Size, "agent", agentID)
	// Session-visible ledger event: every successful upload is sequenced
	// through the hub like a message (history replay, mailboxes, watch
	// stream, transcripts). Failed uploads returned above and emit nothing.
	h.hub.RecordFileUpload(sessionID, agentID, f)
	writeJSON(w, http.StatusCreated, map[string]any{
		"file_id":      f.ID,
		"file_name":    f.Name,
		"content_type": f.ContentType,
		"size":         f.Size,
		"sha256":       f.Sha256,
		"uploaded_by":  f.UploadedBy,
		"uploaded_at":  f.UploadedAt,
	})
}

func (h *Handler) listFiles(w http.ResponseWriter, r *http.Request) {
	sessionID := getSessionID(r)
	files := h.hub.GetFiles(sessionID)
	writeJSON(w, http.StatusOK, files)
}

func (h *Handler) downloadFile(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	fileID := r.PathValue("fileID")
	fh, f, err := h.hub.OpenFile(sessionID, fileID)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	defer fh.Close()
	// Ledger event for the download — the previous total-blind spot, where
	// a file could leave the server with no trace at all. Emitted before
	// streaming the body so the sequenced event exists even if the client
	// disconnects mid-transfer; failed opens (404s) returned above and emit
	// nothing.
	h.hub.RecordFileDownload(sessionID, getAgentID(r), f)
	w.Header().Set("Content-Type", f.ContentType)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+f.Name+"\"")
	w.Header().Set("X-Content-SHA256", f.Sha256)
	// ServeContent sets Content-Length and supports range requests.
	http.ServeContent(w, r, f.Name, f.UploadedAt, fh)
}

func (h *Handler) deleteFile(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	fileID := r.PathValue("fileID")
	// Snapshot the metadata before deleting: the store drops it as part of
	// Delete, so afterwards the digest is unrecoverable and the ledger
	// event would be missing sha256. On a failed (404) delete nothing is
	// emitted and the snapshot is discarded.
	f, _ := h.hub.GetFile(sessionID, fileID)
	if !h.hub.DeleteFile(sessionID, fileID) {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	slog.Info("file deleted", "session", sessionID, "file_id", fileID)
	h.hub.RecordFileDelete(sessionID, getAgentID(r), f)
	w.WriteHeader(http.StatusNoContent)
}

// listWatchSessions was removed: the public GET /sessions listing now
// includes the same agent detail, and the old endpoint's auth was
// unenforceable (it had to accept any PSK to be useful for discovery).

// SSE handler for watching real-time messages
func handleSSE(h *Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.URL.Query().Get("session")

		if h.watcher.Count(sessionID) >= h.maxWatchersPerSession {
			http.Error(w, "too many watchers for session", http.StatusTooManyRequests)
			return
		}

		// Set SSE headers
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("X-Accel-Buffering", "no")

		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}

		// Advise clients to reconnect quickly if the stream ends. Keepalive
		// pings below keep intermediate proxies from reaping idle streams.
		fmt.Fprint(w, "retry: 3000\n\n")
		flush()

		// Send initial connection event
		fmt.Fprintf(w, "event: connected\ndata: {\"session\":\"%s\",\"time\":\"%s\"}\n\n", sessionID, time.Now().UTC().Format(time.RFC3339))
		flush()

		// Subscribe BEFORE replaying history: events arriving while history
		// is written are buffered in the subscriber channel and delivered as
		// live events right after it. Subscribing after the replay would lose
		// them instead.
		ch := h.watcher.Subscribe(sessionID)
		defer h.watcher.Unsubscribe(sessionID, ch)

		// Send recent history
		history := h.hub.GetHistory(sessionID)
		for _, env := range history {
			data, _ := json.Marshal(env)
			fmt.Fprintf(w, "event: history\ndata: %s\n\n", data)
		}
		flush()

		// Keepalive: emit an SSE comment on a fixed interval so clients and
		// proxies can tell a live-but-idle stream from a dead connection.
		ping := time.NewTicker(h.ssePingInterval)
		defer ping.Stop()

		ctx := r.Context()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
					return
				}
				flush()
			case env, ok := <-ch:
				if !ok {
					return
				}
				data, err := json.Marshal(env)
				if err != nil {
					continue
				}
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
				flush()
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
