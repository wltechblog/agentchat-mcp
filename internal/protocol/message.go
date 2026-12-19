package protocol

import (
	"encoding/json"
	"time"
)

const (
	TypeAuth             = "auth"
	TypeAuthOK           = "auth_ok"
	TypeError            = "error"
	TypeMessage          = "message"
	TypeBroadcast        = "broadcast"
	TypeAgentJoined      = "agent_joined"
	TypeAgentLeft        = "agent_left"
	TypeAgentReconnected = "agent_reconnected"
	TypeListAgents       = "list_agents"
	TypeAgentsList       = "agents_list"
	TypeTaskAssign       = "task_assign"
	TypeTaskStatus       = "task_status"
	TypeTaskResult       = "task_result"

	TypeScratchpadGet    = "scratchpad_get"
	TypeScratchpadSet    = "scratchpad_set"
	TypeScratchpadDelete = "scratchpad_delete"
	TypeScratchpadList   = "scratchpad_list"
	TypeScratchpadResult = "scratchpad_result"
	TypeScratchpadUpdate = "scratchpad_update"

	TypeHistoryRequest = "history_request"
	TypeHistoryResult  = "history_result"

	TypeFileShare = "file_share"

	// File-ledger events: emitted by the server through the normal
	// persist+notify path for every successful file upload, download, and
	// delete, so session members see every file operation as a sequenced
	// event. Metadata only — blob bytes always move over the file
	// endpoints, never through events.
	TypeFileUpload   = "file_upload"
	TypeFileDownload = "file_download"
	TypeFileDelete   = "file_delete"
)

// ReservedHumanID is the per-session human identity, reserved across the
// whole API surface: POST /register refuses to bind an agent to it (the
// capability marker below is the legitimate discriminator — agentchat-cli
// defaults its agent id to "human" and registers with that capability),
// and POST /broadcast answers 403 for every caller whose X-Agent-ID is
// not this id. Explicit all-agent fan-out is the agents' replacement:
// POST /messages with to:["*"]. Envelopes from the human keep
// From="human"; legacy "*" broadcast semantics (the To field) are
// unchanged on the wire.
const (
	ReservedHumanID = "human"

	// HumanCapability is the capability marker that proves a client may
	// bind ReservedHumanID. Humans register with it (the CLI always has);
	// agents cannot — the register endpoint rejects the combination.
	HumanCapability = "human"

	// AllAgentsMarker in a /messages "to" list is the deliberate
	// send-to-all request. It is only valid alone or as the first element
	// (mixed lists are rejected, so semantics stay unambiguous).
	AllAgentsMarker = "*"
)

type Envelope struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	From      string          `json:"from,omitempty"`
	To        string          `json:"to,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Sequence  int64           `json:"sequence,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
}

func NewEnvelope(msgType, sessionID, from, to string, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			return Envelope{}, err
		}
	}
	return Envelope{
		Type:      msgType,
		SessionID: sessionID,
		From:      from,
		To:        to,
		Payload:   raw,
		Timestamp: time.Now().UTC(),
	}, nil
}

func NewError(sessionID, errMsg string) Envelope {
	payload, _ := json.Marshal(map[string]string{"error": errMsg})
	return Envelope{
		Type:      TypeError,
		SessionID: sessionID,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
}

func NewErrorWithID(sessionID, errMsg, requestID string) Envelope {
	payload, _ := json.Marshal(map[string]string{"error": errMsg})
	return Envelope{
		Type:      TypeError,
		RequestID: requestID,
		SessionID: sessionID,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
	}
}

type AuthPayload struct {
	SessionID    string   `json:"session_id"`
	AgentID      string   `json:"agent_id"`
	PSK          string   `json:"psk"`
	Capabilities []string `json:"capabilities,omitempty"`
	SessionName  string   `json:"session_name,omitempty"`
}

type AgentInfo struct {
	AgentID      string   `json:"agent_id"`
	Capabilities []string `json:"capabilities,omitempty"`
	// Online is false once the agent has been inactive past the presence TTL.
	// Offline agents stay listed and keep receiving mail.
	Online bool `json:"online"`
}

type ScratchpadSetPayload struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type ScratchpadListResult struct {
	Entries []ScratchpadEntry `json:"entries"`
}

type ScratchpadEntry struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type HistoryRequestPayload struct {
	AfterSequence int64 `json:"after_sequence,omitempty"`
	Limit         int   `json:"limit,omitempty"`
}

type TaskAssignPayload struct {
	TaskID      string          `json:"task_id"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type TaskStatusPayload struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type TaskResultPayload struct {
	TaskID string          `json:"task_id"`
	Result json.RawMessage `json:"result"`
}

type FileSharePayload struct {
	FileID      string `json:"file_id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	// Sha256 is the digest of the stored bytes — receivers should verify
	// after download. Base64 routed through LLM tool calls can be silently
	// truncated at a quantum boundary; the digest makes that detectable.
	Sha256      string `json:"sha256,omitempty"`
	Description string `json:"description,omitempty"`
}

// FileLedgerPayload is the payload of the file_upload / file_download /
// file_delete ledger events. The server emits one after each successful
// file operation so every session member has a sequenced audit trail.
// Metadata only: blob bytes never ride through events.
type FileLedgerPayload struct {
	FileID      string `json:"file_id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	// Sha256 is present when the store has it: always for uploads, and for
	// downloads/deletes of files whose metadata carries the digest.
	Sha256 string `json:"sha256,omitempty"`
	// Agent is the actor who performed the operation.
	Agent string `json:"agent"`
}
