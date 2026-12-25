// Package im is what passes between a messaging transport and the
// orchestrator: the messages that come in, and the Messenger that sends
// answers back. Keeping it apart lets the gateway (WhatsApp) and the
// orchestrator each depend on it instead of on each other.
package im

import (
	"context"
	"strings"
	"time"
)

// Message is an incoming chat message, as handed over by the gateway.
type Message struct {
	AccountID string
	Chat      string
	ChatName  string
	IsGroup   bool
	Sender    string
	// SenderPhone is the sender's number in international format without
	// the plus, when WhatsApp reveals it.
	SenderPhone string
	SenderName  string
	ID          string
	FromMe      bool
	// Owner is set by the orchestrator: the message came from the account
	// itself or from one of its owner's numbers.
	Owner bool
	// Mentioned means the message @mentions the account or replies to it.
	Mentioned bool
	// Queued is set by the actor when the message had to wait for a turn
	// in progress, so its answer will come a while after it.
	Queued bool
	// ReactsTo and Reaction say this is a reaction (an emoji, or nothing
	// when one was taken back) to the message with that ID.
	ReactsTo string
	Reaction string
	// Edits says this is the new text of the message with that ID.
	Edits string
	// GroupSize is the number of participants, for groups.
	GroupSize int
	// Text is what the agent reads: for a reply, the quoted message comes
	// first (see QuoteText).
	Text string
	// QuotedID and QuotedText are the message this one replies to.
	QuotedID   string
	QuotedText string
	Time       time.Time
	Media      *Media
	// Model and Effort override the agent's settings for this message's
	// turn; /once sets them.
	Model  string
	Effort string
	// Prompt, when set, is sent as it is instead of Text: /retry replays
	// a stored prompt this way.
	Prompt string
	// TaskName is set when a scheduled task sent the message; the
	// agent's reply is headed with it.
	TaskName string
	// TaskID is the task's, so a run is not queued twice.
	TaskID string
	// JobName is set when a background job the agent started with
	// hermitator-guest notify reports back; the reply is headed with it.
	JobName string
	// ThreadAccount and ThreadChat, on a message typed in the web console,
	// name the chat whose conversation it continues. The reply is shown
	// only in the console. Empty, it continues the console's own.
	ThreadAccount string
	ThreadChat    string
}

// QuoteText is text as the agent reads a reply to quoted: the quote first,
// as in an email.
func QuoteText(quoted, text string) string {
	return "> " + strings.ReplaceAll(quoted, "\n", "\n> ") + "\n\n" + text
}

// Typed is what the sender wrote, without the message it replies to.
func (m Message) Typed() string {
	if m.QuotedText == "" {
		return m.Text
	}
	return strings.TrimPrefix(m.Text, QuoteText(m.QuotedText, ""))
}

// Media is an attachment. It is only downloaded if the chat is routed.
type Media struct {
	Kind     string // image, audio, video, document, sticker
	MIME     string
	FileName string
	Size     int64
	Voice    bool
	// Quoted means it came with the message being replied to, not this one.
	Quoted bool
	Fetch  func(ctx context.Context) ([]byte, error)
}

// Messenger sends things back to a chat.
type Messenger interface {
	// SendText sends text and returns the message's ID.
	SendText(ctx context.Context, accountID, chat, text string) (string, error)
	// SendReply sends text quoting an earlier message of the chat.
	SendReply(ctx context.Context, accountID, chat, text string, q Quote) (string, error)
	// SendNote sends text and returns the message's ID, for Edit.
	SendNote(ctx context.Context, accountID, chat, text string) (string, error)
	// Edit replaces the text of a message this account sent recently.
	Edit(ctx context.Context, accountID, chat, messageID, text string) error
	SendFile(ctx context.Context, accountID, chat, name string, data []byte, caption string) error
	// SendPoll sends a single-choice poll; votes come back as messages.
	SendPoll(ctx context.Context, accountID, chat, question string, options []string) error
	React(ctx context.Context, accountID, chat, sender, messageID, emoji string) error
	Typing(ctx context.Context, accountID, chat string, typing bool) error
	// MarkRead sends a read receipt, where the account wants them.
	MarkRead(ctx context.Context, accountID, chat, sender, messageID string) error
	// CreateGroup makes a group of the account and the given phone
	// numbers, with those numbers as admins.
	CreateGroup(ctx context.Context, accountID, name string, phones []string) (NewGroup, error)
	// LeaveGroup takes the account out of a group.
	LeaveGroup(ctx context.Context, accountID, chat string) error
	// TagSelf sets the account's member tag in a group, the short text
	// WhatsApp shows beside its name there; an empty one removes it.
	TagSelf(ctx context.Context, accountID, chat, tag string) error
}

// NewGroup is a group CreateGroup made.
type NewGroup struct {
	Chat string
	// Name may be shorter than what was asked for.
	Name string
	// Invite is a link to join by, when WhatsApp did not let the account
	// add someone itself; empty when everyone is in.
	Invite string
}

// Quote names a message a reply attaches to, with its text for the
// preview WhatsApp shows above the reply.
type Quote struct {
	MessageID string
	Sender    string
	Text      string
}
