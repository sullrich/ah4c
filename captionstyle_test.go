package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

type shot struct {
	at   float64
	text string
}

// play608 feeds a player's snapshots to the encoder and decodes what it sends,
// returning what a viewer sees each time the screen changes, and the style
// switches. It keeps only what these captions use: 15 rows, two memories.
func play608(t *testing.T, in []shot, tail float64) (seen, switches []shot) {
	t.Helper()
	e := newTextEngine(captionConfig{}, "test")
	e.enc.setPictureRate(cc608NominalRate)
	p := newPlayerCaptions("box", "test", e.enc)
	defer p.stop()
	tick := 1 / float64(cc608NominalRate)
	var front, back [16]string
	var last [2]byte
	popon, row, roll, shown := false, 15, false, ""
	end := in[len(in)-1].at + tail
	for now := 0.0; now < end; now += tick {
		for len(in) > 0 && in[0].at <= now {
			text := in[0].text
			p.handle(playerLine{Text: &text})
			if p.pacing.roll != roll {
				roll = p.pacing.roll
				switches = append(switches, shot{now, map[bool]string{true: "roll-up", false: "pop-on"}[roll]})
			}
			in = in[1:]
		}
		e.enc.advanceStream(time.Duration(tick * float64(time.Second)))
		pair := e.enc.next()
		a, b := pair[0]&0x7F, pair[1]&0x7F
		if a >= 0x10 && a < 0x18 {
			if pair == last {
				last = [2]byte{}
				continue
			}
		}
		last = pair
		mem := &front
		if popon {
			mem = &back
		}
		switch {
		case a == ccCtrlCC1 && b < 0x40:
			switch b {
			case ccRCL:
				popon = true
			case ccENM:
				back = [16]string{}
			case ccEDM:
				front = [16]string{}
			case ccEOC:
				front, back, popon = back, front, true
			case ccRU3:
				if popon {
					front, back = [16]string{}, [16]string{}
				}
				popon, row = false, 15
			case ccCR:
				front[13], front[14], front[15] = front[14], front[15], ""
			}
		case a == ccTabCC1:
		case a == ccSpecialCC1 && b >= 0x30 && b < 0x40:
			for r, code := range cc608Special {
				if code == b {
					mem[row] += string(r)
				}
			}
		case (a == 0x12 || a == 0x13) && b >= 0x20 && b < 0x40:
			for r, code := range cc608Extended {
				if code == [2]byte{a, b} {
					was := []rune(mem[row])
					mem[row] = string(was[:len(was)-1]) + string(r)
				}
			}
		case a >= 0x10 && a < 0x18 && b >= 0x40:
			for r := range ccPACRow {
				if ccPACRow[r] == a && ccPACBase[r]&0x60 == b&0x60 {
					row = r + 1
				}
			}
		default:
			for _, ch := range []byte{a, b} {
				if ch >= 0x20 {
					r := rune(ch)
					for native, code := range cc608Native {
						if code == ch {
							r = native
						}
					}
					mem[row] += string(r)
					if len([]rune(mem[row])) > 32 {
						t.Fatalf("row too wide: %q", mem[row])
					}
				}
			}
		}
		var rows []string
		for _, r := range front {
			if r != "" {
				rows = append(rows, r)
			}
		}
		if now := strings.Join(rows, "\n"); now != shown {
			shown = now
			seen = append(seen, shot{end, now})
			seen[len(seen)-1].at = clock(e.enc)
		}
	}
	return seen, switches
}

func clock(c *cea608) float64 { return float64(c.streamTime) / float64(time.Second) }

func texts(s []shot) []string {
	var out []string
	for _, x := range s {
		if x.text != "" {
			out = append(out, x.text)
		}
	}
	return out
}

func TestPreparedCaptionsPopOn(t *testing.T) {
	in := []shot{
		{1, "Best friends make\nthe best rivals."}, {3.4, ""},
		{4, "- Who's there?\n- No one."}, {6, "Then who said that?"}, {7, ""},
		{9, "No."}, {9.1, ""}, // gone before it could load
	}
	seen, switches := play608(t, in, 5)
	want := []string{in[0].text, in[2].text, in[3].text, in[5].text}
	if got := texts(seen); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("saw %q, want %q", got, want)
	}
	if len(switches) != 0 {
		t.Errorf("changed style: %v", switches)
	}
	if last := seen[len(seen)-1]; last.text != "" || last.at-seen[len(seen)-2].at < 0.9 {
		t.Errorf("brief caption not held, or never cleared: %v", seen[len(seen)-2:])
	}
}

func TestStyleFollowsTheCaptions(t *testing.T) {
	var in []shot
	say := "LIVE CAPTIONS ARE TYPED AS THEY ARE HEARD"
	for i := 2; i <= len(say); i++ {
		in = append(in, shot{1 + float64(i)/15, say[:i]})
	}
	for i, s := range []string{"Now a movie.", "It has whole captions.", "They replace each other.", "Like this one."} {
		in = append(in, shot{6 + float64(i)*2, s})
	}
	seen, switches := play608(t, in, 4)
	if len(switches) != 2 || switches[0].text != "roll-up" || switches[1].text != "pop-on" {
		t.Fatalf("switches %v", switches)
	}
	if switches[1].at > 10.1 {
		t.Errorf("back to pop-on only at %.1fs", switches[1].at)
	}
	all := strings.ReplaceAll(strings.Join(texts(seen), "|"), "\n", " ")
	for _, s := range []string{"TYPED AS THEY ARE HEARD", "They replace each other.", "Like this one."} {
		if !strings.Contains(all, s) {
			t.Errorf("%q never shown in %q", s, all)
		}
	}
}

func TestLiveCaptionsClearWithTheChannel(t *testing.T) {
	typed := func(at float64, say string) (in []shot) {
		for i := 1; i <= len(say); i++ {
			in = append(in, shot{at + float64(i)/20, say[:i]})
		}
		return in
	}
	in := typed(1, "THAT IS ALL FOR TONIGHT.") // done at 2.2
	in = append(in, shot{2.3, ""})             // before the last word was let go
	in = append(in, typed(8, "GOOD MORNING.")...)
	in = append(in, shot{11, ""})
	in = append(in, typed(11.05, "BACK AT ONCE.")...)
	in = append(in, shot{14, ""}) // the last word is let go by this, not by the wall clock
	seen, _ := play608(t, in, 3)
	blank, full := 0.0, 0.0
	for _, s := range seen {
		if strings.HasSuffix(s.text, "TONIGHT.") && full == 0 {
			full = s.at
		}
		if s.text == "" && blank == 0 {
			blank = s.at
		}
	}
	if full == 0 || blank < full+0.9 || blank > 4 {
		t.Errorf("last word up at %.2f, cleared at %.2f", full, blank)
	}
	all := fmt.Sprintf("%q", texts(seen))
	if strings.Contains(all, "TONIGHT.\\nGOOD") || !strings.Contains(all, `"GOOD MORNING."`) || !strings.Contains(all, `"GOOD MORNING.\nBACK AT ONCE."`) {
		t.Errorf("saw %s", all)
	}
}

func TestLongRowIsWrapped(t *testing.T) {
	say := "This one row of a web caption is a good deal wider than thirty-two columns."
	seen, _ := play608(t, []shot{{1, say}}, 4)
	if got := texts(seen); len(got) != 1 || strings.ReplaceAll(got[0], "\n", " ") != say {
		t.Errorf("saw %q", got)
	}
}

// TestCaptionTrace replays recorded snapshots, one JSON object a line with a
// time and the text, and prints what a viewer would see. For looking at, so it
// only runs when CAPTION_TRACE names a file.
func TestCaptionTrace(t *testing.T) {
	name := os.Getenv("CAPTION_TRACE")
	if name == "" {
		t.Skip("CAPTION_TRACE not set")
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var in []shot
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var l struct {
			Cue  float64
			Text *string
		}
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.Text != nil {
			in = append(in, shot{l.Cue, *l.Text})
		}
	}
	base := in[0].at - 1
	for i := range in {
		in[i].at -= base
	}
	seen, switches := play608(t, in, 5)
	for _, s := range switches {
		fmt.Printf("SWITCH %.2f %s\n", s.at, s.text)
	}
	for _, s := range seen {
		fmt.Printf("SEEN %.2f %q\n", s.at, s.text)
	}
}

// Captions with hardly a gap between them load behind one another, so the lag
// stays at one load and does not add up.
func TestPopOnLagDoesNotGrow(t *testing.T) {
	var in []shot
	for i := 0; i < 20; i++ {
		at := 1 + float64(i)*1.5
		in = append(in, shot{at, fmt.Sprintf("Caption %c is of a common\nlength for a film.", 'A'+i)}, shot{at + 1.45, ""})
	}
	seen, _ := play608(t, in, 4)
	up := map[string]float64{}
	for _, s := range seen {
		up[s.text] = s.at
	}
	for i := 0; i < len(in); i += 2 {
		at, ok := up[in[i].text]
		if !ok || at-in[i].at > 1.5 {
			t.Errorf("%q due %.2f, up %.2f (shown %v)", in[i].text, in[i].at, at, ok)
		}
	}
}

// everyCharacter is a screen for each few characters with a code of their own.
func everyCharacter() []string {
	return []string{
		"[♪♪♪]\n♪ Toyland, joyland ♪", "¿Qué pasa? ¡Mañana! f***", "72°, £5, 25¢, ½ cup",
		"®™©℠ • ¥ «» ÷", "àèâêîôû áéíóúçñÑ", "ÁÉÓÚÜüÀÂÇÈÊËëÎÏï", "ÔÙùÛÃãÍÌìÒòÕõ", "ÄäÖößÅåØø {}\\^_|~",
	}
}

func TestSpecialCharacters(t *testing.T) {
	var in []shot
	for i, s := range everyCharacter() {
		in = append(in, shot{1 + 4*float64(i), s})
	}
	seen, _ := play608(t, in, 5)
	if got := texts(seen); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", everyCharacter()) {
		t.Errorf("saw  %q\nwant %q", got, everyCharacter())
	}
	for in, want := range map[string]string{
		"♫ Wait… ♬": "♪ Wait... ♪", "\u200eOne\u200b": "One", "€5 ‘so’ — “it”": "EUR5 'so' - \"it\"",
		"an accent in the last column, é.": "an accent in the last column, é.",
		"an accent in the last columns, É": "an accent in the last columns, E",
	} {
		seen, _ := play608(t, []shot{{1, in}}, 4)
		if got := texts(seen); len(got) != 1 || got[0] != want {
			t.Errorf("%q: saw %q, want %q", in, got, want)
		}
	}
}

// The meter must not come between the copies of a code, or it shows twice.
func TestCodesAreNotPartedByTheMeter(t *testing.T) {
	c := newCEA608("rollup3", false, 4, 120, ccLagFallback)
	c.setPictureRate(cc608NominalRate)
	c.pushText(strings.Repeat("la ♪♪ É ", 12), true)
	var sent [][2]byte
	for i := 0; i < 3000; i++ {
		c.advanceStream(time.Second / 30)
		sent = append(sent, c.next())
	}
	for i := 0; i < len(sent); i++ {
		if b := sent[i][0] & 0x7F; b >= 0x10 && b < 0x20 {
			if i+1 == len(sent) || sent[i+1] != sent[i] {
				t.Fatalf("pair %d %x went out without its repeat", i, sent[i])
			}
			i++
		}
	}
}

// TestWriteSCC writes the characters as a caption file, for checking with
// another decoder. It only runs when CAPTION_SCC names the file to write.
func TestWriteSCC(t *testing.T) {
	name := os.Getenv("CAPTION_SCC")
	if name == "" {
		t.Skip("CAPTION_SCC not set")
	}
	out := "Scenarist_SCC V1.0\n"
	for i, text := range everyCharacter() {
		e := newTextEngine(captionConfig{}, "test")
		e.enc.setStyle(playerStyle)
		e.enc.showScreen(text, false)
		out += fmt.Sprintf("\n00:00:%02d:00\t", 2+i*5)
		for _, p := range e.enc.queue {
			out += fmt.Sprintf("%02x%02x ", p[0], p[1])
		}
		out += "\n"
	}
	if err := os.WriteFile(name, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}
