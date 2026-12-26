# Architecture

This is how hermitator works, and why it is built the way it is. The
[README](../README.md) has the overview; this document is for people
changing the code or deciding whether to trust it.

## The pieces

One process on the host, `hermitator serve`, contains:

| Component | Package | Job |
|---|---|---|
| Gateway | `internal/gateway` | One whatsmeow client per linked WhatsApp account. Decrypts media, sends replies, reactions and typing indicators, and runs the QR and phone-number pairing flows. |
| Agent API | `internal/waagent` | Client for WhatsApp's Agent Platform API, which serves agents a user creates in WhatsApp and connects with an API key; `waagenttest` fakes it for tests. |
| Messages | `internal/im` | What passes between the gateway and the orchestrator: incoming `Message`s and the `Messenger` that sends answers. Neither imports the other. |
| Orchestrator | `internal/orchestrator` | Routes messages to agents, runs turns, delivers output, and suspends idle sandboxes. |
| Vault | `internal/vault` | Users' encrypted secrets, and what a turn gets from them: environment, credential files, values to redact, egress placeholders. Refreshes ChatGPT tokens on the host. Never touches a sandbox. |
| Catalog | `internal/catalog` | Models, effort levels and pi providers each harness accepts, how pi's own catalogue becomes the models offered, and the rules for providers users add. No state. |
| Sandbox runtime | `internal/sandbox` | runsc, OverlayFS, network namespaces and nftables. |
| Panel | `internal/web` | Server-rendered pages, server-sent events and the terminal WebSocket. |
| Store | `internal/store` | SQLite in WAL mode. |
| Sign-ins | `internal/login` | Claude, Antigravity and ChatGPT sign-ins from the panel, each run in a sandbox the orchestrator lends it, and warnings before a Claude token expires. |
| Host command | `internal/hostcmd` | `/host` in chat: status, doctor, logs, the agent image and restarts. Sees agents through a two-method interface. |
| Host operations | `internal/hostops` | What `/host` and `hermitator doctor` run on the machine: uptime, load, memory, disk, the journal, restarts. |
| Image updater | `internal/imageupdate` | Builds a new agent image when its pinned packages have releases eight days old, and prunes unused ones. |

Inside every sandbox, `hermitator-guest` runs as PID 1. It serves the job
spool, runs turns by driving Claude Code, pi or Antigravity, and is also the
`whatsapp-send` command agents use to send files.

Everything hermitator keeps lives under `/var/lib/hermitator`:

```
hermitator.db            users, agents, accounts, routes, turns, audit log
whatsapp.db              whatsmeow's device keys
images/universal         -> universal-20261017.1
images/universal-*/      rootfs/ (read-only lower layer), ENV, VERSIONS (its pins)
images/.update-failed    pins whose build failed, not tried again on their own
restart-notice.json      who asked for /host restart, until the next process tells them
tools/<hash>/            guest binary and support files, mounted at /opt/hermitator
agents/<id>/
  config.json            OCI bundle config
  upper/ work/ merged/   OverlayFS: the agent's own layer, and the mounted root
  shared/                /shared inside: inbox/, outbox/, outbox/sent/
  spool/                 /run/hermitator inside: jobs/, out/
  checkpoint/            memory image while checkpointed
  guest.log              PID 1's output
whisper/                 speech model
piper/                   voice for spoken replies, when installed
```

## Sandboxes

### Why gVisor

The main alternative is a small virtual machine per agent, such as
Firecracker. It has not been built or measured here; the comparison rests on
how the two work. gVisor fits better for these reasons:

- **Files are plain host directories.** Jobs, attachments and replies cross
  in bind-mounted directories, and an agent's changes are an OverlayFS layer
  the host can read. Firecracker gives a guest block devices and has no way
  to share a live host directory, so all of that would need disk images and
  a channel of its own.
- **It runs on any Linux server.** The systrap platform needs no KVM, which
  many cheap cloud servers do not offer.
- **Memory follows use.** A sandbox takes what its programs take, and a
  checkpoint is about that size. A virtual machine is given a fixed amount,
  does not readily hand back what it has used, and its snapshot covers all
  of its memory unless trimmed.
- **There is less to look after.** One program, `runsc`, rather than a guest
  kernel, disk images and a VM's networking.

What it costs:

- **Isolation.** A virtual machine is generally considered the stronger
  barrier.
- **Speed and compatibility.** Work on many small files, such as
  `npm install`, is slower, and some Linux features are missing.
- **Sleep has surprises.** Restoring kills what `runsc exec` started, hence
  the spool below, and a gVisor upgrade can break sleep without an error,
  hence the check in `hermitator doctor`. A virtual machine is frozen whole.

This suits agents that belong to people who trust each other. Opening an
installation to strangers, or agents needing kernel features gVisor lacks,
would be reasons to look at virtual machines again.

### States

An agent's sandbox is **stopped** (no processes), **running**, or
**checkpointed** (memory image on disk, no processes). The database mirrors
the state for display; the truth is `runsc state` plus whether a checkpoint
image exists, and hermitator reconciles the two at startup.

**Wake** is idempotent. If the sandbox is not running, hermitator makes sure
the network namespace has its address (runsc strips it every time it takes
the interface over), mounts the OverlayFS root if needed, and then either
restores the checkpoint or boots cold. A restore reuses `config.json`
verbatim, because the checkpoint was taken against those exact mounts. If a
restore fails (after a gVisor upgrade, say), the checkpoint is discarded and
the sandbox boots cold: files survive, memory does not.

**Suspend** runs `runsc debug --ps`. If PID 1 is the only process, it kills
the sandbox; its state is already on disk. Otherwise, or if it cannot read
the list, it checkpoints. (`runsc ps` listed the same until gVisor's
release-20261207, which made it list the sandbox's own host process.) Before
either, it removes credential files from the sandbox.

Whether a gVisor release still does all this only shows on a real host, and
when it does not, agents lose their background programs without any error.
So `hermitator doctor` tries it: a small sandbox of its own, with no network,
sleeps and wakes through the same code, and a program in it that counts in
memory has to carry on counting (`internal/sandbox/sleepcheck.go`).

The **reaper** runs every 15 seconds and suspends running agents that have
been idle for their timeout (five minutes by default), unless a turn, a
terminal or a login is holding them awake.

### Why there is a spool instead of `runsc exec`

The obvious way to run a turn is `runsc exec <agent> claude -p ...`. It does
not work for hermitator, for two reasons found while building it:

1. When gVisor restores a checkpoint, it kills every process that was
   started through `runsc exec`, and their descendants: anything an agent
   started during a turn would die at the next wake.
2. A process holding a host file descriptor cannot be checkpointed cleanly.

So nothing long-lived is started through exec. `hermitator-guest init` is
PID 1, and it watches a spool directory that is bind-mounted from the host:

```
jobs/<id>.json    job (argv, env, stdin) written by the host via rename
jobs/<id>.kill    request to SIGTERM the job's process group
out/<id>.out      stdout, appended as the job runs
out/<id>.err      stderr
out/<id>.exit     exit status, written once output is complete
```

The guest polls `jobs/` every 100 ms and the host polls `out/` every 50 ms.
Both sides only create, append to and rename regular files, which gVisor's
gofer handles in its default shared mode for bind mounts without either side
caching stale data. A job's stdout and stderr are pipes that PID 1 copies into
the spool files, not the files themselves: a background process inheriting a
host file would block restore once the host deleted it.

The only thing still started with exec is the web terminal, which is
interactive and is expected to end when the agent sleeps.

### Filesystem

The root is OverlayFS: a shared, read-only image below, the agent's own
directory above. Agents can install anything; it lands in their upper
layer. Images are pinned per agent by their dated name, because changing an
upper layer's lower layer underneath it gives undefined results. New agents
get the newest image.

runsc runs with `--overlay2=none`, so writes go straight to the upper layer
as ordinary files instead of into gVisor's own in-sandbox overlay.

The guest tools are mounted read-only from a content-addressed directory.
A sandbox keeps the bundle it booted with until its next cold boot, so a
checkpoint is always restored against exactly the binary that was running.
An agent that always has something running in the background is always
checkpointed, never stopped, so it would keep its bundle indefinitely;
`/restart` (or Restart on its page) stops it and discards the checkpoint.
Unreferenced bundles are deleted at startup.

### Network

Each agent has a network namespace with a veth pair into the `hermitator0`
bridge, and an address from `10.231.0.0/16`. Bridge ports are isolated from
each other. An nftables table drops everything from the bridge to the host
except replies, everything from the bridge to private, loopback, link-local
and multicast ranges, and all new inbound connections to agents. Outbound
traffic to the internet is masqueraded. The table is rewritten at every
start.

### Compacting before sleep

Each chat stays in one conversation until `/new`, and each turn resumes
it, so the harness sends the whole history again. Providers cache it for an
hour at most (Claude Code asks for an hour), so the first turn after a
longer sleep writes all of it back to the cache at full price: on
Ferris1, the first live agent, a wake after ten hours re-sent 29k of its
40k tokens, and only the system prompt and tools came from the cache. For
an agent woken every few days, that is most of what it costs.

Every turn records how many tokens its last model call read
(`context_tokens`, also on the chat's conversation and on the agent's
page). When the reaper is about to suspend an idle agent with a
conversation of 60k tokens or more whose last turn ended under 45 minutes
ago, it compacts that conversation first, one per tick, while the
history is still cached and cheap to read: Claude Code gets `/compact` as
a print-mode prompt (stream-json input does not take slash commands), pi
gets its `compact` RPC command. Both take instructions for the summary
(`compactKeep`, adapted from UniiChat's compactor): the people's own words
first and close to verbatim, then lasting effects and failures, then
findings, tool steps last; names, ids, paths and errors copied exactly.
Agents are also told that summaries keep little of tool output, so they
say in their replies what they learned that will matter later. The
compaction runs as a turn of its own, recorded with its cost, holding its
conversation's place so a message for it arriving meanwhile waits; the next reaper tick
suspends the agent, or compacts the next. Afterwards the conversation's
size is 0, or pi's estimate, so
it is not compacted again until a turn measures it anew; that holds for a
compaction that fails or cannot start (no credentials) too, which would
otherwise be retried on every tick and keep the agent awake. Nothing is
lost: transcripts keep everything, and agents are told where they are.

### Reviewing before sleep

After ten turns in a conversation with a person's message (scheduled runs
and job reports do not count), an agent about to sleep first looks back
over it for lasting facts, in the same warm window as compaction and
before it. The review runs in a fork of the session (Claude Code's
`--fork-session`, pi's `--fork`) with that conversation's last system
prompt, so
it reads the history from the cache, and the fork's transcript is
deleted afterwards (`Request.Discard`): the review never becomes part of
the conversation. The model adds dated one-line facts under
`## Remembered` in the memory file its harness reads at the start of
every conversation (`~/.claude/CLAUDE.md`, `~/.pi/agent/AGENTS.md`). It
only adds; a line that looks wrong is put to the user in the chat,
headed 🧠, and otherwise it answers `NO_REPLY` and nothing is sent. The
count starts again whether or not the review succeeds. The prompt and
its list of what not to save come from Hermes's background review.

Both harnesses also compact on their own near the model's context limit;
that keeps them working, not cheap, and a mostly sleeping agent with a
large-context model may never reach it.

### Starting from a repository

A new agent can be given a repository. The host boots the sandbox and
clones it into `/workspace/NAME` as a spool job; the GitHub token (a
placeholder, with the egress proxy on) arrives on the job's stdin and is
offered by a credential helper to github.com only, so a URL on another
host cannot collect it. The clone's output goes through the redactor.
With setup chosen, the agent then gets a first message, through the same
path as the web console, asking it to read, install, test and report. If
the clone fails, that message says why instead, so the owner sees it and
the agent can try itself.

### Preview links

`https://PORT-AGENT.<preview domain>/` reaches PORT in an agent's sandbox.
Caddy serves the wildcard with on-demand certificates, asking
`/preview-allowed` first, so only hostnames with a link get one. Those
hostnames land in public certificate-transparency logs, so the secret is
in the link instead: an HMAC of agent, port and a random nonce in the
`previews` table, under a key derived from the master key. Opening the
link swaps it for a cookie scoped to that one host, which the proxy strips
before the request reaches the agent. Deleting the agent's rows revokes
every link; new ones get new nonces.

Each request wakes the agent if needed and counts as activity; a
WebSocket (live reload) counts once, so a forgotten tab does not keep the
sandbox awake. The proxy sets `Host: localhost:PORT`, since dev servers such
as Vite only answer the hosts they expect, and the server has to listen on
0.0.0.0, which agents are told. The host may open connections to agents;
agents still cannot open any to the host.

Agents ask with `hermitator-guest preview PORT`, which first dials the
port on the sandbox's own address and on loopback, and refuses when only
loopback answers, since the link could not reach it. Apps such as
showntell print a local link with their own path and token; given that
URL (or `PORT PATH`), the guest puts its path, query and fragment on the
link itself. Agents that spliced these by hand dropped the secret or the
app's token, so the prompt tells them never to edit a link.

Pages from agents are served from subdomains of a domain the panel may
share, and a subdomain can set cookies for its parents. The panel's
cookies are therefore `__Host-` cookies over HTTPS, which browsers accept
only from the panel's exact host.

### The agent's browser

Some sites need a person to sign in: a password, a CAPTCHA, a code sent to
a phone. `hermitator-guest browser URL` starts a headless Chromium in the
sandbox, with its profile in `~/.hermitator/browser`, and the agent sends
the owner its Browser tab; the agent later drives the signed-in browser
with Playwright's `connect_over_cdp`. The browser runs under a small daemon
in a session of its own (`setsid`), so ending or aborting the turn that
started it leaves it running; like any background process it is
checkpointed with the sandbox, sessions and all, and Chrome's leftover
profile lock is removed before each start, since after a crash its PID may
name something else.

Chrome serves DevTools on loopback only. The daemon forwards port 9223 on
every interface to it, which the host can reach and other agents cannot
(bridge ports are isolated, and new inbound connections are dropped for
everyone but the host). The panel's Browser tab opens a WebSocket to
hermitator, which holds the agent awake, runs `hermitator-guest browser`
as a spool job to start it if needed, and relays over CDP
(`internal/browser`): it attaches to a page in flat-session mode, sizes it
like the phone (`Emulation.setDeviceMetricsOverride`, mobile), streams
`Page.startScreencast` JPEGs to the page, acknowledging each frame at once
and passing on only the newest, and plays taps, scrolls and typing back as
`Input` events, scaled by the frame's own viewport. It follows new tabs and
popups as they open (an OAuth window is one) and falls back to another page
when the one shown closes.

Cookies in that profile are real credentials in the agent's own files,
unlike the placeholders the egress proxy swaps, so the agent can use them
however it likes; the Browser tab says so, and *Forget this browser* on
the agent's Settings deletes the profile. Chromium identifies itself with
a desktop user agent of its own version, since sites refuse sign-ins from
one that calls itself headless.

## Turns

### From message to reply

1. The gateway decrypts an incoming message and hands it to the orchestrator,
   preserving order per account. Status updates, channels, stickers and
   hermitator's own echoes are dropped; nothing is dropped for being old.
   Reactions and edits come through naming the message they are about:
   a stop emoji (❌, 🛑, ⛔, 🚫, ✋) from the owner on a message the
   running turn answers aborts the turn, and on one still queued
   withdraws it; an edit replaces the text of a queued or held message,
   and reaches a turn already working on the original as a message of
   its own. WhatsApp
   holds messages for a device that is offline and delivers them when it
   is back, so after an outage they all arrive at once, and an
   instruction typed during it is still an instruction: one that waited
   over ten minutes reaches the agent headed with its age, and the agent
   judges whether it still wants doing. First the gateway writes the
   message to the `inbound` table, and only then is WhatsApp told it
   arrived (whatsmeow's `SynchronousAck`; by default it is told at once).
   A message stays pending until a turn takes it (or it turns out to be a
   command, held, or for nobody), so one a restart caught in a queue is
   handed over again when the account reconnects; one WhatsApp delivers
   twice is recognised by its ID, which is remembered for three days.
2. Routing: a linked chat goes to its agent. An unlinked direct message from
   the owner goes to the account's fallback agent, if there is one. Anything
   else is ignored. "The owner" means the linked account itself, when it is
   the owner's own number, or one of the owner's own numbers writing to it,
   when it is a number dedicated to agents. Only the owner can run
   commands. `/link CODE` is accepted from anyone, because a valid code
   proves its sender can see the agent's page, and the sender's number is
   then remembered as the owner's. Wrong codes are throttled per sender.
   Direct chats are keyed by phone number even when WhatsApp addresses them
   by LID, so routes keep matching.
3. Each linked chat says which messages start a turn, separately for the
   owner and for everyone else: all, mentions (an @mention of the account, a
   reply to it, or `@agent-name`) or none. A message that does not start a
   turn is held in the database, with any attachment saved straight into
   the agent's inbox on the host. Holding wakes nothing and calls no model.
   The next turn in that chat takes the held messages as a block of labelled
   context ahead of its own, marks them read, and releases them. A chat
   holds at most 200.
4. The agent's actor collects triggering messages for 1.5 seconds, so a
   photo and the caption typed after it make one turn, then starts the turn
   for that chat. Another chat's messages start a turn of their own
   alongside it (see [Turns side by side](#turns-side-by-side)); a
   message for a conversation with a turn running waits for it. A
   plain message from the same chat that arrives while Claude Code is
   working joins the running turn instead (it gets 👀): the host writes it
   to the spool's `steer/<turn>` directory, and the guest, which keeps
   Claude Code's stdin open until its first result, feeds it in as another
   user message. If Claude Code still answers it after that result, the
   earlier answer goes out on its own. Whatever reached the spool too late
   to be fed in starts the next turn, so nothing is lost. pi agents queue
   such messages for the next turn.
5. The turn sends read receipts (on agent numbers only), reacts ⏳, shows
   "typing…", wakes the sandbox, saves attachments
   into `/shared/inbox` (transcribing voice notes on the host), and submits a
   job running `hermitator-guest turn` with the request on stdin.
6. The guest runs the harness and translates its output into a small event
   stream: `started`, `text`, `tool`, `file`, `result`, `error`.
7. Files the agent queues with `whatsapp-send` are delivered while the turn is
   still running: photos as images, `.mp4` as video, `.ogg` as a voice
   note, other audio as a playable audio message, the rest as documents.
   `whatsapp-send --voice WORDS` has the host speak WORDS with piper and
   send the result as a voice note; without piper, the words go as text,
   and agents are only told about `--voice` when it works. When it ends, the reply is converted from Markdown to
   WhatsApp formatting and split into messages, and the reaction becomes ✅.
   In a group, after a message that waited behind another turn, or when
   the turn took over a minute, the reply quotes the message it answers,
   so the phone shows what it is about. A turn that runs past a minute
   also gets one progress note in the chat ("🔧 Working for 3m: Bash npm
   test"), edited in place every 30 seconds as the step or the time
   changes, since edits do not notify; a fresh note is sent once it is
   15 minutes old, as WhatsApp stops allowing edits after about 20. When
   the turn ends the note becomes one line saying how it went and how
   long it took. Scheduled runs get no note.

Agents talk to the host through `/shared` only. Besides the outbox,
guest commands such as `hermitator-guest schedule` drop requests into
`/shared/requests`, which the host answers in a file beside each one; the
host keeps `/shared/tasks.json` current for `hermitator-guest tasks`. All
of it is read through `os.Root`, like the rest of `/shared`.

Between turns, the reaper's tick also looks at awake agents: it delivers
what background jobs queued (at most 20 messages an hour), answers their
requests, and leaves the agent awake
while a `hermitator-guest hold` file in `/shared/holds` is fresh. A hold
refreshes its file every 30 seconds and lapses after three minutes
without, or after twelve hours.

Output and requests go to the chat whose turn they came from. Each turn
sets `HERMITATOR_TURN` in the environment its commands and background
jobs inherit, `whatsapp-send` and every request carry it, and the host
sends to that turn's chat, if the turn is the agent's and the chat is
still linked to it; otherwise to the chat the agent last talked in.

`hermitator-guest recall WORDS` searches the agent's past conversations
where they lie, inside the sandbox: Claude Code's and pi's transcripts and
the chat history files, newest match first, with a reference for
`--show REF` to read the messages around it. From a turn it keeps to that
chat's conversations and history file, which the turn names in
`HERMITATOR_SESSIONS` and `HERMITATOR_HISTORY`; `--all` searches every
chat's, and agents are told to use it only when the owner asks. A compacted conversation's
transcript still holds what the summary dropped; this is how the agent
gets it back without a model call or a host round trip. Agents are told
to look things up this way before guessing.

`hermitator-guest notify -- CMD` is a hold that reports back: when CMD
exits, it asks the host (a `wake` request) to start a turn in the chat
whose turn started it, with CMD's exit code and the last 3,000 bytes of its
output, headed 🔔 with the job's name. It asks before letting go of its
hold, so the sandbox cannot sleep between the job ending and the host
reading the request. Background jobs may start at most six turns an hour.

`hermitator-guest ask QUESTION OPTION...` sends a single-choice WhatsApp
poll the same way. A vote carries only SHA-256 hashes of the chosen
options, so the host keeps each poll it sends (`polls` table) and maps the
hashes back to names; the vote then arrives like any message addressed to
the agent: `[Answer to your poll "Deploy?": Yes]`.

### Scheduled tasks

The host keeps the timetable (`tasks` table; cron parsing in
`internal/schedule`), so an agent with tasks still sleeps until one is
due. A task is a prompt that reaches the agent as a message in the chat it
was set up from, in its usual conversation; the reply is headed with the
task's name. Agents create them with `hermitator-guest schedule`, and the
owner is told about each one; the owner can also set them up from the
chat with `/in`, `/at` and `/every`, which the host parses itself. Times are in the owner's time zone, which
is also the agent's `TZ`. A task may run at most every five minutes, an
agent may have 25, and a task missed while hermitator was down runs once
when it is back, told how late it is. If its chat is no longer linked to
the agent, it pauses. A run that finds nothing worth saying answers
`NO_REPLY` and nothing is sent; a run is skipped while the task's
previous run is still queued or going.

A task can have a check (`schedule --if 'COMMAND'`). At each time the host
wakes the sandbox and runs the command there as a spool job
(`hermitator-guest check`), with the owner's secrets and GitHub token but
no model credentials. Only if it exits 0 and prints something does the
task's turn start, with the output added to its prompt; a watcher that
finds nothing costs a restore and a few seconds of memory, not a model
call. The check's hold does not count as activity, so the agent sleeps
again at the next reaper tick. A failing check is reported to the chat
once, and again only when it works again.

Before any turn starts, the owner's optional daily and monthly spending
limits are checked against the API-equivalent cost of their turns; a turn
that would start past one does not, and crossing 80% sends a warning. A
turn is also given what is left, so one long turn cannot run far past a
limit: Claude Code gets it as `--max-budget-usd` (on top of the resumed
session's running total, which its budget counts), and pi is aborted
once the cost it streams crosses it. Either stops after the model call
that crossed, so the limit can be exceeded by one call.

WhatsApp has no tables, so `wamd` rewrites them: two columns as
`*key*: value` lines, wider ones as a monospace block when it fits across
a phone held upright (34 characters), and otherwise as a record per row,
headed by its first cell, with a `Header: value` line for each other cell.
`/md` draws a reply again for a phone, tables and all. The host keeps the Markdown of the
last ten replies in each chat (agent replies and `/sh` output), with the
IDs of the messages they went out as, so a reply or a 🖼 reaction can name
one. It turns the Markdown into an escaped HTML page (`wamd.HTML`), writes
it to `/shared/render`, and has the sandbox draw it with the image's
Python Playwright as a spool job: a PNG, or a PDF when the page is much
taller than wide. The host runs no browser, and the page loads nothing
else. If drawing fails, the Markdown goes as a file.

Every text to a chat is written to the `unsent` table before it is sent
and deleted once WhatsApp has taken it. One that fails is retried, in
order within its chat, after 10 seconds and then twice as long each time
(at most 10 minutes apart) for a day; one that a restart cut off is sent
when hermitator is back. A resent text opens with a note that it may be
a duplicate, since the first try may have arrived after all.

Each agent is served by one goroutine (its actor) that owns the queue, the
running turns and the holds keeping it awake, so none of that needs locks.
Turns themselves run on their own goroutine and report back to the actor.

### Harnesses

**Claude Code** runs as

```
claude -p --input-format stream-json --output-format stream-json --verbose \
  --dangerously-skip-permissions --session-id <uuid> | --resume <uuid> \
  --append-system-prompt <hermitator's instructions>
```

with `CLAUDE_CODE_OAUTH_TOKEN` in its environment and `ANTHROPIC_API_KEY`
removed (it would take precedence over the subscription). The user message,
including images as base64 blocks, is one line of JSON on stdin. Skipping
permission prompts is safe because nobody is there to answer them and the
sandbox is the boundary. `IS_SANDBOX=1` tells Claude Code that this is
deliberate.

**pi** runs as `pi --mode rpc --session-id <uuid> --provider P --model M`.
The prompt goes in as an RPC command; hermitator waits for `agent_settled`
and cancels any extension dialog, since nobody can answer it. pi ends the
turn when an answer runs into the output limit with no tool call in it,
so whatever the agent said last (often "continuing now…") was not meant
as its reply: the chat gets it, then a note that the model was cut off.
When pi counts the conversation as filling the model's context window
it leaves the model a few output tokens, and every turn ends that way
until `/new`; the note says so, and for a provider of the owner's with
no context window set, that pi assumed 128k tokens.
pi retries the provider errors it recognises and ends the turn on any
other. Some gateways word a passing outage in a way pi misses (Coral
Bricks streams "temporarily unavailable. Please retry."), so when a turn
settles on an error that says to try again, and pi did not already retry
it and give up, hermitator waits and prompts pi to carry on, twice at most.

pi has no Coral Bricks provider. Coral Bricks publishes a pi extension
for it, and hermitator ships a copy at a pinned commit in the tools
bundle (`internal/guestfiles/pi-coralbricks-provider`, refreshed with
`deploy/vendor-pi-coralbricks.sh`); turns on Coral Bricks load it with
`--extension`. It reads the key from `CORALBRICKS_API_KEY`, which the
egress proxy fills in, and takes the model list, limits and prices from
the gateway's `GET /v1/models`, so spending limits see real costs. Each
turn pins its settings to Chat Completions: on the Responses API the
gateway turns an image in a tool result into its base64 text, which the
model cannot see and which is billed a token per byte or so, so one
screenshot can fill the million-token window. The host reads the same
list, which needs no key, hourly in the background
(`catalog.WatchCoralBricks`), so `/model` numbers new models without a
release; until the first read it offers the list hermitator shipped
with. A provider an owner added
at Coral Bricks's address is moved onto the built-in one when hermitator
starts, key and agents with it.

**Antigravity** (Google's CLI) runs as `agy acp --dangerously-skip-permissions`,
an Agent Client Protocol server spoken to over stdin and stdout
(`internal/harness/agy.go`). It differs from the other two in ways the
turn allows for:

| Behaviour | What hermitator does |
|---|---|
| **Session IDs** are agy's own, from `session/new` | Kept after the first turn, like a forked pi session's |
| **`session/load`** replays the conversation first, and accepts IDs agy never saw | Loads only a session whose transcript (`~/.gemini/antigravity-cli/conversations/<id>.db`) exists; drops the replay |
| **Model and thinking level** reset on every load | Set with `session/set_config_option` on every turn |
| **System prompt** | Appended through `_meta.antigravity.systemPrompt.append`, on every turn |
| **A prompt sent mid-turn** joins the turn; the first answers at once | Steering, as for Claude Code |
| **Commands over ten seconds** move to the background; the prompt answers early and agy carries on when the command ends | The turn ends only when no prompt waits, no tool call runs, and agy has taken a step since the last command finished |
| **Background processes** a command starts end when the command returns, `nohup` or not | Agents are told to start them as `(setsid nohup CMD … &)`, which survives |
| **Cost** is not reported, only tokens | Priced from `turn.Prices`, list prices by model, dated where they change |
| **Forks** do not exist | `/fork` and the review before sleep are Claude Code's and pi's only |

Its updater is off (`AGY_CLI_DISABLE_AUTO_UPDATE`); image builds move it.
Antigravity agents run one turn at a time, like pi's, because each turn
rewrites the token file it was given.

All three get hermitator's addition to the system prompt, which tells them they
are talking over WhatsApp, where files arrive, how to send one back and that
background processes should log to a file.

The agent's model and effort go on the command line of every turn
(`--model` and `--effort` for Claude Code, `--model` and `--thinking` for
pi), so changing them needs no restart and the session simply continues;
`/once` overrides them for a single turn. Each turn records the model the
harness reports it ran on.

### One conversation per chat

Each chat an agent is in has a conversation of its own (`chat_threads`:
its session, running cost, size and review count), and the web console
has one more; the workspace and the memory file are shared by all of
them. A turn answers one chat in that chat's conversation, so switching
between chats neither mixes their histories nor invalidates each other's
prompt cache. `/new`, `/compact`, `/sessions`, `/resume` and `/fork` act on the chat
they are sent in, and `/plan` shows only that chat's task list. The web
console can continue any chat's conversation; its reply is shown only in
the console. Separation is of context, not a security boundary: the agent
is root in a sandbox shared by all its chats, and `recall --all` and the
memory file reach across them. Chats that must not share anything need
separate agents.

`/chat` makes such a chat: `internal/orchestrator/chats.go` has the agents'
number create a group with the owner and links it, and `/close` leaves one.
Neither works where the number is the owner's own, or for agents made in
WhatsApp, which have no groups. One number speaks for every agent, so in a
group it carries the agent's name as its member tag. whatsmeow has no call
for that; `internal/gateway/groups.go` sends the protocol message WhatsApp's
apps do. `routes.tag` is the tag last set, so it is sent again only after
a rename or a failure, when the next message arrives.

### Turns side by side

A Claude Code agent runs up to three turns at once (`Config.Parallel`),
one per conversation, so a long job in one chat does not hold up
another, or the web console. Like several Claude Code sessions in one
checkout, they share the workspace, files, processes and browser. A turn
that starts while others run is told so in a note ahead of its prompt
(not kept with the turn, so `/retry` resends what was asked): when they
started, and to check files before changing them, leave other work's git
checkouts alone and use a worktree of its own. The note does not say what
the other turns were asked or where, since that may be another group's
business.

Some things still go one at a time:

| What | Why |
|---|---|
| **One conversation** | Two harness processes on a session would corrupt its transcript; a console message continuing a chat's conversation waits for that chat's turn |
| **pi agents** | pi rewrites `auth.json` when it refreshes a ChatGPT token, and a second turn would write the stale copy back over the fresh one |
| **Owners with a spending limit** | Each turn is given all that is left under it, so two at once could spend twice that |

A turn delivers its own outbox and answers its own requests (`whatsapp-send`,
polls, schedules); while it runs, the others leave those to it, since a
web console turn has no chat to route by and another turn would send its
files to the wrong chat. `/stop` stops the turn in the chat it is sent
in; `/stop all` and the panel's Stop stop them all. `/status` says what
runs here and how many other chats are busy. The agent sleeps only when
none is running.

Session IDs are chosen by hermitator, so they are known before the first
turn. `/new` clears a chat's; switching harness clears every chat's,
since the transcripts are not compatible. Before migration 19 an agent
had one conversation; it carries on in the chat whose message it last
answered.

## Credentials

| Credential | Comes from | Reaches the sandbox as |
|---|---|---|
| Claude subscription | `claude setup-token`, run inside a sandbox from the panel, or pasted in | `CLAUDE_CODE_OAUTH_TOKEN` |
| ChatGPT subscription | Device-code login, run inside a sandbox by pi's own code | `~/.pi/agent/auth.json`, synced back when pi refreshes it |
| Google account, for Antigravity | `agy acp --login`, run inside a sandbox from the panel (`internal/guestfiles/agy-login.py`) | `~/.gemini/antigravity-cli/antigravity-oauth-token`, synced back when agy refreshes it; not offered with the egress proxy on, which cannot yet stand in for it |
| DeepSeek, OpenRouter, OpenCode Go, Coral Bricks | Pasted into the panel | `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`, `OPENCODE_API_KEY`, `CORALBRICKS_API_KEY` |
| The user's own providers | Base URL, API, models and key entered in the panel | `HERMITATOR_PROVIDER_<NAME>_KEY`, named by the provider's entry in `~/.pi/agent/models.json` |
| GitHub | `gh auth token` or a fine-grained token, checked against GitHub when saved | `GH_TOKEN` and `GITHUB_TOKEN`, plus a git credential helper set through `GIT_CONFIG_*`, so git over https uses it without it touching the disk |
| The user's own secrets | Name and value in the panel | An environment variable of that name; the agent's instructions list the names |

They are stored encrypted with XChaCha20-Poly1305 under the master key, with
the owner and name as associated data. They are decrypted per turn and
travel inside the job (a spool file that the guest deletes when it claims
it), never on a command line. pi's credential file is removed from the
sandbox before it is suspended, so it is not left in the upper layer or a
checkpoint image. Environment variables live only in the turn's processes,
though background processes started during a turn inherit them.

Signing in with Claude from the panel runs Claude Code's own
`setup-token` in one of the user's sandboxes, through
`internal/guestfiles/claude-login.py`. The host sends that script as the
job's stdin (`python3 -`) instead of running it from the tools bundle,
because a sandbox keeps the bundle it booted with and one booted before the
helper existed would not have it. The helper gives the command a pseudo-terminal
1000 columns wide (so the sign-in link is never wrapped), a throwaway HOME
and none of the agent's credentials, and reports the link as a JSON line.
setup-token then waits for the code the sign-in page shows; the user pastes
it into the panel, the host writes it under `/shared/login/` (whole, then
renamed, since the helper takes the file the moment it appears), and the
helper types it in and reports the token, which is stored like a pasted
one. The login does not depend on the panel's connection: on a phone the
user leaves the page to sign in and the browser may drop it, so the panel
closes its stream once it has the link, the login waits on its own for up
to 20 minutes, and the request that hands over the code gets the outcome. hermitator keeps no copy of Anthropic's OAuth flow. Like the ChatGPT
login, the token passes through the sandbox on its way, where the agent
could read it; it is the user's own agent, which is given the token on
every turn anyway. A token lasts a year from when it was made, which
hermitator takes to be when it was saved: a month and three days before
that, and once after, the owner is told on WhatsApp (a `notices` row makes
each warning go once).

A user's own provider is any endpoint that speaks OpenAI's Responses or
Chat Completions API or Anthropic's Messages API. Some services serve
Claude only on Anthropic's API and other models only on OpenAI's, so a
model can name an API other than its provider's; `models.json` then gives
that model its own `api` and `baseUrl`, the latter without the `/v1` that
OpenAI's clients expect and Anthropic's adds itself. pi reads it from `models.json` as `custom-<name>`,
so it cannot collide with a provider pi has built in. That file holds
the base URL, the models and the name of the key's variable, never the
key, so it is not scrubbed or redacted. The guest merges it into the file
already in the sandbox: entries the agent added itself stay, and
`custom-` entries and hermitator's built-in providers' entries are
replaced, so editing or removing a provider in the panel takes effect on
the next turn. The file goes with every pi turn for that reason. A file that is not plain JSON (pi
allows comments) is kept as `models.json.bak`. The first model listed is
the default, which the host puts on the command line, since pi has none
for an unknown provider. pi prices these models at nothing, so their
turns do not count towards spending limits.

The models offered for hermitator's own pi providers come from pi itself:
the host reads pi-ai's catalogue files out of each image's rootfs
(`sandbox.Images.PiModels`, kept per image since an exported image never
changes), so an agent is offered what the pi in its own image can run,
and a pi with new models brings them with a new image, without a
hermitator release. A provider listing at most twelve is offered whole;
a longer one (OpenRouter's hundreds) through the shortcuts in
`catalog.PiModels` that its pi still lists, with the rest completed in
the form and accepted by `/model` and `/once`. For the days before pi
lists a new model, a user can add it to one of these providers in
Settings, with the same API tags as their own providers' models. It goes
into `models.json` under pi's own name for the provider with only its ID,
its API if tagged, and `reasoning`; pi takes the base URL and the rest
from a model it already lists there on that API, and prices it at
nothing.

### Keeping credentials out (the egress proxy)

A user can turn on **Keep them out of the sandbox** in Settings. Their
agents then hold placeholders, derived from the master key per user and
credential so they stay the same across turns, restarts and checkpoints,
and shaped like the real thing (`sk-ant-oat01-hermitator-…`). nftables
redirects those agents' HTTPS to public addresses to the egress proxy on
the gateway (`internal/egress`). The proxy reads the server name from the
TLS ClientHello. For a host that one of the user's credentials is for
(`api.anthropic.com` for the Claude token, GitHub's hosts for the GitHub
token, a user's own provider's base URL host for its key, the hosts a user
gives their own secret), it decrypts with a
certificate from hermitator's own CA, swaps placeholders for real values
in headers, Basic credentials and the query, and sends the request on;
a placeholder bound for another host is refused with a 403. Every other
connection is passed through without being decrypted.

The proxy tells agents apart by source address, so a bridge-family rule
pins each agent's veth to its own address: an agent cannot claim
another's and get its credentials swapped in. It also refuses private
destinations, since redirected traffic skips the forward chain.

Sandboxes trust the CA through `NODE_EXTRA_CA_CERTS` and a CA bundle
(`SSL_CERT_FILE` and friends) in the tools bundle. A sandbox only holds
placeholders if the configuration it runs with, the one a restore reuses,
trusts the CA; turning the proxy on stops idle agents so they boot
afresh, and busy ones keep real credentials until they do.

pi's ChatGPT login is an OAuth file that pi reads the account ID from (the
access token is a JWT) and refreshes itself when it nears expiry. A
sandbox holding placeholders gets an unsigned JWT that decodes the same
way, a refresh placeholder that is refused everywhere, and an expiry in
2100, so pi never refreshes; the host refreshes the real token when it
has under six hours left, before turns and as the proxy looks it up.
When pi's file comes back after a turn or a terminal session, an entry
still holding the placeholder is replaced by the stored real one, so
only a fresh login from the terminal changes what is stored.

Every credential value of eight characters or more, and the long strings in
pi's credential file, is replaced with `[secret removed]` in what the agent
sends to WhatsApp (replies, messages, captions), in the stored turn, and in
the live activity view. Files it sends are not inspected. Commit name and
email travel as `GIT_AUTHOR_*` and `GIT_COMMITTER_*`.

The ChatGPT login runs `pi-login.mjs` inside one of the user's sandboxes. It
calls pi's own implementation of OpenAI's device-code flow, so hermitator
does not carry a copy of a provider's auth code. The web page shows the code
and URL as server-sent events.

## Trust boundaries

The agent is assumed hostile. It is root in its sandbox, holds its owner's
model credentials, and can write anything into `/shared` and the spool,
including symlinks pointing at host paths. So:

- The host touches those directories only through `os.Root`, which refuses
  any path that resolves outside them. Outbox files must be regular files;
  hermitator reads them itself and hands the bytes to the gateway.
- Everything the guest prints is parsed as data. The worst an agent can do
  through it is lie about its own turn, or replace its own owner's pi
  credentials.
- The web terminal's environment, which holds credentials, goes to runsc in
  a temporary 0600 process spec file rather than in its arguments.
- The agent's browser and its DevTools are the agent's: the host only
  connects to them, and nothing it reads from them reaches host files.
  What the owner signs in to there, the agent holds for real.

Users are separated by ownership checks on every request (agents, accounts
and routes all belong to one user). Admins manage users but cannot own
agents or accounts; to act on someone's agents they impersonate them, which
puts a banner on every page, keeps admin pages closed until they stop, and
records both identities in the audit log. Sessions are random 256-bit tokens
stored as SHA-256 hashes; passwords are argon2id; logins are throttled per
address; cross-origin form posts are rejected.

## Agents created in WhatsApp

Besides linked numbers, the gateway serves agents the owner creates in
WhatsApp (Settings > Agents) and connects in the panel with the API key
WhatsApp gives them. Such an account has `transport = agent_api`; its key
is the user secret `whatsapp_agent:<account id>`, encrypted like the
others and never in a sandbox. The API is described in WhatsApp's
developer manual (version 1, August 2026).

Messages come by long polling `GET /agent/v1/updates`, so the host needs
no public endpoint. WhatsApp keeps updates for 30 days and polling does
not consume them: the gateway writes each message down (`inbound`, as
for linked numbers) before saving the offset past it, in
`whatsapp_accounts.agent_offset`, so a restart in between hands it over
again rather than losing it. The first poll of a new account reads the
whole buffer but skips messages from more than ten minutes before the
account was connected: they were never meant for hermitator, and an
agent connected again would otherwise answer its history. Only one poll
per agent may run (a second replaces the first with a 409), so the panel
refuses a key that is already connected.

Only its creator can write to such an agent, so every message is the
owner's; WhatsApp gives an opaque `user:<id>`, never a number. The
account's fallback agent answers it with no `/link`. The API cannot
edit, react or send polls, so for these accounts the gateway sends no
progress notes and no reactions, renews the typing indicator every 20 s
(read receipts and typing share 12 requests a minute), sends polls as
numbered text and reads a number in the next message as the vote, splits
text over 4096 characters, and sends files outside the API's types as
documents. A send is repeated only when the API says it certainly did
not go, never after a timeout or server error, so nothing arrives twice.
A key WhatsApp rejects (regenerated, agent removed, app reinstalled)
marks the account logged out until a new one is pasted.

## Restarts

Sandboxes are separate processes in their own cgroups, and runsc keeps its
state in `/run/hermitator`, which systemd preserves across service restarts.
So upgrading hermitator does not touch running agents. At startup it marks
turns that were in flight as interrupted, reconciles each agent's state, and
the reaper picks up running agents as usual. Each chat whose turn was cut
short is told so once WhatsApp reconnects, and `/retry` sends the turn's
whole prompt again (turns keep it for exactly this), prefaced with a note
to check what was already done. Nothing is retried automatically, since a
turn may have pushed code or sent something before it stopped. After a
host reboot, every agent is stopped or checkpointed and wakes on its next
message.

### Restarting from the chat

`/host restart`, for a host operator, writes who asked to
`restart-notice.json` in the data directory and makes `hermitator serve`
return an error once the reply is out. systemd's `Restart=on-failure`
starts it again; the new process finds the notice (if it is less than 15
minutes old), removes it, and tells that chat it is back once WhatsApp
reconnects.

## Agent images

`deploy/build-image.sh` builds an image with podman and exports it to a
dated directory, `images/universal-YYYYMMDD[.N]`, with the pins it was
built with in `VERSIONS`. New agents pin the newest; an agent moves only
when its owner upgrades it, which stops its sandbox, since an OverlayFS
upper layer must never see its lower layer change underneath it and a
checkpoint cannot be restored over another image.

Between the podman build and the export, the script runs `hermitator
check-image`, which starts the new image with podman, no network and the
tools bundle mounted, and runs `hermitator-guest selftest` in it. That
runs a Claude Code turn and a pi turn for each provider with a default
model, through `internal/harness` with the flags it always passes,
against an API address nothing listens on: each must start and fail the
way a harness that understood its input does (an init event and a result
from Claude Code; pi refusing the prompt for want of a key), not with an
unknown option or a model it no longer has. It also runs
`claude-login.py` until `setup-token` shows its sign-in link. A failure
removes the podman tag and exits before anything is exported, so the
current image stays current and the updater reports a failed build.
`HERMITATOR_IMAGE_CHECK=off` skips it.

`internal/imageupdate` keeps the newest current on the host. Once a day
(the first look ten minutes after a start, so a restart does not start a
build) it asks npm and PyPI for the releases `deploy/bump-image.sh` would
choose: the newest that have been out for eight days, never older than
the pins in the installed `image/Containerfile` or the current image's,
with Python's and Node's Playwright on the same minor version. That
usually means one Chromium build for both; when a patch release moves to a
new one, as 1.66.1 did, the image carries both until they meet again. If any
package pin differs from the current image's `VERSIONS`, it runs
build-image.sh with them as `--build-arg`s. Their dependencies are
resolved as of a week ago (`RELEASED_BEFORE`): a day later than the pins,
because a package can be published before what it depends on (playwright
1.65.1 came out 21 minutes before its playwright-core), and a cutoff
falling between the two fails the build. `RELEASED_BEFORE` is set at each
build but is never on its own a reason for one, or every day would bring
an image. Antigravity is a binary from Google's release bucket, whose manifest
names only the latest build; the image pins its URL and SHA-512
(`AGY_URL`, `AGY_SHA512`, amd64 only), and the updater moves them once
the build's `Last-Modified` is a day old. A failed build
leaves the current image alone, writes its pins to `images/.update-failed`
so the same versions are not tried daily (`/host image update` tries
anyway), and tells the host operators with the end of its output. A build
cut off by a restart counts as neither. After a good build, versions of
the family that no agent is pinned to are deleted, with their podman
tags, except the current one and the one before; if the agents cannot be
listed, nothing is deleted.

## Shared limits

Each sandbox has its own memory limit, and all of them sit under one
cgroup, `/hermitator`, which hermitator caps at startup: memory at the
host's total less a fifth (at least 1 GiB, at most 4 GiB kept back), and
CPU weight at half the default. Agents that are each within their limit
can then still not exhaust the host between them; if they try, the OOM
killer chooses among sandboxes, never hermitator, Caddy or sshd.

Disk has no such cap: an upper layer is plain directories on the host's
filesystem, which hermitator's database, checkpoints and any other app
on the server share. So a disk guard (`internal/orchestrator/disk.go`)
measures every two minutes and acts once on each change. A running
agent whose directory (allocated blocks, staying on its filesystem, so
not the mounted image) passes `HERMITATOR_AGENT_DISK_GB` (default 50) is
stopped, its owner told, and its turns wait until a later measurement
finds it under; `/sh` and the Terminal tab still wake it to clean up,
and staying over does not stop it again. When free space falls under
`HERMITATOR_DISK_RESERVE_GB` (default the smaller of a tenth of the
disk and 20 GiB), every running agent is stopped, not checkpointed,
since a checkpoint writes more, the host operators get the largest
agents, and all turns wait until a quarter more than the reserve is
free. Waiting messages stay queued; each chat is told once why.
