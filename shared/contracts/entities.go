package contracts

import "time"

type UserStatus string

const (
	UserPending  UserStatus = "pending"
	UserApproved UserStatus = "approved"
	UserBlocked  UserStatus = "blocked"
)

type JobStatus string

const (
	JobAwaitingConfiguration JobStatus = "awaiting_configuration"
	JobQueued                JobStatus = "queued"
	JobReceived              JobStatus = "received"
	JobPrinting              JobStatus = "printing"
	JobFailed                JobStatus = "failed"
	JobCompleted             JobStatus = "completed"
	JobCancelled             JobStatus = "cancelled"
	JobDeletedOnPC           JobStatus = "deleted_on_pc"
	JobExpired               JobStatus = "expired"
)

type SettingsOwner string

const (
	OwnerTelegram SettingsOwner = "telegram"
	OwnerPC       SettingsOwner = "pc"
)

type PrintAttemptStatus string

const (
	AttemptStarting   PrintAttemptStatus = "starting"
	AttemptSubmitted  PrintAttemptStatus = "submitted"
	AttemptProcessing PrintAttemptStatus = "processing"
	AttemptCompleted  PrintAttemptStatus = "completed"
	AttemptFailed     PrintAttemptStatus = "failed"
	AttemptCancelled  PrintAttemptStatus = "cancelled"
	AttemptUnknown    PrintAttemptStatus = "unknown"
)

type DeviceStatus string

const (
	DeviceOnline  DeviceStatus = "online"
	DeviceOffline DeviceStatus = "offline"
	DeviceRevoked DeviceStatus = "revoked"
	DeviceUnknown DeviceStatus = "unknown"
)

type PrinterState string

const (
	PrinterReady   PrinterState = "ready"
	PrinterBusy    PrinterState = "busy"
	PrinterOffline PrinterState = "offline"
	PrinterStopped PrinterState = "stopped"
	PrinterError   PrinterState = "error"
	PrinterUnknown PrinterState = "unknown"
)

type User struct {
	TelegramID int64      `json:"telegram_id"`
	Username   string     `json:"username,omitempty"`
	FirstName  string     `json:"first_name,omitempty"`
	LastName   string     `json:"last_name,omitempty"`
	Status     UserStatus `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

type PrintNode struct {
	ID             string       `json:"id"`
	DisplayName    string       `json:"display_name"`
	Platform       string       `json:"platform"`
	OSRelease      string       `json:"os_release,omitempty"`
	AgentVersion   string       `json:"agent_version,omitempty"`
	Status         DeviceStatus `json:"status"`
	LastSeenAt     *time.Time   `json:"last_seen_at,omitempty"`
	LeaseUntil     *time.Time   `json:"lease_until,omitempty"`
	LastSyncCursor int64        `json:"last_sync_cursor"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	RevokedAt      *time.Time   `json:"revoked_at,omitempty"`
}

type Printer struct {
	ID                 string              `json:"id"`
	PCID               string              `json:"pc_id"`
	OSPrinterKey       string              `json:"os_printer_key"`
	SystemName         string              `json:"system_name"`
	DisplayName        string              `json:"display_name"`
	Published          bool                `json:"published"`
	Installed          bool                `json:"installed"`
	OSState            string              `json:"os_state,omitempty"`
	CapabilitiesSchema int                 `json:"capabilities_schema_version"`
	CapabilitiesHash   string              `json:"capabilities_hash"`
	Capabilities       PrinterCapabilities `json:"capabilities"`
	LastSeenAt         time.Time           `json:"last_seen_at"`
	CreatedAt          time.Time           `json:"created_at"`
	UpdatedAt          time.Time           `json:"updated_at"`
}

type Job struct {
	ID                    string        `json:"id"`
	UserTelegramID        int64         `json:"user_telegram_id"`
	PCID                  *string       `json:"pc_id"`
	PrinterID             *string       `json:"printer_id"`
	SourceFilename        string        `json:"source_filename"`
	SourceMIME            string        `json:"source_mime"`
	SourceSize            int64         `json:"source_size"`
	SourceSHA256          string        `json:"source_sha256"`
	SourceStorageKey      *string       `json:"source_storage_key,omitempty"`
	PDFSHA256             string        `json:"pdf_sha256"`
	PDFStorageKey         *string       `json:"pdf_storage_key,omitempty"`
	PageCount             int           `json:"page_count"`
	Settings              PrintSettings `json:"settings"`
	SettingsSchemaVersion int           `json:"settings_schema_version"`
	CapabilitiesHash      string        `json:"capabilities_hash,omitempty"`
	Revision              int64         `json:"revision"`
	Status                JobStatus     `json:"status"`
	SettingsOwner         SettingsOwner `json:"settings_owner"`
	PCReceivedAt          *time.Time    `json:"pc_received_at,omitempty"`
	PCClaimedAt           *time.Time    `json:"pc_claimed_at,omitempty"`
	CreatedAt             time.Time     `json:"created_at"`
	UpdatedAt             time.Time     `json:"updated_at"`
	ExpiresAt             time.Time     `json:"expires_at"`
	ExpiryWarningSentAt   *time.Time    `json:"expiry_warning_sent_at,omitempty"`
	CompletedAt           *time.Time    `json:"completed_at,omitempty"`
	DeletedAt             *time.Time    `json:"deleted_at,omitempty"`
	SyncConflict          bool          `json:"sync_conflict"`
	TelegramChatID        *int64        `json:"telegram_chat_id,omitempty"`
	TelegramMessageID     *int64        `json:"telegram_message_id,omitempty"`
}

type PrintAttempt struct {
	ID               string             `json:"id"`
	JobID            string             `json:"job_id"`
	AttemptNo        int                `json:"attempt_no"`
	PCID             string             `json:"pc_id"`
	PrinterID        string             `json:"printer_id"`
	SettingsSnapshot PrintSettings      `json:"settings_snapshot"`
	Status           PrintAttemptStatus `json:"status"`
	OSJobID          *string            `json:"os_job_id"`
	StartedAt        time.Time          `json:"started_at"`
	SubmittedAt      *time.Time         `json:"submitted_at,omitempty"`
	FinishedAt       *time.Time         `json:"finished_at,omitempty"`
	ErrorCode        *string            `json:"error_code,omitempty"`
	ErrorMessage     *string            `json:"error_message,omitempty"`
	RawStatus        map[string]any     `json:"raw_status,omitempty"`
}

// Device event types delivered to a PC through the durable server outbox.
const (
	EventJobAvailable   = "job.available"
	EventJobUpdated     = "job.updated"
	EventJobDeleted     = "job.deleted"
	EventJobExpired     = "job.expired"
	EventPrinterRefresh = "printer.refresh"
	EventPCRevoked      = "pc.revoked"
)

// DeviceEvent is one durable server event for a PC (cursor == ID).
type DeviceEvent struct {
	ID        int64          `json:"cursor"`
	PCID      string         `json:"pc_id"`
	Type      string         `json:"event_type"`
	JobID     string         `json:"job_id,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// Local outbox event types produced offline by a PC.
const (
	LocalEventClaim           = "claim"
	LocalEventSettingsChanged = "settings_changed"
	LocalEventReceived        = "received"
	LocalEventAttemptStarted  = "attempt_started"
	LocalEventAttemptStatus   = "attempt_status"
	LocalEventDelete          = "delete"
	LocalEventExpiry          = "expired"
)

// LocalOutboxEvent is the payload accepted by POST /device/events/batch.
type LocalOutboxEvent struct {
	EventID        string         `json:"event_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	JobID          string         `json:"job_id"`
	EventType      string         `json:"event_type"`
	OccurredAt     time.Time      `json:"occurred_at"`
	Revision       int64          `json:"revision"`
	BaseRevision   int64          `json:"base_revision,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
}

// EventBatchResult is returned by POST /device/events/batch.
type EventBatchResult struct {
	Accepted  []string        `json:"accepted"`
	Conflicts []BatchConflict `json:"conflicts"`
	Jobs      []Job           `json:"jobs,omitempty"`
}

type BatchConflict struct {
	EventID                string         `json:"event_id"`
	Code                   string         `json:"code"`
	Message                string         `json:"message"`
	ServerRevision         int64          `json:"server_revision"`
	ServerSettings         *PrintSettings `json:"server_settings,omitempty"`
	ServerOwner            SettingsOwner  `json:"server_owner,omitempty"`
	LocalSettings          *PrintSettings `json:"local_settings,omitempty"`
	BaseRevision           int64          `json:"base_revision,omitempty"`
	ReconciliationRequired bool           `json:"reconciliation_required"`
}
