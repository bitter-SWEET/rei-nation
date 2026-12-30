package nbastreetv3

import (
	"strings"

	"github.com/dead-game-entrepreneurs/rei-nation/internal/protocol/aries"
)

// Flag fields are letters, one per set bit, from this alphabet (0x4e2360, 0x4e3238).
const flagAlphabet = "@ABCDEFGHIJKLMNOPQRSTUVWXYZ0123"

const (
	// flagPrivate marks a +msg as private; the UI then reads it as 'priv' (0x4d87e8).
	flagPrivate = 1 << 16
	// flagGameChat marks challenge lobby chat, sent privately to each player (0x2dac70).
	flagGameChat = 1 << 29
	maxChatText  = 255
)

func parseFlags(s string) uint32 {
	var v uint32
	for _, r := range s {
		if i := strings.IndexRune(flagAlphabet, r); i >= 0 {
			v |= 1 << i
		}
	}
	return v
}

func formatFlags(v uint32) string {
	var b strings.Builder
	for i := range len(flagAlphabet) {
		if v&(1<<i) != 0 {
			b.WriteByte(flagAlphabet[i])
		}
	}
	return b.String()
}

// message answers mesg. PRIV sends to one persona, otherwise to the sender's room.
// Recipients get +msg with N (sender), T (text) and F (flags), read at 0x2d8c14.
func (l *lobby) message(p *player, f map[string]string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := f["TEXT"]
	if !l.isOnline(p) || !wireText(text, maxChatText) {
		p.client.Send(aries.Reply("mesgfail", nil))
		return
	}
	flags := parseFlags(f["ATTR"])
	if target := nameValue(f["PRIV"]); target != "" {
		to := l.online[strings.ToLower(target)]
		if to == nil {
			p.client.Send(aries.Reply("mesgimst", nil))
			return
		}
		p.client.Send(aries.Reply("mesg", nil))
		// The sender prints its own line (0x2dad54). Match commands to oneself must still arrive.
		if to == p && flags&flagGameChat != 0 {
			return
		}
		if g := p.game; g != nil && !g.started && !g.openTo(to) {
			g.invited[to.personaID] = true
			to.client.Send(aries.Reply("+gam", g.record(nil)))
		}
		to.client.Send(chatFrame(p, text, flags|flagPrivate))
		return
	}
	p.client.Send(aries.Reply("mesg", nil))
	msg := chatFrame(p, text, flags&^flagPrivate)
	for _, member := range l.online {
		if member.room == p.room {
			member.client.Send(msg)
		}
	}
}

func chatFrame(from *player, text string, flags uint32) aries.Frame {
	return aries.Reply("+msg", map[string]string{"N": from.persona, "T": text, "F": formatFlags(flags)})
}
