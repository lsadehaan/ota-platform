package db

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Profile represents an OTA card profile with transport-level settings.
type Profile struct {
	ID           uuid.UUID     `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Name         string        `gorm:"uniqueIndex;not null" json:"name"`
	MaxConcatSMS int           `gorm:"not null;default:7" json:"max_concat_sms"`
	BufferSize   int           `gorm:"not null;default:180" json:"buffer_size"`
	PID          int16         `gorm:"column:pid;not null;default:0" json:"pid"`
	DCS          int16         `gorm:"not null;default:0" json:"dcs"`
	CreatedAt    time.Time     `json:"created_at"`
	Applications []Application `gorm:"foreignKey:ProfileID" json:"applications,omitempty"`
	Cards        []Card        `gorm:"foreignKey:ProfileID" json:"cards,omitempty"`
}

// Application represents a TAR-addressed application within a profile, with its security configuration.
type Application struct {
	ID                uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	ProfileID         uuid.UUID `gorm:"type:uuid;not null;index" json:"profile_id"`
	Name              string    `gorm:"not null" json:"name"`
	TAR               []byte    `gorm:"type:bytea;not null" json:"tar"`
	KIcAlgo           string    `gorm:"column:kic_algo;not null;default:'DES'" json:"kic_algo"`
	KIcMode           string    `gorm:"column:kic_mode;not null;default:'TRIPLE_DES_CBC_2_KEYS'" json:"kic_mode"`
	KIdAlgo           string    `gorm:"column:kid_algo;not null;default:'DES'" json:"kid_algo"`
	KIdMode           string    `gorm:"column:kid_mode;not null;default:'TRIPLE_DES_CBC_2_KEYS'" json:"kid_mode"`
	CertificationMode string    `gorm:"not null;default:'CC'" json:"certification_mode"`
	Ciphered          bool      `gorm:"not null" json:"ciphered"`
	CounterMode       string    `gorm:"not null;default:'COUNTER_REPLAY_OR_CHECK'" json:"counter_mode"`
	PORMode           string    `gorm:"column:por_mode;not null;default:'REPLY_ALWAYS'" json:"por_mode"`
	PORProtocol       string    `gorm:"column:por_protocol;not null;default:'SMS_SUBMIT'" json:"por_protocol"`
	PORCiphered       bool      `gorm:"column:por_ciphered;not null;default:false" json:"por_ciphered"`
	PORCertMode       string    `gorm:"column:por_cert_mode;not null;default:'NO_SECURITY'" json:"por_cert_mode"`
	Profile           Profile   `gorm:"foreignKey:ProfileID" json:"profile,omitempty"`
}

// Card represents a SIM card with its identity and profile association. Its
// keys are in the key store (card_keys, internal/keystore); KVN is the SCP80
// key set its OTA SMS are secured with.
type Card struct {
	ID         uuid.UUID  `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	ICCID      string     `gorm:"column:iccid;uniqueIndex;not null" json:"iccid"`
	IMSI       string     `gorm:"index;not null" json:"imsi"` // not unique: several cards may share an IMSI
	MSISDN     string     `gorm:"uniqueIndex;not null" json:"msisdn"`
	ProfileID  uuid.UUID  `gorm:"type:uuid;not null;index" json:"profile_id"`
	Status     string     `gorm:"not null;default:'active'" json:"status"`
	KVN        int16      `gorm:"column:kvn;not null;default:1" json:"kvn"`
	KeyState   *string    `gorm:"column:key_state" json:"key_state"`
	KeyStateAt *time.Time `gorm:"column:key_state_at" json:"key_state_at"`
	CreatedAt  time.Time  `json:"created_at"`
	Profile    Profile    `gorm:"foreignKey:ProfileID" json:"profile,omitempty"`
}

// CardCounter tracks the OTA counter for a specific card-application pair.
type CardCounter struct {
	CardID        uuid.UUID   `gorm:"type:uuid;primaryKey" json:"card_id"`
	ApplicationID uuid.UUID   `gorm:"type:uuid;primaryKey" json:"application_id"`
	CounterValue  int64       `gorm:"not null;default:0" json:"counter_value"`
	Card          Card        `gorm:"foreignKey:CardID" json:"card,omitempty"`
	Application   Application `gorm:"foreignKey:ApplicationID" json:"application,omitempty"`
}

// Campaign represents a batch operation targeting a set of cards.
type Campaign struct {
	ID                uuid.UUID         `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Name              string            `gorm:"not null" json:"name"`
	Status            string            `gorm:"not null;default:'draft'" json:"status"`
	CampaignType      string            `gorm:"column:campaign_type;not null;default:'script'" json:"campaign_type"` // rfm | script | ram | scp81 | key_rotation
	TemplateID        *string           `gorm:"column:template_id" json:"template_id"`
	TemplateParams    json.RawMessage   `gorm:"column:template_params;type:jsonb" json:"template_params"`
	Summary           string            `gorm:"not null;default:''" json:"summary"`
	CAPFileID         *uuid.UUID        `gorm:"type:uuid;column:cap_file_id" json:"cap_file_id,omitempty"`
	ScriptID          *uuid.UUID        `gorm:"type:uuid;column:script_id" json:"script_id,omitempty"`
	ScheduledAt       *time.Time        `json:"scheduled_at,omitempty"`
	MaxAttempts       int               `gorm:"column:max_attempts;not null;default:1" json:"max_attempts"` // sends per card and step
	ThrottleSMSPerSec *int              `gorm:"column:throttle_sms_per_sec" json:"throttle_sms_per_sec,omitempty"`
	MaxConcatOverride *int              `json:"max_concat_override,omitempty"`
	SendWindow        json.RawMessage   `gorm:"column:send_window;type:jsonb" json:"send_window,omitempty"`
	ApprovedBy        *string           `json:"approved_by,omitempty"`
	ApprovedAt        *time.Time        `json:"approved_at,omitempty"`
	StartedAt         *time.Time        `json:"started_at,omitempty"`
	CompletedAt       *time.Time        `json:"completed_at,omitempty"`
	CreatedBy         *string           `json:"created_by,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
	CAPFile           *CAPFile          `gorm:"foreignKey:CAPFileID" json:"cap_file,omitempty"`
	Script            *Script           `gorm:"foreignKey:ScriptID" json:"script,omitempty"`
	CampaignCommands  []CampaignCommand `gorm:"foreignKey:CampaignID" json:"campaign_commands,omitempty"`
	CampaignTargets   []CampaignTarget  `gorm:"foreignKey:CampaignID" json:"campaign_targets,omitempty"`
}

// CampaignCommand represents a single command step within a campaign.
type CampaignCommand struct {
	ID             uuid.UUID   `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	CampaignID     uuid.UUID   `gorm:"type:uuid;not null;index" json:"campaign_id"`
	Sequence       int         `gorm:"not null" json:"sequence"`
	ApplicationID  uuid.UUID   `gorm:"type:uuid;not null" json:"application_id"`
	Script         []byte      `gorm:"type:bytea;not null" json:"script"`
	ExpectResponse bool        `gorm:"not null" json:"expect_response"`
	Campaign       Campaign    `gorm:"foreignKey:CampaignID" json:"campaign,omitempty"`
	Application    Application `gorm:"foreignKey:ApplicationID" json:"application,omitempty"`
}

// CampaignTarget records static campaign targeting membership.
type CampaignTarget struct {
	CampaignID uuid.UUID `gorm:"type:uuid;primaryKey" json:"campaign_id"`
	CardID     uuid.UUID `gorm:"type:uuid;primaryKey" json:"card_id"`
	CreatedAt  time.Time `json:"created_at"`
	Campaign   Campaign  `gorm:"foreignKey:CampaignID" json:"campaign,omitempty"`
	Card       Card      `gorm:"foreignKey:CardID" json:"card,omitempty"`
}

// CampaignShard is a planner-owned shard manifest for card activation events.
type CampaignShard struct {
	ID          uuid.UUID       `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	CampaignID  uuid.UUID       `gorm:"type:uuid;not null;index" json:"campaign_id"`
	Sequence    int             `gorm:"not null" json:"sequence"`
	Status      string          `gorm:"not null;default:'pending'" json:"status"`
	ItemCount   int             `gorm:"not null;default:0" json:"item_count"`
	Items       json.RawMessage `gorm:"type:jsonb;not null;default:'[]'" json:"items"`
	ClaimedAt   *time.Time      `gorm:"column:claimed_at" json:"claimed_at,omitempty"`
	PublishedAt *time.Time      `gorm:"column:published_at" json:"published_at,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Campaign    Campaign        `gorm:"foreignKey:CampaignID" json:"campaign,omitempty"`
}

// CAPFile stores an uploaded CAP file with its parsed metadata.
type CAPFile struct {
	ID          uuid.UUID       `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Filename    string          `gorm:"not null" json:"filename"`
	AID         string          `gorm:"not null" json:"aid"`
	FileData    []byte          `gorm:"type:bytea;not null" json:"-"`
	FileSize    int             `gorm:"not null" json:"file_size"`
	SHA256Hash  string          `gorm:"column:sha256_hash;not null" json:"sha256_hash"`
	LoadFileHex string          `gorm:"not null" json:"load_file_hex"`
	Sections    json.RawMessage `gorm:"type:jsonb;not null;default:'[]'" json:"sections"`
	UploadedBy  *string         `json:"uploaded_by,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// Script represents a reusable OTA command script.
type Script struct {
	ID           uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Name         string    `gorm:"not null" json:"name"`
	Description  *string   `json:"description,omitempty"`
	TargetTAR    string    `gorm:"column:target_tar;not null" json:"target_tar"`
	Commands     string    `gorm:"not null" json:"commands"`
	CommandCount int       `gorm:"not null;default:0" json:"command_count"`
	Version      int       `gorm:"not null;default:1" json:"version"`
	UpdatedBy    *string   `json:"updated_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ScriptVersion is one saved state of a script.
type ScriptVersion struct {
	ScriptID    uuid.UUID `gorm:"type:uuid;primaryKey" json:"script_id"`
	Version     int       `gorm:"primaryKey" json:"version"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	TargetTAR   string    `gorm:"column:target_tar" json:"target_tar"`
	Commands    string    `json:"commands"`
	SavedBy     *string   `json:"saved_by"`
	SavedAt     time.Time `json:"saved_at"`
}

// CardGroup represents a named collection of cards for targeting campaigns.
type CardGroup struct {
	ID          uuid.UUID         `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Name        string            `gorm:"uniqueIndex;not null" json:"name"`
	Description *string           `json:"description,omitempty"`
	Rule        json.RawMessage   `gorm:"type:jsonb" json:"rule,omitempty"` // nil: the members are listed
	CreatedAt   time.Time         `json:"created_at"`
	Members     []CardGroupMember `gorm:"foreignKey:CardGroupID" json:"members,omitempty"`
}

// CardGroupMember associates a card with a card group.
type CardGroupMember struct {
	CardGroupID uuid.UUID `gorm:"type:uuid;primaryKey" json:"card_group_id"`
	CardID      uuid.UUID `gorm:"type:uuid;primaryKey" json:"card_id"`
	CardGroup   CardGroup `gorm:"foreignKey:CardGroupID" json:"card_group,omitempty"`
	Card        Card      `gorm:"foreignKey:CardID" json:"card,omitempty"`
}

// CardExecutionState tracks per-card execution state within a campaign (Postgres).
type CardExecutionState struct {
	CardID        uuid.UUID  `gorm:"type:uuid;primaryKey" json:"card_id"`
	CampaignID    uuid.UUID  `gorm:"type:uuid;primaryKey;index" json:"campaign_id"`
	Status        string     `gorm:"not null;default:'pending'" json:"status"`
	CurrentStep   int        `gorm:"not null;default:0" json:"current_step"`
	RetryCount    int        `gorm:"not null;default:0" json:"retry_count"`
	LastMsgID     *uuid.UUID `gorm:"type:uuid" json:"last_msg_id,omitempty"`
	LastSMPPID    string     `gorm:"column:last_smpp_id" json:"last_smpp_id"`
	LastError     string     `json:"last_error"`
	TransitionSeq int64      `gorm:"not null;default:0" json:"transition_seq"`
	Counter       int64      `gorm:"not null;default:0" json:"counter"`
	MayHaveRun    string     `gorm:"not null;default:''" json:"may_have_run"` // message ids, separated by commas
	UpdatedAt     time.Time  `gorm:"not null" json:"updated_at"`
}

// CampaignStatsRow is a row of the campaign_stats view: counts of the latest
// state of each card in a campaign (read-only).
type CampaignStatsRow struct {
	CampaignID uuid.UUID `gorm:"type:uuid;primaryKey" json:"campaign_id"`
	Total      int64     `gorm:"not null;default:0" json:"total"`
	Pending    int64     `gorm:"not null;default:0" json:"pending"`
	Queued     int64     `gorm:"not null;default:0" json:"queued"`
	InProgress int64     `gorm:"not null;default:0" json:"in_progress"`
	Completed  int64     `gorm:"not null;default:0" json:"completed"`
	Failed     int64     `gorm:"not null;default:0" json:"failed"`
	Unknown    int64     `gorm:"not null;default:0" json:"unknown"`
	Skipped    int64     `gorm:"not null;default:0" json:"skipped"`
}

// CardLease records the campaign that currently exchanges with a card. A card
// runs one campaign at a time; other campaigns' cards wait in status "queued".
type CardLease struct {
	CardID     uuid.UUID `gorm:"type:uuid;primaryKey" json:"card_id"`
	CampaignID uuid.UUID `gorm:"type:uuid;not null;index" json:"campaign_id"`
	AcquiredAt time.Time `gorm:"not null" json:"acquired_at"`
}

// APIKey is a named API key for a machine, with a role (viewer, operator,
// key_custodian, admin). Only the SHA-256 of the key is stored; the key
// itself is shown once at creation.
type APIKey struct {
	ID         uuid.UUID  `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	Name       string     `gorm:"uniqueIndex;not null" json:"name"`
	Prefix     string     `gorm:"not null" json:"prefix"`
	KeyHash    []byte     `gorm:"type:bytea;uniqueIndex;not null" json:"-"`
	Role       string     `gorm:"not null" json:"role"`
	CreatedBy  *string    `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

// User is a person who signs in to the console. Users are disabled, never
// deleted, so the audit trail keeps their names.
type User struct {
	ID                 uuid.UUID  `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Username           string     `gorm:"not null"`
	DisplayName        string     `gorm:"not null"`
	Role               string     `gorm:"not null"`
	PasswordHash       string     `gorm:"not null"`
	MustChangePassword bool       `gorm:"not null"`
	CreatedBy          *string    ``
	CreatedAt          time.Time  ``
	UpdatedAt          time.Time  ``
	LastSignInAt       *time.Time ``
	DisabledAt         *time.Time ``
}

// TableName overrides for GORM table name resolution.

func (Profile) TableName() string            { return "profiles" }
func (Application) TableName() string        { return "applications" }
func (Card) TableName() string               { return "cards" }
func (CardCounter) TableName() string        { return "card_counters" }
func (Campaign) TableName() string           { return "campaigns" }
func (CampaignCommand) TableName() string    { return "campaign_commands" }
func (CampaignTarget) TableName() string     { return "campaign_targets" }
func (CampaignShard) TableName() string      { return "campaign_shards" }
func (CAPFile) TableName() string            { return "cap_files" }
func (Script) TableName() string             { return "scripts" }
func (CardGroup) TableName() string          { return "card_groups" }
func (CardGroupMember) TableName() string    { return "card_group_members" }
func (CardExecutionState) TableName() string { return "card_execution_states" }
func (CampaignStatsRow) TableName() string   { return "campaign_stats" }
func (CardLease) TableName() string          { return "card_leases" }
func (APIKey) TableName() string             { return "api_keys" }
func (User) TableName() string               { return "users" }
