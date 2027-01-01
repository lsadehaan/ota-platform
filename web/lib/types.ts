// Types for the OTA Platform REST API v1 (docs/api-v1.md).

/** Roles, the same for users, API keys and users of the IDNTEQ console. */
export type Role = "viewer" | "operator" | "key_custodian" | "admin"

/** What a role allows: read < operate; keys (card keys); admin (everything). */
export type Permission = "read" | "operate" | "keys" | "admin"

export interface Page<T> {
  data: T[]
  total: number
  page: number
  page_size: number
  total_pages: number
}

export interface Me {
  /** user: signed in here; key: an API key; console: forwarded by the IDNTEQ console */
  kind: "user" | "key" | "console"
  id: string
  name: string
  display_name?: string
  role: Role
  permissions: Permission[]
  must_change_password?: boolean
}

export interface ApiKey {
  id: string
  name: string
  role: Role
  prefix: string
  created_by: string | null
  created_at: string
  last_used_at: string | null
  revoked_at: string | null
}

export interface User {
  id: string
  username: string
  display_name: string
  role: Role
  must_change_password: boolean
  created_by: string | null
  created_at: string
  last_sign_in_at: string | null
  disabled_at: string | null
}

export interface AuditEvent {
  id: number
  at: string
  actor_kind: "user" | "key" | "console" | "engine" | "anonymous"
  actor_id: string
  actor_name: string
  actor_role: string
  action: string
  object_type: string
  object_id: string
  outcome: "ok" | "denied" | "failed"
  status: number
  summary: string
  details: Record<string, unknown> | null
  remote_addr: string
}

export interface KeystoreStatus {
  backend: string
  master_key_id: string
  keys: number
  cards: number
  imports: number
  last_import_at: string | null
}

export interface CreatedApiKey extends ApiKey {
  key: string
}

export interface RuntimeConfig {
  product_name: string
  sim_view_url: string
  lab: boolean
  /** How long the message log keeps SMS; 0 for ever. */
  message_retention_days: number
}

// Profiles and applications

export const ALGOS = ["DES", "AES"] as const
export const KIC_MODES = ["DES_CBC", "TRIPLE_DES_CBC_2_KEYS", "TRIPLE_DES_CBC_3_KEYS", "AES_CBC"] as const
export const KID_MODES = ["DES_CBC", "TRIPLE_DES_CBC_2_KEYS", "TRIPLE_DES_CBC_3_KEYS", "AES_CMAC"] as const
export const CERT_MODES = ["NO_SECURITY", "RC", "CC"] as const
export const COUNTER_MODES = [
  "NO_COUNTER",
  "COUNTER_NO_REPLAY",
  "COUNTER_MUST_BE_HIGHER",
  "COUNTER_MUST_BE_ONE_HIGHER",
] as const
export const POR_MODES = ["NO_REPLY", "REPLY_ALWAYS", "REPLY_ON_ERROR"] as const
export const POR_PROTOCOLS = ["SMS_DELIVER_REPORT", "SMS_SUBMIT"] as const

export type Algo = (typeof ALGOS)[number]

export interface ApplicationFields {
  name: string
  tar: string
  kic_algo: Algo
  kic_mode: (typeof KIC_MODES)[number]
  kid_algo: Algo
  kid_mode: (typeof KID_MODES)[number]
  certification_mode: (typeof CERT_MODES)[number]
  ciphered: boolean
  counter_mode: (typeof COUNTER_MODES)[number]
  por_mode: (typeof POR_MODES)[number]
  por_protocol: (typeof POR_PROTOCOLS)[number]
  por_ciphered: boolean
  por_cert_mode: (typeof CERT_MODES)[number]
}

export interface Application extends ApplicationFields {
  id: string
  profile_id: string
}

export interface ProfileFields {
  name: string
  pid: number
  dcs: number
  buffer_size: number
  max_concat_sms: number
}

export interface Profile extends ProfileFields {
  id: string
  created_at: string
  card_count: number
  applications: Application[]
}

export interface Preset {
  id: string
  name: string
  description: string
  profile: ProfileFields
  application: ApplicationFields
}

// Cards

export interface Card {
  id: string
  iccid: string
  imsi: string
  msisdn: string
  profile_id: string
  profile_name: string
  status: string
  /** The SCP80 key set the card's OTA SMS are secured with. */
  kvn: number
  key_state: "rotation_not_applied" | "needs_attention" | null
  key_state_at: string | null
  created_at: string
  busy_campaign_id: string | null
}

export interface CardCounter {
  application_id: string
  application_name: string
  tar: string
  counter_mode: string
  /** the last counter the engine used; the next command uses a higher one */
  counter: number
  counter_hex: string
  last_por: { counter: string; status_code: number; status_text: string; at: string } | null
  /** the card's last answer refused the counter */
  out_of_step: boolean
}

/** GET /cards/:id/counters: one entry per application, with the card-level facts. */
export interface CardCounters {
  data: CardCounter[]
  /** ENGINE_COUNTER_FLOOR=unix_time: new counters are at least the unix time */
  time_floor: boolean
  /** a running or paused campaign the card is in; no resync until it ends */
  busy: string
}

/** When a campaign may send: between start and end (HH:MM) in time_zone, on days (1 Monday … 7 Sunday; none: every day). */
export interface SendWindow {
  start: string
  end: string
  time_zone: string
  days?: number[]
}

export type StartApproval = "off" | "key_changes" | "all"

export interface EngineSettings {
  start_approval: StartApproval
  default_send_window: SendWindow | null
  message_retention_days: number
  card_state_retention_days: number
  /** No card results are deleted before this (the week after an upgrade that set the period). */
  card_state_retention_from: string | null
  messages_deleted_before: string | null
  campaign_globe: boolean
  updated_by: string | null
  updated_at: string | null
  smsc_rate_cap_sms_per_sec: number | null
  product_name: string
  sim_view_url: string
  lab: boolean
  instance: string
  version: string
  commit: string
  default_max_attempts: number
  environment: { name: string; value: string }[]
}

export interface CardGroupRule {
  iccid_from?: string
  iccid_to?: string
  imsi_prefix?: string
  profile_id?: string
}

export interface CardGroup {
  id: string
  name: string
  description?: string | null
  created_at: string
  member_count?: number
  members?: Card[]
  rule?: CardGroupRule | null
}

export interface CardImportResult {
  dry_run: boolean
  /** Cards in the file. */
  cards: number
  created: number
  skipped: number
  errors: number
  details: string[]
  warnings: string[]
  preview: { line: number; iccid: string; imsi: string; msisdn: string; profile_name: string }[]
}

// Files and templates

export interface EFInfo {
  fid: string
  name: string
  df: string
  structure: string
  size: number
  description?: string
}

export type TemplateParamType = "plmn_list" | "string" | "hex" | "fid" | "int"

export interface TemplateParam {
  name: string
  label: string
  type: TemplateParamType
  required?: boolean
  help?: string
  default?: unknown
}

export interface Template {
  id: string
  name: string
  category: "rfm" | "ram" | string
  available: boolean
  description: string
  params?: TemplateParam[]
}

export interface TemplateBuild {
  template_id: string
  summary: string
  script_hex: string
  apdus: { apdu_hex: string; description: string }[]
}

// Campaigns

export type CampaignStatus =
  | "draft"
  | "scheduled"
  | "running"
  | "paused"
  | "completed"
  | "completed_with_errors"
  | "failed"
  | "aborted"

export interface CampaignStats {
  total: number
  pending: number
  queued: number
  in_progress: number
  completed: number
  failed: number
  unknown: number
  skipped: number
  progress_percent: number
}

export interface CampaignCommand {
  sequence: number
  application_id: string
  application_name: string
  tar: string
  script_hex: string
  expect_response: boolean
}

export interface Campaign {
  id: string
  name: string
  status: CampaignStatus
  campaign_type: "rfm" | "script" | string
  template_id: string | null
  template_params: Record<string, unknown> | null
  summary: string
  max_attempts: number
  throttle_sms_per_sec: number | null
  scheduled_at: string | null
  started_at: string | null
  completed_at: string | null
  created_at: string
  updated_at: string
  created_by: string | null
  send_window: SendWindow | null
  send_window_open: boolean | null
  send_window_changes_at: string | null
  approval_required: boolean
  approved_by: string | null
  approved_at: string | null
  card_results_deleted: boolean
  /** The card results are not deleted before this; null: unfinished, for ever or gone. */
  card_results_until: string | null
  /** Set if some of the campaign's SMS are gone: those from before this. */
  messages_deleted_before: string | null
  stats: CampaignStats
  commands?: CampaignCommand[]
  /** Of one running campaign: why its SMS wait at the engine now. */
  held_by?: "smsc_load" | "no_load_signal"
  /** Of one running campaign: cards whose SMS the SMSC keeps until the phone is back. */
  waiting_for_phone?: number
}

export interface CreateCampaignBody {
  name: string
  template?: { id: string; params: Record<string, unknown> }
  application_id?: string
  commands?: { application_id: string; script_hex: string; expect_response: boolean }[]
  card_ids?: string[]
  card_group_id?: string
  profile_ids?: string[]
  max_attempts?: number
  throttle_sms_per_sec?: number
  scheduled_at?: string | null
  send_window?: SendWindow | null
  start: boolean
}

export interface CreateKeyRotationBody {
  name: string
  application_id: string
  to_kvn: number
  new_keys: "generated" | "imported"
  card_ids?: string[]
  card_group_id?: string
  profile_ids?: string[]
  max_attempts?: number
  throttle_sms_per_sec?: number
  scheduled_at?: string | null
  send_window?: SendWindow | null
  start: boolean
}

export type CampaignCardStatus =
  | "pending"
  | "queued"
  | "awaiting_dlr"
  | "awaiting_por"
  | "awaiting_session"
  | "in_session"
  | "completed"
  | "failed"
  | "unknown"
  | "skipped"

export interface PoR {
  status_code: number
  status_text: string
  ok: boolean
  authenticated: boolean
  tar: string
  counter: string | number
  commands_executed: number
  last_sw: string
  response_data_hex: string
  transport: "deliver_report" | "mo_sms" | string
}

export interface CampaignCard {
  card_id: string
  iccid: string
  imsi: string
  msisdn: string
  status: CampaignCardStatus
  step: number
  total_steps: number
  attempts: number
  last_error: string
  updated_at: string
  last_mt_id: string | null
  por: PoR | null
  response_data_hex: string
}

// Messages

export interface Message {
  id: string
  campaign_id: string | null
  card_id: string
  msisdn: string
  direction: "MT" | "MO" | string
  status: string
  created_at: string
  updated_at: string
  counter: string | number | null
  smpp_message_id: string | null
  dlr_status: string | null
  script_hex: string
  secured_hex: string
  mt_id: string | null
  mo_id: string | null
  deliver_report_hex: string
  error: string
  por: PoR | null
}

// Scripts and CAP files

export interface Script {
  id: string
  name: string
  description?: string | null
  target_tar: string
  commands: string
  command_count: number
  version: number
  updated_by?: string | null
  created_at: string
  updated_at: string
}

export interface ScriptVersion {
  script_id: string
  version: number
  name: string
  description?: string | null
  target_tar: string
  commands: string
  saved_by?: string | null
  saved_at: string
}

export interface CAPFile {
  id: string
  filename: string
  aid: string
  file_size: number
  sha256_hash: string
  load_file_hex?: string
  sections: Record<string, number>
  uploaded_by?: string | null
  created_at: string
}

export interface CAPPreview {
  cap_file_id: string
  aid: string
  max_block_size: number
  total_apdus: number
  apdus: { type: string; apdu: string }[]
}

// Dashboard and monitoring

export interface DashboardKPIs {
  total_cards: number
  active_campaigns: number
  total_campaigns: number
  messages_today: number
  mt_messages: number
  mo_messages: number
  delivered_messages: number
  undelivered_messages: number
  /** The SMSC cannot say whether the phone got them. */
  unknown_messages: number
  success_rate: number
}

export interface ThroughputPoint {
  timestamp: string
  sent: number
  delivered: number
  failed: number
  unknown: number
}

export interface ActivityEntry {
  id: string
  campaign_id?: string | null
  card_id: string
  msisdn: string
  iccid: string
  direction: string
  status: string
  dlr_status?: string | null
  por_status_code?: number | null
  created_at: string
  updated_at: string
}

export interface Health {
  status: string
  timestamp: string
  components: { name: string; status: string; details?: string; latency_ms: number }[]
}

export interface ErrorCount {
  key: string
  count: number
}

export interface ErrorSummary {
  status_errors: ErrorCount[]
  dlr_errors: ErrorCount[]
  por_errors: ErrorCount[]
  campaign_errors: { campaign_id: string; campaign_name: string; failed_count: number }[]
}

// SIM view (separate read-only lab service)

export interface SimCardSummary {
  id: string
  label: string
  description: string
  route: string
  iccid: string
  imsi: string
  msisdn: string
}

// A file of the card as the SIM view reads it. Secret files are listed with
// hidden: true and a reason only; files with keys inside come with hex: null
// and a note on what was removed (redacted).
export interface SimFile {
  path: string
  fid: string
  name: string
  df: string
  hidden?: boolean
  reason?: string
  redacted?: string
  structure?: "transparent" | "linear_fixed" | "cyclic" | string
  size?: number
  record_len?: number | null
  hex?: string | null
  decoded?: { summary?: string; fields?: Record<string, unknown> } | null
  mtime?: string
}

export interface SimCardDetail extends SimCardSummary {
  updated_at: string
  files: SimFile[]
}

export interface CardKeyInfo {
  kvn: number
  kid: number
  type: string
  usage: string
  algorithm: string
  length: number
  kcv: string
  kcv_method: string
  kcv_source: string
  status: string
  import_batch_id: string | null
  source_file: string | null
  source_line: number | null
  updated_at: string
}

export interface SCP81Status {
  enabled: boolean
  admin_path?: string
  connect_ip?: string
  connect_port?: number
  http_host?: string
  rfm_aid?: string
  psk_methods: string[]
}

export interface CardSCP81 {
  sd_aid: string
  eid?: string
  identity_format: "sgp02" | "opaque"
  opaque_identity?: string
  kvn: number
  psk_kid: number
  psk_source: "stored" | "derived"
  psk_method?: string
  psk_master_keys?: string[]
  connect_ip: string | null
  connect_port: number | null
  http_host?: string
  endpoint_source: "card" | "group" | "deployment"
}

export interface SCP81Session {
  id: string
  campaign_id: string | null
  card_id: string
  status: string
  cipher: string | null
  tls_version: string | null
  max_fragment_length: number | null
  resumes: number
  steps: unknown[] | null
  error: string | null
  created_at: string
  finished_at: string | null
  iccid?: string
  campaign_name?: string | null
}

export interface KeyImportBatch {
  id: string
  source: string
  mode: "insert-only" | "upsert"
  verify_kcv: boolean
  cards: number
  keys: number
  created_by: string
  created_at: string
}

export interface KeyFileIssue {
  line?: number
  severity: string
  field?: string
  message: string
}

export interface KeyImportResult {
  batch_id?: string
  dry_run: boolean
  cards: number
  keys: number
  inserted: number
  updated: number
  results: { iccid: string; line: number; card_id?: string; status: "inserted" | "updated" | "rejected"; inserted: number; updated: number }[]
  error_count: number
}

export interface KeyFileImport {
  result: KeyImportResult
  file: {
    name: string
    format: string
    cards: number
    key_sets: number
    keys: number
    warnings: KeyFileIssue[]
    skipped: string[]
  }
}

export interface SMSCLink {
  host: string
  port: number
  system_id: string
  source_addr: string
  connections: number
  window_size: number
  tls: boolean
  state: "bound" | "partly_bound" | "not_bound"
  active_connections: number
  window_in_use: number
  window_capacity: number
  queue_depth: number
  limited_by: "" | "window" | "rate" | "smsc_load" | "no_load_signal"
  sending: boolean
  reason: string
  changed_by: string | null
  changed_at: string | null
  rate_cap_sms_per_sec: number | null
}
