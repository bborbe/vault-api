// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"time"

	"github.com/bborbe/vault/pkg/domain"
)

// TaskItem is the typed projection of one task page. It is served by
// GET /api/v1/tasks and GET /api/v1/tasks/{id}.
type TaskItem struct {
	ID string `json:"id"`
	// TaskIdentifierPrevious is the page's recorded predecessor identifier, empty
	// when the page was never re-addressed. ID carries the CURRENT identifier; this
	// carries the one it replaced, so a consumer holding only the listing can answer
	// "which file carries this identifier" for both keys. Without it the predecessor
	// is readable only by reading every page — the N+1 this projection exists to
	// remove, and the reason an alias lookup could never be answered from the index.
	TaskIdentifierPrevious string   `json:"task_identifier_previous,omitempty"`
	Title                  string   `json:"title"`
	Path                   string   `json:"path"`
	Status                 string   `json:"status"`
	Phase                  string   `json:"phase"`
	TaskType               string   `json:"task_type"`
	ShortID                string   `json:"short_id,omitempty"`
	Stage                  string   `json:"stage"`
	Assignee               string   `json:"assignee"`
	Goals                  []string `json:"goals"`
	Cluster                *string  `json:"cluster"`
	Flag                   bool     `json:"flag"`
	// FlagYAML is whether the page's `flag:` is a strict YAML boolean true — a
	// quoted `"true"` reads false here, unlike Flag's GetBool which accepts it.
	// Served so a consumer whose approval rule is the strict YAML-boolean rule
	// (claude-supervisor's pkg.FlagAdmits(block, "task")) reads the verdict off
	// the projection instead of parsing the frontmatter block.
	FlagYAML bool `json:"flag_yaml"`
	// Running is the page's frontmatter `running:`, "a session should be alive on
	// this page". Served so the fleet tick can read the positive signal from the
	// index instead of re-parsing each task page.
	Running bool `json:"running"`
	// RunningSet reports whether the page carries a `running` key at all, on the
	// same terms as GoalItem's field: an explicit `running: false` is a deliberate
	// stand-down, while a page with no `running` key is not. Served so a task
	// reader can tell the two apart without the record endpoint's untyped
	// frontmatter map.
	RunningSet bool `json:"running_set"`
	// ApprovedAt and ApprovedBy are the page's approval record, carried verbatim
	// (empty when the page was never approved). Served so a reader that gates on
	// approval — flagged-blockers' ActionFor, proposemanagers' approved scan —
	// reads the typed projection instead of the record endpoint's untyped
	// frontmatter map.
	ApprovedAt string `json:"approved_at,omitempty"`
	ApprovedBy string `json:"approved_by,omitempty"`
	// CardID is the page's `card_id` — the attention card id recorded on the
	// page — empty when none. Served so the close path's uncarded-gate check
	// reads it off the projection instead of the page frontmatter map.
	CardID string `json:"card_id,omitempty"`
	// Topics is the page's `topics:` list, carried raw as written — a
	// `[[wikilink]]` entry keeps its brackets, like Goals — always non-nil so a
	// page recording none serialises as [] rather than null. Served so the inbox
	// reader reads a task's topic off the projection instead of the page
	// frontmatter map.
	Topics []string `json:"topics"`
	// ReapprovedAt and ManagerAtApproval are two more approval-record scalars
	// carried verbatim (empty when absent). ReapprovedAt is the decision-park
	// reader's second approval stamp; ManagerAtApproval is the approved-not-started
	// reader's recorded manager at approval time.
	ReapprovedAt      string `json:"reapproved_at,omitempty"`
	ManagerAtApproval string `json:"manager_at_approval,omitempty"`
	// Repo is the task's `repo:` checkout path, carried verbatim (empty when
	// absent). The worker keep-alive reads HEAD from that checkout to detect
	// commit progress, so it reads the path off the typed projection instead of
	// parsing the page frontmatter.
	Repo  string `json:"repo,omitempty"`
	Vault string `json:"vault"`
	// CurrentJob is the task's raw frontmatter current_job — the id of the job
	// that claimed it, empty when none has. The gauge reports its presence as
	// job_state; the id itself is served because a reader chasing a stuck record
	// needs the job, not just the fact of one.
	CurrentJob string `json:"current_job,omitempty"`
	// PRState is the task's last observed PR state, written into the frontmatter
	// by the daily close-obsolete sweep: open, merged, closed or none. Empty means
	// the sweep has not looked at this record yet.
	PRState string `json:"pr_state,omitempty"`
	// UpdatedAt is the page's last-modified time, which is what `updated_since`
	// filters on. It is a pointer because a page the storage layer reported no
	// mtime for must be distinguishable from one modified at the zero instant.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// DeferDate is the task's frontmatter defer_date, nil when the field is
	// absent. It is served because the `due` filter reads it and a caller checking
	// the boundary needs the value the filter saw.
	DeferDate *time.Time `json:"defer_date,omitempty"`
	// DeferDateRaw is the page's `defer_date` in the string form a defer-date
	// parser expects: the written scalar verbatim when YAML left it a string, and
	// a date-only (YYYY-MM-DD) or RFC3339 rendering of the parsed instant when
	// YAML parsed it to a time. Empty when the key is absent or its value is a
	// YAML null (a bare key and an explicit `null` both parse to nil and both read
	// as "no defer"). A consumer with its own grammar (date-only means local
	// midnight) reads this rather than the parsed instant.
	DeferDateRaw string `json:"defer_date_raw,omitempty"`
	// DeferDateInvalid reports that the page carries a non-empty `defer_date` this
	// index could not parse — a value a consumer must treat as deferred rather
	// than absent. DeferDate is nil in that case, so the two answers would
	// otherwise collapse.
	DeferDateInvalid bool `json:"defer_date_invalid,omitempty"`
	// CompletedDate is the task's frontmatter completed_date, rendered the way
	// vault-cli's own JSON renders a date: YYYY-MM-DD for a date-only value,
	// RFC3339 for one carrying a time, nil when the field is absent or
	// unparseable.
	//
	// It is served because the completion time is otherwise unrecoverable from
	// this listing: a board that needs "completed in the last N hours" has only
	// UpdatedAt to bound on, and UpdatedAt moves whenever the page is re-indexed
	// rather than when it was completed. A consumer must not substitute the one
	// for the other — a page touched by a sweep looks freshly completed, and a
	// genuinely recent completion disappears the moment its stamp ages out.
	CompletedDate *string `json:"completed_date,omitempty"`

	// The fields below are the rest of what the board renders. Without them a
	// consumer serving the board from this list must read each task page itself —
	// an N+1 over the whole vault — or drop the field from the card.
	//
	// BlockedBy is the page's blocked_by list, always non-nil so a row with no
	// blockers serialises as [] rather than null. The board's blocked badge reads
	// the list itself, not a precomputed boolean, because it also names the
	// blockers on the card.
	BlockedBy []string `json:"blocked_by"`
	// BlockedByScalar reports that the page's `blocked_by` value is a non-empty
	// SCALAR (the legacy malformed shape, e.g. `blocked_by: '[[X]]'`), which
	// BlockedBy projects as an empty list. A consumer that treats a declared
	// blocker as blocking needs the presence this flag carries.
	BlockedByScalar bool `json:"blocked_by_scalar"`
	// BlockedByRaw is the scalar's text when BlockedByScalar is true, empty
	// otherwise. A consumer that extracts the `[[...]]` targets from a legacy
	// scalar (`blocked_by: '[[X]]'`) reads them from here — the list projection
	// drops the scalar, so without it every scalar row reads as an unparsed
	// blocker.
	BlockedByRaw string `json:"blocked_by_raw,omitempty"`
	// Priority is the frontmatter priority as an integer, 0 when absent. It is
	// always emitted so a caller ordering the board never has to infer "missing"
	// from an absent key.
	Priority int `json:"priority"`
	// PrioritySet reports whether the page carries a `priority` key at all, so an
	// explicit `priority: 0` stays distinguishable from an absent key.
	PrioritySet bool `json:"priority_set"`
	// DueDate and PlannedDate are the frontmatter dates rendered by vault-cli's
	// own rule: YYYY-MM-DD for a date-only value, RFC3339 for one carrying a time,
	// nil when absent. The board's urgency tiers compare the date-only form
	// against today, which is why this is a string and not a timestamp.
	DueDate     *string `json:"due_date"`
	PlannedDate *string `json:"planned_date"`
	// ClaudeSessionID is the page's recorded session, null when it carries none.
	// The board's live-session badge resolves liveness from it.
	ClaudeSessionID *string `json:"claude_session_id"`
	// ClaudeSessionHost is the page's `claude_session_host`: the machine that
	// created the session, a short host name or `k8s/<cluster>`. Omitted when the
	// page names none, which means unknown. It explains why a session cannot be
	// resumed elsewhere and never decides it.
	ClaudeSessionHost string `json:"claude_session_host,omitempty"`
	// Jira is the page's own `jira:` value, carried verbatim — in the vaults it is
	// as often a bare key as a browse URL — and null when absent.
	Jira *string `json:"jira"`
	// Mode is the page's own `mode:` value, the execution mode the row opens with,
	// null when absent. It is carried verbatim because the field is free-form on
	// disk.
	Mode *string `json:"mode"`
	// Role is the page's own `role:` value — who the session behind the row is for:
	// `human`, `agent` or `manager`. Null when the page declares none, which is a
	// real state: 96 of the 365 open tasks in the primary vault carry no role, so a
	// default here would report an owner the page never named. A pointer rather than
	// GoalItem's plain string for exactly that reason.
	Role *string `json:"role"`
	// Stopped and StopDate are the operator's Stop mark on the task page
	// (`stopped:` + `stop_date:`, written by the stand-down), on the same terms as
	// GoalItem's. Stopped is the raw truthy read — a later operator re-flag
	// overrides it, and the caller applies that ordering from FlagSetAt and
	// FlagSetBy. Without them a board reload cannot tell a stopped-but-live task
	// from any other live one.
	Stopped  bool       `json:"stopped"`
	StopDate *time.Time `json:"stop_date,omitempty"`
	// FlagSetBy is the page's `flag_set_by`, empty when absent; empty is a real
	// value (no provenance), so it is not omitted. FlagSetAt is the page's
	// `flag_set_at`, nil when absent or unparseable. Together they let a caller
	// decide whether an operator re-flag is newer than StopDate.
	FlagSetBy string     `json:"flag_set_by"`
	FlagSetAt *time.Time `json:"flag_set_at,omitempty"`
	// OpenQuestions is the task's Open Questions section in section order, always
	// non-nil so a task with none serialises as [] rather than null.
	OpenQuestions []domain.OpenQuestion `json:"open_questions"`
	// PhaseRaw carries the page's `phase:` verbatim when it is not a normalised
	// task phase, and is empty otherwise. Legacy pages carry the STATUS value in
	// the phase field (`completed`, `aborted`, `ready`, `backlog`); those pages are
	// real tasks, so they are served with an empty normalised Phase rather than
	// dropped, and this field keeps the value the page actually said. Empty for
	// every page whose phase normalised, so a reader can tell "no phase" from "a
	// phase this index could not normalise".
	PhaseRaw string `json:"phase_raw,omitempty"`
	// PhaseSet reports whether the page carries a `phase` key at all. Phase alone
	// cannot tell a page with `phase: ""` (an explicitly blank phase, which a
	// consumer classifies as unknown) from a page that never wrote the key (which
	// it classifies as absent) — both project an empty Phase. Served on the same
	// terms as RunningSet: presence, not value.
	PhaseSet bool `json:"phase_set"`
	// Degraded marks a row served from a page whose frontmatter did not parse.
	// Only `status` and `phase` are recovered (by a line scan, not a YAML
	// parser), so every other field is empty and the reader must not treat an
	// empty value here as "the page says nothing" — it says nothing *readable*.
	// A degraded row is served rather than dropped so an open task is never
	// invisible to a consumer; DegradedReason names why it is degraded.
	Degraded bool `json:"degraded,omitempty"`
	// DegradedReason carries the exclusion class the page would have had, so a
	// consumer can report it without inventing wording of its own.
	DegradedReason string `json:"degraded_reason,omitempty"`
	// Cwd is the page's `cwd:` — the directory a session for this row opens in.
	// It is served because the fleet tick must spawn a session in the row's own
	// directory, and without a typed field the only way to read the value is the
	// record endpoint's untyped `frontmatter` map, which is the coupling
	// vault-api exists to remove.
	Cwd *string `json:"cwd,omitempty"`
	// ManagedBy is the page's `managed_by:` — who holds the row. Served on the
	// same terms as Cwd, and for the same reason: a consumer that has to fall
	// back to the untyped map keeps a second definition of the page.
	ManagedBy *string `json:"managed_by,omitempty"`
	// Launcher is the page's `launcher:` — the launcher family the row opens
	// under. Served on the same terms as Cwd.
	Launcher *string `json:"launcher,omitempty"`
	// GoalLoop is the page's `goal_loop:` — the open decision refuses a row that
	// carries it, so the field is served typed instead of read out of the record
	// endpoint's untyped frontmatter map.
	GoalLoop bool `json:"goal_loop"`
	// Target is the page's `target:` — the spawn target the open decision reads.
	Target *string `json:"target,omitempty"`
	// Shipping is the page's `shipping:` — the open decision's shipping flag.
	Shipping bool `json:"shipping"`
	// MetricsSessions is the `session_id` of every entry in the page's
	// `metrics_sessions` list, in page order, always non-nil so a page recording
	// none serialises as [] rather than null. A row can record several sessions,
	// and a consumer resolving "which sessions worked this row" otherwise has to
	// parse the page's frontmatter itself.
	MetricsSessions []string `json:"metrics_sessions"`
	// ProgressHash is the sha256 of the page's `# Progress` section body, hex,
	// first 16 characters; the hash of the empty string when the page carries no
	// such section. It is served because the sweep gate's stall rule compares it
	// between two ticks — an unchanged hash means the row recorded no progress
	// however much its frontmatter moved — and without it the sweep must read one
	// page body per tracked row, an N+1 over the tracked set. Computed at index
	// time from the body the index already parsed, so it costs the list route
	// nothing.
	ProgressHash string `json:"progress_hash"`
	// Met is the page's ticked-vs-total checkbox tally, `n/m`, or `—` when the
	// page declares no boxes. Served on the same terms as ProgressHash: it is the
	// label the stall rule's card renders, and reading it per row is the other
	// half of the same N+1.
	//
	// It is a string rather than a pair of integers because `—` is a real third
	// state — "this page declares no work" — and a struct of counts would have to
	// invent a sentinel for it.
	Met string `json:"met"`
	// DeclaredWait is the page's `declared_wait:` frontmatter, carried verbatim.
	// Unlike the two fields above it is NOT body-derived; it is served alongside
	// them because the sweep reads all three off one row, and a projection that
	// carried two of them would leave the third to the record endpoint and defeat
	// the point.
	DeclaredWait string `json:"declared_wait,omitempty"`
	// TargetVault is the page's `target_vault:` — the vault the row belongs to.
	// Served because claude-supervisor's UnclaimableFrontmatter parses it locally
	// today; a consumer still reading it from the record endpoint's untyped map
	// keeps a second definition of the page.
	TargetVault string `json:"target_vault"`
	// CreatedBy is the page's `created_by:` — who created the row. Served for the
	// `recurring-task-creator` exemption in claude-supervisor's expired-defer rule.
	CreatedBy string `json:"created_by"`
	// Recurring is the page's `recurring:` value, carried verbatim. A non-empty
	// value exempts the row from that same expired-defer rule; without it the
	// consumer must parse the page's frontmatter itself.
	Recurring string `json:"recurring"`
	// CreatedDate is the page's `created_date:` passed through as written — a
	// date-only value stays YYYY-MM-DD, a timestamp keeps its full form — and nil
	// when the field is absent. It is a *string rather than DeferDate's
	// *time.Time because the consumer truncates it to the first ten characters,
	// and a parse would add a failure mode the raw value does not have.
	CreatedDate *string `json:"created_date,omitempty"`
	// JobStartedAt is the page's `job_started_at:`, passed through on the same
	// terms as CreatedDate. Its first ten characters are the window date
	// claude-supervisor's UnclaimableWindowDate truncates to.
	JobStartedAt *string `json:"job_started_at,omitempty"`
	// TaskIdentifier is the page's `task_identifier:` as written — the join key a
	// decision record's `related_task:` names. ID carries the same value when the
	// page records one and falls back to the filename slug when it does not, so
	// this field is the raw frontmatter reading: empty on a page that never
	// recorded an identifier, never the slug.
	TaskIdentifier string `json:"task_identifier"`
	// RequiredDecision is the page's `required_decision:` — the name of the
	// decision record that alone can mark this task accepted, empty when the page
	// names none.
	RequiredDecision string `json:"required_decision"`
	// WideReachDecision is the page's `wide_reach_decision:` — the mark that makes
	// a task wait without a record, carried verbatim (the consumer reads
	// `pending`).
	WideReachDecision string `json:"wide_reach_decision"`
	// The five lock fields are projected only while the lock feature is enabled,
	// and all carry omitempty so a row with no lock emits no lock_* key.
	LockCluster    string   `json:"lock_cluster,omitempty"`
	LockJob        string   `json:"lock_job,omitempty"`
	LockID         string   `json:"lock_id,omitempty"`
	LockValidUntil string   `json:"lock_valid_until,omitempty"`
	LockKeys       []string `json:"lock_keys,omitempty"`
}

// LockItem is one live lock as GET /api/v1/locks reports it. LockKeys is always
// non-nil so an unlocked-key list serialises as [] rather than null.
type LockItem struct {
	TaskID         string   `json:"task_id"`
	Title          string   `json:"title"`
	Path           string   `json:"path"`
	LockCluster    string   `json:"lock_cluster"`
	LockJob        string   `json:"lock_job"`
	LockID         string   `json:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"`
}

// DecisionItem is the typed projection of one `40 Decisions` record page. It is
// served by GET /api/v1/decisions/{name}.
type DecisionItem struct {
	// Name is the record's filename stem, the identifier the route addresses.
	Name string `json:"name"`
	// RelatedTask is the page's `related_task:` — the task the record decides on.
	RelatedTask string `json:"related_task"`
	// AckedRevision is the page's `acked_revision:` — the revision of the record
	// the operator acked. The consumer compares it against a hash of Body.
	AckedRevision string `json:"acked_revision"`
	// Body is the page text after the closing frontmatter fence, byte-identical
	// to the consumer's SplitFrontmatter body — including the newline immediately
	// after the closing `---`. When the page carries no frontmatter block the
	// whole text is the body, matching SplitFrontmatter.
	Body string `json:"body"`
}

// IsTerminalStatus reports whether a task status ends the task's life. The vault
// has exactly two, and this is the one definition of them: the open-task gauge
// uses it to decide what counts as open (openTasksByState), and the create route
// uses it to decide whether an occupying task may be reopened. A second copy of
// this predicate is how the two answers drift apart.
func IsTerminalStatus(status string) bool {
	return status == "completed" || status == "aborted"
}

// GoalItem is the typed projection of one goal page. It is served by
// GET /api/v1/goals and GET /api/v1/goals/{id}.
type GoalItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Path   string `json:"path"`
	Status string `json:"status"`
	// Phase is the page's frontmatter `phase:`, carried raw. Goals and topics
	// keep their own phase convention (GoalFrontmatter.Phase preserves legacy
	// and hand-typed values rather than normalising them), and the board's
	// displayPhase maps `in_progress` onto the `execution` column client-side.
	// It is served because the board groups goals and topics into phase columns
	// exactly as it groups tasks: without it every card lands in the "—" column.
	Phase string `json:"phase"`
	// PhaseSet reports whether the page carries a `phase` key at all, on the same
	// terms as TaskItem.PhaseSet.
	PhaseSet bool     `json:"phase_set"`
	Themes   []string `json:"themes"`
	// Topics is the page's frontmatter `topics:` list, carried raw as written — a
	// `[[wikilink]]` entry keeps its brackets, like TaskItem.Goals. Served because
	// a consumer resolving the goal's topic read this key from the page text
	// itself, the client-side parse the typed projection exists to remove.
	Topics []string `json:"topics"`
	// MetricsSessions is the `session_id` of every entry in the page's
	// `metrics_sessions` list, in page order, always non-nil so a page recording
	// none serialises as [] rather than null. On the same terms as
	// TaskItem.MetricsSessions: a consumer joining a session to the goal it
	// worked otherwise has to parse the page's frontmatter itself.
	MetricsSessions []string `json:"metrics_sessions"`
	Assignee        string   `json:"assignee,omitempty"`
	// Priority is the page's frontmatter priority as an integer, 0 when absent,
	// always emitted like TaskItem.Priority so the board can order goal cards.
	Priority int `json:"priority"`
	// PrioritySet reports whether the page carries a `priority` key at all, on the
	// same terms as TaskItem.PrioritySet.
	PrioritySet bool   `json:"priority_set"`
	Vault       string `json:"vault"`
	// Flag is the page's frontmatter `flag:`, served so a consumer selecting the
	// operator-flagged rows can filter server-side instead of re-reading the page.
	// Without it a goal's flag was invisible to every API consumer, which is why
	// the flagged tick had to parse goal pages itself.
	Flag bool `json:"flag"`
	// Running is the page's frontmatter `running:`, "a session should be alive on
	// this page". Served on the same terms as Flag so the tick can select goal rows
	// carrying it without reading each page.
	Running bool `json:"running"`
	// RunningSet reports whether the page carries a `running` key at all, so a
	// consumer can tell an explicit `running: false` — a deliberate stand-down —
	// from an absent field, which means the page was never cut over. Without it
	// the two collapse into the same `running: false` and a stopped goal cannot be
	// distinguished from a fresh one. Served on the same terms as Running.
	RunningSet bool `json:"running_set"`
	// SessionID is the page's recorded `claude_session_id`, empty when none. A
	// consumer resolving a subject's live manager needs the recorded session, and
	// this is the only field that carries it.
	SessionID string `json:"claude_session_id"`
	// SessionHost is the page's `claude_session_host`, on the same terms as
	// TaskItem.ClaudeSessionHost.
	SessionHost string `json:"claude_session_host,omitempty"`
	// The five fields below exist so a goal or topic can be enriched from this
	// projection alone. A consumer that selects flagged rows needs the same
	// per-kind facts a task's frontmatter carries — role, mode, due date,
	// unresolved blockers and flag provenance — and without them it must either
	// read the page itself or silently apply the task rule to goals and topics.
	// Both outcomes are wrong: the first defeats the index, the second lets a
	// future-deferred goal open a manager early.
	Role      string `json:"role"`
	Mode      string `json:"mode"`
	DeferDate string `json:"defer_date,omitempty"`
	// Completed is the page's `completed:` value — the date `vault-cli goal
	// complete` stamps — carried verbatim and omitted when absent. Goals and
	// topics store their finish date under this key, not the task key
	// `completed_date`, so without it a consumer cannot tell a goal completed
	// today from one completed months ago.
	Completed string   `json:"completed,omitempty"`
	BlockedBy []string `json:"blocked_by,omitempty"`
	// BlockedByScalar reports a non-empty scalar `blocked_by` on the same terms
	// as TaskItem.BlockedByScalar.
	BlockedByScalar bool `json:"blocked_by_scalar,omitempty"`
	// BlockedByRaw is the scalar's text when BlockedByScalar is true, on the same
	// terms as TaskItem.BlockedByRaw.
	BlockedByRaw string `json:"blocked_by_raw,omitempty"`
	// FlagSetBy is the page's `flag_set_by`, empty when absent. Empty is a real
	// value here — it means the page carries no provenance, which a consumer may
	// treat as a refusal — so it is not omitted.
	FlagSetBy string `json:"flag_set_by"`
	// ApprovedAt is the page's `approved_at` approval record, carried verbatim and
	// omitted when absent — on the same terms as TaskItem.ApprovedAt. Served so a
	// goal's flag-provenance verdict reads approved_at off the projection instead
	// of the page.
	ApprovedAt string `json:"approved_at,omitempty"`
	// Jira is the page's own `jira:` value, carried verbatim and null when
	// absent, on the same terms as TaskItem.Jira. Without it a goal's ticket is
	// reachable only by reading the page, so a consumer rendering the goal's
	// card has to guess it from the title — and a title that does not lead with
	// the key then shows no ticket at all.
	Jira *string `json:"jira"`
	// Stopped and StopDate are the operator's deliberate stand-down of the goal,
	// served so the wrapper's flagged tick can honour it for a goal the way it
	// already does for a task. Without them the tick had no input for a goal —
	// `flagged_rows_vaultapi.go` populated Stopped only for `kind == "task"` — so a
	// deliberately stood-down goal manager was resumed on ABSENT. Stopped is the
	// operative flag (the tick reopens only when a flag is strictly newer than
	// StopDate); StopDate is informational.
	Stopped  bool       `json:"stopped"`
	StopDate *time.Time `json:"stop_date,omitempty"`
	// FlagSetAt is the page's `flag_set_at`, nil when absent or unparseable.
	// Served so a caller can apply the re-flag ordering against StopDate itself
	// rather than reading the page.
	FlagSetAt *time.Time `json:"flag_set_at,omitempty"`
	// QuietCheckExempt is the page's `quiet_check_exempt` reason — present when
	// the subject is exempt from the quiet stand-down check, empty when the page
	// carries no marker. Served so managerquiet reads the reason off the
	// projection instead of the record endpoint's untyped frontmatter map.
	QuietCheckExempt string `json:"quiet_check_exempt,omitempty"`
	// CardID is the page's `card_id` — the attention card id recorded on the
	// page — empty when none. Served on the same terms as TaskItem.CardID.
	CardID string `json:"card_id,omitempty"`
	// ManagerLauncher is the page's `manager_launcher:` — the per-subject launcher
	// override the resume path resolves. Served so resolvelauncher reads it off the
	// projection instead of the page frontmatter map.
	ManagerLauncher string `json:"manager_launcher,omitempty"`
	// Objective and Objectives are the goal page's `objective:` and `objectives:`
	// entries, carried raw as written (a `[[wikilink]]` keeps its brackets, like
	// Themes/Topics), always non-nil so a page recording none serialises as []
	// rather than null. Both keys exist in the vault and a page carries at most one
	// of them. Served so next-focus traces a goal to its objective from the
	// projection instead of parsing the page's frontmatter.
	Objective  []string `json:"objective"`
	Objectives []string `json:"objectives"`
	// FlagYAML is whether the page's `flag:` is a strict YAML boolean true — a
	// quoted `"true"` reads false here, unlike Flag's GetBool which accepts it.
	// Served so a consumer whose approval rule is the strict YAML-boolean rule
	// reads the verdict off the projection instead of parsing the frontmatter.
	FlagYAML bool `json:"flag_yaml"`
}

// TopicItem is the typed projection of one topic page. It is served by
// GET /api/v1/topics.
type TopicItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Path   string `json:"path"`
	Status string `json:"status"`
	// Phase is the topic's own `phase:` on the same terms as GoalItem.Phase.
	Phase string `json:"phase"`
	// PhaseSet reports whether the page carries a `phase` key at all, on the same
	// terms as TaskItem.PhaseSet.
	PhaseSet bool     `json:"phase_set"`
	Goals    []string `json:"goals"`
	Themes   []string `json:"themes"`
	// MetricsSessions is the topic's `metrics_sessions` session ids, on the same
	// terms as GoalItem.MetricsSessions.
	MetricsSessions []string `json:"metrics_sessions"`
	Assignee        string   `json:"assignee,omitempty"`
	// Priority is the topic's own `priority:` on the same terms as GoalItem.Priority.
	Priority int `json:"priority"`
	// PrioritySet is the topic's `priority:` presence, on the same terms as
	// TaskItem.PrioritySet.
	PrioritySet bool   `json:"priority_set"`
	Vault       string `json:"vault"`
	// Flag and SessionID carry the same two fields GoalItem documents, for the
	// same reason: a topic can be flagged, and its manager's recorded session is
	// what a consumer resolves a subject's liveness from. The enrichment fields
	// are documented on GoalItem and apply identically here.
	Flag bool `json:"flag"`
	// FlagYAML is whether the page's `flag:` is a strict YAML boolean true, on
	// the same terms as GoalItem.FlagYAML.
	FlagYAML bool `json:"flag_yaml"`
	// Running and RunningSet carry the same two fields GoalItem documents, for the
	// same reason: a topic is held on an explicit `running: false`, and presence is
	// what tells that apart from a page with no `running` key at all.
	Running    bool   `json:"running"`
	RunningSet bool   `json:"running_set"`
	SessionID  string `json:"claude_session_id"`
	// SessionHost is the page's `claude_session_host`, on the same terms as
	// TaskItem.ClaudeSessionHost.
	SessionHost string `json:"claude_session_host,omitempty"`
	Role        string `json:"role"`
	Mode        string `json:"mode"`
	DeferDate   string `json:"defer_date,omitempty"`
	// Completed is the topic's `completed:` value, on the same terms as
	// GoalItem.Completed.
	Completed string   `json:"completed,omitempty"`
	BlockedBy []string `json:"blocked_by,omitempty"`
	// BlockedByScalar reports a non-empty scalar `blocked_by` on the same terms
	// as TaskItem.BlockedByScalar.
	BlockedByScalar bool `json:"blocked_by_scalar,omitempty"`
	// BlockedByRaw is the scalar's text when BlockedByScalar is true, on the same
	// terms as TaskItem.BlockedByRaw.
	BlockedByRaw string `json:"blocked_by_raw,omitempty"`
	FlagSetBy    string `json:"flag_set_by"`
	// ApprovedAt is the page's `approved_at` approval record, on the same terms as
	// GoalItem.ApprovedAt.
	ApprovedAt string `json:"approved_at,omitempty"`
	// FlagSetAt is the page's `flag_set_at`, nil when absent or unparseable, on
	// the same terms as GoalItem.FlagSetAt. Without it a topic's flag-provenance
	// verdict lost its approval instant.
	FlagSetAt *time.Time `json:"flag_set_at,omitempty"`
	// Jira is the topic's own `jira:` value, on the same terms as GoalItem.Jira.
	// No topic page declares one today, so it reads null everywhere — the key is
	// served anyway, because a consumer's card slot is already wired to it and
	// absence would read as "this build has no such field".
	Jira *string `json:"jira"`
	// QuietCheckExempt is the topic's `quiet_check_exempt` reason, on the same
	// terms as GoalItem.QuietCheckExempt.
	QuietCheckExempt string `json:"quiet_check_exempt,omitempty"`
	// CardID is the topic's `card_id`, on the same terms as GoalItem.CardID.
	CardID string `json:"card_id,omitempty"`
	// ManagerLauncher is the topic's `manager_launcher:`, on the same terms as
	// GoalItem.ManagerLauncher.
	ManagerLauncher string `json:"manager_launcher,omitempty"`
	// PageType is the page's `page_type:` — "topic" on a topic page — carried
	// verbatim, empty when the page declares none. Served so a consumer telling a
	// real topic page from a stray file in `23 Topics/` reads it off the typed
	// projection instead of parsing the page frontmatter (manager-predispatch's
	// subject resolution gates a topic on `page_type == "topic"`).
	PageType string `json:"page_type,omitempty"`
}

// ObjectiveItem is the typed projection of one objective page in the vault's
// objectives directory. It is served by GET /api/v1/objectives.
type ObjectiveItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Path   string `json:"path"`
	Status string `json:"status"`
	// Phase is the objective page's frontmatter `phase:` on the same terms as
	// GoalItem.Phase; empty when the page carries none.
	Phase string `json:"phase"`
	// PhaseSet reports whether the page carries a `phase` key at all.
	PhaseSet bool `json:"phase_set"`
	// StatedShare is the page's `stated_share:` value as written (e.g. "10.0%"),
	// empty when the page carries none. Served so next-focus reads an objective's
	// planned share from the projection instead of parsing the page.
	StatedShare string `json:"stated_share"`
	// Flag, FlagYAML and FlagSetBy carry the same fields GoalItem documents, for
	// the same reason: an objective page can be a ranked candidate, so the
	// consumer reads its approval state off the projection.
	Flag      bool   `json:"flag"`
	FlagYAML  bool   `json:"flag_yaml"`
	FlagSetBy string `json:"flag_set_by"`
	Vault     string `json:"vault"`
}

// ExcludedPage is one page the index dropped from a list set, with the reason it
// was dropped. It exists because a bare warning count is not attributable: a
// consumer can see that something was excluded but not which page or why, so an
// open task whose frontmatter fails to parse disappears from the API with nothing
// naming it. Reason carries the exclusion class — "unparseable frontmatter",
// "unknown status <value>", "unknown phase <value>" — so a caller can group by
// class without parsing prose.
type ExcludedPage struct {
	Vault  string `json:"vault"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// VaultInfo is one vault as vault-cli's config declares it: the fields
// claude-wrapper needs to resolve a session's working directory and launcher.
// It is served by GET /api/v1/vaults so a daemon reads its vault list over HTTP
// instead of shelling `vault-cli config list`.
type VaultInfo struct {
	Name              string `json:"name"`
	Path              string `json:"path"`
	TasksDir          string `json:"tasks_dir,omitempty"`
	GoalsDir          string `json:"goals_dir,omitempty"`
	ClaudeScript      string `json:"claude_script,omitempty"`
	WorkerLauncher    string `json:"worker_launcher,omitempty"`
	ManagerLauncher   string `json:"manager_launcher,omitempty"`
	SessionProjectDir string `json:"session_project_dir,omitempty"`
}

// ListResponse is the envelope every list endpoint returns. Total is the number
// of items in the response; Warnings counts files excluded from the index
// because they could not be parsed or carry a value outside the enum, and
// Excluded names those files. Both are scoped to the vaults the request asked
// for — an unfiltered request reports every served vault, a `vault=` request
// reports only that one — because a count covering vaults the caller did not ask
// for describes a population its own items cannot be reconciled against.
type ListResponse[T any] struct {
	Items           []T   `json:"items"`
	Total           int   `json:"total"`
	Warnings        int   `json:"warnings"`
	IndexAgeSeconds int64 `json:"index_age_seconds"`
	// Excluded is the per-page detail behind Warnings: one row per excluded
	// page, sorted by vault then name. omitempty keeps the wire shape unchanged
	// for the endpoints that do not populate it yet (goals, topics).
	Excluded []ExcludedPage `json:"excluded,omitempty"`
	// Vaults names every vault this instance serves — the primary first, then
	// each attached vault in attach order. It exists because a list query cannot
	// express coverage: a vault this instance does not index and a vault it does
	// index but which has no matching rows both answer with an empty list, so a
	// consumer joining its own configured set against this field is the only way
	// to tell "no source for that vault" from "nothing in that vault".
	//
	// It is the CONFIGURED set, not a liveness claim: an attached vault whose
	// last build failed, or whose first build is still running, still appears
	// here, so a consumer must read /readiness's unavailable_vaults and
	// indexing_vaults to tell "served and fresh" from "stale or missing". omitempty exists for wire-compatibility with builds predating the
	// field; this producer always emits at least the primary vault, so an empty
	// array never means "covers nothing".
	Vaults []string `json:"vaults,omitempty"`
}

// AssigneeList is the body of GET /api/v1/assignees: every distinct assignee the
// index holds across its vaults, sorted, plus whether any task is unassigned. The
// board renders it as the assignee dropdown, so that dropdown does not depend on
// the board holding every task row — a name that appears only on completed or
// aborted rows is still a name a filter can select.
type AssigneeList struct {
	Named         []string `json:"named"`
	HasUnassigned bool     `json:"has_unassigned"`
}

// Readiness is the body of GET /readiness.
type Readiness struct {
	Ready           bool   `json:"ready"`
	Vault           string `json:"vault"`
	IndexAgeSeconds int64  `json:"index_age_seconds"`
	// TreeAgeSeconds is how long ago the working tree was last fetched from its
	// remote, and is null when the tree carries no FETCH_HEAD to measure. It is
	// separate from IndexAgeSeconds because the two fail independently: the index
	// can stop being confirmed on a live tree, and a tree can freeze under a
	// healthy loop. A caller gating on Ready does not need to read it, but an
	// operator diagnosing a red pod does: it says which half went stale.
	TreeAgeSeconds *int64 `json:"tree_age_seconds"`
	Head           string `json:"head"`
	// ExportError names why the last build could not export HEAD, and is empty
	// when the export succeeded. It exists because an export failure is not
	// fatal: the build falls back to the live working tree, and publishIfUnmoved
	// then abandons that build as soon as HEAD moves — which it does every ~40 s.
	// The index therefore stops advancing with no error on any other surface, and
	// a caller sees only "not ready" or a stale row. Measured 2026-12-12: 67
	// minutes of failed reads whose only trace was a log line repeated 502 times.
	ExportError string `json:"export_error,omitempty"`
	// ExportHead is the commit the failed export tried, so the error can be
	// matched to a ref. Empty when ExportError is empty.
	ExportHead string `json:"export_head,omitempty"`
	// RepoHead is the repository's HEAD right now, read from disk at request time.
	// It is reported alongside Head (the commit the index was built from) because
	// the two diverge for up to a full rebuild interval, and during that window a
	// caller that reads a row and sees an old value cannot tell "the write never
	// landed" from "the write landed and the index has not caught up". Head alone
	// cannot answer that: it names what was indexed, never what is committed.
	RepoHead string `json:"repo_head,omitempty"`
	// IndexLagging is true when RepoHead and Head name different commits, i.e. the
	// index is serving content older than the repository. It is the signal a
	// caller polls for instead of inferring staleness from a missing value: the
	// rate limit on rebuilds means this can stay true for minutes while Ready
	// remains true and IndexAgeSeconds stays small, because verification and
	// freshness are different questions. Measured 2026-12-10: a write landed in
	// 0.05 s and the API served the old value for over 180 s while /readiness
	// reported ready with a fresh index age.
	IndexLagging bool `json:"index_lagging"`
	Warnings     int  `json:"warnings"`
	// UnavailableVaults names every attached vault whose last build failed or whose
	// tree cannot be read. It is empty outside multi-vault mode. An attached vault never gates Ready —
	// the primary vault's freshness does — but a list query that silently lacks a
	// vault's rows reads exactly like "that vault has nothing", so the gap is
	// named here as well as in the log.
	UnavailableVaults []string `json:"unavailable_vaults,omitempty"`
	// IndexingVaults names every attached vault whose first build has not finished
	// yet and has not failed. Its rows are missing for the same reason they are for
	// an unavailable vault, but nothing is broken and the gap closes by itself, so a
	// consumer must not present it as a fault.
	IndexingVaults []string `json:"indexing_vaults,omitempty"`
	// WriteStall is true when the git-rest write path is stalled: enough slow or
	// timed-out round-trips landed inside the stall window (or are still in
	// flight past the threshold) to be a sustained stall rather than one slow
	// call. It is a separate signal and does NOT gate Ready: vault-api runs one
	// replica per vault, so a 503 would drain the only Service endpoint while
	// the pod still serves reads. It exists because the index and tree freshness
	// checks cannot see this failure: the tree stays fresh and the index
	// verified while every claim and write blocks on a saturated git-rest.
	WriteStall bool `json:"write_stall"`
	// WriteStallReason names the stalled operation and its duration, so an
	// operator diagnosing a red pod can tell which hop blocked. Empty when
	// WriteStall is false.
	WriteStallReason string `json:"write_stall_reason,omitempty"`
}
