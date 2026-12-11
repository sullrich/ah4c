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
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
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
	playerRetry         = 3 * time.Second
)

// playerCaptionsDefault is the setting before anyone has saved one on the
// Closed Captions page.
func playerCaptionsDefault() bool {
	return strings.EqualFold(os.Getenv("PLAYER_CAPTIONS"), "TRUE")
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
		p.prev, p.rows, p.sent = nil, nil, 0
		return ended, nil, newScreen
	}
	if scrolled, ok := p.align(cur); ok {
		p.sent -= scrolled
	} else {
		ended = p.flush()
		newScreen = len(p.prev) > 0
		p.sent = 0
	}
	if last := len(cur) - 1; last > p.sent {
		words = cur[p.sent:last]
		p.sent = last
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
	p.sent = len(p.prev)
	return w
}

// align reports whether cur carries on from the last snapshot, and how many
// words have left the top of the screen since.
func (p *playerWords) align(cur []string) (int, bool) {
	if len(p.prev) == 0 {
		return 0, false
	}
	for s := 0; s <= p.sent; s++ {
		// A screen scrolls by whole rows.
		if (s == 0 || p.rows[s]) && p.continues(cur, s) {
			return s, true
		}
	}
	return 0, false
}

// continues reports whether cur is the last snapshot with s words gone from the
// top.
func (p *playerWords) continues(cur []string, s int) bool {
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
		// After a scroll, a single word in common is too easily chance.
		return kept >= 2 || held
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
	lastCue time.Time
	hold    *time.Timer
}

func newPlayerCaptions(tunerip, label string, enc *cea608) *playerCaptions {
	ctx, cancel := context.WithCancel(context.Background())
	return &playerCaptions{tunerip: tunerip, label: label, enc: enc, ctx: ctx, cancel: cancel}
}

// start begins following the box. It returns at once: this is called from the
// stream, which waits for nothing here.
func (p *playerCaptions) start() {
	p.once.Do(func() {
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
	for p.ctx.Err() == nil {
		// Set on every connection: a box that rebooted has forgotten it.
		err := p.adb("shell", "setprop", "log.tag."+playerCaptionTag, "VERBOSE").Run()
		if err == nil {
			err = p.readLog()
		}
		if p.ctx.Err() != nil {
			return
		}
		if err != nil {
			logger("[CC] %s lost the player's caption log: %v", p.label, err)
		}
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(playerRetry):
		}
		exec.CommandContext(p.ctx, "adb", "connect", p.tunerip).Run()
	}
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
		p.track = line.Track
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
	p.hold = time.AfterFunc(playerWordHold, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.using {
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
func playerHasCaptions(track *bool, lastCue, now time.Time) bool {
	if track != nil {
		return *track
	}
	return !lastCue.IsZero() && now.Sub(lastCue) < playerCaptionLinger
}

// speak runs write with speech captions in charge of the encoder, and does
// nothing while the player's captions are.
func (p *playerCaptions) speak(write func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if playerHasCaptions(p.track, p.lastCue, time.Now()) {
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
	go setPlayerLog(p.tunerip, "SUPPRESS")
}
