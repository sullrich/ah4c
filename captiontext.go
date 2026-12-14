package main

// Captions from the player itself.
//
// An HDMI encoder carries pixels and sound, so the captions a streaming app has
// never reach ah4c, and speech recognition rebuilds what was already there.
// FastChannels Player can write each caption it draws to Android's log, and
// ah4c already talks to every tuner over adb, so it reads them from there and
// feeds them to the same CEA-608 encoder the recognizer uses.
//
// Nothing is asked of the player until ah4c sets a log property on the box, and
// a box whose app never writes the tag simply keeps its speech captions.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	playerCaptionTag = "FCPlayer.CC"
	// playerWordHold is how long the last word of a caption waits to be
	// finished. Live captions grow a character at a time, so the word at the
	// end is not a word until another follows it or it stops growing.
	playerWordHold = 500 * time.Millisecond
	// playerCaptionLinger is how long speech captions stay quiet after the
	// player's last caption, when the player has not said whether the channel
	// has a caption track.
	playerCaptionLinger = 15 * time.Second
	// playerTrackFresh is how long the player's word on the caption track is
	// believed. It repeats it every five seconds, so silence means the answer
	// was about another channel or the player has gone.
	playerTrackFresh = 12 * time.Second
	playerRetry      = 3 * time.Second
	playerRetryMax   = time.Minute
)

// playerCaptionsDefault is the setting before anyone has saved one on the
// Closed Captions page.
func playerCaptionsDefault() bool {
	return strings.EqualFold(os.Getenv("PLAYER_CAPTIONS"), "TRUE")
}

// ---------------------------------------------------------------------------
// Player version
// ---------------------------------------------------------------------------

// A player older than this reports no captions, which looks the same as a
// channel without any. So the box is asked, and the page and log say so. It
// only informs: nothing is held back on the answer.
const (
	playerPackage        = "com.fastchannels.player"
	playerMinVersionCode = 19
	playerMinVersionName = "5.2.18"
	// playerVersionFresh is how long an answer from startup is believed.
	playerVersionFresh = 5 * time.Minute
	// playerVersionPage is the same for the page, where someone who has just
	// updated is waiting for the warning to go.
	playerVersionPage = 30 * time.Second
)

var (
	playerVersionCodeRE = regexp.MustCompile(`\bversionCode=(\d+)`)
	playerVersionNameRE = regexp.MustCompile(`\bversionName=(\S+)`)

	playerVersionsMu sync.Mutex
	playerVersions   = map[string]playerVersion{} // by tuner address
)

type playerVersion struct {
	asked time.Time
	old   string // the version installed, when it is too old
}

// oldPlayerVersion reads dumpsys package output and returns the installed
// version if it is too old. A box without the player, or output that cannot be
// read, is not reported.
func oldPlayerVersion(dumpsys string) string {
	m := playerVersionCodeRE.FindStringSubmatch(dumpsys)
	if m == nil {
		return ""
	}
	code, err := strconv.Atoi(m[1])
	if err != nil || code >= playerMinVersionCode {
		return ""
	}
	if n := playerVersionNameRE.FindStringSubmatch(dumpsys); n != nil {
		return n[1]
	}
	return "build " + m[1]
}

// playerDumpsys is a variable so that tests need no box.
var playerDumpsys = func(tunerip string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), adbTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "adb", "-s", tunerip, "shell", "dumpsys", "package", playerPackage).Output()
	return string(out), err
}

// checkPlayerVersion asks one box, unless it was asked within maxAge or a tune
// is still on its way to first video. It waits on adb, so it is only ever run
// on its own goroutine.
func checkPlayerVersion(tunerip, label string, maxAge time.Duration) {
	if tunesPending() {
		return
	}
	playerVersionsMu.Lock()
	v := playerVersions[tunerip]
	if time.Since(v.asked) < maxAge {
		playerVersionsMu.Unlock()
		return
	}
	said, before := v.old, v.asked
	v.asked = time.Now()
	playerVersions[tunerip] = v
	playerVersionsMu.Unlock()

	out, err := playerDumpsys(tunerip)
	old := oldPlayerVersion(out)

	playerVersionsMu.Lock()
	if err != nil {
		// No answer is not an answer: keep what was known and ask again.
		old, v.asked = said, before
	}
	v.old = old
	playerVersions[tunerip] = v
	playerVersionsMu.Unlock()
	if old != "" && old != said {
		logger("[CC] %s %s", label, oldPlayerText(old))
	}
}

func oldPlayerText(version string) string {
	return "FastChannels Player " + version + " is too old to report captions; " +
		playerMinVersionName + " or newer is needed"
}

// checkPlayerVersions refreshes every captioned tuner without waiting.
func checkPlayerVersions(cfg captionConfig, maxAge time.Duration) {
	for i, t := range tuners {
		if t.tunerip != "" && captionsTuner(cfg, i) {
			go checkPlayerVersion(t.tunerip, fmt.Sprintf("tuner%d", i), maxAge)
		}
	}
}

// playerWarnings is what the Closed Captions page shows: the answers already
// in hand, with a refresh started for next time.
func playerWarnings(cfg captionConfig) []string {
	warnings := []string{}
	if !cfg.Player {
		return warnings
	}
	checkPlayerVersions(cfg, playerVersionPage)
	playerVersionsMu.Lock()
	defer playerVersionsMu.Unlock()
	for i, t := range tuners {
		if old := playerVersions[t.tunerip].old; old != "" && captionsTuner(cfg, i) {
			warnings = append(warnings, fmt.Sprintf("Tuner %d: %s", i, oldPlayerText(old)))
		}
	}
	return warnings
}

// ---------------------------------------------------------------------------
// Snapshots into words
// ---------------------------------------------------------------------------

// playerWords turns snapshots of the text on screen into the words that are new.
//
// The player reports everything it is showing, every time it changes. The
// encoder takes words once, in order. Between the two is knowing which words of
// this snapshot have already been sent, after the top row has scrolled away.
type playerWords struct {
	prev []string     // the last snapshot, as words
	rows map[int]bool // which of those words start a row
	sent int          // how many of them have been handed on
	// flushed says the last word handed on went without anything after it,
	// so it may turn out to have been only part of a word.
	flushed bool
}

// update takes a snapshot and returns the words to send. ended holds what was
// left of the screen being replaced and newScreen says the line should break
// before words.
func (p *playerWords) update(text string) (ended, words []string, newScreen bool) {
	var cur []string
	rows := map[int]bool{}
	for _, row := range strings.Split(text, "\n") {
		rows[len(cur)] = true
		cur = append(cur, strings.Fields(row)...)
	}
	if len(cur) == 0 {
		ended = p.flush()
		newScreen = len(p.prev) > 0
		p.prev, p.rows, p.sent, p.flushed = nil, nil, 0, false
		return ended, nil, newScreen
	}
	if scrolled, ok := p.align(cur, rows); ok {
		p.sent -= scrolled
		// What went out cannot be edited, so a word that has since grown is
		// sent again whole.
		if i := p.sent - 1; p.flushed && i >= 0 && grew(p.prev[i+scrolled], cur[i]) {
			p.sent, p.flushed = i, false
		}
	} else {
		ended = p.flush()
		newScreen = len(p.prev) > 0
		p.sent, p.flushed = 0, false
	}
	if last := len(cur) - 1; last > p.sent {
		words = cur[p.sent:last]
		p.sent, p.flushed = last, false
	}
	p.prev, p.rows = cur, rows
	return ended, words, newScreen
}

// flush hands over the word being held, if there is one.
func (p *playerWords) flush() []string {
	if p.sent >= len(p.prev) {
		return nil
	}
	w := p.prev[p.sent:]
	p.sent, p.flushed = len(p.prev), true
	return w
}

// grew reports whether is adds letters or digits to was. Added punctuation is
// not worth saying a word twice for.
func grew(was, is string) bool {
	rest, ok := strings.CutPrefix(is, was)
	return ok && strings.IndexFunc(rest, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}) >= 0
}

// align reports whether cur carries on from the last snapshot, and how many
// words have left the top of the screen since.
func (p *playerWords) align(cur []string, rows map[int]bool) (int, bool) {
	if len(p.prev) == 0 {
		return 0, false
	}
	for s := 0; s <= p.sent; s++ {
		// A screen scrolls by whole rows.
		if (s == 0 || p.rows[s]) && p.continues(cur, rows, s) {
			return s, true
		}
	}
	return 0, false
}

// continues reports whether cur is the last snapshot with s words gone from the
// top.
func (p *playerWords) continues(cur []string, rows map[int]bool, s int) bool {
	kept := p.sent - s
	if kept > len(cur) {
		return false
	}
	wrong := 0
	for i := 0; i < kept; i++ {
		was, is := p.prev[s+i], cur[i]
		if was == is || (i == kept-1 && strings.HasPrefix(is, was)) {
			continue
		}
		wrong++
	}
	// One corrected word in a long run is a correction. In a short one it is a
	// different caption.
	if wrong > 1 || (wrong == 1 && kept < 4) {
		return false
	}
	held := p.sent < len(p.prev) && kept < len(cur) &&
		(strings.HasPrefix(cur[kept], p.prev[p.sent]) || strings.HasPrefix(p.prev[p.sent], cur[kept]))
	switch {
	case kept == 0:
		return held
	case s == 0:
		return true
	default:
		// After a scroll, a single word in common is too easily chance, unless
		// it is a whole row, already sent, now alone or with a row below it.
		wholeRow := kept == 1 && p.sent == len(p.prev) && (len(cur) == 1 || rows[1]) && cur[0] == p.prev[s]
		return kept >= 2 || held || wholeRow
	}
}

// ---------------------------------------------------------------------------
// Encoder
// ---------------------------------------------------------------------------

// encoderStyle is the part of the encoder's settings that differ between text
// arriving as it is recognized and text arriving as it is shown.
type encoderStyle struct {
	popon      bool
	boxRows    int
	rows       byte
	maxLag     float64
	minRollGap time.Duration
}

// setStyle changes how the encoder presents text, dropping what is queued and
// clearing the screen so nothing of the old style is left on it. It returns the
// style it replaced.
func (c *cea608) setStyle(s encoderStyle) encoderStyle {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := encoderStyle{c.popon, c.boxRows, c.rows, c.maxLag, c.minRollGap}
	c.popon, c.boxRows, c.rows, c.maxLag, c.minRollGap = s.popon, s.boxRows, s.rows, s.maxLag, s.minRollGap
	c.queue = c.queue[:0]
	c.held = c.held[:0]
	c.popDwells = c.popDwells[:0]
	c.popPending = 0
	c.started = false
	c.col = 0
	c.pendingBreak = false
	c.ctrl(ccEDM)
	return old
}

// breakLine ends the current row once there is something to put on the next.
func (c *cea608) breakLine() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started && c.col > 0 {
		c.pendingBreak = true
	}
}

// nextPMTVersion marks a rewritten program table as a new one. A demuxer that
// has already read the table ignores a change that arrives under the same
// version number. p is a packet built by addCaptionDescriptor.
func nextPMTVersion(p []byte) {
	sec := psiSection(tsPayload(p))
	if len(sec) < 8 {
		return
	}
	end := 3 + (int(sec[1]&0x0F)<<8 | int(sec[2]))
	if end > len(sec) || end < 8 {
		return
	}
	version := (sec[5]>>1 + 1) & 0x1F
	sec[5] = sec[5]&0xC1 | version<<1
	crc := mpegCRC(sec[:end-4])
	sec[end-4], sec[end-3], sec[end-2], sec[end-1] = byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc)
}

// playerStyle is roll-up with no metering: the app has already paced the words.
var playerStyle = encoderStyle{rows: ccRU3}

// ---------------------------------------------------------------------------
// Following the box
// ---------------------------------------------------------------------------

// playerLine is one line the player writes under playerCaptionTag.
type playerLine struct {
	// Text is everything on screen. A pointer so that an empty screen is told
	// apart from a line that says nothing about it.
	Text *string `json:"t"`
	// Track says whether the channel has a caption track at all.
	Track *bool `json:"track"`
}

// playerCaptions follows one box for the length of one stream.
type playerCaptions struct {
	tunerip string
	label   string
	enc     *cea608

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once

	mu      sync.Mutex
	words   playerWords
	using   bool         // the encoder is carrying the player's text
	speech  encoderStyle // what to put back for the recognizer
	track   *bool
	trackAt time.Time
	lastCue time.Time
	hold    *time.Timer
	holds   int // which hold is current; a replaced one does nothing
}

func newPlayerCaptions(tunerip, label string, enc *cea608) *playerCaptions {
	ctx, cancel := context.WithCancel(context.Background())
	return &playerCaptions{tunerip: tunerip, label: label, enc: enc, ctx: ctx, cancel: cancel}
}

// start begins following the box. It returns at once: this is called from the
// stream, which waits for nothing here.
func (p *playerCaptions) start() {
	p.once.Do(func() {
		if p.tunerip == "" {
			return
		}
		// Claimed here rather than in the goroutine, so a stream that closes at
		// once still finds the box to be its own.
		playerOwnersMu.Lock()
		playerOwners[p.tunerip] = p
		playerOwnersMu.Unlock()
		go p.follow()
	})
}

// playerOwners remembers which stream last asked each box to log, so a stream
// closing late does not switch off the one that replaced it.
var (
	playerOwnersMu sync.Mutex
	playerOwners   = map[string]*playerCaptions{}
)

// A box left logging also stops drawing its captions, and a stream that never
// got to stop() leaves it that way. So boxes are switched back when ah4c starts
// and when the setting is switched off.
func quietPlayerBoxes() {
	for _, t := range tuners {
		if t.tunerip != "" {
			go quietPlayerBox(t.tunerip)
		}
	}
}

// quietPlayerBox switches logging off on a box no stream is reading. The lock
// is not held over adb, which would make a tune wait on it, so a stream that
// arrived meanwhile has its setting put back.
func quietPlayerBox(tunerip string) {
	if playerOwned(tunerip) {
		return
	}
	setPlayerLog(tunerip, "SUPPRESS")
	if playerOwned(tunerip) {
		setPlayerLog(tunerip, "VERBOSE")
	}
}

func playerOwned(tunerip string) bool {
	playerOwnersMu.Lock()
	defer playerOwnersMu.Unlock()
	return playerOwners[tunerip] != nil
}

// setPlayerLog is a variable so that tests need no box.
var setPlayerLog = func(tunerip, level string) {
	ctx, cancel := context.WithTimeout(context.Background(), adbTimeout)
	defer cancel()
	exec.CommandContext(ctx, "adb", "-s", tunerip, "shell",
		"setprop", "log.tag."+playerCaptionTag, level).Run()
}

func (p *playerCaptions) adb(args ...string) *exec.Cmd {
	return exec.CommandContext(p.ctx, "adb", append([]string{"-s", p.tunerip}, args...)...)
}

func (p *playerCaptions) follow() {
	wait, said := playerRetry, false
	for p.ctx.Err() == nil {
		began := time.Now()
		// Set on every connection: a box that rebooted has forgotten it.
		err := p.adb("shell", "setprop", "log.tag."+playerCaptionTag, "VERBOSE").Run()
		if err == nil {
			err = p.readLog()
		}
		if p.ctx.Err() != nil {
			return
		}
		p.lost()
		// A log that held for a while was a good connection. A box that never
		// answers is retried ever less often and mentioned once.
		if time.Since(began) > playerRetryMax {
			wait, said = playerRetry, false
		}
		if err != nil && !said {
			logger("[CC] %s lost the player's caption log: %v", p.label, err)
			said = true
		}
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, playerRetryMax)
		exec.CommandContext(p.ctx, "adb", "connect", p.tunerip).Run()
	}
}

// lost forgets what the player said about the track: nothing more will be heard
// to correct it, and speech must not stay muted on its account.
func (p *playerCaptions) lost() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.track = nil
}

func (p *playerCaptions) readLog() error {
	// -T 1 starts at the end of the log: older captions belong to another tune.
	cmd := p.adb("logcat", "-v", "raw", "-T", "1", "-s", playerCaptionTag)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p.read(out)
	return cmd.Wait()
}

func (p *playerCaptions) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		var line playerLine
		if json.Unmarshal(sc.Bytes(), &line) == nil {
			p.handle(line)
		}
	}
}

func (p *playerCaptions) handle(line playerLine) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return
	}
	if line.Track != nil {
		p.track, p.trackAt = line.Track, time.Now()
	}
	if line.Text == nil {
		return
	}
	if *line.Text != "" {
		p.lastCue = time.Now()
		if !p.using {
			p.using = true
			p.speech = p.enc.setStyle(playerStyle)
			p.enc.unheard.Store(false)
			p.words = playerWords{}
			logger("[CC] %s captions are coming from the player", p.label)
		}
	}
	if !p.using {
		return
	}
	ended, words, newScreen := p.words.update(*line.Text)
	p.push(ended)
	if newScreen {
		p.enc.breakLine()
	}
	p.push(words)

	if p.hold != nil {
		p.hold.Stop()
	}
	p.holds++
	current := p.holds
	p.hold = time.AfterFunc(playerWordHold, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		// One already waiting for the lock cannot be stopped.
		if p.using && current == p.holds {
			p.push(p.words.flush())
		}
	})
}

// push sends words to the encoder. Callers hold the lock.
func (p *playerCaptions) push(words []string) {
	if len(words) > 0 {
		p.enc.pushText(strings.Join(words, " "), false)
	}
}

// playerHasCaptions decides whether speech text is to be discarded. What the
// player says about the channel's caption track is taken first. A player that
// says nothing is judged by how recently it sent a caption.
func playerHasCaptions(track *bool, trackAt, lastCue, now time.Time) bool {
	if track != nil && now.Sub(trackAt) < playerTrackFresh {
		return *track
	}
	return !lastCue.IsZero() && now.Sub(lastCue) < playerCaptionLinger
}

// speak runs write with speech captions in charge of the encoder, and does
// nothing while the player's captions are.
func (p *playerCaptions) speak(write func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if playerHasCaptions(p.track, p.trackAt, p.lastCue, time.Now()) {
		return
	}
	if p.using {
		p.using = false
		p.enc.setStyle(p.speech)
		logger("[CC] %s the player has no captions, back to speech", p.label)
	}
	write()
}

// stop ends the following and, unless a newer stream has taken the box over,
// tells the player to stop logging.
func (p *playerCaptions) stop() {
	p.cancel()
	p.mu.Lock()
	if p.hold != nil {
		p.hold.Stop()
	}
	p.mu.Unlock()

	playerOwnersMu.Lock()
	defer playerOwnersMu.Unlock()
	if playerOwners[p.tunerip] != p {
		return
	}
	delete(playerOwners, p.tunerip)
	// Not a plain switch off: a newer stream may claim the box before the
	// command lands, and this puts its setting back.
	go quietPlayerBox(p.tunerip)
}
