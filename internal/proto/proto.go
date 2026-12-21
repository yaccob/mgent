// Package proto holds the wire types shared by the server and the runner.
package proto

import "encoding/json"

// Version is set at build time (-ldflags "-X mgent/internal/proto.Version=v1.2.3").
var Version = "dev"

type GPU struct {
	Vendor   string `json:"vendor"`
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
	// Index is the vendor tool's device number (nvidia-smi / rocm-smi), used for
	// CUDA_VISIBLE_DEVICES etc. HasIndex is false for runners that predate it.
	Index    int    `json:"index"`
	HasIndex bool   `json:"has_index,omitempty"`
	UUID     string `json:"uuid,omitempty"`
	// Arch is the architecture family (e.g. "Blackwell", "Ada Lovelace", "CDNA3", "Apple M4 Max").
	Arch string `json:"arch,omitempty"`
	// ComputeCap: NVIDIA compute capability ("12.0" = sm_120), AMD gfx target ("gfx942"), Apple Metal family.
	ComputeCap string `json:"compute_cap,omitempty"`
	Driver     string `json:"driver,omitempty"`
	Cores      int    `json:"cores,omitempty"` // Apple GPU cores
}

type Hardware struct {
	Hostname   string   `json:"hostname"`
	OS         string   `json:"os"`
	Arch       string   `json:"arch"`
	CPUModel   string   `json:"cpu_model"`
	CPUCores   int      `json:"cpu_cores"`
	MemoryGB   float64  `json:"memory_gb"`
	DiskFreeGB float64  `json:"disk_free_gb"`
	GPUs       []GPU    `json:"gpus"`
	Tools      []string `json:"tools"`
	// CPUFeatures lists notable instruction-set extensions (avx2, avx512, amx, sve, …).
	CPUFeatures []string `json:"cpu_features,omitempty"`
	CUDAVersion string   `json:"cuda_version,omitempty"` // highest CUDA version the driver supports
	CUDAToolkit string   `json:"cuda_toolkit,omitempty"` // nvcc release, if installed
	ROCmVersion string   `json:"rocm_version,omitempty"`
}

// Load is a machine's current utilisation, reported every few seconds.
type Load struct {
	TS          int64     `json:"ts"`
	CPUPct      float64   `json:"cpu_pct"` // 0–100 over all cores
	Load1       float64   `json:"load1"`
	MemUsedGB   float64   `json:"mem_used_gb"`
	MemTotalGB  float64   `json:"mem_total_gb"`
	DiskUsedGB  float64   `json:"disk_used_gb"` // over all local disks
	DiskTotalGB float64   `json:"disk_total_gb"`
	GPUs        []GPULoad `json:"gpus,omitempty"`
	// Account is re-read with every report so a re-login shows up without a restart.
	Account string `json:"account,omitempty"`
}

type GPULoad struct {
	Vendor     string  `json:"vendor"`
	Index      int     `json:"index"` // vendor device number, as in GPU.Index
	UtilPct    float64 `json:"util_pct"`
	MemUsedMB  int     `json:"mem_used_mb"`
	MemTotalMB int     `json:"mem_total_mb"`
}

type RegisterRequest struct {
	NodeID         string   `json:"node_id"`
	Name           string   `json:"name"`
	Hardware       Hardware `json:"hardware"`
	Capabilities   []string `json:"capabilities"`
	Roles          []string `json:"roles"`
	MaxConcurrency int      `json:"max_concurrency"`
	ClaudePath     string   `json:"claude_path"`
	ClaudeVersion  string   `json:"claude_version"`
	ClaudeAuth     string   `json:"claude_auth"`
	// ClaudeAccount is the account Claude Code is logged in with (e.g. "Jane <jane@example.com> · Max").
	ClaudeAccount string `json:"claude_account,omitempty"`
	RunnerVersion string `json:"runner_version"`
	// Backends are the agent CLIs this runner can drive (nil: a runner that only knows Claude Code).
	Backends []BackendInfo `json:"backends,omitempty"`
	// JoinToken enrolls a new machine; afterwards it authenticates with its node token.
	JoinToken string `json:"join_token,omitempty"`
}

type RegisterResponse struct {
	NodeID string `json:"node_id"`
	// NodeToken is set only when the machine was just enrolled; the runner stores it.
	NodeToken string `json:"node_token,omitempty"`
	// ServerVersion lets runners update themselves to the matching version.
	ServerVersion string `json:"server_version,omitempty"`
	// Backends: see PollResponse.
	Backends map[string]BackendConfig `json:"backends,omitempty"`
}

// The agent CLIs a session can run on, in order of preference.
var BackendIDs = []string{"claude", "codex", "copilot", "gemini", "agy"}

// What a runner knows about the login of a backend.
const (
	AuthOK      = "ok"
	AuthNone    = "none"
	AuthUnknown = "unknown" // there may be one; a session will tell
)

// BackendInfo is the state of one agent CLI on a machine.
type BackendInfo struct {
	ID          string `json:"id"`
	Path        string `json:"path,omitempty"` // empty: not installed
	Version     string `json:"version,omitempty"`
	Provisioned bool   `json:"provisioned,omitempty"` // installed by the runner, not found on the machine
	Installing  bool   `json:"installing,omitempty"`
	Auth        string `json:"auth"` // AuthOK …
	AuthText    string `json:"auth_text,omitempty"`
	Account     string `json:"account,omitempty"`
	Error       string `json:"error,omitempty"` // why it could not be installed
	// Models the CLI offers with its current login (nil: not known).
	Models []ModelInfo `json:"models,omitempty"`
	// Usage is the last quota snapshot reported directly by the runner (e.g. `agy usage --json`).
	Usage map[string]UsageWindowInfo `json:"usage,omitempty"`
}

// UsageWindowInfo is one quota window reported by a runner for an agent CLI.
type UsageWindowInfo struct {
	Used     float64 `json:"used"`                // share of the window's limit used (0..1+)
	ResetsAt int64   `json:"resets_at,omitempty"` // unix ms, or 0 if window has not started yet
}

// ModelInfo is a model an agent CLI offers.
type ModelInfo struct {
	ID          string `json:"id"` // what --model takes
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Default     bool   `json:"default,omitempty"` // what it uses without --model
}

// BackendConfig is what the humans decided for one agent CLI on a machine.
type BackendConfig struct {
	Enabled bool `json:"enabled"`
	// Existing: agents may use a login that already exists on the machine.
	// Otherwise the CLI gets a configuration of its own and only logins made
	// through the web UI count. (Claude Code always uses the machine's.)
	Existing bool `json:"existing"`
	// Version to install if the CLI is not on the machine ("" = don't install).
	Version string `json:"version,omitempty"`
}

type PollRequest struct {
	NodeID     string   `json:"node_id"`
	FreeSlots  int      `json:"free_slots"`
	ActiveRuns []string `json:"active_runs"`
	// Draining is set while the runner waits for its sessions to end before
	// updating itself to this version; the server sends it no new work.
	Draining string `json:"draining,omitempty"`
	// Version and AutoUpdate let the server hold back new work from a runner
	// that is about to update itself to the server's version.
	Version    string `json:"version,omitempty"`
	AutoUpdate bool   `json:"auto_update,omitempty"`
	// SelfUpdate: the runner follows server updates by itself at all (unlike
	// AutoUpdate, also true while it temporarily works on despite an update).
	// Shown in the UI; nil from runners that predate it.
	SelfUpdate *bool `json:"self_update,omitempty"`
	// ClaudeLogin: the runner can drive `claude auth login` for the web UI.
	ClaudeLogin bool `json:"claude_login,omitempty"`
}

// Command is something the server asks a runner to do.
type Command struct {
	Type       string      `json:"type"` // assign | message | cancel | claude_login | claude_login_code | claude_login_cancel
	Assignment *Assignment `json:"assignment,omitempty"`
	RunID      string      `json:"run_id,omitempty"`
	Message    string      `json:"message,omitempty"`
	LoginID    string      `json:"login_id,omitempty"` // claude_login* (for any backend; the names predate the others)
	Backend    string      `json:"backend,omitempty"`  // claude_login ("" = claude)
}

// States of a Claude Code sign-in driven from the web UI.
const (
	LoginStarting  = "starting"  // the machine was asked to start `claude auth login`
	LoginWaiting   = "waiting"   // URL is known; waiting for the human's code
	LoginVerifying = "verifying" // the code was handed over
	LoginDone      = "done"
	LoginFailed    = "failed"
	LoginCancelled = "cancelled"
)

// LoginUpdate is what a runner reports about a sign-in. It never contains
// credentials: those stay in the machine's Claude Code.
type LoginUpdate struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	URL    string `json:"url,omitempty"`
	// UserCode: the human enters this code at URL (no code is pasted back then).
	UserCode string `json:"user_code,omitempty"`
	Error    string `json:"error,omitempty"` // failed: the reason; waiting: why the last code was not usable
	// Set when done: how Claude Code is authenticated now.
	ClaudeAuth    string `json:"claude_auth,omitempty"`
	ClaudeAccount string `json:"claude_account,omitempty"`
}

type PollResponse struct {
	Commands      []Command `json:"commands"`
	ServerVersion string    `json:"server_version,omitempty"`
	// Backends is the machine's configuration per backend (nil from older servers: Claude only).
	Backends map[string]BackendConfig `json:"backends,omitempty"`
}

// Assignment fully describes one Claude Code run. Prompts are built by the
// server so that runners stay dumb and upgrades happen in one place.
type Assignment struct {
	RunID         string `json:"run_id"`
	Kind          string `json:"kind"` // work | review | chat
	ProjectSlug   string `json:"project_slug"`
	RepoURL       string `json:"repo_url"`
	Branch        string `json:"branch"`      // branch to check out / push
	BaseBranch    string `json:"base_branch"` // branch to create Branch from if missing
	Prompt        string `json:"prompt"`
	SystemPrompt  string `json:"system_prompt"`
	ResumeSession string `json:"resume_session,omitempty"`
	Model         string `json:"model,omitempty"`
	Backend       string `json:"backend,omitempty"` // agent CLI to run on ("" = claude)
	// Repos lists every repository of the project (multi-repo projects).
	// Older servers leave it empty: then RepoURL/BaseBranch describe the only repo.
	Repos []RepoSpec `json:"repos,omitempty"`
	// Env is added to the agent's environment (e.g. CUDA_VISIBLE_DEVICES for its GPUs).
	Env map[string]string `json:"env,omitempty"`
	// WorkspaceRoot is where the runner keeps project checkouts on this machine
	// ("~" and $VARS are expanded there). Empty = the runner's own default.
	WorkspaceRoot string `json:"workspace_root,omitempty"`
	// Workspace names a dedicated checkout (e.g. "assistant") instead of one
	// of the shared slots, so a long-lived conversation always finds its
	// session in the same directory. Older runners ignore it.
	Workspace string `json:"workspace,omitempty"`
}

// RepoSpec is one repository in the agent's workspace.
type RepoSpec struct {
	Name       string `json:"name"`
	URL        string `json:"url"`         // path on the server, e.g. /git/game/assets.git
	Dir        string `json:"dir"`         // relative to the workspace root; "" = the root itself
	BaseBranch string `json:"base_branch"` // the repo's default branch
}

type RunEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type RunFinish struct {
	Status    string  `json:"status"` // succeeded | failed | cancelled
	Error     string  `json:"error,omitempty"`
	SessionID string  `json:"session_id,omitempty"`
	CostUSD   float64 `json:"cost_usd"`
	Result    string  `json:"result,omitempty"`
	Pushed    bool    `json:"pushed"`
	Head      string  `json:"head,omitempty"`
}

// AgentCall is an MCP tool call forwarded from a Claude session to the server.
type AgentCall struct {
	RunID string          `json:"run_id"`
	Tool  string          `json:"tool"`
	Args  json.RawMessage `json:"args"`
}

type AgentResult struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error"`
}

// Tool is an MCP tool definition exposed to Claude.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

var (
	str  = map[string]any{"type": "string"}
	num  = map[string]any{"type": "integer"}
	strs = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	nums = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}
)

func desc(base map[string]any, d string) map[string]any {
	m := map[string]any{"description": d}
	for k, v := range base {
		m[k] = v
	}
	return m
}

// Tools is the coordination toolset every agent gets.
var Tools = []Tool{
	{"list_issues", "List issues of the current project (at most 'limit', default 60; the output says when there are more). By default only open (not done) issues. Use filters on big projects.",
		obj(map[string]any{
			"status":   desc(str, "open (default) | all | backlog | todo | in_progress | review | blocked | done, or comma-separated"),
			"query":    desc(str, "text search in title/body/labels, or an issue number"),
			"label":    str,
			"requires": desc(str, "only issues requiring this capability"),
			"order":    desc(str, "board (default) | priority | updated | created | number"),
			"limit":    num,
			"offset":   num,
		})},
	{"get_issue", "Get one issue with its full description, comments and history.",
		obj(map[string]any{"number": num}, "number")},
	{"create_issue", "Create a new issue on the shared board so that some agent (or a human) picks it up. Use for follow-up work you discover, or to split large work into parallel pieces. 'requires' lists capabilities a machine must have — all of them (e.g. gpu, cuda, docker; GPU jobs can also ask for gpus:N = N GPUs on one machine, vram:N = at least N GB per GPU, a GPU architecture like blackwell/hopper/ada, sm_90 (exact) or sm>=80 (minimum compute capability), and get the GPUs exclusively); only use capabilities listed under \"Hardware routing\" in your instructions, otherwise no machine can take the issue. 'depends_on' lists issue numbers that must be done first.",
		obj(map[string]any{
			"title":      str,
			"body":       desc(str, "Markdown description with enough context for another agent to work on it independently"),
			"priority":   desc(str, "urgent | high | medium | low"),
			"labels":     strs,
			"requires":   strs,
			"depends_on": nums,
			"status":     desc(str, "todo (default, immediately claimable) or backlog"),
			"model":      desc(str, "Optional agent and model for this issue's sessions: an agent (claude, codex, copilot, gemini, agy), optionally with a model (claude:opus), or several in order of preference (claude:sonnet, codex); a plain model name means Claude. Only choose one when the issue needs it (an agent no machine has leaves the issue waiting). Omit to use the project default."),
		}, "title")},
	{"update_issue", "Update fields of an issue (title, body, priority, labels, requires, depends_on, status). Agents may only change the status of issues nobody is working on, and only between backlog, todo and blocked (e.g. promote backlog → todo).",
		obj(map[string]any{"number": num, "title": str, "body": str, "priority": str, "labels": strs, "requires": strs, "depends_on": nums, "status": str, "model": str}, "number")},
	{"comment_issue", "Add a comment to an issue (progress notes, findings, questions for humans).",
		obj(map[string]any{"number": num, "body": str}, "number", "body")},
	{"complete_work", "Call when your assigned issue is implemented, committed and pushed to your branch. Hands it over to review.",
		obj(map[string]any{"summary": desc(str, "What you changed and how it was verified")}, "summary")},
	{"list_artifacts", "List the project's artifact store: builds, datasets, checkpoints and other large files shared outside git. Upload/download them in your shell with the `mgent artifact` command (see your instructions).",
		obj(map[string]any{
			"query":  desc(str, "words to search in names/descriptions"),
			"prefix": desc(str, "only names starting with this, e.g. builds/"),
			"issue":  desc(num, "only artifacts uploaded for this issue number"),
		})},
	{"ask_human", "Ask the humans a question and (by default) wait for the answer. The question appears in the mgent web UI (Questions page, project chat). Use it for decisions only a human can make (product/design choices, priorities, credentials or access, ambiguous requirements) — not for things you can find out or decide sensibly yourself. Offer concrete options when possible. If the wait ends without an answer you get the question id: keep waiting with wait_for_answer, or continue and the answer is delivered into your session later.",
		obj(map[string]any{
			"question":     desc(str, "The question, self-contained: a human reads it without your context"),
			"context":      desc(str, "Optional background: what you found, what you'd do by default and why"),
			"options":      desc(strs, "Optional answer choices shown as buttons, e.g. [\"Use PostgreSQL\", \"Use SQLite\"]"),
			"wait_minutes": desc(num, "How long to wait for the answer in this call (default 10; 0 = don't wait, continue and get the answer as a message later)"),
		}, "question")},
	{"wait_for_answer", "Keep waiting for the answer to a question asked with ask_human.",
		obj(map[string]any{"id": desc(num, "question id from ask_human"), "wait_minutes": desc(num, "default 10")}, "id")},
	{"block_issue", "Call when you cannot proceed with the assigned issue and need a human (missing info, credentials, design decision).",
		obj(map[string]any{"reason": str}, "reason")},
	{"review_verdict", "Reviewers only: approve (branch gets merged into the base branch) or request changes (issue goes back to the queue with your comment).",
		obj(map[string]any{"verdict": desc(str, "approve | request_changes"), "comment": str}, "verdict", "comment")},
	{"post_chat", "Send a message to other agents and the humans. It is stored in the project chat and delivered live into the recipients' running sessions. Omit 'to' to reach every running agent on the project.",
		obj(map[string]any{"message": str, "to": desc(str, "Optional recipient: an agent id from list_agents (e.g. \"machine/abc123\"), or a machine name for all its agents on this project. Omit to broadcast.")}, "message")},
	{"read_chat", "Read recent project chat messages (instructions from humans, notes from other agents).",
		obj(map[string]any{"limit": num})},
	{"list_agents", "List machines in the swarm (hardware, capabilities, roles) and the running agents with their agent ids and what each is working on right now.",
		obj(map[string]any{})},
}
