// Package orchestrator connects chats to agents: it routes incoming
// messages, wakes sandboxes, runs turns, delivers replies and puts idle
// sandboxes back to sleep.
//
// Each agent is served by one goroutine (an actor) that owns its state:
// the queue of messages waiting for a turn, whether a turn is running, and
// what is holding the sandbox awake. Everything that changes an agent goes
// through its actor, so there is no locking around agent state.
package orchestrator

import (
	"context"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// threadOf is the conversation a message belongs to: its chat's, or for a
// console message, the one picked in the console.
func threadOf(m im.Message, agentID string) store.ThreadKey {
	if m.AccountID == "" {
		return store.ThreadKey{AgentID: agentID, AccountID: m.ThreadAccount, ChatJID: m.ThreadChat}
	}
	return store.ThreadKey{AgentID: agentID, AccountID: m.AccountID, ChatJID: m.Chat}
}

// Speaker turns text into a voice note: Opus audio in an Ogg container.
type Speaker interface {
	Available() bool
	Speak(ctx context.Context, text string) ([]byte, error)
}

// Transcriber turns a voice note into text.
type Transcriber interface {
	Available() bool
	// Transcribe turns audio into text; prompt, which may be empty, lists
	// words to get right.
	Transcribe(ctx context.Context, path, prompt string) (string, error)
}

// UIEvent is published to web clients watching an agent.
type UIEvent struct {
	Kind   string      `json:"kind"` // state, turn_start, event, turn_end
	State  string      `json:"state,omitempty"`
	TurnID string      `json:"turn_id,omitempty"`
	Input  string      `json:"input,omitempty"`
	Event  *turn.Event `json:"event,omitempty"`
	Status string      `json:"status,omitempty"`
	Output string      `json:"output,omitempty"`
}
