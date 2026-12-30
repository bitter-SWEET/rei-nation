package nbastreetv3

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dead-game-entrepreneurs/rei-nation/internal/protocol/aries"
	"github.com/dead-game-entrepreneurs/rei-nation/internal/storage"
)

// Both clients report a match with rank after they reconnect (0x2e73a0), so the
// record of who played outlives the lobby sockets and the game itself.
type startedMatch struct {
	id     int
	params string
	names  [2]string
	ids    [2]int64
	when   int64
	report string // The saved result, empty until the first valid report.
	ended  bool   // Set once either player is back in the lobby.
}

// GAMEMODE values, named at 0x278b98. The fourth, Shoot Around, has no opponent.
const (
	worldChallenge = iota
	nbaChallenge
	exhibition
)

const (
	dunkContest   = 1 // GAMETYPE, named at 0x278c08.
	maxStat       = 1_000_000
	statSlots     = 16  // STAT is a 0x40-byte buffer (0x2e51f0).
	infoSlots     = 155 // INFO is a 0x26c-byte buffer (0x2e51cc).
	attributeSlot = 135 // ballerattr0 on the stats screen (0x27a47c).
	attributes    = 10
)

// recordKeys are the win, loss and disconnect stats of each GAMEMODE.
var recordKeys = [...]struct{ win, loss, disconnect string }{
	worldChallenge: {"wwin", "wloss", "wdisc"},
	nbaChallenge:   {"nwin", "nloss", "ndisc"},
	exhibition:     {"ewin", "eloss", "edisc"},
}

// recordSlots place the stats in STAT, in the order of the disc's NBASTREET3 list (0x2f2724).
// Slots 2 (rep) and 15 (balance) stay 0 because how retail awarded them is unknown.
var recordSlots = map[string]int{
	"games": 1, "wwin": 3, "wloss": 4, "wdisc": 6, "ewin": 9, "eloss": 10, "edisc": 11,
	"nwin": 12, "nloss": 13, "ndisc": 14,
}

// playerStats are the stats screen rows. The best game goes in slot and the total in slot+1.
var playerStats = []struct {
	field, key string
	slot       int
}{
	{"STEALS", "steals", 2}, {"TRICKPT", "tricks", 4}, {"DUNK", "dunks", 7},
	{"BLOCK", "blocks", 11}, {"GAMEBRK", "gamebreakers", 13}, {"REBOUND", "boards", 19},
}

func bestKey(key string) string { return key + "_best" }

// rememberMatch is called with the lobby lock when a game starts.
func (l *lobby) rememberMatch(g *match) {
	if len(g.members) != 2 {
		return // The report names teams by player, so only one-on-one results are clear.
	}
	m := &startedMatch{id: g.id, params: g.params, when: g.when}
	for i, member := range g.members {
		m.names[i], m.ids[i] = member.p.persona, member.p.personaID
		l.started[member.p.personaID] = m
	}
}

type playerResult struct {
	score        int
	disconnected bool
	stats        []int // In playerStats order, nil for a dunk contest.
}

type matchResult struct {
	mode     int
	finished bool
	players  [2]playerResult // In startedMatch order.
}

// reportMatch answers rank. The client ignores the reply (0x33f078).
func (l *lobby) reportMatch(ctx context.Context, p *player, f map[string]string) {
	p.client.Send(aries.Reply("rank", nil))
	l.logReport(p, f)
	l.mu.Lock()
	var m *startedMatch
	if l.isOnline(p) {
		m = l.started[p.personaID]
	}
	if m == nil {
		l.mu.Unlock()
		l.ignoreReport(p, "no started match")
		return
	}
	result, ok := parseReport(m, f)
	summary := fmt.Sprint(result)
	first := ok && m.report == ""
	when, err := time.Parse("2006.1.2 15:04:05", nameValue(f["WHEN"])) // The +ses time as text (0x4e2cb0).
	sameStart := err == nil && when.Unix() == m.when
	agrees := m.report == summary
	if first {
		m.report = summary
	}
	l.mu.Unlock()
	switch {
	case !ok:
		l.ignoreReport(p, "invalid fields")
	case !first && agrees:
		l.ignoreReport(p, "already saved")
	case !first:
		l.ignoreReport(p, "differs from the saved report")
	default:
		l.saveResult(ctx, m, result, sameStart)
	}
}

func (l *lobby) ignoreReport(p *player, reason string) {
	p.client.Log().Info("result ignored", "reason", reason)
}

// logReport keeps the match settings and flags. Names and AUTH are never logged.
func (l *lobby) logReport(p *player, f map[string]string) {
	var args []any
	for _, key := range []string{"GAMEMODE", "GAMETYPE", "VENUE", "WINSCORE", "TEAM0SCR", "TEAM1SCR", "DISC0", "DISC1",
		"DISCTIME", "DISCUNPLUG", "DESYNC", "PADUNPLUG", "PADUNSTBL"} {
		args = append(args, strings.ToLower(key), numberOr(f[key], "none"))
	}
	p.client.Log().Info("result received", args...)
}

func parseReport(m *startedMatch, f map[string]string) (matchResult, bool) {
	var r matchResult
	r.mode = atoiDefault(f["GAMEMODE"], -1)
	if r.mode < 0 || r.mode >= len(recordKeys) {
		return r, false
	}
	var seen [2]bool
	for n := range r.players {
		suffix := strconv.Itoa(n)
		i := 0
		if name := nameValue(f["NAME"+suffix]); strings.EqualFold(name, m.names[1]) {
			i = 1
		} else if !strings.EqualFold(name, m.names[0]) {
			return r, false
		}
		score, ok := reportNumber(f["SCORE"+suffix])
		if !ok || seen[i] {
			return r, false
		}
		seen[i] = true
		r.players[i].score = score
		r.players[i].disconnected = atoiDefault(f["DISC"+suffix], 0) != 0
		if atoiDefault(f["GAMETYPE"], 0) == dunkContest {
			continue // Its fields count other things than the stats screen shows.
		}
		for _, s := range playerStats {
			value, ok := reportNumber(f[s.field+suffix])
			if !ok {
				return r, false
			}
			r.players[i].stats = append(r.players[i].stats, value)
		}
	}
	a, b := r.players[0], r.players[1]
	if target := atoiDefault(f["WINSCORE"], 0); target > 0 {
		r.finished = max(a.score, b.score) >= target
	} else {
		r.finished = !a.disconnected && !b.disconnected
	}
	r.finished = r.finished && a.score != b.score
	return r, true
}

func reportNumber(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0 && n <= maxStat
}

// saveResult adds one match to both players. An unfinished one counts only as
// played, and as a disconnect for whoever the report flags.
func (l *lobby) saveResult(ctx context.Context, m *startedMatch, r matchResult, sameStart bool) {
	if l.stats == nil {
		return
	}
	l.resultMu.Lock()
	defer l.resultMu.Unlock()
	for i, player := range r.players {
		keys := recordKeys[r.mode]
		// The zeros put a player without a win on the rankings too.
		counts := map[string]int{"games": 1, keys.win: 0, keys.loss: 0, keys.disconnect: 0}
		switch {
		case r.finished && player.score > r.players[1-i].score:
			counts[keys.win] = 1
		case r.finished:
			counts[keys.loss] = 1
		case player.disconnected:
			counts[keys.disconnect] = 1
		}
		if err := l.addStats(ctx, m.ids[i], counts, player.stats); err != nil {
			l.env.Log.Warn("could not save result", "error_type", fmt.Sprintf("%T", err))
			return
		}
	}
	l.refreshRecords(ctx, m)
	l.env.Log.Info("result saved", "mode", r.mode, "finished", r.finished,
		"start_time_matches", sameStart, "score", fmt.Sprintf("%d-%d", r.players[0].score, r.players[1].score))
}

// refreshRecords sends the new totals to everyone in a court with either player.
// It is called with resultMu.
func (l *lobby) refreshRecords(ctx context.Context, m *startedMatch) {
	for i, id := range m.ids {
		saved, err := l.numbers(ctx, id)
		if err != nil {
			l.env.Log.Warn("could not load record", "error_type", fmt.Sprintf("%T", err))
			return
		}
		l.mu.Lock()
		if p := l.online[strings.ToLower(m.names[i])]; p != nil && p.personaID == id {
			p.record = recordText(saved)
			if p.room != nil {
				for member := range p.room.members {
					member.client.Send(aries.Reply("+usr", l.playerInfo(p)))
				}
			}
		}
		l.mu.Unlock()
	}
}

func (l *lobby) addStats(ctx context.Context, persona int64, counts map[string]int, stats []int) error {
	var updates []storage.StatUpdate
	for key, n := range counts {
		updates = append(updates, storage.StatUpdate{Key: key, Value: strconv.Itoa(n), Add: true})
	}
	if stats != nil {
		saved, err := l.numbers(ctx, persona)
		if err != nil {
			return err
		}
		for i, s := range playerStats {
			updates = append(updates, storage.StatUpdate{Key: s.key, Value: strconv.Itoa(stats[i]), Add: true},
				storage.StatUpdate{Key: bestKey(s.key), Value: strconv.Itoa(max(stats[i], saved[bestKey(s.key)]))})
		}
	}
	return l.stats.UpdateStats(ctx, gameKey, persona, updates)
}

// numbers reads every saved match stat of a persona.
func (l *lobby) numbers(ctx context.Context, persona int64) (map[string]int, error) {
	if l.stats == nil {
		return nil, errNoStats
	}
	var keys []string
	for key := range recordSlots {
		keys = append(keys, key)
	}
	for _, s := range playerStats {
		keys = append(keys, s.key, bestKey(s.key))
	}
	_, values, err := l.stats.PersonaStats(ctx, gameKey, persona, keys)
	if err != nil {
		return nil, err
	}
	saved := make(map[string]int, len(values))
	for _, v := range values {
		saved[v.Key] = atoiDefault(wholeNumber(v.Value), 0)
	}
	return saved, nil
}

// statFields builds STAT and INFO. The stats screen reads the baller's attributes from INFO.
func (l *lobby) statFields(ctx context.Context, persona int64, baller string) (map[string]string, error) {
	saved, err := l.numbers(ctx, persona)
	if err != nil {
		return nil, err
	}
	var info [infoSlots]int
	for _, s := range playerStats {
		info[s.slot], info[s.slot+1] = saved[bestKey(s.key)], saved[s.key]
	}
	lines := aries.Frame{Body: baller}.Fields()
	for i := range attributes {
		info[attributeSlot+i] = max(atoiDefault(lines["ATTR"+strconv.Itoa(i)], 0), 0)
	}
	return map[string]string{"STAT": recordText(saved), "INFO": hexList(info[:])}, nil
}

func recordText(saved map[string]int) string {
	var stat [statSlots]int
	for key, slot := range recordSlots {
		stat[slot] = saved[key]
	}
	return hexList(stat[:])
}

// hexList is the client's "l*" text: comma-separated hex numbers (0x4e3a58).
func hexList(values []int) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.FormatInt(int64(v), 16)
	}
	return strings.Join(out, ",")
}
