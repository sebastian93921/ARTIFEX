// ARTIFEX domain model — types used across the UI.
// Derived from functional specification section 7, key data shapes.

export type TaskStatus = "created" | "queued" | "pending" | "running" | "paused" | "done" | "failed" | "timeout";
export type EngineMode = "exploring" | "paused" | "stalled" | "idle";

export type APIKeyScope = "tasks:read" | "tasks:write" | "mcp:read" | "mcp:write";

export interface APIKeyMetadata {
  id: number;
  owner: string;
  name: string;
  scopes: APIKeyScope[];
  created_at: string;
  expires_at?: string | null;
  revoked_at?: string | null;
}

export interface CreateAPIKeyInput {
  name: string;
  scopes: APIKeyScope[];
  expires_at?: string;
}

export interface CreatedAPIKey extends APIKeyMetadata {
  key: string; // One-time secret; never persist this response.
}

export interface Task {
  id: string;
  name?: string; // Optional task name; blank/omitted falls back to description for display.
  category_id?: number;
  category_name?: string;
  pinned?: boolean;
  pinned_at?: string | null;
  description: string;
  goal: string;
  status: TaskStatus;
  created_at: string;
  created_unix?: number; // created_at as unix seconds (run-duration calc)
  completed_at?: string; // RFC3339 finish time (done/failed); "" if unfinished
  completed_unix?: number; // completed_at as unix seconds (0/undef if unfinished)
  last_activity_unix?: number; // unix seconds of the last activity (0/undef if none)
  paused?: boolean;
  queued?: boolean;
  active?: boolean;
  in_flight?: number;
  findings?: { critical: number; high: number; medium: number; low: number }; // Registered finding counts by severity.
  last_activity?: string;
  stalled?: boolean;
  goals_total?: number;
  goals_met?: number;
  engine_mode?: EngineMode;
  tokens?: TokenTotal; // whole-task token consumption
  llm_profile_id?: number; // LLM profile used; absent = default profile
  llm_profile_ids?: number[]; // ordered task-level failover chain
  active_llm_profile_id?: number; // profile used by the next LLM call
  llm_failover_state?: "default" | "ready" | "chain_exhausted" | string;
  llm_failover_reason?: string;
  source_task_ids?: string[]; // directly related tasks inherited as read-only context
  archive_blocked_by_task_id?: string; // live direct dependent that must be archived first
  company_ids?: number[]; // associated company scopes; current company assets join the task at creation
  coverage_enabled?: boolean; // Coverage feature switch set at creation, on by default; false disables calculation/display.
}

export interface TaskCategory {
  id: number;
  name: string;
  task_count: number;
  created_at: string;
  updated_at: string;
}

export interface TaskTemplate {
  id: number;
  name: string;
  description: string;
  goal: string;
  category_id?: number | null; // Preset category; null/omitted means none.
  intercept_rules?: AssetInterceptRuleInput[]; // Preset task-specific block/allow rules.
  created_at: string;
  updated_at: string;
}

export interface DeleteTaskOptions {
  delete_assets: boolean;
  delete_traffic: boolean;
  delete_files: boolean;
  delete_findings: boolean;
  delete_llm_records: boolean;
}

export interface DeleteTaskResult {
  deleted: string;
  assets_deleted: number;
  assets_detached: number;
  traffic_deleted: number;
  files_deleted: boolean;
  findings_deleted: number;
  llm_records_deleted: number;
  cleanup_warning?: string;
}

export type TaskArchiveState =
  | "archive_queued"
  | "archiving"
  | "archive_failed"
  | "ready"
  | "restore_queued"
  | "restoring"
  | "restore_failed"
  | "delete_queued"
  | "deleting"
  | "delete_failed";

export interface TaskArchiveTokenStats {
  calls?: number;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
}

export interface TaskArchive {
  id: number;
  task_id: number;
  state: TaskArchiveState;
  phase: string;
  progress: number;
  error?: string;
  warnings?: string[];
  format_version: number;
  sha256?: string;
  original_size: number;
  compressed_size: number;
  task_name: string;
  task_description: string;
  task_goal: string;
  original_status: TaskStatus;
  category_id?: number;
  category_name?: string;
  source_task_ids: number[];
  remaining_timeout_seconds: number;
  data_counts: Record<string, number>;
  aggregate_stats: {
    tokens?: TaskArchiveTokenStats;
    skills?: Record<string, number>;
    tools?: Record<string, number>;
    findings?: Record<string, number>;
  };
  archived_at?: string;
  requested_at: string;
  created_at: string;
  updated_at: string;
}

export interface TaskArchivePage {
  items: TaskArchive[];
  total: number;
  page: number;
  size: number;
}

export interface ArchiveBatchItem {
  id: string;
  archive_id?: number;
  ok: boolean;
  queued: boolean;
  error?: string;
}

// ---- Asset graph (global, shared across tasks) ----
export type AssetType =
  | "company"
  | "domain"
  | "ip"
  | "port"
  | "service"
  | "site"
  | "endpoint"
  | "parameter"
  | "tech"
  | "credential"
  | "data";

export type NodeState = "observed" | "confirmed" | "tombstoned";

export interface AssetNode {
  id: string;
  type: AssetType;
  name: string;
  key: string; // nkey
  value?: string;
  company_id?: string; // Owning company asset ID; empty means unassigned.
  state: NodeState;
  confidence: number; // 0..1
  attrs?: Record<string, unknown>;
  first_seen: string;
  last_seen: string;
}

export type AssetRel =
  | "owns"
  | "resolves"
  | "exposes"
  | "runs"
  | "serves"
  | "has_endpoint"
  | "has_param"
  | "fingerprinted"
  | "authenticates_as"
  | "reachable"
  | "has_subdomain";

export interface Edge {
  src: string;
  dst: string;
  rel: AssetRel | ExploreRel;
}

// Task asset view — server-side enriched, paginated.
export interface TaskAssetRef {
  id: string;
  name?: string;
  key: string;
  attrs?: Record<string, unknown>;
}

export interface TaskAssetItem extends AssetNode {
  techs?: TaskAssetRef[];
  auth?: TaskAssetRef[];
  params?: TaskAssetRef[];
}

export interface TaskAssetView {
  counts: Record<string, number>;
  total: number;
  items: TaskAssetItem[];
}

// ---- New unified asset model (new backend) ----
export type NewAssetType = "root_domain" | "ip" | "subdomain" | "app" | "service" | "endpoint";

export interface Asset {
  id: number;
  type: NewAssetType;
  company_id?: number;
  task_ids: number[];
  domain?: string;
  root_domain?: string;
  ip?: string;
  c_segment?: string;
  port?: number;
  icp?: string;
  bound_domains?: string[];
  open_ports?: { port: number; service?: string }[];
  record_type?: string;
  record_value?: string[] | string;
  bundle_id?: string;
  app_name?: string;
  category?: string;
  app_description?: string;
  app_icp?: string;
  url?: string;
  service_type?: string;
  service_name?: string;
  favicon_mmh3?: string;
  status_code?: number;
  content_length?: number;
  page_title?: string;
  technologies?: string[];
  auth?: Record<string, unknown>[];
  method?: string;
  params?: Record<string, unknown>[];
  extra?: Record<string, unknown>;
  last_seen: string;
  task_source?: string;
  task_source_summary?: string;
  task_source_node_id?: number;
}

export interface IntentAsset {
  intent_id: number | string;
  asset_id: number;
  type: NewAssetType;
  label: string;
  source: string;
  source_summary: string;
  source_node_id?: number;
  source_task_id: number;
  inherited: boolean;
}

export interface TaskAssetMutation {
  requested: number;
  attached: number;
  existing: number;
}

export interface TaskAssetScopeMutation {
  requested: number;
  assets_linked: number;
  assets_existing: number;
  scopes_added: number;
  scopes_existing: number;
}

// ---- Asset coverage graph (per task) ----
// Force-directed coverage node keys: assets a:<id>, companies c:<id>,
// and missing root-domain asset rows r:<domain>. in_scope=false identifies gray connector context nodes.
export interface CoverageGraphNode {
  key: string;
  kind: "company" | "root_domain" | "subdomain" | "ip" | "service" | "app" | "endpoint";
  label: string;
  tested: boolean;
  in_scope: boolean;
  asset_id?: number;
  company_id?: number;
  domain?: string;
  root_domain?: string;
  ip?: string;
  url?: string;
  port?: number;
  service_type?: string;
  app_name?: string;
  page_title?: string;
  status_code?: number;
}

export interface CoverageGraphEdge {
  src: string;
  dst: string;
}

export interface CoverageGraphData {
  nodes: CoverageGraphNode[];
  edges: CoverageGraphEdge[];
}

// Asset-linked intents/facts/findings in a task graph, for coverage drawers.
export interface CoverageAssetRef {
  id: number;
  kind: string;
  state: string;
  summary: string;
  source_task_id?: string;
  inherited?: boolean;
}
export interface CoverageAssetRefs {
  intents: CoverageAssetRef[];
  facts: CoverageAssetRef[];
  findings: CoverageAssetRef[];
}

// ---- Workspace file manager (workDir) ----
export interface WorkspaceEntry {
  name: string;
  path: string; // workspace-relative, forward slashes
  dir: boolean;
  size: number;
  mtime: number; // unix millis
}
export interface WorkspaceListing {
  path: string;
  entries: WorkspaceEntry[];
}
export interface WorkspaceFile {
  path: string;
  size: number;
  binary: boolean;
  too_large?: boolean;
  content?: string;
}

// A test scope entry defines the coverage denominator and authorization boundary.
export interface TaskScopeRow {
  id: number;
  task_id: number;
  kind: "company" | "root_domain" | "subdomain" | "ip" | "cidr" | "icp" | "keyword";
  company_id?: number;
  company_name?: string; // Resolved by backend companies JOIN; populated only for kind=company.
  domain?: string;
  net?: string;
  value?: string;
  source: "auto" | "agent" | "manual";
  reason?: string;
}

export type CompanyScopeKind = "domain" | "ip" | "cidr" | "icp" | "keyword";

// Structured asset-scope rules submitted when creating a company.
export interface CompanyScopeRule {
  kind: CompanyScopeKind;
  value: string;
}

// Scope-write results: errors identify invalid submitted rows; warnings identify preexisting unrelated data
// that may distort ownership, such as assets storing hostnames in IP fields.
export interface CompanyScopeMutation {
  added: number;
  skipped: number;
  invalid: number;
  errors?: string[];
  warnings?: string[];
}

// Company asset-scope rule, the sole source of ownership truth.
export interface ScopeRow {
  id: number;
  company_id: number;
  kind: CompanyScopeKind;
  domain?: string; // Populated for kind=domain.
  net?: string; // Populated for kind=ip or cidr.
  value?: string; // May be returned directly by the backend for kind=icp or keyword.
  raw: string; // Original user input for display and form refill.
  reason?: string;
}

// Company combines a type=company asset node, icon, asset count, and scope rules.
export interface Company {
  id: number;
  name: string;
  logo?: string; // Remote icon URL; empty falls back to the name initial.
  asset_count: number;
  scope?: ScopeRow[];
}

// ---- Exploration graph (per task) ----
export type ExploreKind = "task" | "begin" | "goal" | "intent" | "fact" | "finding" | "hint" | "digest";
export type GoalState = "open" | "met" | "abandoned";
export type IntentState = "open" | "running" | "paused" | "done" | "blocked" | "exhausted" | "stopped";
export type FindingState = "confirmed" | "dismissed";
export type HintState = "active" | "consumed";
export type ExploreRel = "spawns" | "derived_from" | "yields" | "proves" | "covers";

export interface TaskNode {
  id: string;
  type: ExploreKind;
  payload?: string;
  priority: number; // 0..10
  state: string; // GoalState | IntentState | FindingState | HintState
  origin: string;
  ts: string;
  source_task_id?: string;
  inherited?: boolean;
  delete_reason?: string; // Deletion reason for soft-deleted intents (state='deleted').
}

// Broadcast page contains creation-ordered nodes, related edges, and opposite nodes indexed in refs,
// explaining origins and outputs without loading the whole graph.
export interface ExplorationNodePage {
  items: TaskNode[];
  total: number;
  page: number;
  size: number;
  edges: Edge[];
  refs: Record<string, TaskNode>;
  // Node-ID-to-anchored-assets map for page nodes and neighbors, shown on expansion.
  assets: Record<string, FindingAsset[]>;
}

export interface ExplorationNodeQuery {
  page?: number;
  size?: number;
  kinds?: ExploreKind[];
  states?: string[];
  q?: string;
  order?: "asc" | "desc";
}

// Objective-card data with payload already parsed into text/vulnclass by the backend.
export interface TaskGoal {
  id: string;
  text: string;
  vulnclass?: string;
  state: string; // GoalState
  origin?: string;
  ts: string;
}

// Constraint-card data: allow permits and deny prohibits.
export type ConstraintKind = "allow" | "deny";
export interface TaskConstraint {
  id: string;
  kind: ConstraintKind;
  text: string;
  origin?: string;
  ts?: string;
}

// ---- Findings ----
export type Severity = "critical" | "high" | "medium" | "low";

// Resolution states: pending, in progress, confirmed, resolved, fixed, false positive, ignored, duplicate, risk accepted.
export type FindingStatus =
  | "pending"
  | "in_progress"
  | "confirmed"
  | "resolved"
  | "fixed"
  | "false_positive"
  | "ignored"
  | "duplicate"
  | "risk_accepted";

// FindingAsset references a bound asset with its label prerendered by the backend.
export interface FindingAsset {
  id: string;
  type: string;
  label: string;
}

export interface Finding {
  traffic_count?: number;
  evidence_version?: number;
  report_evidence_version?: number;
  report_stale?: boolean;
  id: string;
  finding_id?: string; // Independent findings-table row ID used for updates/details; legacy task nodes may lack it.
  vulnclass: string;
  name?: string; // Vulnerability name; empty display falls back to vulnclass.
  severity: Severity;
  status: FindingStatus;
  summary: string;
  evidence: string;
  report?: string; // Detailed Markdown report returned only by details, empty in lists.
  intent_id?: string;
  param_id?: string;
  task_id?: string;
  task_description?: string;
  source_task_id?: string;
  inherited?: boolean;
  assets?: FindingAsset[];
  ts: string;
}

// FindingsPage is the server-paginated findings response.
export interface FindingsPage {
  items: Finding[];
  total: number;
  page: number;
  page_size: number;
}

export interface FindingGroup {
  task_id: string | number | null;
  task_name?: string; // Optional task name; blank/omitted means unnamed.
  task_description: string;
  task_status: string;
  count: number;
  critical: number;
  high: number;
  medium: number;
  low: number;
  last_found_at: string;
}

export interface FindingGroupsPage {
  items: FindingGroup[];
  total: number;
  finding_total: number;
  page: number;
  page_size: number;
}

export interface FindingDeepenResponse {
  task_id: string;
  intent_id: string;
  state: IntentState;
  queued: boolean;
}

// FindingStats aggregates all findings for cards and type options, independent of pagination.
export interface FindingStats {
  total: number;
  pending: number;
  critical: number;
  high: number;
  medium: number;
  low: number;
  vulnclasses: string[];
  tasks: FindingTaskOption[];
}

// FindingTaskOption lists tasks with findings, descriptions, and counts. Empty description indicates deletion,
// so the frontend falls back to the task ID.
export interface FindingTaskOption {
  id: string | number;
  name?: string; // Optional task name; blank/omitted means unnamed.
  description: string;
  count: number;
}

// FindingQuery contains pagination, filters, and sort parameters.
export interface FindingQuery {
  page: number;
  pageSize: number;
  severity?: "all" | Severity;
  status?: "all" | FindingStatus;
  vulnclass?: string;
  task?: string; // Task ID; all or empty disables task filtering.
  query?: string;
  sort?: "severity" | "time";
  // Asset-tree node key selects its entire subtree; empty disables asset filtering.
  assetScope?: string;
}

// Findings by asset.
export type FindingAssetKind = "company" | "root_domain" | "subdomain" | "ip" | "service" | "app" | "endpoint" | "none";

// FindingAssetNode keys include a:<id> assets, c:<id> companies,
// r:<domain> roots without asset rows, and __none__ for unassigned assets.
export interface FindingAssetNode {
  key: string;
  parent?: string;
  kind: FindingAssetKind;
  label: string;
  asset_id?: number;
  company_id?: number;
  self: number; // Findings attached directly to this asset.
  total: number; // Includes descendants, deduplicated by finding.
  critical: number;
  high: number;
  medium: number;
  low: number;
  last_found_at: string;
}

export interface FindingAssetTree {
  nodes: FindingAssetNode[];
  finding_total: number;
  truncated: boolean;
  dropped_kinds?: string[];
}

// FINDING_UNASSIGNED_ASSET corresponds to backend db.FindingUnassignedAsset.
export const FINDING_UNASSIGNED_ASSET = "__none__";

// ---- Activity / sessions ----
export type ActivityKind =
  | "tool_use"
  | "tool_result"
  | "text"
  | "thinking"
  | "result"
  | "user"
  | "intent" // LLM-generated exploration objective leading a worker session (UI-synthesized)
  | "round" // planner round boundary marker (engine-emitted)
  | "usage" // live cumulative token usage (per model turn); not rendered
  | "llm_switch" // automatic/manual task-level LLM switch
  | "llm_failover" // task-level provider switch / chain exhaustion audit event
  | "artifact" // a file the agent published from its conversation workspace
  | "workspace" // workspace audit note (e.g. cleanup)
  | "intercept_request"; // user-approval request from the intercept layer

// ConversationPreviewKind is how the workspace API says a file may be opened.
export type ConversationPreviewKind = "html" | "image" | "text" | "download";

// ArtifactMeta is the transcript card payload stored with kind="artifact".
export interface ArtifactMeta {
  artifact_id: number;
  name: string;
  path: string;
  size: number;
  mime: string;
  title?: string;
  preview: ConversationPreviewKind;
}

// ConversationArtifact is one published file of a chat thread.
export interface ConversationArtifact {
  id: number;
  conversation_id: number;
  path: string;
  name: string;
  size: number;
  mime: string;
  title?: string;
  created_at: string;
  updated_at: string;
  preview: ConversationPreviewKind;
  download_url: string;
  preview_url?: string;
}

export interface ConversationWorkspaceEntry {
  name: string;
  path: string;
  dir: boolean;
  size: number;
  mtime: number;
  preview?: ConversationPreviewKind;
  too_large?: boolean;
}

export interface ConversationWorkspaceStats {
  files: number;
  dirs: number;
  bytes: number;
  artifacts: number;
  truncated?: boolean;
}

export interface ConversationWorkspaceListing {
  path: string;
  entries: ConversationWorkspaceEntry[];
  truncated: boolean;
  stats: ConversationWorkspaceStats;
  limits: { max_files: number; max_bytes: number; max_list_entries: number };
}

export interface ConversationWorkspaceCleanResult {
  removed_files: number;
  removed_dirs: number;
  removed_bytes: number;
  errors: string[];
  stats: ConversationWorkspaceStats;
}

// ChatAttachment path is relative to the session/task working directory, the Agent's CWD.
export interface ChatAttachment {
  name: string;
  path: string;
  size: number;
  abs?: string; // Absolute path returned for staging uploads and appended to descriptions before task creation.
}

export interface Activity {
  seq: number;
  intent_id?: string;
  worker: string; // session owner: planner | mainagent | work#1 ...
  ts: string;
  kind: ActivityKind;
  tool?: string;
  tool_use_id?: string;
  is_error?: boolean;
  summary: string;
  detail?: string;
  metadata?: {
    llm_transition?: LLMTransition;
    browser_shot?: BrowserShot; // page screenshot captured after a browser MCP call
    artifact?: ArtifactMeta; // published workspace file (kind="artifact")
    removed?: number; // workspace cleanup: files removed (kind="workspace")
    bytes?: number;
    errors?: string[];
  };
  source_task_id?: string;
  inherited?: boolean;
  main_seg?: number; // main-agent conversation segment (present only on worker="mainagent" rows)
  // token usage (present only on kind='result')
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
}

export interface LLMAuditProfile {
  id: number;
  name: string;
  format: string;
  model: string;
}

// BrowserShot is the page screenshot the backend captures after each browser MCP
// tool call. Path is relative to the data dir (the workspace download root).
export interface BrowserShot {
  path: string;
  url?: string;
  tool?: string;
  at?: number;
}

export interface LLMTransition {
  mode: "automatic" | "manual" | "exhausted";
  reason: string;
  previous?: LLMAuditProfile;
  next?: LLMAuditProfile;
}

export interface TaskLLMResolution {
  profile_id?: number;
  name: string;
  format: string;
  model: string;
  source: "task_chain" | "agent_binding" | "global_profile" | "environment" | "global";
  available: boolean;
  reason?: string;
}

export interface TaskLLMResolutions {
  mainagent: TaskLLMResolution;
  planner: TaskLLMResolution;
  worker: TaskLLMResolution;
}

// Agent triggers: P3 scheduling for custom Agents only.
export interface AgentTrigger {
  id: number;
  agent_key: string;
  enabled: boolean;
  interval_sec: number; // Timer every N seconds; 0 disables scheduling.
  on_finding: boolean; // Trigger when any task discovers a finding.
  on_goal_met: boolean; // Trigger when any task meets an objective.
  on_task_timeout: boolean; // Trigger when any task times out.
  on_tool_call: boolean; // Trigger when a selected tool call finishes.
  on_task_create: boolean; // Trigger when any task is created.
  interval_message: string; // Independent user messages for each trigger condition.
  finding_message: string;
  goal_message: string;
  task_timeout_message: string;
  tool_call_message: string;
  task_create_message: string;
  tool_names: string[]; // Selected on_tool_call tool keys, at least one.
  last_fire?: string;
}

// ---- Conversations (chat page) ----
export interface ActiveFindingRetest {
  id: number;
  finding_id: string;
  conversation_id: number;
  status: "pending" | "running";
}

export interface FindingRetest {
  id: number;
  finding_id: number;
  conversation_id: number | null;
  status: "pending" | "running" | "completed" | "failed" | "stopped";
  verdict: "" | "reproduced" | "fixed" | "inconclusive";
  notes: string;
  summary: string;
  evidence: string;
  error: string;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}

export interface Conversation {
  id: number;
  running?: boolean; // live server state, returned with the conversation list
  agent_key: string;
  title: string;
  llm_profile_id?: number;
  pinned?: boolean;
  pinned_at?: string | null;
  // Joint threads only: participant agent keys in discussion order, primary first.
  participants?: string[];
  // Queued child retest threads only: the chat conversation that requested them.
  parent_conversation_id?: number;
  created_at: string;
  updated_at: string;
}

// One entry of a conversation's sequential retest queue. Status is the queue's
// scheduling state; verdict/summary/evidence come from the child retest itself.
export type ConversationRetestStatus = "pending" | "running" | "completed" | "failed" | "stopped" | "skipped";
export type ConversationRetestVerdict = "" | "reproduced" | "fixed" | "inconclusive";

export interface ConversationRetest {
  id: number;
  parent_conversation_id: number;
  finding_id: string;
  finding_title?: string;
  finding_severity?: string;
  position: number;
  status: ConversationRetestStatus;
  // Skipped rows only: the state of the retest this queue row was deduplicated
  // onto. While it is pending/running the row is still active and later settles
  // with that retest's verdict/evidence. `retest_status` is the backend JSON
  // field; `linked_status` is accepted as the equivalent alias.
  retest_status?: ConversationRetestStatus;
  linked_status?: ConversationRetestStatus;
  verdict?: ConversationRetestVerdict;
  notes?: string;
  summary?: string;
  evidence?: string;
  evidence_truncated?: boolean;
  error?: string;
  retest_id?: number;
  conversation_id?: number;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
}

// ---- Chain analysis (finding details/list → linked A2A conversation) ----
export type ChainLinkStatus = "verified" | "potential" | "blocked";
export type ChainAnalysisStatus = "pending" | "running" | "completed" | "failed" | "stopped";

// One ordered dependency: the earlier finding enables the later one when the
// precondition holds. status says whether stored evidence establishes it.
export interface ChainLink {
  from_finding_id: number;
  to_finding_id: number;
  status: ChainLinkStatus;
  precondition?: string;
  evidence?: string;
}

// The analyst's advisory severity assessment. It never changes a finding.
export interface ChainSeverityAssessment {
  recommended?: "" | Severity;
  rationale?: string;
  demonstrated_impact?: string;
}

export interface ChainAnalysisResult {
  links: ChainLink[];
  preconditions: string[];
  severity: ChainSeverityAssessment;
  summary: string;
  report_path?: string;
}

// One chain-analysis run: the selected finding snapshots, its linked
// conversation and the stored advisory conclusion.
export interface ChainAnalysis {
  id: number;
  finding_id: number;
  conversation_id: number | null;
  finding_ids: number[];
  notes: string;
  status: ChainAnalysisStatus;
  result?: ChainAnalysisResult | null;
  error: string;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
}

// ---- Backend logs (/logs page) ----
export interface LogLine {
  seq: number;
  db_id?: number; // server_logs.id; present for DB-persisted lines
  ts: string;
  level: "info" | "warn" | "error";
  tag: string;
  text: string;
}

export type SessionRole = "mainagent" | "planner" | "worker" | "system";
export type SessionStatus = "running" | "paused" | "done" | "blocked" | "exhausted" | "pending" | "stopped" | "deleted";

// Daily token aggregate bucket (GET /api/tokens/daily).
export interface DailyTokenBucket {
  date: string; // "YYYY-MM-DD"
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

// Per-worker token usage (GET /api/exploration/tokens).
export interface TokenUsage {
  worker: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

export interface SessionTokenUsage {
  session: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

export interface BatchControlItem {
  id: string;
  ok: boolean;
  status?: string;
  queued?: boolean;
  error?: string;
}

// Per-task bulk-category results. Only deleted tasks can fail; category writes are atomic.
export interface BatchCategoryItem {
  id: string;
  ok: boolean;
  error?: string;
}

// Whole-task (all agents) token aggregate.
export interface TokenTotal {
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

// Global per-profile token spend from the llm_usage ledger (GET /api/tokens/usage).
export interface ProfileUsage {
  profile_name: string;
  calls: number;
  tasks: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

// One (profile, UTC day) token bucket for the dashboard's daily chart (new source).
export interface ProfileDayUsage {
  profile_name: string;
  date: string; // YYYY-MM-DD
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
}

// Response of GET /api/tokens/usage — the dashboard's "new" (llm_usage) token view.
export interface UsageStats {
  by_profile: ProfileUsage[];
  daily: ProfileDayUsage[];
}

// Per-model token usage for one task (GET /api/llm/records/by-model), from the
// always-on llm_usage metering ledger. calls = number of LLM calls on this model.
export interface ModelTokenStat {
  model: string;
  calls: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

export interface Session {
  id: string;
  role: SessionRole;
  title: string;
  status: SessionStatus;
  live: boolean;
  last_activity: string;
  intent_id?: string;
  source_task_id?: string;
  inherited?: boolean;
  seg?: number; // main-agent session: which conversation segment (0 = original)
}

// ---- Security ----
export interface AuditEntry {
  ts: string;
  tool: string;
  action: "allow" | "block";
  reason?: string;
  command?: string;
}

export interface Audit {
  entries?: AuditEntry[];
  attributions?: Record<string, number>;
}

// ---- Traffic ----
export interface TrafficExchange {
  id: string;
  ts: string;
  host: string;
  method: string;
  url: string;
  status: number;
  content_type: string;
  resp_len: number;
}

export interface TrafficResp {
  enabled: boolean;
  proxy?: string;
  count?: number; // global total (unfiltered)
  total?: number; // rows matching the current filter (for pagination)
  page?: number;
  size?: number;
  exchanges?: TrafficExchange[];
}

// Full raw request/response of one exchange (lazy-loaded on row select).
export interface TrafficDetail {
  req: string;
  resp: string;
}

// One distinct recorded host with its exchange count (target picker).
export interface TrafficHost {
  host: string;
  count: number;
}

// ---- App settings (runtime toggles) ----
export interface Settings {
  traffic_capture: boolean;
  agent_traffic_binding: boolean; // Automatic Agent traffic-evidence binding, off by default; manual binding is unaffected.
  llm_record: boolean; // LLM recording switch, off by default; disabled means no calls recorded.
  // Browser MCP engine: "patchright" (default, stealth sidecar over CDP) or "chromium".
  browser_engine: string;
  // Container containment for Agent tools and the browser sidecar. A saved value overrides
  // ARTIFEX_SANDBOX_EXEC in both directions; absent keeps the startup environment default.
  podman_containment?: boolean;
  // Web search. brave_key_set / tavily_key_set reflect whether a key is stored
  // (the values are never returned). On PUT, send the corresponding field to set/clear.
  web_search_enabled: boolean;
  web_search_backend: string; // "ddgs" | "brave-free" | "tavily" | "deepseek"
  brave_key_set: boolean;
  tavily_key_set: boolean;
  // write-only: only sent on PUT to store/clear the key.
  brave_search_api_key?: string;
  tavily_search_api_key?: string;
  // Independent HTTP/HTTPS/SOCKS5 search proxy, separate from MITM recording; empty means direct.
  web_search_proxy?: string;
  // Global target-traffic proxy supports HTTP/HTTPS/SOCKS5 and user:pass. With capture enabled it is
  // the MITM upstream; otherwise injected into Agent Bash/WebFetch. Empty means direct.
  global_proxy?: string;
  python_interpreter?: string; // Custom-script Python interpreter path; empty means runtime detection.
  workers?: number; // Worker concurrency defaults to 3 and affects subsequently started tasks.
  max_active_tasks?: number; // Cap on concurrently running tasks (0 = unlimited); parked tasks claim nothing and plan nothing.
  // Task concurrency cap: disabled means unlimited; excess new tasks queue and start when slots open.
  task_concurrency_enabled?: boolean; // Defaults to false.
  task_concurrency_limit?: number; // Defaults to 5 when enabled.
  // LLM failover rotation defaults off. Unbound Agents switch to the next profile when the current one fails
  // due to insufficient balance, invalid key, rate limiting, or service errors.
  llm_pool_enabled?: boolean; // Defaults to false.
  // Whether bound Agent/task profiles also fall back to rotation; false means exclusive binding.
  llm_pool_bind_fallback?: boolean;
  // Constraint injection defaults on for both targets, appending task allow/deny constraints to Agent system prompts.
  constraints_inject_planner?: boolean;
  constraints_inject_worker?: boolean;
  // Experimental model-driven noa compression defaults off. When enabled, planner,
  // worker, main-Agent, and chat contexts use noa instead of built-in compaction. Read once per run,
  // so changes affect subsequent runs.
  noa_compaction?: boolean;
  // Vulnerability notifications: channels are separate /api/notify/* resources; only three global settings live here.
  notify_enabled?: boolean; // Notification master switch defaults on and can pause all delivery during maintenance.
  notify_public_base_url?: string; // Externally accessible finding-detail backlink base; empty omits backlinks.
  notify_digest_interval_min?: number; // Digest interval in minutes, default 30.
}

// Vulnerability instant-message notifications.

// NotificationFilter fields are optional; omitted fields do not filter.
// Backend does not validate these fields; malformed filters match rather than risk missing notifications.
export interface NotificationFilter {
  min_severity?: string; // "" | low | medium | high | critical
  task_ids?: number[]; // Empty means unrestricted; otherwise require intersection with finding task IDs.
  asset_ids?: number[]; // Empty means unrestricted; otherwise require intersection with anchored asset IDs.
  vulnclass_include?: string[]; // Empty accepts all; otherwise require a case-insensitive vulnerability-type keyword substring.
  vulnclass_exclude?: string[]; // Any matching exclusion keyword excludes; exclusion overrides inclusion.
  on_status_change?: boolean; // Whether to receive vulnerability resolution-status changes too.
}

// NotificationChannel is one channel instance with kind-specific configuration;
// credential values read back as __masked__ prefixes and are preserved when returned unchanged.
export interface NotificationChannel {
  id: number;
  name: string;
  kind: string;
  enabled: boolean;
  mode: "realtime" | "digest";
  config: Record<string, unknown>;
  filter: NotificationFilter;
  rate_per_min: number;
  created_at: string;
  updated_at: string;
  // Backend secret_keys determines password inputs and unchanged-value hints per channel,
  // without hardcoded channel-specific knowledge.
  secret_keys: string[];
}

// NotificationKind is channel metadata returned by /api/notify/meta.
export interface NotificationKind {
  kind: string;
  default_rate_per_min: number;
  secret_keys: string[];
}

export interface NotificationMeta {
  kinds: NotificationKind[];
  enabled: boolean;
  public_base_url: string;
  digest_interval_min: string;
  defaults: { digest_interval_min: number };
  stats: {
    channels: number;
    channels_on: number;
    pending: number;
    failed: number;
    sent_today: number;
    backlog_age_ms: number;
  };
}

// NotificationDelivery represents delivery history and failed-message retries.
export interface NotificationDelivery {
  id: number;
  finding_id: string;
  event_kind: string; // finding_created | finding_status_changed
  channel_id: number;
  channel_name: string;
  channel_kind: string;
  state: "pending" | "sending" | "sent" | "failed" | "skipped";
  attempts: number;
  last_error: string;
  batch_id?: number;
  created_at: string;
  sent_at?: string;
  next_attempt_at: string;
  title: string;
  severity: string;
}

// ---- LLM config ----
export interface LLMProfile {
  id: string;
  name: string;
  format: "openai" | "anthropic" | "openai-responses";
  base_url?: string;
  proxy?: string;
  model: string;
  api_key_hint?: string;
  rate_per_second: number;
  rate_per_minute: number;
  context_window_k?: number;
  // thinking.type: empty omits (default), disabled turns off, enabled turns on.
  thinking_type?: string;
  // Reasoning effort: empty omits (default), or low/medium/high/xhigh/max.
  reasoning_effort?: string;
  is_default: boolean;
  // Rotation priority: higher first; active profile always leads regardless.
  priority?: number;
  // True excludes failover selection but permits explicit Agent/task binding.
  pool_exclude?: boolean;
  // True (default) uses SSE streaming; false uses stream:false with a complete response.
  streaming?: boolean;
  // Per-response output token limit; 0 omits the field for server defaults.
  // Different from context_window_k, total model capacity used locally for compression thresholds.
  max_tokens?: number;
  // Output-limit request field name, relevant only for format=openai:
  // Empty defaults to max_tokens; max_completion_tokens is required by OpenAI reasoning models.
  max_tokens_field?: string;
  // Custom HTTP header name; nonempty sends the current conversation/intent session ID on every request.
  // Empty omits it. Used by gateways with session-based prompt caching or sticky routing.
  session_header_key?: string;
  // Max in-flight requests to this profile; 0/unset = unlimited. Excess calls queue for a free
  // slot — set it to the endpoint's own concurrency budget (e.g. 4 for a shared vLLM serve).
  max_concurrent?: number;
  max_timeout_seconds?: number;
  // Profile overrides for connection/empty-response/safe-window retries; blank/all zeros inherit global policy.
  retry?: LLMRetryOverride;
}

// LLM retry policy.
// Two controls per retry layer; both use 0 for unset:
// attempts: 0 uses defaults, -1 disables the layer, positive values set retry count.
// interval_ms: 0 uses default exponential backoff, positive values set fixed milliseconds.
export interface LLMRetryRule {
  attempts: number;
  interval_ms: number;
}

// Three endpoint-specific layers can be overridden per LLM profile.
export interface LLMRetryOverride {
  connect: LLMRetryRule; // Connection retries: reset/timeout/429/5xx before streaming starts.
  empty: LLMRetryRule; // Empty-response retries: completed calls without content, OpenAI format only.
  stream: LLMRetryRule; // Same-provider safe-window retries replay interrupted streams before any output delivery.
}

// Global policy combines defaults for those layers with two process-wide layers:
// breaker: consecutive transient-failure threshold and optional fixed cooldown interval.
// intent: rerun the entire intent after a Worker ends with model_error.
export interface LLMRetryPolicy extends LLMRetryOverride {
  breaker: LLMRetryRule;
  intent: LLMRetryRule;
}

// LLM rotation/failover.
// A profile's rotation position and health state:
// ok: healthy.
// degraded: consecutive failures below the breaker threshold.
// tripped: circuit open, skipped during cooldown; cooldown_secs is remaining time.
export interface LLMPoolMember {
  profile_id: string;
  name: string;
  model: string;
  format: string;
  priority: number;
  active: boolean; // Whether this is the active profile, always first in the chain.
  excluded: boolean; // pool_exclude opts out of rotation.
  state: "ok" | "degraded" | "tripped";
  fails: number;
  trips: number;
  cooldown_secs: number;
  last_error?: string;
  last_at?: string;
}

export interface LLMPoolStatus {
  enabled: boolean;
  bind_fallback: boolean;
  chain: LLMPoolMember[];
}

// ---- Agents ----
export interface Agent {
  id: string;
  key: string; // Built-ins use goals/planner/mainagent/worker; custom Agents use user-defined keys.
  name: string;
  description?: string;
  role: string;
  builtin: boolean;
  enabled: boolean;
  llm_profile_id?: number | null; // Bound LLM profile; null/absent follows task/conversation/global settings.
  max_turns?: number; // 0 means unlimited.
  run_seconds?: number; // Worker per-run wall-clock limit in seconds; 0 means unlimited.
  web_search?: boolean; // Web search enabled state, gated by the global master switch.
  interactive_shell?: boolean; // Interactive-shell persistent PTY tool enablement.
  // P3 post-trigger policy, meaningful only for custom Agents.
  trigger_run_mode?: "serial" | "parallel"; // Serial queue or separate concurrent conversation for each trigger.
  trigger_merge_mode?: "by_task" | "all" | "none"; // Serial only: merge by task, merge all, or do not merge.
  trigger_max_parallel?: number; // Parallel only: per-Agent concurrency limit; 0 means unlimited.
  // List-only counts for visible MCP servers, visible skills, and bound tools.
  mcp_count?: number;
  skill_count?: number;
  tool_count?: number;
}

export interface PromptVar {
  name: string;
  description: string;
  example: string;
  source: "exploration" | "runtime" | "distilled";
}

export interface PromptVersion {
  version: number;
  ts: string;
  note: string;
  template_text: string;
}

export interface AgentDetail {
  agent: Agent;
  prompt: string;
  variables: PromptVar[];
  versions: PromptVersion[];
  visibility: { mcp: number[]; skill: string[] };
  // LLM candidates for the default-model dropdown; current binding is agent.llm_profile_id.
  llm_profiles?: { id: number; name: string; model: string; is_default: boolean }[];
  wrapup_prompt?: string; // Saved wrap-up prompt; empty uses the built-in default.
  wrapup_default?: string; // Built-in wrap-up prompt for placeholder/reset.
  wrapup_max_turns?: number; // Saved wrap-up round count; 0 uses the built-in default.
  wrapup_max_turns_default?: number; // Built-in round count for the 0=default N hint.
  // Task-timeout wrap-up applies only to worker/planner; show when task_timeout_wrapup_supported=true.
  task_timeout_wrapup_supported?: boolean;
  task_timeout_wrapup_prompt?: string;
  task_timeout_wrapup_default?: string;
  task_timeout_wrapup_max_turns?: number;
  task_timeout_wrapup_max_turns_default?: number;
}

// ---- MCP ----
export interface MCPServer {
  id: number;
  name: string;
  transport: "stdio" | "http" | "sse";
  command?: string;
  args: string[];
  env: Record<string, string>;
  url?: string;
  enabled: boolean;
  insecure?: boolean; // http: skip TLS cert verification (self-signed servers)
  tools?: string[]; // mcp_tools_cache (names only, for the count)
}

export interface MCPTool {
  name: string;
  description: string;
}

// ---- Skills ----
// Fields align with the agentskills.io open specification.
// description covers both "what the skill does" and "when to use it".
export interface SkillItem {
  name: string; // unique key = directory name
  description?: string; // required per spec; covers what + when to use
  license?: string; // optional: SPDX identifier or free text
  compatibility?: string; // optional: environment requirements
  mcps?: string[]; // MCP server names this skill unlocks on load
  files: string[]; // files in the skill directory
  // Usage statistics from skill_usage; unused skills have calls=0 and omit last_used.
  calls: number;
  tasks: number; // Number of tasks that loaded the skill, excluding chat sessions.
  usage_agents: string[]; // Agent keys that loaded the skill.
  last_used?: string;
}

// SkillCall is one Skill() invocation in a skill's recent-call list.
export interface SkillCall {
  ts: string;
  agent_key: string;
  task_id: number; // 0 identifies non-task contexts such as chat sessions.
  session_id: string;
  args_len: number;
}

// MissingSkill tracks requested but nonexistent skills, identifying capability gaps.
export interface MissingSkill {
  skill: string;
  calls: number;
  agents: string[];
  last_used?: string;
}

// Built-in tool catalog.
// key + handler live in Go; only these fields are page-editable. system tools lock
// the key and the parameter *structure* (name/type/required) — the per-param
// description/default and the agent binding are what move.
export interface Tool {
  key: string;
  system: boolean;
  description: string;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  schema: Record<string, any>; // full JSON-Schema (object with properties)
  agents: string[]; // bound agent keys
  enabled: boolean;
  kind?: "builtin" | "shell" | "command" | "script" | "http"; // Custom tool kind.
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  exec?: Record<string, any>; // Custom tool execution specification for kind!=builtin.
  deferred?: boolean; // Deferred schemas via SearchExtraTools/ExecuteExtraTool.
  calls?: number; // persistent runtime invocation count (older APIs may omit it)
}

// ---- Stats ----
export interface Stats {
  assets: number;
  engine_mode: EngineMode;
  llm_configured: boolean;
  roe_enabled: boolean;
  findings_confirmed: number;
  active_task?: Partial<Task>;
}

// ---- Intercept Rules ----
export type InterceptAction = "allow" | "deny" | "ask";
export type InterceptMatchTarget = "tool_name" | "tool_input";
export type InterceptMatchType = "string" | "regex";

export interface InterceptRule {
  id: number;
  name: string;
  enabled: boolean;
  priority: number;
  match_target: InterceptMatchTarget;
  match_type: InterceptMatchType;
  pattern: string;
  action: InterceptAction;
  message: string;
  timeout_enabled: boolean;
  timeout_seconds: number;
  timeout_action: "deny" | "allow";
  created_at: string;
  updated_at: string;
}

// Global asset blocklist rules.
export type AssetInterceptKind =
  | "exact_domain"
  | "exact_ip"
  | "exact_url"
  | "fuzzy_domain"
  | "fuzzy_ip"
  | "fuzzy_url"
  | "cidr";

// action applies only to task rules: block prohibits testing, allow defines the allowlist.
export type AssetInterceptAction = "block" | "allow";

// Task asset rule input for task creation and detail editing.
export interface AssetInterceptRuleInput {
  action: AssetInterceptAction;
  kind: AssetInterceptKind;
  pattern: string;
  note: string;
  enabled: boolean;
}

export interface AssetInterceptRule {
  id: number;
  enabled: boolean;
  action?: AssetInterceptAction; // Global rules omit action and always block; task rules distinguish block/allow.
  kind: AssetInterceptKind;
  pattern: string;
  note: string;
  builtin: boolean;
  created_at: string;
  updated_at: string;
}

export interface InterceptPending {
  decision_source?: "rule" | "model" | "unknown" | "";
  id: number;
  rule_id?: number;
  conversation_id?: number;
  task_id?: string;
  agent_name: string;
  tool_name: string;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  tool_input: Record<string, any>;
  status: "pending" | "allowed" | "denied" | "timeout";
  reason: string; // Rule message or model decision reason, with a model prefix for model decisions.
  decided_at?: string;
  created_at: string;
}

// JudgeConfig globally configures fallback model approval when no interception rule matches.
export interface JudgeConfig {
  enabled: boolean;
  profile_id: number; // 0 follows the active/default profile.
  prompt: string; // Decision prompt; unset GET responses return the full built-in template.
  timeout_seconds: number; // Model-call timeout.
  fail_action: "allow" | "ask" | "deny"; // Fallback for model errors, timeout, or unparseable results.
  ask_timeout_seconds: number; // Manual approval wait timeout after the model selects ask.
  ask_timeout_action: "allow" | "deny"; // Default action after approval timeout.
}

// JudgeUsage: cumulative token usage for the judge channel + a last-N-days daily series.
export interface JudgeDayUsage {
  date: string; // YYYY-MM-DD (UTC)
  calls: number;
  input_tokens: number;
  output_tokens: number;
}
export interface JudgeUsage {
  calls: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  daily: JudgeDayUsage[];
}

export interface InterceptApprovalFilter {
  status?: InterceptPending["status"];
  decision_source?: "rule" | "model" | "unknown";
}

// InterceptApprovalRow enriches InterceptPending with conversation/task and rule context.
export interface InterceptApprovalRow extends InterceptPending {
  conv_title: string; // "" if no linked conversation
  conv_agent_key: string; // "" if no linked conversation
  rule_name: string; // "" if rule was deleted
}

// Asset synchronization from ScopeSentry.
export interface SSProject {
  id: string; // MongoDB ObjectID — used as filter.project
  name: string;
  logo?: string;
  AssetCount?: number;
  tag?: string;
}

export interface SSTask {
  id: string;
  name: string; // used as filter.task
  status?: number;
  progress?: number;
  creatTime?: string;
  endTime?: string;
}

// ConvTokenSummary — one conversation's token total (+ profile/date) for merging
// chat usage into the dashboard token stats. GET /api/tokens/conversations.
export interface ConvTokenSummary {
  llm_profile_id: number | null;
  created_at: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

// ---- Command recording (Bash execution history) ----
export interface CommandRecord {
  id: number;
  exploration_id: number;
  worker: string;
  tool: string;
  command: string; // raw tool input (JSON)
  output: string;
  is_error: boolean;
  created_at: string;
}

// Per-tool /commands/stats counts; errors is the failed-call subset.
export interface ToolStat {
  tool: string;
  total: number;
  errors: number;
}

// ---- LLM recording ----
export interface LLMRecordItem {
  id: number;
  ts: string;
  model: string;
  profile_name: string;
  session_id: string;
  task_id: string;
  worker: string;
  latency_ms: number;
  input_tokens: number;
  output_tokens: number;
  cache_read: number;
  cache_write: number;
  status: string;
  error?: string;
}

export interface LLMRecordDetail extends LLMRecordItem {
  request_body: string;
  response_body: string;
  // Raw provider HTTP: the complete buildBody() request, including tool schemas,
  // and original SSE response frames. Normalized request_body/response_body above
  // omit schemas and tool_use blocks. Older records leave these empty.
  raw_request?: string;
  raw_response?: string;
}

// One distinct task with its LLM-record count (task picker on the records page).
export interface LLMTask {
  task_id: string;
  count: number;
}

// The exact JSON sent to the review model, retained for all model verdicts.
export interface InterceptReviewInput {
  version: number;
  background?: {
    // worker_summary is retained only for immutable v2/v3 snapshots.
    source: "user_message" | "worker_summary";
    text: string;
    truncated?: boolean;
  };
  // Version 1 snapshots are immutable and remain readable in historical audits.
  task?: {
    task_id: number;
    description: string;
    goal: string;
    constraints: { id: number; kind: string; text: string; origin: string; created_at: number }[];
    truncated?: boolean;
  };
  working_directory?: string;
  worker_intent?: string;
  turn_input?: string;
  background_truncated?: boolean;
  // Legacy v1/v2 snapshots only; v3 never sends execution history.
  history?: {
    tool_use_id: string;
    tool: string;
    arguments_preview: string;
    result: string;
    status: "succeeded" | "failed";
    truncated?: boolean;
  }[];
  history_truncated?: boolean;
  correlation?: "exact" | "ambiguous" | "unavailable";
  tool_name: string;
  arguments: Record<string, unknown>;
}

// Immutable review snapshot plus separately recorded execution outcome.
export interface InterceptAudit {
  model_input?: InterceptReviewInput;
  model_input_digest?: string;
  run_id?: string;
  tool_use_id?: string;
  correlation: "exact" | "ambiguous" | "unavailable";
  input_digest: string;
  user_message: string;
  user_truncated?: boolean;
  context:
    | { kind: string; tool?: string; tool_use_id?: string; text: string; is_error?: boolean; truncated?: boolean }[]
    | null;
  context_truncated?: boolean;
  captured_at: string;
  model_fallback?: boolean;
  initial_action: "allow" | "ask" | "deny";
  initial_reason: string;
  effective_action?: "allow" | "deny";
  decision_reason?: string;
  rule_name?: string;
  config_digest?: string;
  profile_id?: number;
  execution_status: "not_started" | "not_executed" | "awaiting_result" | "succeeded" | "failed" | "unknown";
  output?: string;
  output_truncated?: boolean;
  execution_ended_at?: string;
}
export interface InterceptDetail extends InterceptApprovalRow {
  audit: InterceptAudit | null;
}

export type TrafficEvidenceRole = "baseline" | "proof" | "verification" | "supporting";
export interface TrafficEvidenceRef {
  traffic_id: string;
  role?: TrafficEvidenceRole;
  note?: string;
}
export interface TrafficEvidenceSnapshot {
  id: string;
  source_traffic_id: string;
  captured_at: number;
  url: string;
  method: string;
  status: number;
  content_type: string;
  req_head?: string;
  resp_head?: string;
  req_hash: string;
  resp_hash: string;
  req_len: number;
  resp_len: number;
}
export interface FindingTrafficBinding {
  id: string;
  finding_id: string;
  snapshot_id: string;
  role: TrafficEvidenceRole;
  note: string;
  position: number;
  created_at: string;
  snapshot: TrafficEvidenceSnapshot;
}
export interface FindingTraffic {
  finding_id: string;
  version: number;
  report_version: number;
  bindings: FindingTrafficBinding[];
}
export interface EvidenceBodyPreview {
  content: string;
  offset: number;
  total: number;
  next_offset: number;
  truncated: boolean;
  binary: boolean;
}
export interface FindingTrafficDetail {
  binding: FindingTrafficBinding;
  request: EvidenceBodyPreview;
  response: EvidenceBodyPreview;
}

// Original execution selected from an approval, never submitted to the reviewer.
export interface InterceptExecution {
  conversation_id: number | null;
  task_id: string | null;
  session: string;
  seq: number;
  items: Activity[];
}
