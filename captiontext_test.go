package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// sent runs snapshots through playerWords and returns what the encoder would be
// given, with a bar where the screen was replaced.
func sent(snapshots ...string) string {
	var p playerWords
	var out []string
	for _, s := range snapshots {
		ended, words, newScreen := p.update(s)
		out = append(out, ended...)
		if newScreen {
			out = append(out, "|")
		}
		out = append(out, words...)
	}
	return strings.Join(append(out, p.flush()...), " ")
}

func TestPlayerWords(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []string
		want string
	}{
		{"grows a character at a time", []string{"TH", "THE", "THE E", "THE EYES"}, "THE EYES"},
		{"top row scrolls away", []string{"ONE TWO\nTHREE", "ONE TWO\nTHREE FOUR", "THREE FOUR\nFIVE"}, "ONE TWO THREE FOUR FIVE"},
		{"held word is first after a scroll", []string{"ONE TWO\nTHR", "THREE"}, "ONE TWO THREE"},
		{"new screen", []string{"HELLO THERE", "GOOD NIGHT"}, "HELLO THERE | GOOD NIGHT"},
		{"new screen sharing one word", []string{"I SAW THE", "THE END"}, "I SAW THE | THE END"},
		{"cleared then repeated", []string{"YES", "", "YES"}, "YES | YES"},
		{"unfinished word corrected", []string{"A BIG DOF", "A BIG DOG"}, "A BIG DOG"},
		{"one sent word corrected in a long run", []string{"WE ALL KNOW THAT TOO", "WE ALL NEW THAT TOO MUCH"}, "WE ALL KNOW THAT TOO MUCH"},
	} {
		if got := sent(c.in...); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPlayerHasCaptions(t *testing.T) {
	now := time.Now()
	yes, no := true, false
	for _, c := range []struct {
		name  string
		track *bool
		last  time.Time
		want  bool
	}{
		{"nothing heard", nil, time.Time{}, false},
		{"recent caption", nil, now.Add(-time.Second), true},
		{"gone quiet", nil, now.Add(-playerCaptionLinger), false},
		{"track, long silence", &yes, now.Add(-time.Hour), true},
		{"no track", &no, now, false},
	} {
		if got := playerHasCaptions(c.track, now.Add(-time.Second), c.last, now); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestPlayerTakesTheEncoder(t *testing.T) {
	e := newTextEngine(captionConfig{}, "test")
	p := newPlayerCaptions("box", "test", e.enc)
	e.enc.setStyle(encoderStyle{popon: true, boxRows: 2, rows: ccRU3})

	spoke := 0
	p.speak(func() { spoke++ })
	p.read(strings.NewReader("--------- beginning of main\n{\"n\":1,\"t\":\"HELLO THERE\"}\n"))
	p.speak(func() { spoke++ })
	if spoke != 1 || !p.using || e.enc.popon || e.enc.backlog() == 0 {
		t.Fatalf("player did not take over: spoke=%d using=%v popon=%v", spoke, p.using, e.enc.popon)
	}

	p.lastCue = time.Now().Add(-playerCaptionLinger)
	p.speak(func() { spoke++ })
	if spoke != 2 || p.using || !e.enc.popon {
		t.Fatalf("speech did not get the encoder back: spoke=%d using=%v popon=%v", spoke, p.using, e.enc.popon)
	}
	p.stop()
}

func TestNoCaptionTrackUntilTheFirstCaption(t *testing.T) {
	// PAT naming a program table on PID 0x1000, then that table with one H.264
	// stream on PID 0x100.
	packet := func(pid int, section []byte) []byte {
		p := bytes.Repeat([]byte{0xFF}, tsPacketSize)
		copy(p, []byte{0x47, 0x40 | byte(pid>>8), byte(pid), 0x10, 0x00})
		crc := mpegCRC(section)
		copy(p[5:], append(section, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc)))
		return p
	}
	pat := packet(0, []byte{0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00, 0x00, 0x01, 0xF0, 0x00})
	pmt := packet(0x1000, []byte{0x02, 0xB0, 0x12, 0x00, 0x01, 0xC1, 0x00, 0x00, 0xE1, 0x00, 0xF0, 0x00, 0x1B, 0xE1, 0x00, 0xF0, 0x00})

	e := newTextEngine(captionConfig{}, "test")
	var out bytes.Buffer
	inj := newCaptionInjector(&out, e.enc, "test")
	inj.Write(pat)
	inj.Write(pmt)
	if !bytes.Equal(out.Bytes(), append(append([]byte(nil), pat...), pmt...)) {
		t.Fatal("stream changed before there was anything to say")
	}

	p := newPlayerCaptions("box", "test", e.enc)
	p.read(strings.NewReader("{\"track\":true}\n{\"t\":\"\"}\n"))
	if !e.enc.unheard.Load() {
		t.Fatal("woke without a caption")
	}
	inj.late = true // as a picture passing through would have left it
	p.read(strings.NewReader("{\"t\":\"HELLO\"}\n"))
	out.Reset()
	inj.Write(pmt)
	sec := psiSection(tsPayload(out.Bytes()))
	end := 3 + (int(sec[1]&0x0F)<<8 | int(sec[2]))
	if !bytes.Contains(sec[:end], captionDescriptor) {
		t.Fatal("caption service not announced after the first caption")
	}
	if got := sec[5] >> 1 & 0x1F; got != 1 {
		t.Fatalf("table version %d, want 1", got)
	}
	if mpegCRC(sec[:end]) != 0 {
		t.Fatal("bad table checksum")
	}
	p.stop()
}

func TestCaptionsTuner(t *testing.T) {
	all := captionConfig{}
	some := captionConfig{Tuners: []int{1}}
	if !captionsTuner(all, 0) || !captionsTuner(some, 1) {
		t.Error("a selected tuner was left out")
	}
	if captionsTuner(some, 0) {
		t.Error("an unselected tuner was captioned")
	}
}

// The environment variable sets the starting value only: a saved setting wins,
// and a file saved before the setting existed keeps the starting value.
func TestPlayerSettingAndEnvironment(t *testing.T) {
	t.Setenv("PLAYER_CAPTIONS", "true")
	for file, want := range map[string]bool{`{}`: true, `{"player":false}`: false} {
		cfg := defaultCaptionConfig()
		if err := json.Unmarshal([]byte(file), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Player != want {
			t.Errorf("%s: player = %v, want %v", file, cfg.Player, want)
		}
	}
}

func TestQuietPlayerBox(t *testing.T) {
	was := setPlayerLog
	defer func() { setPlayerLog = was; delete(playerOwners, "box") }()
	var got []string
	arrives := false
	setPlayerLog = func(_, level string) {
		got = append(got, level)
		if arrives {
			playerOwners["box"] = &playerCaptions{}
		}
	}

	quietPlayerBox("box")
	playerOwners["box"] = &playerCaptions{}
	quietPlayerBox("box")
	if strings.Join(got, " ") != "SUPPRESS" {
		t.Errorf("idle then owned box: %v", got)
	}

	got, arrives = nil, true
	delete(playerOwners, "box")
	quietPlayerBox("box")
	if strings.Join(got, " ") != "SUPPRESS VERBOSE" {
		t.Errorf("stream arriving during the switch off: %v", got)
	}
}

func TestOldPlayerVersion(t *testing.T) {
	for out, want := range map[string]string{
		"    versionCode=18 minSdk=25\n    versionName=5.2.17\n": "5.2.17",
		"    versionCode=19 minSdk=25\n    versionName=5.2.18\n": "",
		"    versionCode=20\n    versionName=5.3.0\n":            "",
		"    versionCode=7\n":                                    "build 7",
		"Unable to find package: com.fastchannels.player\n":      "",
		"": "",
	} {
		if got := oldPlayerVersion(out); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

// "|" is the pause that sends the held word before it is known to be finished.
func TestPlayerWordsAfterPause(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []string
		want string
	}{
		{"word grows after being sent", []string{"THE E", "|", "THE EYES ARE"}, "THE E EYES ARE"},
		{"one word grows after being sent", []string{"I", "|", "I'M HERE"}, "I I'M HERE"},
		{"punctuation added", []string{"HERE", "|", "HERE, NOW"}, "HERE NOW"},
		{"one-word row left alone by a scroll", []string{"ONE TWO\nTHREE", "|", "THREE", "THREE\nFOUR"}, "ONE TWO THREE FOUR"},
		{"one-word row kept over a scroll", []string{"ONE TWO\nTHREE", "|", "THREE\nFOUR FIVE"}, "ONE TWO THREE FOUR FIVE"},
	} {
		var w playerWords
		var out []string
		for _, s := range c.in {
			if s == "|" {
				out = append(out, w.flush()...)
				continue
			}
			ended, words, _ := w.update(s)
			out = append(append(out, ended...), words...)
		}
		out = append(out, w.flush()...)
		if got := strings.Join(out, " "); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// What the player last said about the track must not outlive the player saying
// it: the channel may have changed, or the log may be gone.
func TestPlayerTrackAnswerExpires(t *testing.T) {
	now := time.Now()
	yes := true
	if playerHasCaptions(&yes, now.Add(-playerTrackFresh), time.Time{}, now) {
		t.Error("an old answer still muted speech")
	}
	p := newPlayerCaptions("box", "test", nil)
	p.track, p.trackAt = &yes, now
	p.lost()
	if p.track != nil {
		t.Error("the answer outlived the log")
	}
}

// An unreachable box must not erase a warning already known.
func TestPlayerVersionNoAnswer(t *testing.T) {
	was := playerDumpsys
	defer func() { playerDumpsys = was; delete(playerVersions, "box") }()
	playerVersions["box"] = playerVersion{old: "5.2.17"}
	playerDumpsys = func(string) (string, error) { return "", errors.New("offline") }
	checkPlayerVersion("box", "test", 0)
	if v := playerVersions["box"]; v.old != "5.2.17" || !v.asked.IsZero() {
		t.Errorf("after no answer: %+v", v)
	}
}
