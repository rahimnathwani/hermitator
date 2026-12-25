package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/rahimnathwani/hermitator/internal/im"
)

// WhatsApp's limits. Group names were 25 characters for years and are 100
// now; a server that still refuses the longer one says "not acceptable".
const (
	groupNameMax    = 100
	groupNameOldMax = 25
	memberTagMax    = 30
)

// CreateGroup implements im.Messenger.
func (g *Gateway) CreateGroup(ctx context.Context, accountID, name string, phones []string) (im.NewGroup, error) {
	if g.agent(accountID) != nil {
		return im.NewGroup{}, errors.ErrUnsupported
	}
	cli, err := g.client(accountID)
	if err != nil {
		return im.NewGroup{}, err
	}
	req := whatsmeow.ReqCreateGroup{Name: clipRunes(name, groupNameMax)}
	for _, p := range phones {
		req.Participants = append(req.Participants, types.NewJID(p, types.DefaultUserServer))
	}
	info, err := cli.CreateGroup(ctx, req)
	if errors.Is(err, whatsmeow.ErrIQNotAcceptable) && len([]rune(req.Name)) > groupNameOldMax {
		req.Name = clipRunes(name, groupNameOldMax)
		info, err = cli.CreateGroup(ctx, req)
	}
	if err != nil {
		return im.NewGroup{}, err
	}
	out := im.NewGroup{Chat: info.JID.String(), Name: req.Name}

	// Who got in: the reply to the request marks who did not, and why, but
	// the group itself is the authority.
	members := info.Participants
	if now, err := cli.GetGroupInfo(ctx, info.JID); err == nil {
		members = now.Participants
	}
	joined := joinedPhones(members)
	var admins []types.JID
	for _, p := range members {
		if p.Error == 0 && slices.Contains(phones, participantPhone(p)) {
			admins = append(admins, p.JID)
		}
	}
	if len(admins) > 0 {
		// So the owner can rename the group or add people. It works
		// without, so a failure is only worth a line in the log.
		if _, err := cli.UpdateGroupParticipants(ctx, info.JID, admins, whatsmeow.ParticipantChangePromote); err != nil {
			g.log.Warn("make the owner an admin of a new group", "err", err)
		}
	}
	for _, p := range phones {
		if joined[p] {
			continue
		}
		// Their privacy settings do not let this number add them.
		for _, m := range info.Participants {
			if m.Error != 0 {
				g.log.Info("whatsapp did not add someone to a new group", "code", m.Error)
			}
		}
		if out.Invite, err = cli.GetGroupInviteLink(ctx, info.JID, false); err != nil {
			cli.LeaveGroup(ctx, info.JID)
			return im.NewGroup{}, fmt.Errorf("WhatsApp would not add you to the group, nor give a link to join it: %w", err)
		}
		break
	}
	return out, nil
}

// participantPhone is a member's number, which a group that addresses
// people by LID gives separately.
func participantPhone(p types.GroupParticipant) string {
	if p.PhoneNumber.User != "" {
		return p.PhoneNumber.User
	}
	if p.JID.Server == types.DefaultUserServer {
		return p.JID.User
	}
	return ""
}

func joinedPhones(members []types.GroupParticipant) map[string]bool {
	joined := map[string]bool{}
	for _, p := range members {
		if p.Error == 0 {
			joined[participantPhone(p)] = true
		}
	}
	return joined
}

// LeaveGroup implements im.Messenger.
func (g *Gateway) LeaveGroup(ctx context.Context, accountID, chat string) error {
	if g.agent(accountID) != nil {
		return errors.ErrUnsupported
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	return cli.LeaveGroup(ctx, jid)
}

// TagSelf implements im.Messenger. Members set their own tag, by sending
// the group a protocol message.
func (g *Gateway) TagSelf(ctx context.Context, accountID, chat, tag string) error {
	if g.agent(accountID) != nil {
		return errors.ErrUnsupported
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	msg, extra := tagMessage(tag, time.Now())
	resp, err := cli.SendMessage(ctx, jid, msg, extra)
	if err == nil {
		g.sent.add(resp.ID)
	}
	return err
}

// tagMessage is the message that sets the sender's member tag, or removes
// it when tag is empty. whatsmeow has no call for it; the "meta" node is
// what WhatsApp's own apps send along.
func tagMessage(tag string, now time.Time) (*waE2E.Message, whatsmeow.SendRequestExtra) {
	reason := "user_update"
	if tag == "" {
		reason = "user_delete"
	}
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_GROUP_MEMBER_LABEL_CHANGE.Enum(),
		MemberLabel: &waE2E.MemberLabel{
			Label:          proto.String(clipRunes(tag, memberTagMax)),
			LabelTimestamp: proto.Int64(now.Unix()),
		},
	}}, whatsmeow.SendRequestExtra{AdditionalNodes: &[]waBinary.Node{{
		Tag:   "meta",
		Attrs: waBinary.Attrs{"tag_reason": reason, "appdata": "member_tag"},
	}}}
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
