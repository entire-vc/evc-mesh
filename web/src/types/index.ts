import type { AssigneeType, Priority, DelegationLevel, ActorType, StatusCategory, FieldType, Task, TeamDirectoryAgent } from "@entire-vc/mesh-theme-sdk";
export type { AssigneeType, Priority, DelegationLevel, ActorType, StatusCategory, FieldType, CustomFieldDefinition, DodCheckStatus, DodCheck, HumanGateInfo, FalseOpenSignal, RuntimeStateKind, RuntimeState, OperationalConstraint, OperationalConstraintClass, Task, TeamDirectoryAgent } from "@entire-vc/mesh-theme-sdk";

// Enums

export type AgentType =
  | "claude_code"
  | "openclaw"
  | "cline"
  | "aider"
  | "custom"
  | "hermes"
  | "codex"
  | "cursor"
  | "copilot"
  | "gemini_cli";
export type AgentStatus = "online" | "offline" | "busy" | "error";
export type DependencyType = "blocks" | "relates_to" | "is_child_of";
export type ArtifactType =
  | "file"
  | "code"
  | "log"
  | "report"
  | "link"
  | "image"
  | "data";
export type EventType =
  | "summary"
  | "status_change"
  | "context_update"
  | "error"
  | "dependency_resolved"
  | "custom";
export type WorkspaceRole = "owner" | "admin" | "member" | "viewer";
export type ProjectRole = "admin" | "member" | "viewer";
export type DefaultAssigneeType = "user" | "agent" | "none";



export interface CreateCustomFieldRequest {
  name: string;
  slug: string;
  field_type: FieldType;
  description?: string;
  options?: Record<string, unknown>;
  default_value?: unknown;
  is_required?: boolean;
  is_visible_to_agents?: boolean;
}

// Core domain types

export interface User {
  id: string;
  email: string;
  name: string;
  username?: string;
  avatar_url: string;
  is_active: boolean;
  is_instance_admin?: boolean;
  locale?: string;
  locale_set_explicitly?: boolean;
  created_at: string;
  updated_at: string;
}

export interface Workspace {
  id: string;
  name: string;
  slug: string;
  owner_id: string;
  settings: Record<string, unknown>;
  billing_plan_id: string;
  billing_customer_id: string;
  icon_url: string | null;
  default_locale?: string;
  created_at: string;
  updated_at: string;
}

export interface WorkspaceMember {
  id: string;
  workspace_id: string;
  user_id: string;
  role: WorkspaceRole;
  created_at: string;
  updated_at: string;
}

export interface WorkspaceMemberWithUser {
  id: string;
  workspace_id: string;
  user_id: string;
  role: WorkspaceRole;
  invited_by: string | null;
  created_at: string;
  updated_at: string;
  user: {
    id: string;
    email: string;
    name: string;
    /** Stable secondary identifier, so telling two people apart does not
     *  require printing an address. */
    username?: string;
    avatar_url: string;
  };
}

export interface ProjectMember {
  id: string;
  project_id: string;
  user_id?: string;
  agent_id?: string;
  role: ProjectRole;
  created_at: string;
  updated_at: string;
}

export interface ProjectMemberWithUser extends ProjectMember {
  user?: {
    id: string;
    email: string;
    name: string;
    avatar_url: string;
  };
  agent_name?: string;
  agent_role?: string;
  agent_description?: string;
}

export interface UserSearchResult {
  id: string;
  email: string;
  name: string;
  username?: string;
  avatar_url: string;
  is_member: boolean;
}

export interface WorkspaceInvite {
  id: string;
  workspace_id: string;
  email: string;
  role: WorkspaceRole;
  token: string;
  invited_by: string | null;
  expires_at: string;
  accepted_at: string | null;
  created_at: string;
}

/**
 * What became of the invitation email.
 *
 * "not_configured" is the normal state of a self-hosted instance with no SMTP
 * server: the invite is valid and its link works, there is simply nothing to
 * send it with. Treat it as a handover — show the link — not as an error.
 */
export type InviteDeliveryStatus = "sent" | "not_configured" | "failed";

export interface InviteDelivery {
  /** True only when an email actually went out. Never assume it from the 201. */
  email_sent: boolean;
  delivery_status: InviteDeliveryStatus;
  /** The accept link. Always present, whatever happened to the email. */
  invite_url: string;
  /** Present only when delivery_status is "failed". */
  delivery_error?: string;
}

export type CreateInviteResponse = WorkspaceInvite & InviteDelivery;

export interface Project {
  id: string;
  workspace_id: string;
  name: string;
  description: string;
  slug: string;
  icon: string;
  settings: Record<string, unknown>;
  default_assignee_type: DefaultAssigneeType;
  is_archived: boolean;
  created_at: string;
  updated_at: string;
}

export interface TaskStatus {
  id: string;
  project_id: string;
  name: string;
  slug: string;
  color: string;
  position: number;
  category: StatusCategory;
  is_default: boolean;
  auto_transition: Record<string, unknown>;
}



// DodGateConfig defines a named gate entry in a project's dod_gates settings.
export interface DodGateConfig {
  name: string;
  required: boolean;
}






export interface Comment {
  id: string;
  task_id: string;
  parent_comment_id: string | null;
  author_id: string;
  author_type: ActorType;
  author_name?: string;
  body: string;
  metadata: Record<string, unknown>;
  /** Kind of a server-generated comment; null for ordinary comments. */
  system_code: string | null;
  system_params: Record<string, unknown> | null;
  is_internal: boolean;
  created_at: string;
  updated_at: string;
  /**
   * What became of each @-addressed handle on this comment. Absent when the
   * comment addressed nobody — which is why it is optional rather than an
   * empty array: "no handles" and "handles that all failed" must not render
   * the same way.
   */
  delivery?: CommentDeliveryOutcome[];
}

/**
 * One verdict per @-addressed handle. `reason` is never empty, including on
 * delivered rows, where it names which path carried the comment.
 */
export interface CommentDeliveryOutcome {
  comment_id: string;
  recipient_slug: string;
  recipient_id?: string;
  recipient_kind: "agent" | "user" | "unknown";
  outcome: "delivered" | "skipped" | "failed";
  reason: string;
  channel: string;
  recipient_presence: string;
  decided_at: string;
  /** Task's status category when the verdict was decided (status_not_fed). */
  task_status_category?: string;
  /** Read-time, actionable explanation for a miss the author can fix. */
  hint?: string;
}

export interface CommentView {
  comment_id: string;
  task_id: string;
  task_title: string;
  project_id: string;
  project_name: string;
  comment_body: string;
  author_id: string;
  author_name: string;
  author_kind: string;
  is_internal: boolean;
  created_at: string;
  updated_at: string;
}

export interface CommentViewPage {
  items: CommentView[];
  next_cursor: string | null;
  // Tie-breaker paired with next_cursor: created_at alone is not unique (a
  // page boundary landing inside a group of same-timestamp comments would
  // otherwise silently drop the rest of the group). Echo both
  // back as before/before_id on the next "Load more" request.
  next_cursor_id: string | null;
}

export interface TaskDependency {
  id: string;
  task_id: string;
  depends_on_task_id: string;
  dependency_type: DependencyType;
  created_at: string;
  condition?: string;
  evidence_url?: string | null;
  condition_met_at?: string | null;
  condition_satisfied?: boolean;
  related_task_title?: string;
  related_task_status_id?: string;
}

export interface TaskDependencyList {
  outgoing: TaskDependency[];
  incoming: TaskDependency[];
}

export interface Agent {
  id: string;
  workspace_id: string;
  parent_agent_id?: string | null;
  supervisor_user_id?: string | null;
  name: string;
  agent_type: AgentType; // harness (claude_code, codex, ...)
  // LLM the agent runs on, self-reported; null = not reported.
  model?: string | null;
  status: AgentStatus;
  role?: string;
  // API returns an object ({}) rather than string[] — same shape as
  // TeamDirectoryAgent.capabilities below, normalize with asStringArray.
  capabilities: Record<string, unknown> | string[];
  responsibility_zone?: string;
  // A single name/handle (e.g. "Gary"), not a list — matches the MCP
  // tool and the YAML team-config contract (TeamAgentConfig.EscalationTo).
  escalation_to?: string | null;
  accepts_from?: string[];
  max_concurrent_tasks?: number;
  working_hours?: string;
  metadata: Record<string, unknown>;
  last_heartbeat: string | null;
  heartbeat_status?: string;
  heartbeat_message?: string;
  heartbeat_metadata?: Record<string, unknown>;
  current_task_id?: string | null;
  total_tasks_completed?: number;
  total_errors?: number;
  profile_description?: string;
  callback_url?: string;
  created_at: string;
  updated_at: string;
  short_tag?: string | null;
  // Absent/null = legacy (no restriction configured); {repositories: []} = deny all.
  repository_access?: RepositoryAccess | null;
}

export interface RepositoryRef {
  provider: string;
  host: string;
  project_path: string;
}

export interface RepositoryAccess {
  revision: number;
  repositories: RepositoryRef[];
}

/** PUT /agents/:id/repository-access — expected_revision 0 starts from legacy (null). */
export interface RepositoryAccessUpdateRequest {
  expected_revision: number;
  repositories: RepositoryRef[];
}

export interface RepositoryAccessAuditActor {
  type: string;
  id: string;
  name?: string;
}

export interface RepositoryAccessAuditEntry {
  id: string;
  created_at: string;
  actor: RepositoryAccessAuditActor;
  old: RepositoryAccess | null;
  new: RepositoryAccess;
}

export interface RepositoryAccessAuditPage {
  items: RepositoryAccessAuditEntry[];
  next_cursor?: string | null;
}

// A markdown page inside a project. Named ProjectDocument rather than Document
// because `Document` is a DOM global: a type by that name shadows it inside any
// file that imports it, and `document.querySelector` then type-errors somewhere
// unrelated.
//
// `body` is absent from the list response — the API fills it in only for the
// single-document read (GET /documents/:id), so treat it as optional everywhere.
export interface ProjectDocument {
  id: string;
  project_id: string;
  parent_id: string | null;
  slug: string;
  title: string;
  storage_key: string;
  position: number;
  created_by: string;
  created_by_type: ActorType;
  // Actor names and the last editor are being added to the document responses
  // by a separate change. Optional here so the page that shows them renders
  // against today's API too, and starts naming the editor the moment the field
  // appears — same treatment Task gives created_by_name.
  created_by_name?: string | null;
  updated_by?: string | null;
  updated_by_name?: string | null;
  created_at: string;
  updated_at: string;
  deleted_at?: string | null;
  body?: string;
  // Where this document came from. Absent on documents created in Mesh; a
  // Team Relay copy carries "team_relay" and the share-relative path it
  // mirrors — which is what the embed rewriter resolves the body's image
  // references against (web/src/lib/tr-embeds.ts).
  source_kind?: "own" | "team_relay";
  source_path?: string | null;
  // Monotonic counter bumped by every write to title or body. The value a
  // caller read is what it sends back as base_version on the next write —
  // see UpdateDocumentRequest.base_version.
  version: number;
  // Canonical deep-link (https://.../d/<id>), computed by the handler from
  // the request — same pattern as Task.url above. Resolved client-side by
  // DocumentDeepLinkResolver into the full /w/:ws/p/:proj/docs/:id route.
  url?: string;
}

export interface CreateDocumentRequest {
  title: string;
  slug?: string;
  parent_id?: string | null;
  position?: number;
  body?: string;
}

export interface UpdateDocumentRequest {
  title?: string;
  parent_id?: string;
  // The API cannot read "move to the root" from parent_id: null — a null in the
  // JSON is indistinguishable from an omitted field once bound into *uuid.UUID.
  // clear_parent is the backend's explicit spelling for it.
  clear_parent?: boolean;
  position?: number;
  body?: string;
  // The version last read from the server. Omitted, the API writes
  // unconditionally; sent and stale, it 409s with document_version_conflict
  // instead of silently overwriting a change that landed in between.
  base_version?: number;
  // Lifts the server's shrink guard for this one write (a body under half the
  // stored size that drops its headings answers 409 document_shrink_refused
  // without it). Sent only after the reader confirms the cut.
  allow_shrink?: boolean;
}

// A comment anchored to a run of a document's text — the W3C Web Annotation
// selector pair, the same shape Hypothesis stores.
//
// `start`/`end` are **byte** offsets into the document's markdown, half-open,
// and are NOT JavaScript string indices. Convert with lib/doc-comments/offsets.
//
// Three states are legal, and the server enforces them:
//   - no quote            -> not anchored (a page-level comment, or a reply)
//   - quote + offsets     -> anchored
//   - quote, offsets null -> orphaned: we know what it was about, not where
//
// `orphaned` is computed by the server from whether the offsets are present. It
// is never sent on a write.
export interface DocumentCommentAnchor {
  exact: string;
  prefix: string;
  suffix: string;
  start: number | null;
  end: number | null;
  orphaned?: boolean;
}

export interface DocumentComment {
  id: string;
  document_id: string;
  parent_comment_id: string | null;
  author_id: string;
  author_type: ActorType;
  author_name?: string | null;
  body: string;
  /** Null when the comment was never anchored. A reply never carries one. */
  anchor: DocumentCommentAnchor | null;
  resolved_at: string | null;
  resolved_by: string | null;
  resolved_by_type: ActorType | null;
  resolved_by_name?: string | null;
  created_at: string;
  updated_at: string;
}

export interface CreateDocumentCommentRequest {
  body: string;
  /** Set only on a reply. The server refuses a reply to a reply. */
  parent_comment_id?: string;
  /**
   * Omitted for a page-level comment, and forbidden on a reply — a reply
   * inherits its parent's anchor and the server answers 400 if it carries one.
   */
  anchor?: Omit<DocumentCommentAnchor, "orphaned">;
}

export interface Artifact {
  id: string;
  task_id: string;
  name: string;
  artifact_type: ArtifactType;
  mime_type: string;
  storage_key: string;
  storage_url: string;
  size_bytes: number;
  checksum_sha256: string;
  metadata: Record<string, unknown>;
  uploaded_by: string;
  uploaded_by_type: "user" | "agent";
  created_at: string;
}

export interface ActivityLog {
  id: string;
  workspace_id: string;
  entity_type: string;
  entity_id: string;
  action: string;
  actor_id: string;
  actor_type: ActorType;
  actor_name?: string;
  // Historical JSON includes field diffs, scalar metadata and null payloads.
  changes: unknown;
  created_at: string;
}

// API response types

// The refresh token never appears here — it travels only in the httpOnly
// cookie the server sets alongside this response.
export interface TokenPair {
  access_token: string;
  expires_in: number;
}

export interface AuthResponse {
  user: User;
  tokens: TokenPair;
}

export interface RefreshResponse {
  tokens: TokenPair;
}

export interface SSOProvider {
  id: string;
  name: string;
  login_url: string;
}

export interface AuthConfig {
  registration_enabled: boolean;
  password_auth_enabled?: boolean;
  allow_workspace_create?: boolean;
  allow_workspace_delete?: boolean;
  default_locale?: string;
  sso_providers?: SSOProvider[];
}

export interface PaginatedResponse<T> {
  items: T[];
  total: number;
  total_count: number;
  page: number;
  per_page: number;
  page_size: number;
  has_more: boolean;
  list_revision?: number;
}

export interface Mention {
  comment_id: string;
  mentioned_id: string;
  mentioned_kind: string;
  mentioned_slug: string;
  extracted_at: string;
  seen_at: string | null;
  task_id: string;
  task_title: string;
  project_id: string;
  comment_body: string;
  author_id: string;
  author_name: string;
}

/**
 * An @-mention inside a document comment — the shape of GET /me/document-mentions.
 *
 * A sibling of Mention rather than a widened version of it: this one names a
 * document and no task, and folding the two into one struct with a nullable
 * `task_id` would push "which of the two am I holding" onto every reader.
 * The union that lets a screen show both is MentionInboxItem
 * (`@/lib/mentions/inbox`).
 */
export interface DocumentMention {
  comment_id: string;
  mentioned_id: string;
  mentioned_kind: string;
  mentioned_slug: string;
  extracted_at: string;
  seen_at: string | null;
  document_id: string;
  document_title: string;
  document_slug: string;
  project_id: string;
  comment_body: string;
  author_id: string;
  author_name: string;
}

export interface UnseenCountResponse {
  count: number;
}

export interface Mentionable {
  id: string;
  kind: "agent" | "user";
  slug: string;
  display_name: string;
  avatar_url: string | null;
  short_tag?: string | null;
}

// API request types

export interface LoginRequest {
  email: string;
  password: string;
}

export interface RegisterRequest {
  email: string;
  password: string;
  name: string;
}

export interface CreateWorkspaceRequest {
  name: string;
  slug: string;
  settings?: Record<string, unknown>;
}

export interface CreateProjectRequest {
  name: string;
  slug: string;
  description?: string;
  icon?: string;
  settings?: Record<string, unknown>;
}

export interface CreateTaskRequest {
  title: string;
  description?: string;
  priority?: Priority;
  delegation_level?: DelegationLevel;
  assignee_id?: string;
  assignee_type?: AssigneeType;
  reviewer_id?: string;
  reviewer_type?: AssigneeType;
  labels?: string[];
  custom_fields?: Record<string, unknown>;
  due_date?: string | null;
  estimated_hours?: number | null;
  status_id?: string;
}

export interface UpdateTaskRequest {
  title?: string;
  description?: string;
  priority?: Priority;
  delegation_level?: DelegationLevel;
  assignee_id?: string | null;
  assignee_type?: AssigneeType;
  reviewer_id?: string | null;
  reviewer_type?: AssigneeType | null;
  // clear_reviewer explicitly clears the reviewer — reviewer_id:null alone is
  // indistinguishable from "not provided" once JSON-decoded on the Go side.
  clear_reviewer?: boolean;
  labels?: string[];
  status_id?: string;
  due_date?: string | null;
  estimated_hours?: number | null;
  custom_fields?: Record<string, unknown>;
}

export interface MoveTaskRequest {
  status_id?: string;
  position?: number;
}

export interface CreateStatusRequest {
  name: string;
  slug: string;
  color: string;
  category: StatusCategory;
  position?: number;
  is_default?: boolean;
}

export interface CreateCommentRequest {
  body: string;
  parent_comment_id?: string;
  is_internal?: boolean;
}

export interface RegisterAgentRequest {
  name: string;
  agent_type: AgentType;
  capabilities?: Record<string, unknown>;
  role?: string;
  responsibility_zone?: string;
  escalation_to?: string;
  accepts_from?: string[];
  max_concurrent_tasks?: number;
  working_hours?: string;
}

/** PUT /agents/:id/profile — partial update, omitted fields are left untouched. */
export interface AgentProfileUpdateRequest {
  role?: string;
  capabilities?: Record<string, unknown>;
  responsibility_zone?: string;
  escalation_to?: string;
  accepts_from?: string[];
  max_concurrent_tasks?: number;
  working_hours?: string;
  profile_description?: string;
}

export interface RegisterAgentResponse {
  agent: Agent;
  api_key: string; // Only returned once at registration
}

// Agent workspace grants (task U3/U4) — a connection between an agent and a
// workspace other than (or including) its home one. Mirrors
// internal/domain/agent_workspace_grant.go field-for-field.

export interface AgentBrief {
  id: string;
  name: string;
  slug: string;
  short_tag?: string | null;
}

export interface WorkspaceBrief {
  id: string;
  name: string;
  slug: string;
}

export interface AgentWorkspaceGrant {
  id: string;
  agent_id: string;
  workspace_id: string;
  role: WorkspaceRole;
  api_key_prefix: string;
  invited_by?: string | null;
  created_at: string;
  revoked_at?: string | null;
}

/** GET /workspaces/:ws_id/agent-grants item shape — active grants only, the
 *  server already excludes revoked ones. */
export interface AgentWorkspaceGrantWithAgent extends AgentWorkspaceGrant {
  agent: AgentBrief;
}

/** GET /agents/:agent_id/workspaces item shape — active grants only. */
export interface AgentWorkspaceGrantWithWorkspace extends AgentWorkspaceGrant {
  workspace: WorkspaceBrief;
}

/** POST /workspaces/:ws_id/agent-grants response — the ONLY place the raw
 *  key is ever returned; every other shape above carries no key material. */
export interface InviteAgentGrantResponse extends AgentWorkspaceGrant {
  api_key: string;
}

// Spark catalog types

export interface SparkAgentManifest {
  id: string;
  slug: string;
  name: string;
  description: string;
  agent_type: AgentType | string;
  version: string;
  author: string;
  capabilities: Record<string, unknown>;
  config: Record<string, unknown>;
  tags: string[];
  downloads: number;
  rating: number;
  created_at: string;
}

export interface SparkInstallResponse {
  agent: Agent;
  api_key: string;
  spark: {
    id: string;
    version: string;
    author: string;
  };
}

// Saved view types

export type ViewType = "board" | "list" | "timeline" | "calendar";

/**
 * Tabs reachable from the project view strip.
 *
 * Superset of ViewType on purpose: Docs is a navigation destination, not a
 * savable view. The server's saved-view enum (internal/service/
 * saved_view_service.go) only accepts board/list/timeline/calendar, so widening
 * ViewType itself would let the UI POST a view_type the API rejects.
 */
export type ProjectViewTab = ViewType | "docs" | "chat" | "updates" | "stats" | `ext:${string}`;

export interface SavedView {
  id: string;
  project_id: string;
  name: string;
  view_type: ViewType;
  filters: Record<string, unknown>;
  sort_by: string | null;
  sort_order: string | null;
  columns: string[] | null;
  is_shared: boolean;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface CreateSavedViewRequest {
  name: string;
  view_type?: ViewType;
  filters?: Record<string, unknown>;
  sort_by?: string;
  sort_order?: string;
  columns?: string[];
  is_shared?: boolean;
}

export interface UpdateSavedViewRequest {
  name?: string;
  view_type?: ViewType;
  filters?: Record<string, unknown>;
  sort_by?: string;
  sort_order?: string;
  columns?: string[];
  is_shared?: boolean;
}

// Project update types

export type UpdateStatus = "on_track" | "at_risk" | "off_track" | "completed";

export interface TextItem {
  text: string;
}

export interface ProjectUpdateMetrics {
  tasks_completed: number;
  tasks_total: number;
  tasks_in_progress: number;
}

export interface ProjectUpdate {
  id: string;
  project_id: string;
  title: string;
  status: UpdateStatus;
  summary: string;
  highlights: TextItem[];
  blockers: TextItem[];
  next_steps: TextItem[];
  metrics: ProjectUpdateMetrics;
  created_by: string;
  created_at: string;
}

export interface CreateProjectUpdateRequest {
  title: string;
  status?: UpdateStatus;
  summary: string;
  highlights?: TextItem[];
  blockers?: TextItem[];
  next_steps?: TextItem[];
}

// Initiative types

export type InitiativeStatus = "active" | "completed" | "archived";

export interface Initiative {
  id: string;
  workspace_id: string;
  name: string;
  description: string;
  status: InitiativeStatus;
  target_date: string | null;
  created_by: string;
  created_at: string;
  updated_at: string;
  total_tasks?: number;
  completed_tasks?: number;
  linked_projects?: Project[];
}

export interface CreateInitiativeRequest {
  name: string;
  description?: string;
  status?: InitiativeStatus;
  target_date?: string | null;
}

export interface UpdateInitiativeRequest {
  name?: string;
  description?: string;
  status?: InitiativeStatus;
  target_date?: string | null;
}


export interface TeamDirectoryHuman {
  id: string;
  name: string;
  /** The @-handle. What the mention renderers match an `@word` against. */
  username: string;
  email: string;
  avatar_url: string;
  role: string;
  capabilities: string[];
  responsibility_zone: string;
  availability: string;
  projects: string[];
}

export interface TeamDirectory {
  workspace: string;
  agents: TeamDirectoryAgent[];
  humans: TeamDirectoryHuman[];
}

// Org Chart tree types
export interface OrgChartAgentNode extends TeamDirectoryAgent {
  children: OrgChartAgentNode[];
}

export interface OrgChartData {
  workspace: string;
  agent_tree: OrgChartAgentNode[];
  humans: TeamDirectoryHuman[];
}

// Rules
export interface AssignmentRulesConfig {
  default_assignee?: string;
  by_type?: Record<string, string>;
  by_priority?: Record<string, string>;
  fallback_chain?: string[];
}

export interface EffectiveAssignmentRule {
  value: string;
  source: string;
}

export interface EffectiveAssignmentRules {
  default_assignee?: EffectiveAssignmentRule;
  by_type?: Record<string, EffectiveAssignmentRule>;
  by_priority?: Record<string, EffectiveAssignmentRule>;
  fallback_chain?: string[];
}

export interface TransitionRule {
  allowed: string[];
  description?: string;
  on_transition?: { auto_assign?: boolean; set_reviewer?: string; notify?: string[] };
  requires?: { approval?: boolean };
}

export interface WorkflowRulesConfig {
  statuses?: string[];
  transitions?: Record<string, TransitionRule>;
  enforcement_mode?: string;
  policies?: Record<string, { allowed: string[] }>;
}

export interface WorkflowRulesResponse extends WorkflowRulesConfig {
  my_permissions?: {
    my_role: string;
    my_name: string;
    can_transition: Record<string, boolean>;
    can_create_tasks: boolean;
    can_delete_tasks: boolean;
    can_reassign: boolean;
  };
}

export interface RuleViolation {
  id: string;
  workspace_id: string;
  project_id?: string;
  actor_id: string;
  actor_type: string;
  rule_type: string;
  violation_detail: unknown;
  action_taken: string;
  created_at: string;
}

// Config Import/Export types

export interface ImportResult {
  team?: { agents_updated: number; humans_updated: number; errors?: string[] };
  assignment_rules?: { updated: boolean };
  workflow_templates?: { created: number; updated: number };
  warnings: string[];
}

export interface TeamImportResult {
  agents_updated: number;
  humans_updated: number;
  errors?: string[];
}

// Notification types

export interface Notification {
  id: string;
  workspace_id: string;
  user_id: string | null;
  event_type: string;
  title: string;
  body: string;
  // The API already renders title/body in the viewer's language from these;
  // absent on notifications that predate message codes.
  message_code?: string;
  message_params?: Record<string, unknown>;
  metadata: Record<string, unknown>;
  is_read: boolean;
  created_at: string;
}

export interface NotificationPreference {
  id: string;
  workspace_id: string;
  user_id: string | null;
  agent_id: string | null;
  channel: string;
  events: string[];
  is_enabled: boolean;
  config: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface NotificationListResponse {
  items: Notification[];
  unread_count: number;
}

export interface UpdateNotificationPreferencesRequest {
  workspace_id: string;
  channel?: string;
  events?: string[];
  is_enabled?: boolean;
  config?: Record<string, string>;
}

// API error type
export interface ApiError {
  error?: string;
  message?: string;
  code: string | number;
  error_code?: string;
  details?: Record<string, string>;
  validation?: Record<string, string>;
  context?: Record<string, unknown>;
}

// WebSocket / EventBus types

export interface EventBusMessage {
  id: string;
  workspace_id: string;
  project_id: string;
  task_id: string | null;
  agent_id: string | null;
  event_type: EventType;
  subject: string;
  payload: Record<string, unknown>;
  tags: string[];
  ttl: string;
  created_at: string;
  expires_at: string | null;
  // Enriched fields — populated by the list endpoint via LEFT JOINs.
  task_title?: string | null;
  project_name?: string | null;
  actor_name?: string | null;
}

export interface WSMessage {
  type: string;
  channel: string;
  data: Record<string, unknown>;
  timestamp: string;
}

// VCS Link types

export type VCSProvider = "github" | "gitlab";
export type VCSLinkType = "pr" | "commit" | "branch";
export type VCSLinkStatus = "open" | "merged" | "closed";

export interface VCSLink {
  id: string;
  task_id: string;
  provider: VCSProvider;
  link_type: VCSLinkType;
  external_id: string;
  url: string;
  title: string;
  status: VCSLinkStatus | "";
  metadata: Record<string, unknown>;
  created_at: string;
  /**
   * When `status` was last confirmed by a status-carrying write (provider
   * webhook or an explicit-status re-link). `null` = never confirmed: an
   * "open" PR link with null may well have been closed or merged since.
   * Optional so older API responses without the field still type-check.
   */
  status_synced_at?: string | null;
  /** Latest GitLab pipeline state of this MR link; null for GitHub links and MRs without a pipeline. */
  pipeline_status?: string | null;
  pipeline_updated_at?: string | null;
}

export interface CreateVCSLinkRequest {
  provider?: VCSProvider;
  link_type: VCSLinkType;
  external_id: string;
  url: string;
  title?: string;
  status?: VCSLinkStatus;
}

// Integration types

export type IntegrationProvider = "github" | "gitlab" | "spark" | "mcp" | "telegram" | "team_relay";

export interface IntegrationConfig {
  id: string;
  workspace_id: string;
  provider: IntegrationProvider;
  config: Record<string, unknown>;
  is_active: boolean;
  created_at: string;
  updated_at: string;
}

// What the runtime actually does for one provider in this workspace
// (GET /workspaces/:id/integrations -> effective[]). The screen renders status
// from this, never from the row alone: an integration can run off instance env
// with no row at all.
export interface EffectiveIntegrationStatus {
  provider: IntegrationProvider;
  effective_enabled: boolean;
  source: "workspace" | "env" | "none";
  has_workspace_row: boolean;
  env_available: boolean;
  health: "ok" | "disabled" | "not_configured";
}

// A telegram IntegrationConfig's `config` is always this shape — the API
// never returns bot_token, encrypted or not, only whether one is set.
export interface TelegramIntegrationConfig {
  bot_username?: string;
  bot_token_set?: boolean;
}

// A github IntegrationConfig's `config` is always this shape — the API
// never returns the token/webhook_secret, only whether each is set
// (mirrors TelegramIntegrationConfig's bot_token_set).
export interface GitHubIntegrationConfig {
  token_set?: boolean;
  webhook_secret_set?: boolean;
}

// A gitlab IntegrationConfig's `config` shape. base_url is not a secret and
// passes through unmasked — useful to show back what was configured.
export interface GitLabIntegrationConfig {
  base_url?: string;
  token_set?: boolean;
  webhook_secret_set?: boolean;
}

// A telegram-channel NotificationPreference's `config` is always this shape.
export interface TelegramPreferenceConfig {
  telegram_username?: string;
  telegram_chat_id?: number;
  telegram_bind_token?: string;
  telegram_bind_expires_at?: string;
}

export interface TelegramBotInfo {
  /** A bot is configured for this workspace and its token decrypts. */
  available: boolean;
  bot_username: string;
  /**
   * This server could actually reach the Telegram Bot API just now. Distinct
   * from `available`, which only says a bot is on file: a configured bot on a
   * host with no outbound route to api.telegram.org looks perfectly healthy
   * and delivers nothing.
   */
  reachable: boolean;
  /** Why the channel cannot deliver, ready to show. Empty when it can. */
  unavailable_reason: string;
}

// Recurring tasks types

export type RecurringFrequency = "daily" | "weekly" | "monthly" | "custom";

export interface RecurringSchedule {
  id: string;
  workspace_id: string;
  project_id: string;
  title_template: string;
  description_template: string;
  frequency: RecurringFrequency;
  cron_expr: string;
  timezone: string;
  assignee_id: string | null;
  assignee_type: AssigneeType;
  priority: Priority;
  labels: string[];
  status_id: string | null;
  is_active: boolean;
  starts_at: string;
  ends_at: string | null;
  max_instances: number | null;
  next_run_at: string | null;
  last_triggered_at: string | null;
  instance_count: number;
  created_by: string;
  created_by_type: ActorType;
  created_at: string;
  updated_at: string;
}

export interface RecurringInstanceSummary {
  task_id: string;
  instance_number: number;
  title: string;
  status_category: StatusCategory;
  completed_at: string | null;
  created_at: string;
  last_comment: string | null;
  artifact_count: number;
}

export interface CreateRecurringRequest {
  title_template: string;
  description_template?: string;
  frequency: RecurringFrequency;
  cron_expr?: string;
  timezone?: string;
  assignee_id?: string;
  assignee_type?: AssigneeType;
  priority?: Priority;
  labels?: string[];
  is_active?: boolean;
  starts_at?: string;
  ends_at?: string;
  max_instances?: number;
}

export interface UpdateRecurringRequest {
  title_template?: string;
  description_template?: string;
  frequency?: RecurringFrequency;
  cron_expr?: string;
  timezone?: string;
  assignee_id?: string | null;
  assignee_type?: AssigneeType;
  priority?: Priority;
  labels?: string[];
  is_active?: boolean;
  starts_at?: string;
  ends_at?: string | null;
  max_instances?: number | null;
}

export interface TriggerRecurringResponse {
  task: Task;
  instance_number: number;
}

// Task template types

export interface TaskTemplate {
  id: string;
  project_id: string;
  name: string;
  description: string;
  title_template: string;
  description_template: string;
  priority: Priority;
  labels: string[];
  estimated_hours: number | null;
  custom_fields: Record<string, unknown> | null;
  assignee_id: string | null;
  assignee_type: AssigneeType | null;
  status_id: string | null;
  created_by: string | null;
  created_at: string;
  updated_at: string;
}

export interface CreateTemplateRequest {
  name: string;
  description?: string;
  title_template?: string;
  description_template?: string;
  priority?: Priority;
  labels?: string[];
  estimated_hours?: number | null;
  custom_fields?: Record<string, unknown>;
  assignee_id?: string | null;
  assignee_type?: AssigneeType | null;
  status_id?: string | null;
}

export interface UpdateTemplateRequest {
  name?: string;
  description?: string;
  title_template?: string;
  description_template?: string;
  priority?: Priority;
  labels?: string[];
  estimated_hours?: number | null;
  custom_fields?: Record<string, unknown>;
  assignee_id?: string | null;
  assignee_type?: AssigneeType | null;
  status_id?: string | null;
}

// Memory types

export interface Memory {
  id: string;
  workspace_id: string;
  project_id?: string | null;
  agent_id?: string | null;
  key: string;
  content: string;
  scope: "workspace" | "project" | "agent";
  tags: string[];
  source_type: "agent" | "human" | "system";
  relevance: number;
  created_at: string;
  updated_at: string;
  expires_at?: string | null;
  last_accessed_at?: string | null;
  archived: boolean;
}

export interface ScoredMemory extends Memory {
  score: number;
}

export type MemorySourceType = "agent" | "human" | "system";

export type MemoryOrderBy =
  | "created_at:desc"
  | "relevance:desc"
  | "decayed_relevance:desc";

// MemoryFilter is the combined (AND) filter set applied to the memory list/search.
// All fields are optional; an empty filter returns the unfiltered list.
export interface MemoryFilter {
  q?: string;
  scope?: string; // "all" | "workspace" | "project" | "agent"
  tags?: string[];
  tagsMode?: "all" | "any"; // maps to tags= (AND) vs tags_any= (OR)
  sourceType?: MemorySourceType | "";
  createdBy?: string; // agent id (only meaningful when sourceType === "agent")
  since?: string; // YYYY-MM-DD (local date)
  until?: string; // YYYY-MM-DD (local date)
  relevanceMin?: number; // 0.0–1.0
  includeExpired?: boolean;
  includeArchived?: boolean;
  orderBy?: MemoryOrderBy;
}

// Analytics types

export interface AnalyticsMetrics {
  task_metrics: {
    total: number;
    /** Past due and not done or cancelled, now (a snapshot like total). Absent from servers before it was added. */
    overdue?: number;
    by_status_category: Record<string, number>;
    by_priority: Record<string, number>;
    created_this_period: number;
    completed_this_period: number;
    /** Same snapshot as by_status_category, largest first, at most 50 rows. */
    by_assignee?: Array<{
      assignee_id: string | null;
      assignee_type: "agent" | "user" | "unassigned";
      name: string;
      count: number;
    }>;
    by_project?: Array<{
      project_id: string;
      project_name: string;
      count: number;
    }>;
  };
  agent_metrics: {
    total_agents: number;
    active_agents: number;
    tasks_by_agent: Array<{
      agent_id: string;
      agent_name: string;
      completed: number;
    }>;
  };
  event_metrics: {
    total_events: number;
    by_type: Record<string, number>;
    retained_since: string | null;
    period_fully_covered: boolean;
  };
  timeline: Array<{
    date: string;
    created: number;
    completed: number;
  }>;
  cost_metrics: {
    total_cost: number;
    total_tokens_in: number;
    total_tokens_out: number;
    session_count: number;
    reported_session_count: number;
    cost_incomplete?: boolean;
    tokens_in_incomplete?: boolean;
    tokens_out_incomplete?: boolean;
    by_agent: Array<{
      agent_id: string;
      agent_name: string;
      cost: number;
      tokens_in: number;
      tokens_out: number;
    }>;
    by_project: Array<{
      project_id: string;
      project_name: string;
      cost: number;
      tokens_in: number;
      tokens_out: number;
    }>;
    by_day: Array<{
      date: string;
      cost: number;
      tokens_in: number;
      tokens_out: number;
    }>;
    top_tasks: Array<{
      task_id: string;
      task_title: string;
      cost: number;
      tokens_in: number;
      tokens_out: number;
      session_count: number;
    }>;
  };
}

// OAuth consent (MCP-OAuth 2/5) — shapes of GET/POST /api/v1/oauth/consent and
// GET /api/v1/oauth/grants.

/** GET /oauth/consent: what the consent screen shows. `workspaces` are only the
 *  ones the signed-in user belongs to. */
export interface OAuthConsentInfo {
  client_name: string;
  redirect_uri: string;
  redirect_host: string;
  /** true when EVERY redirect URI the client registered is loopback. */
  loopback_warning: boolean;
  scope: string;
  workspaces: Pick<Workspace, "id" | "name" | "slug">[];
  /** OpenID Connect sign-in (scope `openid` only): the app learns who you are
   *  and nothing else, so there is no workspace to pick and no connector
   *  agent. Absent or false for the MCP connector flow. */
  identity_only?: boolean;
}

export interface OAuthGrant {
  id: string;
  client_id: string;
  workspace_id: string;
  agent_id: string;
  scope: string;
  created_at: string;
  revoked_at?: string | null;
  client_name: string;
  agent_name: string;
  agent_short_tag?: string | null;
  workspace: WorkspaceBrief;
}

// Device Authorization Flow (/connect) and Personal API Tokens (/api/v1/me/tokens)

export type UserTokenScope = "read" | "write" | "human_gate:answer";

export interface DeviceAuthWorkspace {
  id: string;
  name: string;
  slug: string;
  role: WorkspaceRole | string;
}

export interface DeviceAuthInfo {
  user_code: string;
  client_name: string;
  device_label?: string | null;
  scopes: string[];
  expires_at: string;
  workspaces: DeviceAuthWorkspace[];
}

export interface DeviceAuthApproveRequest {
  user_code: string;
  workspace_id: string;
  scopes: string[];
  label?: string;
}

export interface DeviceAuthApproveResponse {
  status: "approved";
  workspace_id: string;
  workspace_name: string;
  token_prefix: string;
}

export interface DeviceAuthDenyResponse {
  status: "denied";
}

export interface UserAPIToken {
  id: string;
  user_id: string;
  workspace_id: string;
  workspace_name?: string | null;
  token_prefix: string;
  label: string;
  scopes: string[];
  expires_at: string;
  last_used_at?: string | null;
  revoked_at?: string | null;
  created_at: string;
}

export interface IssuedUserAPIToken extends UserAPIToken {
  token: string;
}

export interface CreateUserAPITokenRequest {
  label: string;
  workspace_id: string;
  scopes: string[];
  expires_in_days: number;
}
