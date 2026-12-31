// Package link drives one configured link: both directions of rounds between
// this store and a far one, when to run each, the stored state, control
// requests, and what to tell a person.
//
// A link holds its identity lock for as long as it runs, so no second process
// drives it. Its two directions run concurrently; every change to the stored
// state happens under the link's mutex and is saved at once.
package link

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/iMUngHee/switchboard/internal/config"
	"github.com/iMUngHee/switchboard/internal/pagercli"
	"github.com/iMUngHee/switchboard/internal/round"
	"github.com/iMUngHee/switchboard/internal/state"
	"github.com/iMUngHee/switchboard/internal/transport"
)

const (
	// DefaultGrace is how long in-flight rounds may finish once shutdown
	// begins, so relay in still wakes its recipients.
	DefaultGrace = 10 * time.Second
	// controlEvery is how often a running link looks for control requests.
	controlEvery = time.Second
	// maxSleep bounds one timer, so a wait re-reads the wall clock after a
	// machine sleeps instead of trusting a timer that slept with it.
	maxSleep = 15 * time.Second
	// stateFailures is how many state writes in a row may fail before the
	// link counts as degraded.
	stateFailures = 3
)

// Options configures a link.
type Options struct {
	Name     string // this store's peer name for the far store
	Config   config.Link
	Pager    config.Pager
	StateDir string
	Engine   round.Engine  // a template: each direction gets a copy with its own Save
	Sem      chan struct{} // shared by every link to bound concurrent rounds; nil means no bound
	Notifier Notifier      // nil tells no one
	Log      *slog.Logger  // nil discards
	Grace    time.Duration // zero means DefaultGrace
	SSH      string        // the ssh client; found on PATH when empty
}

// Link is an open, locked link.
type Link struct {
	opt  Options
	key  string
	lock *state.Lock

	mu           sync.Mutex
	st           state.Link
	dirs         [2]*direction
	awake        time.Time // when this process started, or the machine last woke
	notified     Health
	noteSeq      uint64 // counts health changes, so they are told in order
	saveFailures int
	wake         [2]chan struct{}

	notifyMu sync.Mutex
	sentSeq  uint64

	// controlPaths asks ssh where a master for the way to the far side
	// listens (see watchLogin); nil when the far side is not reached with
	// ssh, or with no connection sharing. resumedFor is the masters' sockets
	// the link resumed for; l.mu guards it.
	controlPaths func(ctx context.Context) []string
	// gate holds the link's ssh until a master listens (gate.go); nil
	// unless wait_for_master is set.
	gate       *masterGate
	resumedFor []os.FileInfo
	resumes    uint64 // how many resumes this process made, which tells one stop from the next

	// Seams for tests.
	now      func() time.Time
	jitter   func(time.Duration) time.Duration
	runRound func(ctx context.Context, e *round.Engine, d round.Direction, in round.Input) round.Outcome
	runWait  func(ctx context.Context, d *direction) waitAnswer // nil: never wait for mail, only poll
	// tick is how often a pause (sleep or a wait for mail) looks at the
	// clock and the link's stop mark; zero means maxSleep.
	tick time.Duration
	// waitFor is what relay wait is asked to wait; zero means WaitTimeout.
	waitFor time.Duration
	// loginEvery is how often watchLogin looks; zero means LoginWatch.
	loginEvery time.Duration
}

// waitAnswer is what one relay wait came to.
type waitAnswer int

const (
	waitFailed  waitAnswer = iota // no usable answer: poll once
	waitReady                     // mail is waiting on the From side
	waitTimeout                   // none came within WaitTimeout
	waitMissing                   // exit 2: that pager has no relay wait, or refuses the peer
)

// ErrDriven means another switchboard process already drives the link.
var ErrDriven = errors.New("another switchboard process already drives this link")

// Open finds this store's id, takes the link's identity lock and loads its
// state.
func Open(ctx context.Context, opt Options) (*Link, error) {
	if opt.Grace <= 0 {
		opt.Grace = DefaultGrace
	}
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	local := transport.LocalEndpoint{Pager: opt.Pager.Path, DB: opt.Pager.DB}
	far, err := FarEndpoint(opt.Config, opt.SSH)
	if err != nil {
		return nil, fmt.Errorf("link %s: %w", opt.Name, err)
	}
	gate, err := newMasterGate(far, opt.Config)
	if err != nil {
		return nil, fmt.Errorf("link %s: %w", opt.Name, err)
	}
	id, err := relayID(ctx, opt.Engine.Runner, local)
	if err != nil {
		return nil, fmt.Errorf("link %s: this store: %w", opt.Name, err)
	}
	if err := os.MkdirAll(opt.StateDir, 0o700); err != nil {
		return nil, err
	}
	key := state.Key(id, opt.Name)
	lock, err := state.TryLock(opt.StateDir, key)
	if errors.Is(err, state.ErrLocked) {
		return nil, fmt.Errorf("link %s: %w", opt.Name, ErrDriven)
	}
	if err != nil {
		return nil, err
	}
	st, err := state.Load(opt.StateDir, key)
	if err != nil {
		lock.Close()
		return nil, err
	}
	st.LastLocalStore = id
	// What a process before this one was doing about relay wait is not what
	// this one does: a stored wait is a crash's leftover, and a restart,
	// usually after an upgrade, asks a side without relay wait again at once.
	// status reads the file, so what is cleared is saved at once below, not
	// left there until a backoff and a round have passed.
	stale := false
	for _, d := range []*state.Direction{&st.Outbound, &st.Inbound} {
		stale = stale || !d.WaitingSince.IsZero() || !d.NoWaitUntil.IsZero() || !d.MasterWaitSince.IsZero()
		d.WaitingSince, d.NoWaitUntil, d.MasterWaitSince = time.Time{}, time.Time{}, time.Time{}
	}

	l := &Link{opt: opt, key: key, lock: lock, st: st, notified: Healthy,
		now: wallClock, jitter: spread, runRound: func(ctx context.Context, e *round.Engine, d round.Direction, in round.Input) round.Outcome {
			return e.Run(ctx, d, in)
		}}
	l.runWait = l.relayWait
	l.gate = gate
	if s, ok := far.(transport.SSHEndpoint); ok && !s.Windows {
		l.controlPaths = func(ctx context.Context) []string { p, _ := sshControlPaths(ctx, s, masterCheck); return p }
	}
	l.awake = l.now()
	cfg := opt.Config
	l.dirs[0] = &direction{name: "outbound", poll: cfg.PollOutbound, st: &l.st.Outbound,
		round: round.Direction{Link: opt.Name, Name: "outbound", From: round.Side{Endpoint: local, Peer: cfg.Peer}, To: round.Side{Endpoint: far, Peer: cfg.RemotePeer}}}
	l.dirs[1] = &direction{name: "inbound", poll: cfg.PollInbound, st: &l.st.Inbound,
		round: round.Direction{Link: opt.Name, Name: "inbound", From: round.Side{Endpoint: far, Peer: cfg.RemotePeer}, To: round.Side{Endpoint: local, Peer: cfg.Peer}}}
	for i := range l.wake {
		l.wake[i] = make(chan struct{}, 1)
	}
	if stale {
		l.mu.Lock()
		l.save()
		l.mu.Unlock()
	}
	return l, nil
}

// Key is the link's identity key.
func (l *Link) Key() string { return l.key }

// Close releases the identity lock.
func (l *Link) Close() error { return l.lock.Close() }

// Run drives the link until ctx ends. Rounds already running then get
// Options.Grace to finish before they are stopped.
func (l *Link) Run(ctx context.Context) {
	roundCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(l.opt.Grace, cancel) })
	defer stop()

	var wg sync.WaitGroup
	for i, d := range l.dirs {
		wg.Go(func() { l.loop(ctx, roundCtx, i, d) })
	}
	wg.Go(func() { l.watchLogin(ctx) })
	l.control(ctx)
	wg.Wait()
}

// Once runs one round in each direction now, in this process, and returns
// their outcomes: what `switchboard once` does when no daemon holds the link.
// It must not be called while Run runs.
func (l *Link) Once(ctx context.Context) [2]round.Outcome {
	var out [2]round.Outcome
	var wg sync.WaitGroup
	for i, d := range l.dirs {
		wg.Go(func() { _, out[i] = l.step(ctx, d) })
	}
	wg.Wait()
	return out
}

func (l *Link) loop(ctx, roundCtx context.Context, i int, d *direction) {
	l.mu.Lock()
	wait := d.firstWait(l.now())
	l.mu.Unlock()
	for l.pause(ctx, i, d, wait) {
		wait, _ = l.turn(ctx, roundCtx, d)
		if ctx.Err() != nil {
			return
		}
	}
}

// pause waits before d's next round: for mail, through relay wait, when the
// last round left nothing to carry; otherwise for wait (see sleep). It
// reports false when ctx ended.
func (l *Link) pause(ctx context.Context, i int, d *direction, wait time.Duration) bool {
	if !l.mayWait(d) {
		return l.sleep(ctx, i, wait)
	}
	return l.await(ctx, i, d)
}

// mayWait says whether d's next pause waits for mail: the last round left
// nothing to carry (see direction.after), the link is not stopped, and the
// From side is not known to lack relay wait.
func (l *Link) mayWait(d *direction) bool {
	if l.runWait == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return d.settled && !l.st.NeedsHuman && !d.held() && !l.now().Before(d.st.NoWaitUntil)
}

// await runs relay wait on the side d's mail comes from and returns when it
// answers, so the next round runs as soon as mail is waiting. Like sleep it
// ends on a wake-up (resume, a once request) and notices the machine
// sleeping, after which it runs a round at once: the wait was cut off with
// the network. A wait holds no round slot and does not get the grace rounds
// get at shutdown. It is always ended and reaped before await returns.
func (l *Link) await(ctx context.Context, i int, d *direction) bool {
	// Inbound, relay wait runs on the far side, through ssh: without a
	// master it is not started, and the round that follows holds instead.
	if l.gate != nil && d == l.dirs[1] {
		_, _, up := l.master(ctx)
		if ctx.Err() != nil {
			return false
		}
		if !up || l.stopped() {
			return true
		}
	}
	// Saved, so status can say the direction is waiting and since when. The
	// round that follows clears it in its own save. A mark that the From side
	// has no relay wait has run out by now (see mayWait): it goes, so status
	// never shows it once relay wait is asked again.
	l.mu.Lock()
	d.st.WaitingSince = l.now()
	d.st.NoWaitUntil = time.Time{}
	l.save()
	l.mu.Unlock()
	wctx, cancel := context.WithCancel(ctx)
	answer := make(chan waitAnswer, 1)
	started, wallStarted := time.Now(), l.now()
	go func() { answer <- l.runWait(wctx, d) }()
	end := func() { cancel(); <-answer }
	every := l.every()
	for {
		expect := l.now().Add(every)
		t := time.NewTimer(every)
		select {
		case a := <-answer:
			t.Stop()
			cancel()
			// A timeout long before the time asked for breaks wait's
			// contract, and taken as an answer it would run a round and
			// a wait back to back, without end. Both clocks must say so:
			// the monotonic one stops while the machine sleeps, and the
			// wall clock can be set back.
			half := l.waitTimeout() / 2
			if a == waitTimeout && time.Since(started) < half && l.now().Sub(wallStarted) < half {
				a = waitFailed
			}
			return l.answered(ctx, i, d, a)
		case <-t.C:
			if now := l.now(); now.Sub(expect) > time.Minute {
				l.mu.Lock()
				l.awake = now
				l.mu.Unlock()
				end()
				return true
			}
			if l.stopped() {
				end()
				return l.sleep(ctx, i, d.poll)
			}
		case <-l.wake[i]:
			t.Stop()
			end()
			return true
		case <-ctx.Done():
			t.Stop()
			end()
			return false
		}
	}
}

// answered acts on what relay wait said: a round now on "ready" and on
// "timeout", which is the safety poll; otherwise back off from a short retry to
// the ordinary poll interval. A side without relay wait is polled for WaitRetry before it is
// asked again.
func (l *Link) answered(ctx context.Context, i int, d *direction, a waitAnswer) bool {
	if a != waitFailed {
		d.failedWaits = 0
	}
	switch a {
	case waitReady:
		l.mu.Lock()
		d.woke = true
		l.mu.Unlock()
		return true
	case waitTimeout:
		return true
	}
	// A poll sleep comes first, so the wait is over now rather than at the
	// next round: status must not show it waiting through the sleep.
	l.mu.Lock()
	d.st.WaitingSince = time.Time{}
	if a == waitMissing {
		d.st.NoWaitUntil = l.now().Add(WaitRetry)
	}
	l.save()
	l.mu.Unlock()
	if a == waitMissing {
		l.opt.Log.Info("relay wait unavailable, polling", "link", l.opt.Name, "direction", d.name, "retry_in", WaitRetry.String())
	} else {
		// A wait that failed with the master gone: the round that follows
		// holds at once, rather than after a poll.
		if l.gate != nil && d == l.dirs[1] {
			if _, _, up := l.master(ctx); !up {
				return ctx.Err() == nil
			}
		}
		d.failedWaits++
		delay := backoff(250*time.Millisecond, d.failedWaits, d.poll)
		l.opt.Log.Debug("relay wait failed, polling once", "link", l.opt.Name, "direction", d.name, "retry_in", delay)
		return l.sleep(ctx, i, delay)
	}
	return l.sleep(ctx, i, d.poll)
}

// every is how often a pause looks at the clock: tick, or maxSleep.
func (l *Link) every() time.Duration {
	if l.tick > 0 {
		return l.tick
	}
	return maxSleep
}

// relayWait runs relay wait on d's From side for WaitTimeout.
func (l *Link) relayWait(ctx context.Context, d *direction) waitAnswer {
	r := pagercli.Runner{Timeout: l.waitTimeout() + waitSlack, StdoutCap: 1 << 10}
	out, err := r.Hold(ctx, d.round.From.Endpoint, "relay", "wait", "--peer", d.round.From.Peer, "--timeout", l.waitTimeout().String())
	return readWait(out, err)
}

func (l *Link) waitTimeout() time.Duration {
	if l.waitFor > 0 {
		return l.waitFor
	}
	return WaitTimeout
}

// readWait reads relay wait's answer: exactly one line, "ready" or
// "timeout", from a clean exit.
func readWait(out pagercli.Output, err error) waitAnswer {
	res := out.Result
	switch {
	case err != nil || !res.Started || res.TimedOut || out.Over:
		return waitFailed
	case res.ExitCode == 2:
		return waitMissing
	case res.ExitCode != 0:
		return waitFailed
	}
	switch strings.TrimSuffix(strings.TrimSuffix(string(out.Stdout), "\n"), "\r") {
	case "ready":
		return waitReady
	case "timeout":
		return waitTimeout
	}
	return waitFailed
}

// sleep waits for wait to pass on the wall clock, for a wake-up, or for ctx.
// A stopped link sleeps until woken. It reports false when ctx ended.
//
// The wait ends at whichever comes first of two deadlines. One is on the wall
// clock, read without its monotonic reading: that reading stops while the
// machine sleeps, and a wait measured by it alone would ignore the night. The
// other is monotonic, so a wall clock set back cannot stretch the wait.
func (l *Link) sleep(ctx context.Context, i int, wait time.Duration) bool {
	target := l.now().Add(wait)
	deadline := time.Now().Add(wait) // monotonic: a clock set back cannot stretch it
	for {
		rem := min(target.Sub(l.now()), time.Until(deadline))
		if l.stopped() {
			rem = maxSleep
		} else if rem <= 0 {
			return true
		}
		step := min(rem, l.every())
		expect := l.now().Add(step)
		t := time.NewTimer(step)
		select {
		case <-t.C:
			// A timer that fired far later than set slept with the machine.
			// A long wait for an unreachable far side ends then: a laptop
			// that wakes has usually just found its network again.
			if now := l.now(); now.Sub(expect) > time.Minute {
				l.mu.Lock()
				l.awake = now
				probing := l.dirs[i] != nil && l.dirs[i].probing
				l.mu.Unlock()
				if probing {
					return true
				}
			}
		case <-l.wake[i]:
			t.Stop()
			return true
		case <-ctx.Done():
			t.Stop()
			return false
		}
	}
}

// step runs one round in direction d, records it, and returns how long to
// wait before the next. The second result is the outcome.
func (l *Link) step(ctx context.Context, d *direction) (time.Duration, round.Outcome) {
	return l.turn(ctx, ctx, d)
}

// turn is step for a running link: once stop ends no round starts, but one
// already running keeps roundCtx.
func (l *Link) turn(stop, roundCtx context.Context, d *direction) (time.Duration, round.Outcome) {
	if l.stopped() {
		return 0, round.Outcome{Class: round.NeedsHuman}
	}
	if stop.Err() != nil {
		return 0, round.Outcome{Class: round.Stopped}
	}
	var path string
	if l.gate != nil {
		// The master is looked for before taking a round slot, so a slow
		// ssh -G or socket holds up no other link; inside the slot only the
		// one found is looked at again.
		p, _, up := l.master(stop)
		switch {
		case stop.Err() != nil:
			return 0, round.Outcome{Class: round.Stopped}
		case !up:
			return l.hold(d)
		}
		path = p
	}
	if l.opt.Sem != nil {
		select {
		case l.opt.Sem <- struct{}{}:
			defer func() { <-l.opt.Sem }()
		case <-stop.Done():
			return 0, round.Outcome{Class: round.Stopped}
		}
		if stop.Err() != nil { // both were ready, and select chose at random
			return 0, round.Outcome{Class: round.Stopped}
		}
	}
	if l.gate != nil {
		m, up := l.stillUp(stop, path)
		switch {
		case stop.Err() != nil:
			return 0, round.Outcome{Class: round.Stopped}
		case l.stopped(): // the other direction stopped the link meanwhile
			return 0, round.Outcome{Class: round.NeedsHuman}
		case !up:
			// Gone, or its answer expired, while the slot was awaited: look
			// again at once, outside the slot.
			return 0, round.Outcome{Class: round.Idle, Code: CodeNoMaster}
		}
		l.admit(d, m)
	}
	ctx := roundCtx
	l.mu.Lock()
	in := round.Input{Pending: d.st.PendingAck, Limit: d.limit, PrevCode: d.st.Code}
	l.mu.Unlock()

	e := l.opt.Engine
	e.Save = func(p []string) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		d.st.PendingAck = p
		return l.save()
	}
	// A wake-up already waiting asked for a round, and this one answers it:
	// left behind, it would end the pause after this round at once, ahead of
	// the not-before the round returns. One that comes while the round runs
	// still wakes the next pause.
	l.drainWake(d)
	o := l.runRound(ctx, &e, d.round, in)
	if l.gate != nil && (o.Class == round.NeedsHuman || o.Class == round.Auth) {
		// Dropped before the stop is marked, so the login watcher's first
		// look at it asks ssh -G anew.
		l.gate.invalidate()
	}

	l.mu.Lock()
	if s := l.farStore(d, o); s != "" {
		l.st.LastRemoteStore = s
	}
	if o.Class == round.Stopped {
		// Shutting down says nothing about the link: keep what it last was,
		// and only the results still to ack.
		d.st.PendingAck = o.Pending
		l.save()
		l.mu.Unlock()
		return 0, o
	}
	now := l.now()
	wait := d.after(o, now, l.jitter)
	if o.Class == round.NeedsHuman || o.Class == round.Auth {
		l.st.NeedsHuman = true
	}
	// Told it is offline by now, so try it rarely: a retry every 30 seconds
	// for hours helps no one. Waking the machine ends the wait (see sleep).
	d.probing = o.Class == round.Offline && l.dirHealth(d, now) == Offline
	if d.probing {
		wait = l.jitter(OfflineProbe)
		// Not stored: a restart tries once at start, and status shows no
		// next time rather than the 30-second backoff's, long past.
		d.st.NotBefore = time.Time{}
	}
	l.save()
	h, changed := l.health(now)
	var seq uint64
	if changed {
		l.noteSeq++
		seq = l.noteSeq
	}
	l.mu.Unlock()

	if changed {
		l.opt.Log.Info("link health", "link", l.opt.Name, "health", string(h), "direction", d.name, "class", string(o.Class), "code", o.Code)
		l.tell(seq, h)
	}
	return wait, o
}

// farStore is the far store's id as round o in direction d saw it, or "".
// Outbound, the far side runs relay in and its results name it; inbound, it
// runs relay out and its records do.
func (l *Link) farStore(d *direction, o round.Outcome) string {
	if d == l.dirs[1] { // inbound
		return o.FromStore
	}
	return o.ToStore
}

// tell notifies a health change unless a later one was told first: the two
// directions decide under the lock but notify outside it, and the last word
// a person gets must be the current one.
func (l *Link) tell(seq uint64, h Health) {
	l.notifyMu.Lock()
	defer l.notifyMu.Unlock()
	if seq <= l.sentSeq {
		return
	}
	l.sentSeq = seq
	if l.opt.Notifier != nil {
		l.opt.Notifier.Notify(l.opt.Name, h, l.opt.Config.Hint)
	}
}

// control picks up resume and once requests until ctx ends.
func (l *Link) control(ctx context.Context) {
	t := time.NewTicker(controlEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		kinds, err := state.Take(l.opt.StateDir, l.key)
		if err != nil {
			l.opt.Log.Warn("control requests", "link", l.opt.Name, "code", "state-io", "err", err)
		}
		for _, k := range kinds {
			if k == state.KindResume {
				l.Resume()
			}
			l.wakeAll()
		}
	}
}

// Resume clears the link's needs-human mark and backoff and runs both
// directions at once.
func (l *Link) Resume() {
	l.mu.Lock()
	l.resume()
	l.mu.Unlock()
	l.opt.Log.Info("link resumed", "link", l.opt.Name)
	l.wakeAll()
}

// resume is Resume's change to the link, without the wake-up. The caller
// holds l.mu.
func (l *Link) resume() {
	l.resumes++
	l.st.Resume()
	for _, d := range l.dirs {
		d.reruns, d.drained = 0, 0
		d.endStreak()
		d.isDegraded = false
	}
	// Nothing has been told since the resume, so the next round's health is
	// told whatever it is: the same cause again, or that the link works.
	l.notified = ""
	l.save()
}

func (l *Link) wakeAll() {
	for _, w := range l.wake {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// drainWake takes a wake-up waiting for direction d, if any.
func (l *Link) drainWake(d *direction) {
	for i, x := range l.dirs {
		if x == d {
			select {
			case <-l.wake[i]:
			default:
			}
		}
	}
}

func (l *Link) stopped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.NeedsHuman
}

// save writes the state. The caller holds l.mu.
func (l *Link) save() error {
	err := state.Save(l.opt.StateDir, l.key, l.st)
	if err != nil {
		l.saveFailures++
		l.opt.Log.Warn("state write failed", "link", l.opt.Name, "code", "state-io", "err", err)
	} else {
		l.saveFailures = 0
	}
	return err
}

// FarEndpoint says how to reach the far side of a configured link.
func FarEndpoint(cfg config.Link, sshPath string) (transport.Endpoint, error) {
	var ep transport.Endpoint
	switch {
	case cfg.SSH != nil:
		if sshPath == "" {
			p, err := exec.LookPath("ssh")
			if err != nil {
				return nil, fmt.Errorf("no ssh client on PATH: %w", err)
			}
			if sshPath, err = filepath.Abs(p); err != nil {
				return nil, err
			}
		}
		ep = transport.SSHEndpoint{SSH: sshPath, Host: cfg.SSH.Host, Pager: cfg.SSH.Pager, Options: cfg.SSH.Options, Windows: runtime.GOOS == "windows"}
	case cfg.Exec != nil:
		ep = transport.ExecEndpoint{Argv: cfg.Exec.Argv, Env: cfg.Exec.Env}
	default:
		return nil, errors.New("the link has neither ssh nor exec")
	}
	return ep, ep.Validate()
}

// LocalStoreID returns this store's id, from `relay id` on the local pager.
func LocalStoreID(ctx context.Context, r pagercli.Runner, p config.Pager) (string, error) {
	return relayID(ctx, r, transport.LocalEndpoint{Pager: p.Path, DB: p.DB})
}

func relayID(ctx context.Context, r pagercli.Runner, ep transport.Endpoint) (string, error) {
	out, err := r.Run(ctx, ep, nil, "relay", "id")
	if err != nil {
		return "", err
	}
	if res := out.Result; !res.Started || res.TimedOut || res.ExitCode != 0 {
		return "", fmt.Errorf("relay id did not run cleanly (exit %d)", res.ExitCode)
	}
	return pagercli.ParseRelayID(out.Stdout)
}

// wallClock is time.Now without its monotonic reading (see sleep).
func wallClock() time.Time { return time.Now().Round(0) }

// spread varies d by up to ±JitterFraction, so links that failed together do
// not retry together.
func spread(d time.Duration) time.Duration {
	f := 1 + JitterFraction*(2*rand.Float64()-1)
	return time.Duration(float64(d) * f)
}
