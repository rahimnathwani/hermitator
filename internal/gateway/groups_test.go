package gateway

import (
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

func TestTagMessage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct{ tag, label, reason string }{
		{"Ferris1", "Ferris1", "user_update"},
		{"", "", "user_delete"},
		{strings.Repeat("é", 40), strings.Repeat("é", 29) + "…", "user_update"},
	} {
		msg, extra := tagMessage(tc.tag, now)
		pm := msg.GetProtocolMessage()
		if pm.GetType() != waE2E.ProtocolMessage_GROUP_MEMBER_LABEL_CHANGE || pm.GetMemberLabel().GetLabel() != tc.label || pm.GetMemberLabel().GetLabelTimestamp() != now.Unix() {
			t.Fatalf("tagMessage(%q) = %v", tc.tag, msg)
		}
		nodes := *extra.AdditionalNodes
		if len(nodes) != 1 || nodes[0].Tag != "meta" || nodes[0].Attrs["appdata"] != "member_tag" || nodes[0].Attrs["tag_reason"] != tc.reason {
			t.Fatalf("tagMessage(%q) nodes = %v", tc.tag, nodes)
		}
	}
}

func TestJoinedPhones(t *testing.T) {
	joined := joinedPhones([]types.GroupParticipant{
		{JID: types.NewJID("111", types.DefaultUserServer)},
		{JID: types.NewJID("999", types.HiddenUserServer), PhoneNumber: types.NewJID("222", types.DefaultUserServer)},
		{JID: types.NewJID("333", types.DefaultUserServer), Error: 403},
	})
	if !joined["111"] || !joined["222"] || joined["333"] {
		t.Fatalf("joined = %v", joined)
	}
}
