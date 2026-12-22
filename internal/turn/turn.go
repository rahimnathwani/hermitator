// Package turn defines the JSON exchanged between hermitator and the
// hermitator-guest binary that runs a harness inside a sandbox.
//
// A turn request goes in on the guest's stdin. A stream of Events comes
// back on its stdout, one JSON object per line, ending with a "result" or
// an "error" event.
package turn

// Paths inside every sandbox. The guest reads overrides from the
// environment variables named alongside, which is how the unsandboxed
// development runtime points it somewhere else.
const (
	SpoolDir  = "/run/hermitator" // HERMITATOR_SPOOL
	SharedDir = "/shared"         // HERMITATOR_SHARED
	Workspace = "/workspace"      // HERMITATOR_WORKSPACE
	ToolsDir  = "/opt/hermitator"
)

// Paths relative to the shared directory.
const (
	InboxDir  = "inbox"
	OutboxDir = "outbox"
	// RequestsDir holds requests from guest commands, such as schedule,
	// for the host, and its answers to them.
	RequestsDir = "requests"
	// HoldsDir holds a file per running `hermitator-guest hold`, which
	// keeps the sandbox awake.
	HoldsDir = "holds"
	// RenderDir holds pages the host has the sandbox draw for /md, and
	// the pictures it draws, for as long as that takes.
	RenderDir = "render"
	// TasksFile lists the agent's scheduled tasks, written by the host.
	TasksFile = "tasks.json"
)

// The agent's browser, for signing in to websites from the panel. Chrome
// serves DevTools on BrowserDebugPort on loopback only; the guest forwards
// BrowserPort on every interface to it, so the host can reach it while
// other agents cannot (their bridge ports are isolated from each other).
const (
	BrowserDebugPort = 9222
	BrowserPort      = 9223
	// BrowserListenEnv overrides the forwarder's address. The unsandboxed
	// runtime sets it to loopback, since there it would be on the host's
	// own interfaces.
	BrowserListenEnv = "HERMITATOR_BROWSER_LISTEN"
)

// PiAuthPath is where pi keeps credentials, relative to $HOME.
const PiAuthPath = "~/.pi/agent/auth.json"

// AgyTokenPath is where Antigravity keeps its Google sign-in, relative to
// $HOME: an OAuth token it refreshes in place, which is all it needs.
const AgyTokenPath = "~/.gemini/antigravity-cli/antigravity-oauth-token"

// PiModelsPath is where pi reads extra providers from. The guest merges
// what the host sends into it rather than replacing it.
const PiModelsPath = "~/.pi/agent/models.json"

// CustomProviderPrefix starts the names of users' own providers in pi's
// models.json. hermitator owns those entries and the ones for its built-in
// providers; the agent's other entries there are left alone.
const CustomProviderPrefix = "custom-"

// Harness names.
const (
	Claude = "claude"
	Pi     = "pi"
	// Agy is Google's Antigravity CLI, driven over the Agent Client
	// Protocol.
	Agy = "agy"
)

// Request asks the guest to run one turn.
type Request struct {
	Harness   string `json:"harness"`
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
	// Images are attached inline for vision. Relative paths are resolved
	// against the shared directory.
	Images []Image `json:"images,omitempty"`
	Model  string  `json:"model,omitempty"`
	// Effort is Claude Code's --effort or pi's --thinking level.
	Effort string `json:"effort,omitempty"`
	// Provider selects pi's model provider; ignored for Claude.
	Provider string `json:"provider,omitempty"`
	// Compact summarises the session's older history instead of running
	// a prompt, so the next turn after a long sleep re-reads less. Prompt
	// then says what the summary must keep.
	Compact bool `json:"compact,omitempty"`
	// Fork continues SessionID in a new session, leaving the old one as
	// it was.
	Fork bool `json:"fork,omitempty"`
	// Discard deletes a forked session's transcript once the turn is over:
	// a look back at the conversation that should not become part of it.
	Discard bool `json:"discard,omitempty"`
	// SteerID names the spool directory where messages sent during the
	// turn arrive. Claude Code only; pi's messages wait for the next turn.
	SteerID      string `json:"steer_id,omitempty"`
	SystemPrompt string `json:"system_prompt,omitempty"`
	// MaxCostUSD is the most the turn may spend, in the dollars costs are
	// reported in; 0 is no limit. The harness stops partway past it.
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
	// SessionCostUSD is what the session had cost before this turn, as
	// Claude Code reports it: its budget counts the restored total too.
	SessionCostUSD float64 `json:"session_cost_usd,omitempty"`
	// Env is added to the harness environment. Credentials travel here so
	// they never touch a command line.
	Env map[string]string `json:"env,omitempty"`
	// Files are written before the harness starts. Files marked Sync are
	// read back afterwards and reported in "file" events if they changed,
	// which is how refreshed OAuth tokens find their way home.
	Files   []File `json:"files,omitempty"`
	Workdir string `json:"workdir,omitempty"`
}

// Image is an attachment the harness should see inline.
type Image struct {
	Path string `json:"path"`
	MIME string `json:"mime"`
}

// File is written into the sandbox before a turn. A leading "~/" in Path
// is the guest's home directory.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    uint32 `json:"mode,omitempty"`
	Sync    bool   `json:"sync,omitempty"`
}

// Event types.
const (
	EventStarted = "started"
	EventText    = "text"
	EventTool    = "tool"
	EventFile    = "file"
	EventResult  = "result"
	EventError   = "error"
	EventUsage   = "usage"
	EventTodos   = "todos"
	// EventReply is an answer before the last: one to a message that
	// reached the harness while it was finishing its previous answer.
	EventReply = "reply"
	// EventSteered says the harness took in a message sent mid-turn.
	EventSteered = "steered"
)

// StopBudget, a result's StopReason, says the turn stopped partway at
// its MaxCostUSD.
const StopBudget = "budget"

// StopLength, a result's StopReason, says the model's last answer ran
// into its output limit, so the turn ended where it was cut off rather
// than where the agent meant to stop.
const StopLength = "length"

// StopContextFull, a result's StopReason, says the conversation no longer
// fits the model's context window: the harness left the model only a
// handful of output tokens, and every turn will end the same way.
const StopContextFull = "context_full"

// Steer is a message for a running turn, from the spool's steer directory.
type Steer struct {
	Text string `json:"text"`
}

// Event is one line of guest output.
type Event struct {
	Type      string  `json:"type"`
	Text      string  `json:"text,omitempty"`
	Tool      string  `json:"tool,omitempty"`
	Detail    string  `json:"detail,omitempty"`
	SessionID string  `json:"session_id,omitempty"`
	Model     string  `json:"model,omitempty"`
	CostUSD   float64 `json:"cost_usd,omitempty"`
	Path      string  `json:"path,omitempty"`
	Content   string  `json:"content,omitempty"`
	IsError   bool    `json:"is_error,omitempty"`
	// Windows are subscription usage windows, in "usage" events.
	Windows []UsageWindow `json:"windows,omitempty"`
	// Todos is the agent's task list, in "todos" events.
	Todos []Todo `json:"todos,omitempty"`
	// ContextTokens is how many tokens the session's last model call read,
	// in "result" events: what the next turn re-reads. After compacting,
	// it is the harness's own estimate, or 0 when it has none.
	ContextTokens int `json:"context_tokens,omitempty"`
	// StopReason says why a result came early: StopBudget, StopLength or
	// StopContextFull.
	StopReason string `json:"stop_reason,omitempty"`
}

// UsageWindow is how much of a subscription's allowance for a period is
// used, as the provider reports it.
type UsageWindow struct {
	Name        string  `json:"name"` // five_hour, seven_day, ...
	Utilization float64 `json:"utilization"`
	ResetsAt    int64   `json:"resets_at"` // Unix seconds
}

// Todo is one item of the agent's own task list.
type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"` // pending, in_progress, completed
}
