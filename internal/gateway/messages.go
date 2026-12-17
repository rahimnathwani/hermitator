package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/rahimnathwani/hermitator/internal/media"
)

// maxDownload caps attachments hermitator will fetch for an agent.
const maxDownload = 100 << 20

// convert turns a whatsmeow message into an im.Message.
func (g *Gateway) convert(ctx context.Context, a *account, e *events.Message) (im.Message, bool) {
	info := e.Info
	switch {
	case e.Message == nil:
		return im.Message{}, false
	case info.Chat.Server == types.BroadcastServer, info.Chat.Server == types.NewsletterServer:
		return im.Message{}, false // status updates and channels
	case g.sent.has(info.ID):
		return im.Message{}, false
	}
	m := e.Message
	cli := a.client
	msg := im.Message{
		AccountID:   a.id,
		Chat:        canonicalChat(ctx, cli, info).String(),
		IsGroup:     info.IsGroup,
		Sender:      info.Sender.String(),
		SenderPhone: phoneOf(ctx, cli, info.Sender, info.SenderAlt),
		SenderName:  info.PushName,
		ID:          info.ID,
		FromMe:      info.IsFromMe,
		Time:        info.Timestamp,
	}
	if e.IsEdit {
		// An edit: the new content of an earlier message, which may be
		// waiting for a turn still.
		pm := m.GetProtocolMessage()
		if pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT || pm.GetEditedMessage() == nil || pm.GetKey().GetID() == "" {
			return im.Message{}, false
		}
		msg.Edits, msg.Text = pm.GetKey().GetID(), editedText(pm.GetEditedMessage())
		msg.ChatName, msg.GroupSize = g.chatName(ctx, cli, info)
		return msg, true
	}
	var ctxInfo *waE2E.ContextInfo
	download := func(d whatsmeow.DownloadableMessage, size uint64) func(context.Context) ([]byte, error) {
		return func(ctx context.Context) ([]byte, error) {
			if size > maxDownload {
				return nil, fmt.Errorf("it is %d MB; hermitator fetches at most %d MB", size>>20, maxDownload>>20)
			}
			return cli.Download(ctx, d)
		}
	}
	switch {
	case m.GetConversation() != "":
		msg.Text = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		msg.Text = m.GetExtendedTextMessage().GetText()
		ctxInfo = m.GetExtendedTextMessage().GetContextInfo()
	case m.GetImageMessage() != nil:
		img := m.GetImageMessage()
		msg.Text, ctxInfo = img.GetCaption(), img.GetContextInfo()
		msg.Media = &im.Media{Kind: "image", MIME: img.GetMimetype(), Size: int64(img.GetFileLength()), Fetch: download(img, img.GetFileLength())}
	case m.GetAudioMessage() != nil:
		au := m.GetAudioMessage()
		ctxInfo = au.GetContextInfo()
		msg.Media = &im.Media{Kind: "audio", MIME: au.GetMimetype(), Size: int64(au.GetFileLength()), Voice: au.GetPTT(), Fetch: download(au, au.GetFileLength())}
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		msg.Text, ctxInfo = v.GetCaption(), v.GetContextInfo()
		msg.Media = &im.Media{Kind: "video", MIME: v.GetMimetype(), Size: int64(v.GetFileLength()), Fetch: download(v, v.GetFileLength())}
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		msg.Text, ctxInfo = d.GetCaption(), d.GetContextInfo()
		msg.Media = &im.Media{Kind: "document", MIME: d.GetMimetype(), FileName: d.GetFileName(), Size: int64(d.GetFileLength()), Fetch: download(d, d.GetFileLength())}
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		msg.Text, ctxInfo = locationText("Location", l.GetDegreesLatitude(), l.GetDegreesLongitude(), l.GetName(), l.GetAddress(), l.GetComment()), l.GetContextInfo()
	case m.GetLiveLocationMessage() != nil:
		l := m.GetLiveLocationMessage()
		msg.Text, ctxInfo = locationText("Live location", l.GetDegreesLatitude(), l.GetDegreesLongitude(), "", "", l.GetCaption()), l.GetContextInfo()
	case m.GetContactMessage() != nil:
		c := m.GetContactMessage()
		msg.Text, ctxInfo = "[Contact card: "+c.GetDisplayName()+"]", c.GetContextInfo()
		msg.Media = vcardMedia(c.GetDisplayName(), c.GetVcard())
	case m.GetContactsArrayMessage() != nil:
		cs := m.GetContactsArrayMessage()
		var names, cards []string
		for _, c := range cs.GetContacts() {
			names = append(names, c.GetDisplayName())
			cards = append(cards, strings.TrimSpace(c.GetVcard()))
		}
		msg.Text, ctxInfo = "[Contact cards: "+strings.Join(names, ", ")+"]", cs.GetContextInfo()
		msg.Media = vcardMedia(cs.GetDisplayName(), strings.Join(cards, "\n"))
	case m.GetReactionMessage() != nil:
		r := m.GetReactionMessage()
		if r.GetKey().GetID() == "" {
			return im.Message{}, false
		}
		msg.Reaction, msg.ReactsTo = r.GetText(), r.GetKey().GetID()
		msg.ChatName, msg.GroupSize = g.chatName(ctx, cli, info)
		return msg, true
	case m.GetPollUpdateMessage() != nil:
		text, ok := g.pollAnswer(ctx, cli, e)
		if !ok {
			return im.Message{}, false
		}
		// A vote on the agent's poll is addressed to the agent.
		msg.Text, msg.Mentioned = text, true
	default:
		return im.Message{}, false // reactions, stickers, protocol messages
	}
	if ctxInfo != nil {
		own := []string{}
		if cli.Store.ID != nil {
			own = append(own, cli.Store.ID.ToNonAD().String())
		}
		if !cli.Store.LID.IsEmpty() {
			own = append(own, cli.Store.LID.ToNonAD().String())
		}
		for _, j := range ctxInfo.GetMentionedJID() {
			if slices.Contains(own, j) {
				msg.Mentioned = true
			}
		}
		// Replying to one of the account's own messages addresses it too.
		if p, err := types.ParseJID(ctxInfo.GetParticipant()); err == nil && slices.Contains(own, p.ToNonAD().String()) {
			msg.Mentioned = true
		}
		if q := ctxInfo.GetQuotedMessage(); q != nil {
			msg.QuotedID = ctxInfo.GetStanzaID()
			if quoted := quotedText(q); quoted != "" {
				msg.QuotedText, msg.Text = quoted, im.QuoteText(quoted, msg.Text)
			}
			// "What's in this?" in reply to a photo means the photo: bring it
			// along, from WhatsApp's servers, as if it came with this message.
			if msg.Media == nil {
				msg.Media = quotedMedia(q, download)
			}
		}
	}
	msg.ChatName, msg.GroupSize = g.chatName(ctx, cli, info)
	return msg, true
}

// locationText describes a shared location: coordinates the agent can
// use, the place's name and address when WhatsApp sent them, and a map
// link, so "find a pharmacy near here" works from a pin.
func locationText(kind string, lat, lon float64, name, address, comment string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s: %.5f, %.5f", kind, lat, lon)
	if place := strings.TrimSpace(strings.Join(compact(name, address), ", ")); place != "" {
		b.WriteString(" (" + place + ")")
	}
	fmt.Fprintf(&b, " https://maps.google.com/?q=%.5f,%.5f]", lat, lon)
	if comment = strings.TrimSpace(comment); comment != "" {
		b.WriteString(" " + comment)
	}
	return b.String()
}

func compact(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// vcardMedia is a shared contact as a .vcf file for the agent's inbox.
func vcardMedia(name, vcard string) *im.Media {
	if strings.TrimSpace(vcard) == "" {
		return nil
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "contact"
	}
	data := []byte(vcard)
	return &im.Media{Kind: "document", MIME: "text/vcard", FileName: name + ".vcf", Size: int64(len(data)),
		Fetch: func(context.Context) ([]byte, error) { return data, nil }}
}

// phoneOf returns the phone number behind a user JID, which WhatsApp may
// give as a hidden "LID" instead, with the phone number as its alternate.
func phoneOf(ctx context.Context, cli *whatsmeow.Client, jid, alt types.JID) string {
	switch {
	case jid.Server == types.DefaultUserServer:
		return jid.User
	case alt.Server == types.DefaultUserServer:
		return alt.User
	case jid.Server == types.HiddenUserServer:
		if pn, err := cli.Store.LIDs.GetPNForLID(ctx, jid.ToNonAD()); err == nil && !pn.IsEmpty() {
			return pn.User
		}
	}
	return ""
}

// canonicalChat names a direct chat by phone number when it can. WhatsApp
// addresses the same person sometimes by number and sometimes by LID, and
// a route has to keep matching either way.
func canonicalChat(ctx context.Context, cli *whatsmeow.Client, info types.MessageInfo) types.JID {
	chat := info.Chat.ToNonAD()
	if info.IsGroup || chat.Server != types.HiddenUserServer {
		return chat
	}
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	if alt.Server == types.DefaultUserServer {
		return alt.ToNonAD()
	}
	if pn, err := cli.Store.LIDs.GetPNForLID(ctx, chat); err == nil && !pn.IsEmpty() {
		return pn.ToNonAD()
	}
	return chat
}

// quotedMedia is the attachment of a quoted message, or nil.
func quotedMedia(q *waE2E.Message, download func(whatsmeow.DownloadableMessage, uint64) func(context.Context) ([]byte, error)) *im.Media {
	var md *im.Media
	switch {
	case q.GetImageMessage() != nil:
		img := q.GetImageMessage()
		md = &im.Media{Kind: "image", MIME: img.GetMimetype(), Size: int64(img.GetFileLength()), Fetch: download(img, img.GetFileLength())}
	case q.GetAudioMessage() != nil:
		au := q.GetAudioMessage()
		md = &im.Media{Kind: "audio", MIME: au.GetMimetype(), Size: int64(au.GetFileLength()), Voice: au.GetPTT(), Fetch: download(au, au.GetFileLength())}
	case q.GetVideoMessage() != nil:
		v := q.GetVideoMessage()
		md = &im.Media{Kind: "video", MIME: v.GetMimetype(), Size: int64(v.GetFileLength()), Fetch: download(v, v.GetFileLength())}
	case q.GetDocumentMessage() != nil:
		d := q.GetDocumentMessage()
		md = &im.Media{Kind: "document", MIME: d.GetMimetype(), FileName: d.GetFileName(), Size: int64(d.GetFileLength()), Fetch: download(d, d.GetFileLength())}
	default:
		return nil
	}
	md.Quoted = true
	return md
}

// editedText is the text of a message as edited: its body, or the new
// caption of a photo or file.
func editedText(m *waE2E.Message) string {
	switch {
	case m.GetConversation() != "":
		return m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetText()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetCaption()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetCaption()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetCaption()
	}
	return ""
}

func quotedText(q *waE2E.Message) string {
	switch {
	case q.GetConversation() != "":
		return q.GetConversation()
	case q.GetExtendedTextMessage() != nil:
		return q.GetExtendedTextMessage().GetText()
	case q.GetImageMessage() != nil:
		return "[image] " + q.GetImageMessage().GetCaption()
	case q.GetDocumentMessage() != nil:
		return "[file " + q.GetDocumentMessage().GetFileName() + "]"
	case q.GetLocationMessage() != nil:
		l := q.GetLocationMessage()
		return locationText("Location", l.GetDegreesLatitude(), l.GetDegreesLongitude(), l.GetName(), l.GetAddress(), l.GetComment())
	case q.GetContactMessage() != nil:
		return "[contact card: " + q.GetContactMessage().GetDisplayName() + "]"
	}
	return ""
}

// nameCache keeps group names so every message does not cost a request.
type nameCache struct {
	mu    sync.Mutex
	names map[string]cachedName
}

type cachedName struct {
	name string
	size int
	at   time.Time
}

// chatName returns a chat's display name and, for groups, its size.
func (g *Gateway) chatName(ctx context.Context, cli *whatsmeow.Client, info types.MessageInfo) (string, int) {
	key := info.Chat.String()
	g.names.mu.Lock()
	if c, ok := g.names.names[key]; ok && time.Since(c.at) < time.Hour {
		g.names.mu.Unlock()
		return c.name, c.size
	}
	g.names.mu.Unlock()

	var name string
	var size int
	switch {
	case info.IsGroup:
		if gi, err := cli.GetGroupInfo(ctx, info.Chat); err == nil {
			name, size = gi.Name, len(gi.Participants)
		}
	case cli.Store.ID != nil && (info.Chat.User == cli.Store.ID.User || info.Chat.User == cli.Store.LID.User):
		name = "Message yourself"
	default:
		if c, err := cli.Store.Contacts.GetContact(ctx, info.Chat); err == nil && c.Found {
			name = firstNonEmpty(c.FullName, c.PushName, c.BusinessName)
		}
		if name == "" && !info.IsFromMe {
			name = info.PushName
		}
	}
	g.names.mu.Lock()
	if g.names.names == nil {
		g.names.names = map[string]cachedName{}
	}
	g.names.names[key] = cachedName{name, size, time.Now()}
	g.names.mu.Unlock()
	return name, size
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// SendText implements im.Messenger.
func (g *Gateway) SendText(ctx context.Context, accountID, chat, text string) (string, error) {
	if a := g.agent(accountID); a != nil {
		return g.agentSendText(ctx, a, chat, text, "")
	}
	return g.SendNote(ctx, accountID, chat, text)
}

// SendReply implements im.Messenger: text that quotes an
// earlier message, so the phone shows what it answers.
func (g *Gateway) SendReply(ctx context.Context, accountID, chat, text string, q im.Quote) (string, error) {
	if a := g.agent(accountID); a != nil {
		return g.agentSendText(ctx, a, chat, text, q.MessageID)
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return "", err
	}
	info := &waE2E.ContextInfo{StanzaID: proto.String(q.MessageID), QuotedMessage: &waE2E.Message{Conversation: proto.String(q.Text)}}
	if sender, err := types.ParseJID(q.Sender); err == nil && !sender.IsEmpty() {
		info.Participant = proto.String(sender.ToNonAD().String())
	}
	resp, err := cli.SendMessage(ctx, jid, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: info}})
	if err != nil {
		return "", err
	}
	g.sent.add(resp.ID)
	return resp.ID, nil
}

// SendNote implements im.Messenger: a text whose ID comes
// back, so it can be edited. Agent accounts cannot edit, so they send no
// notes; their typing indicator shows the agent at work instead.
func (g *Gateway) SendNote(ctx context.Context, accountID, chat, text string) (string, error) {
	if g.agent(accountID) != nil {
		return "", errors.ErrUnsupported
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return "", err
	}
	resp, err := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return "", err
	}
	g.sent.add(resp.ID)
	return resp.ID, nil
}

// Edit implements im.Messenger. WhatsApp lets a message be
// edited for about twenty minutes after it was sent.
func (g *Gateway) Edit(ctx context.Context, accountID, chat, messageID, text string) error {
	if g.agent(accountID) != nil {
		return errors.ErrUnsupported
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	resp, err := cli.SendMessage(ctx, jid, cli.BuildEdit(jid, messageID, &waE2E.Message{Conversation: proto.String(text)}))
	if err == nil {
		g.sent.add(resp.ID)
	}
	return err
}

// SendPoll implements im.Messenger: a single-choice poll,
// remembered so its votes can be read back. Agent accounts send it as
// numbered text, and read a number in the next message as the vote.
func (g *Gateway) SendPoll(ctx context.Context, accountID, chat, question string, options []string) error {
	if a := g.agent(accountID); a != nil {
		return g.agentSendPoll(ctx, a, chat, question, options)
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	resp, err := cli.SendMessage(ctx, jid, cli.BuildPollCreation(question, options, 1))
	if err != nil {
		return err
	}
	g.sent.add(resp.ID)
	return g.store.PutPoll(ctx, &store.Poll{MessageID: resp.ID, AccountID: accountID, ChatJID: chat, Question: question, Options: options})
}

// pollAnswer turns a vote on one of the account's polls into text.
func (g *Gateway) pollAnswer(ctx context.Context, cli *whatsmeow.Client, e *events.Message) (string, bool) {
	key := e.Message.GetPollUpdateMessage().GetPollCreationMessageKey()
	poll, err := g.store.Poll(ctx, key.GetID())
	if err != nil {
		return "", false // not ours, or forgotten
	}
	vote, err := cli.DecryptPollVote(ctx, e)
	if err != nil {
		g.log.Warn("decrypt poll vote", "poll", poll.MessageID, "err", err)
		return "", false
	}
	chosen := chosenOptions(poll.Options, vote.GetSelectedOptions())
	if len(chosen) == 0 {
		return "", false // a vote taken back
	}
	return fmt.Sprintf("[Answer to your poll %q: %s]", poll.Question, strings.Join(chosen, ", ")), true
}

// outboundKind says how a file goes out: photos as images, mp4 as video,
// Ogg Opus as a voice note, other common audio as a playable audio
// message, and everything else as a document, which WhatsApp delivers
// unrecompressed.
func outboundKind(mimeBase string) string {
	switch mimeBase {
	case "image/jpeg", "image/png", "image/webp":
		return "image"
	case "video/mp4":
		return "video"
	case "audio/ogg", "audio/opus":
		return "voice"
	case "audio/mpeg", "audio/mp4", "audio/aac", "audio/x-m4a":
		return "audio"
	}
	return "document"
}

// SendFile implements im.Messenger.
func (g *Gateway) SendFile(ctx context.Context, accountID, chat, name string, data []byte, caption string) error {
	if a := g.agent(accountID); a != nil {
		return g.agentSendFile(ctx, a, chat, name, data, caption)
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	base, _, _ := strings.Cut(mimeType, ";")

	var msg *waE2E.Message
	switch kind := outboundKind(base); kind {
	case "voice", "audio":
		up, err := cli.Upload(ctx, data, whatsmeow.MediaAudio)
		if err != nil {
			return err
		}
		au := &waE2E.AudioMessage{
			Mimetype: proto.String(base), PTT: proto.Bool(kind == "voice"),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}
		if kind == "voice" {
			au.Mimetype = proto.String("audio/ogg; codecs=opus")
		}
		if seconds := media.AudioSeconds(ctx, data, filepath.Ext(name)); seconds > 0 {
			au.Seconds = proto.Uint32(uint32(seconds))
		}
		msg = &waE2E.Message{AudioMessage: au}
	case "image":
		up, err := cli.Upload(ctx, data, whatsmeow.MediaImage)
		if err != nil {
			return err
		}
		msg = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: proto.String(caption), Mimetype: proto.String(base),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}}
	case "video":
		up, err := cli.Upload(ctx, data, whatsmeow.MediaVideo)
		if err != nil {
			return err
		}
		msg = &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Caption: proto.String(caption), Mimetype: proto.String(base),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}}
	default:
		up, err := cli.Upload(ctx, data, whatsmeow.MediaDocument)
		if err != nil {
			return err
		}
		msg = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			Caption: proto.String(caption), Mimetype: proto.String(mimeType),
			FileName: proto.String(name), Title: proto.String(name),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}}
	}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err == nil {
		g.sent.add(resp.ID)
	}
	return err
}

// React implements im.Messenger. Agents cannot react, so for them it
// does nothing.
func (g *Gateway) React(ctx context.Context, accountID, chat, sender, messageID, emoji string) error {
	if g.agent(accountID) != nil {
		return nil
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	senderJID, _ := types.ParseJID(sender)
	resp, err := cli.SendMessage(ctx, jid, cli.BuildReaction(jid, senderJID, messageID, emoji))
	if err == nil {
		g.sent.add(resp.ID)
	}
	return err
}

// MarkRead implements im.Messenger. Only agent numbers send read
// receipts; on the owner's own account they would mark messages as read
// before the owner had seen them.
func (g *Gateway) MarkRead(ctx context.Context, accountID, chat, sender, messageID string) error {
	if a := g.agent(accountID); a != nil {
		return a.client.MarkRead(ctx, messageID, false)
	}
	acct, err := g.store.Account(ctx, accountID)
	if err != nil || acct.Personal() {
		return err
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	senderJID, _ := types.ParseJID(sender)
	return cli.MarkRead(ctx, []types.MessageID{messageID}, time.Now(), jid, senderJID)
}

// Typing implements im.Messenger.
func (g *Gateway) Typing(ctx context.Context, accountID, chat string, typing bool) error {
	if a := g.agent(accountID); a != nil {
		return g.agentTyping(ctx, a, chat, typing)
	}
	cli, jid, err := g.target(accountID, chat)
	if err != nil {
		return err
	}
	state := types.ChatPresencePaused
	if typing {
		state = types.ChatPresenceComposing
	}
	return cli.SendChatPresence(ctx, jid, state, types.ChatPresenceMediaText)
}

func (g *Gateway) target(accountID, chat string) (*whatsmeow.Client, types.JID, error) {
	cli, err := g.client(accountID)
	if err != nil {
		return nil, types.JID{}, err
	}
	jid, err := types.ParseJID(chat)
	if err != nil {
		return nil, types.JID{}, err
	}
	return cli, jid, nil
}

var _ im.Messenger = (*Gateway)(nil)

// chosenOptions maps a vote's option hashes back to the options' names.
func chosenOptions(options []string, selected [][]byte) []string {
	var chosen []string
	hashes := whatsmeow.HashPollOptions(options)
	for _, h := range selected {
		for i, opt := range hashes {
			if bytes.Equal(h, opt) {
				chosen = append(chosen, options[i])
			}
		}
	}
	return chosen
}
