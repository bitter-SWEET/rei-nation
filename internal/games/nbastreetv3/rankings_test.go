package nbastreetv3

import (
	"strconv"
	"strings"
	"testing"
)

// rankingRows asks for a list as the disc does and reads the rows it announces.
func rankingRows(t *testing.T, c testClient, ask map[string]string) (header map[string]string, rows []map[string]string) {
	t.Helper()
	f := map[string]string{"CHAN": "6", "CI": "0", "II": "0", "VI": "0", "SEQN": "4", "COLS": "1"}
	for k, v := range ask {
		f[k] = v
	}
	c.send("snap", f)
	reply := until(c, "snap")
	header = reply.Fields()
	if reply.Code != ([4]byte{}) || header["CHAN"] != f["CHAN"] || header["SEQN"] != f["SEQN"] {
		t.Fatalf("snap %v answered with code %q, %v", ask, reply.Code, header)
	}
	count, err := strconv.Atoi(header["RANGE"])
	if err != nil {
		t.Fatal(err)
	}
	for range count {
		rows = append(rows, until(c, "+snp").Fields())
	}
	return header, rows
}

// The disc reads R with this grammar (0x4defc8) and refuses the list when the counts disagree.
func TestCategoryListMatchesItsCounts(t *testing.T) {
	t.Parallel()
	c := signIn(t, startLobby(t), "host", "Hoster")
	c.send("cate", map[string]string{"VIEW": "main"})
	f := until(c, "cate").Fields()
	parts := strings.Split(f["R"], ",")
	text := func(limit int) {
		if len(parts) == 0 || parts[0] == "" || len(parts[0]) > limit {
			t.Fatalf("bad name at %q", parts)
		}
		parts = parts[1:]
	}
	number := func() int {
		n, err := strconv.Atoi(parts[0])
		if err != nil {
			t.Fatal(err)
		}
		parts = parts[1:]
		return n
	}
	categories, indexes, variations := atoiDefault(f["CC"], 0), 0, 0
	for range categories {
		text(31)
		n := number()
		indexes += n
		for range n {
			text(31)
			v := number()
			for range v {
				text(31)
				if board := number(); board != variations {
					t.Errorf("board number %d, want %d", board, variations)
				}
				for range number() {
					number()
				}
				variations++
			}
		}
	}
	if len(parts) != 0 || categories == 0 || f["IC"] != strconv.Itoa(indexes) || f["VC"] != strconv.Itoa(variations) {
		t.Errorf("CC=%s IC=%s VC=%s, read %d/%d/%d with %q left", f["CC"], f["IC"], f["VC"], categories, indexes, variations, parts)
	}
}

func TestRankingsShowSavedMatches(t *testing.T) {
	t.Parallel()
	addr := startLobby(t)
	host, guest, report := playMatch(t, addr)
	if _, rows := rankingRows(t, host, map[string]string{"START": "0"}); len(rows) != 0 {
		t.Fatalf("rows before any result: %v", rows)
	}
	host.send("rank", report)
	until(host, "rank")
	// Reading a profile on the reporting socket waits for its report to be handled.
	profileSlots(t, host, "Hoster", "STAT")

	header, rows := rankingRows(t, guest, map[string]string{"START": "0"})
	if header["CC"] != "5" || header["COLNAME0"] != "Rank" || header["COLNAME1"] != "Name" || header["COLNAME2"] != "Rep" || header["COLNAME5"] != "" {
		t.Errorf("header = %v", header)
	}
	if len(rows) != 2 || rows[0]["S"] != "1,Hoster,108,1,0" || rows[0]["N"] != "Hoster" || rows[0]["R"] != "1" ||
		rows[0]["P"] != "108" || rows[0]["O"] != "1" || rows[1]["S"] != "2,Visitor,96,0,1" {
		t.Errorf("rows = %v", rows)
	}
	// Dunks by best game.
	if _, rows = rankingRows(t, guest, map[string]string{"CHAN": "9", "II": "2", "VI": "1", "START": "1", "RANGE": "20"}); len(rows) != 1 ||
		rows[0]["S"] != "2,Visitor,1,1,1" {
		t.Errorf("rows from the second place = %v", rows)
	}
	// A place of one's own, by name and by the sign the disc uses for an empty name.
	for _, find := range []string{"$", "Visitor"} {
		if _, rows = rankingRows(t, guest, map[string]string{"FIND": find, "RANGE": "1"}); len(rows) != 1 || rows[0]["R"] != "2" {
			t.Errorf("FIND %s = %v", find, rows)
		}
	}
	host.c.Close()
	signIn(t, addr, "third", "Bystander")
	_, rows = rankingRows(t, guest, map[string]string{"BUDDIES": "Visitor,Bystander,Nobody,hoster"})
	if len(rows) != 2 || rows[0]["N"] != "Hoster" || rows[1]["N"] != "Visitor" {
		t.Errorf("friends = %v", rows)
	}
}

func TestRankingRefusesWhatItDoesNotList(t *testing.T) {
	t.Parallel()
	c := signIn(t, startLobby(t), "host", "Hoster")
	for _, bad := range []map[string]string{
		{"CI": "1"}, {"CI": "-1"}, {"II": "7"}, {"VI": "2"}, {"VI": "x"}, {"CHAN": "5"}, {"CHAN": "10"}, {"SEQN": ""},
	} {
		f := map[string]string{"CHAN": "6", "CI": "0", "II": "0", "VI": "0", "SEQN": "1", "START": "0"}
		for k, v := range bad {
			f[k] = v
		}
		c.send("snap", f)
		if reply := until(c, "snap"); string(reply.Code[:]) != "fail" {
			t.Errorf("snap %v answered %q", bad, reply.Code)
		}
	}
	for _, ask := range []map[string]string{{"START": "-100"}, {"START": "500"}, {"START": "0", "RANGE": "0"}} {
		if _, rows := rankingRows(t, c, ask); len(rows) != 0 {
			t.Errorf("%v gave %v", ask, rows)
		}
	}
}

func TestOfflineProfileShowsRecord(t *testing.T) {
	t.Parallel()
	host, guest, report := playMatch(t, startLobby(t))
	host.send("rank", report)
	until(host, "rank")
	host.c.Close()
	const want = "0,1,6c,1,0,0,0,0,0,0,0,0,0,0,0,1f4"
	// The first replies may still come from the closing socket's player.
	if stat := strings.Join(profileSlots(t, guest, "hoster", "STAT"), ","); stat != want {
		t.Errorf("gpro STAT = %s", stat)
	}
	guest.send("user", map[string]string{"PERS": "hoster"})
	if f := until(guest, "user").Fields(); f["PERS"] != "Hoster" || f["STAT"] != want {
		t.Errorf("user = %v", f)
	}
}
