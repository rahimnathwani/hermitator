// Package hostcmd answers /host, the chat command host operators use to
// look after the server itself: its health, logs, agent image and
// restarts. It sees agents only through Agents, so it does not depend on
// the orchestrator that routes the command to it.
package hostcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/vault"
)

// Ops is what /host asks of the server itself, outside any agent:
// cmd/hermitator provides it (internal/hostops). Nothing in it takes an
// argument that reaches a shell.
type Ops interface {
	Version() string
	// Facts are lines about the machine: uptime, load, memory, disk.
	Facts(ctx context.Context) []string
	// Doctor runs `hermitator doctor` and reports whether it passed.
	Doctor(ctx context.Context) (string, bool)
	// Logs returns recent warnings and errors, unredacted.
	Logs(ctx context.Context, n int) (string, error)
	// Restart ends the process for systemd to start again.
	Restart()
	// ImageStatus describes the agent image and its updates.
	ImageStatus() string
	// UpdateImage looks for new releases now, and builds an image with
	// them, in the background; the operators hear how it went. It says
	// why not when it cannot start.
	UpdateImage(ctx context.Context) (started bool, why string)
}

// Agents is what /host needs to know about running agents.
type Agents interface {
	// Activity is an agent's sandbox state as last seen ("" when it has
	// not been looked at since startup) and whether a turn is running.
	Activity(agentID string) (state string, busy bool)
	// NewerImage names a newer image the agent could move to, or "".
	NewerImage(a *store.Agent) string
}

// Commands answers /host. Ops nil turns it off.
type Commands struct {
	Store  *store.Store
	Vault  *vault.Vault
	Ops    Ops
	Agents Agents
	Images *sandbox.Images
	// StateDir keeps who asked for a restart across it; empty forgets.
	StateDir string
	Log      *slog.Logger
}

// restartNotice is who asked for a restart, so the next process can tell
// them it is back.
type restartNotice struct {
	AccountID string    `json:"account_id"`
	Chat      string    `json:"chat"`
	At        time.Time `json:"at"`
}

const (
	restartNoticeFile = "restart-notice.json"
	// A notice older than this is from a restart that never finished
	// coming back, and is dropped rather than announced late.
	restartNoticeFor = 15 * time.Minute
	defaultLogLines  = 20
	maxLogLines      = 100
)

func (c *Commands) restartNoticePath() string {
	if c.StateDir == "" {
		return ""
	}
	return filepath.Join(c.StateDir, restartNoticeFile)
}

// Allowed reports whether /host may answer in msg's chat: one linked to
// an agent, a direct chat with the agents' number, or the owner's chat
// with themselves. On the owner's own number, everything they send counts
// as theirs, so without this /host typed in a chat with a friend would
// tell the friend about the server.
func (c *Commands) Allowed(ctx context.Context, acct *store.Account, msg im.Message) bool {
	if _, err := c.Store.Route(ctx, acct.ID, msg.Chat); err == nil {
		return true
	}
	if msg.IsGroup {
		return false
	}
	if acct.Personal() {
		return acct.Phone != "" && msg.Chat == acct.Phone+"@s.whatsapp.net"
	}
	return !msg.FromMe
}

// Run answers /host for a user an admin has made a host operator. Slow
// work goes on in the background, under ctx, and replies when done.
func (c *Commands) Run(ctx context.Context, acct *store.Account, msg im.Message, arg string, reply func(string)) {
	u, err := c.Store.User(ctx, acct.UserID)
	if err != nil {
		return
	}
	if !u.HostOperator {
		reply("/host reports on and restarts the whole server, so only users an admin allows can run it. An admin turns it on for you on the Users page.")
		return
	}
	if c.Ops == nil {
		reply("/host is not available on this server.")
		return
	}
	sub, rest, _ := strings.Cut(strings.ToLower(strings.TrimSpace(arg)), " ")
	rest = strings.TrimSpace(rest)
	audit := func(detail string) {
		action := "host.status"
		if sub != "" {
			action = "host." + sub
		}
		c.Store.Audit(ctx, acct.UserID, acct.UserID, action, detail)
	}
	switch sub {
	case "", "status":
		audit("")
		reply(c.status(ctx))
	case "doctor":
		audit("")
		go func() {
			text, ok := c.Ops.Doctor(ctx)
			head := "🩺 *All checks pass*"
			if !ok {
				head = "🩺 *Some checks failed*"
			}
			reply(head + "\n\n" + text)
		}()
	case "logs", "log":
		n := defaultLogLines
		if rest != "" {
			v, err := strconv.Atoi(rest)
			if err != nil || v < 1 {
				reply("Usage: /host logs [N], the last N warnings and errors (default 20, at most 100).")
				return
			}
			n = min(v, maxLogLines)
		}
		audit(strconv.Itoa(n))
		go func() {
			text, err := c.Ops.Logs(ctx, n)
			if err != nil {
				reply("⚠️ Could not read the log: " + err.Error())
				return
			}
			reply("📜 *Recent warnings and errors*\n\n" + c.Vault.Everyone(ctx).Apply(vault.RedactTokens(text)))
		}()
	case "image", "images":
		audit(rest)
		if rest == "update" {
			if ok, why := c.Ops.UpdateImage(ctx); !ok {
				reply("Cannot look for a new image now: " + why + ".")
				return
			}
			reply("🔨 Looking for releases over a week old, and building a new image if there are any. That takes a few minutes; every host operator hears how it went.")
			return
		}
		text := "🧱 " + c.Ops.ImageStatus()
		agents, _ := c.Store.Agents(ctx, "")
		behind := 0
		for _, a := range agents {
			if c.Agents.NewerImage(a) != "" {
				behind++
			}
		}
		if behind > 0 {
			text += fmt.Sprintf("\n%s on older images; owners upgrade with /upgrade, or Upgrade on the agent's page.", agentCount(behind))
		}
		reply(text + "\n\n/host image update looks for new releases now.")
	case "restart":
		if rest != "yes" {
			busy := c.busyAgents(ctx)
			text := "Restarting hermitator takes a few seconds. Sandboxes keep running, and WhatsApp reconnects by itself."
			switch len(busy) {
			case 0:
			case 1:
				text += fmt.Sprintf(" *%s* is working now; its turn is cut off, and /retry in its chat runs it again.", busy[0])
			default:
				text += fmt.Sprintf(" %d agents are working now (%s); their turns are cut off, and /retry in each chat runs them again.", len(busy), strings.Join(busy, ", "))
			}
			reply(text + "\n\nSend /host restart yes to go ahead.")
			return
		}
		audit("")
		if path := c.restartNoticePath(); path != "" {
			b, _ := json.Marshal(restartNotice{AccountID: msg.AccountID, Chat: msg.Chat, At: time.Now()})
			if err := os.WriteFile(path, b, 0o600); err != nil {
				c.Log.Warn("restart notice", "err", err)
			}
		}
		reply("🔁 Restarting. I will say so here when it is back.")
		go func() {
			// Let the reply go out first.
			time.Sleep(time.Second)
			c.Ops.Restart()
		}()
	default:
		reply(hostHelp)
	}
}

const hostHelp = `*/host*, for the server itself
/host: version, uptime, load, memory, disk, agents and WhatsApp numbers
/host doctor: hermitator doctor's checks
/host logs [N]: the last N warnings and errors (default 20)
/host image: the agent image and its updates; /host image update builds one now if there are new releases
/host restart: restart hermitator; sandboxes keep running`

func (c *Commands) status(ctx context.Context) string {
	var b strings.Builder
	b.WriteString("🖥 *Host*\n")
	for _, line := range c.Ops.Facts(ctx) {
		b.WriteString("\n" + line)
	}
	agents, _ := c.Store.Agents(ctx, "")
	var awake, working int
	for _, a := range agents {
		state, busy := c.Agents.Activity(a.ID)
		if state == "" {
			state = a.State
		}
		if state == sandbox.Running {
			awake++
		}
		if busy {
			working++
		}
	}
	fmt.Fprintf(&b, "\nAgents: %d, %d awake, %d working", len(agents), awake, working)
	if fams := c.Images.Families(); len(fams) > 0 {
		var imgs []string
		for _, f := range fams {
			if cur, err := c.Images.Current(f); err == nil {
				imgs = append(imgs, cur)
			}
		}
		b.WriteString("\nImage: " + strings.Join(imgs, ", "))
	}
	return b.String()
}

// busyAgents names the agents with a turn running.
func (c *Commands) busyAgents(ctx context.Context) []string {
	agents, _ := c.Store.Agents(ctx, "")
	var out []string
	for _, a := range agents {
		if _, busy := c.Agents.Activity(a.ID); busy {
			out = append(out, a.Name)
		}
	}
	return out
}

// RestartNotice is the message for whoever asked for the restart that
// started this process, and where to send it; ok is false when nobody is
// waiting. It reads the notice once: a second call finds nothing.
func (c *Commands) RestartNotice() (accountID, chat, text string, ok bool) {
	path := c.restartNoticePath()
	if path == "" {
		return "", "", "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", false
	}
	os.Remove(path)
	var n restartNotice
	if json.Unmarshal(b, &n) != nil || time.Since(n.At) > restartNoticeFor || n.AccountID == "" || n.Chat == "" {
		return "", "", "", false
	}
	took := time.Since(n.At).Round(time.Second)
	text = "✅ hermitator is back"
	if c.Ops != nil {
		text += ", running " + c.Ops.Version()
	}
	text += fmt.Sprintf(", %s after you asked.", took)
	return n.AccountID, n.Chat, text, true
}

func agentCount(n int) string {
	if n == 1 {
		return "1 agent"
	}
	return strconv.Itoa(n) + " agents"
}
