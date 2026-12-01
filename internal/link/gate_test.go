package link

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iMUngHee/switchboard/internal/config"
	"github.com/iMUngHee/switchboard/internal/pagercli"
	"github.com/iMUngHee/switchboard/internal/round"
	"github.com/iMUngHee/switchboard/internal/state"
	"github.com/iMUngHee/switchboard/internal/testenv"
	"github.com/iMUngHee/switchboard/internal/transport"
)

// lookups is a fake ssh -G for a gate: it answers with what is set, counts
// its calls, and can be held until released.
type lookups struct {
	mu       sync.Mutex
	paths    []string
	complete bool
	calls    int
	gate     chan struct{} // non-nil: each call waits for a receive
	started  chan struct{}
}

func (f *lookups) set(complete bool, paths ...string) {
	f.mu.Lock()
	f.paths, f.complete = paths, complete
	f.mu.Unlock()
}

func (f *lookups) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *lookups) lookup(ctx context.Context) ([]string, bool) {
	f.mu.Lock()
	f.calls++
	g, started := f.gate, f.started
	f.mu.Unlock()
	if started != nil {
		started <- struct{}{}
	}
	if g != nil {
		select {
		case <-g:
		case <-ctx.Done():
			return nil, false
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...), f.complete
}

// gated gives l a gate over f that keeps answers for fresh and reuses any
// for reuse, and holds for every between looks.
func gated(l *Link, f *lookups, fresh, reuse, every time.Duration) {
	l.gate = &masterGate{lookup: f.lookup, fresh: fresh, reuse: reuse}
	l.loginEvery = every
}

// counted is a round runner that counts its rounds and ends each with o.
func counted(n *atomic.Int32, o round.Outcome) func(context.Context, *round.Engine, round.Direction, round.Input) round.Outcome {
	return func(context.Context, *round.Engine, round.Direction, round.Input) round.Outcome {
		n.Add(1)
		return o
	}
}

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows OpenSSH has no ControlMaster, so no link waits for one")
	}
}

// TestGateNoMasterRunsNoRound: with no master, a round runs no ssh, changes
// nothing about the link's health, tells no one, and the hold is saved.
func TestGateNoMasterRunsNoRound(t *testing.T) {
	skipWindows(t)
	c := newClock()
	l, rec := testLink(t, c)
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	f := &lookups{}
	f.set(true, filepath.Join(shortDir(t), "m"))
	gated(l, f, time.Hour, time.Hour, LoginWatch)
	l.st.Inbound.Class = string(round.Offline)

	for range 3 {
		wait, o := l.step(t.Context(), l.dirs[1])
		if o.Class != round.Idle || o.Code != CodeNoMaster || wait != LoginWatch {
			t.Fatalf("step: %v %+v, want a hold of LoginWatch", wait, o)
		}
	}
	if n := runs.Load(); n != 0 {
		t.Fatalf("%d rounds ran with no master", n)
	}
	if notes := rec.all(); len(notes) != 0 {
		t.Fatalf("notified %+v", notes)
	}
	l.mu.Lock()
	in := *l.dirs[1].st
	l.mu.Unlock()
	if in.Class != string(round.Offline) || in.ConsecutiveFailures != 0 || !in.MasterWaitSince.Equal(c.now()) {
		t.Fatalf("inbound %+v, want its class kept and held since now", in)
	}
	saved, err := state.Load(l.opt.StateDir, l.key)
	if err != nil || !saved.Inbound.MasterWaitSince.Equal(c.now()) {
		t.Fatalf("saved %+v %v, want the hold", saved.Inbound, err)
	}
}

// TestGateMasterUpRuns: a running link holds both directions, running no
// round and no relay wait, until a master listens; then each runs within
// a held look and the holds end.
func TestGateMasterUpRuns(t *testing.T) {
	skipWindows(t)
	w := newWaiter()
	l := waitLink(t, newClock(), w)
	l.now = time.Now
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	sock := filepath.Join(shortDir(t), "m")
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, 0, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "both directions held", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.dirs[0].held() && l.dirs[1].held()
	})
	time.Sleep(150 * time.Millisecond)
	if calls, _ := w.count(); runs.Load() != 0 || calls != 0 {
		t.Fatalf("with no master: %d rounds, %d relay waits", runs.Load(), calls)
	}

	listenAt(t, sock)
	waitFor(t, "both directions to run and the holds to end", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return !l.dirs[0].held() && !l.dirs[1].held() && l.st.Outbound.Class == string(round.Idle) && l.st.Inbound.Class == string(round.Idle)
	})
}

// TestGateJumpMasterOpens: a master on a jump host's ControlPath admits the
// round, with none on the host's own.
func TestGateJumpMasterOpens(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	dir := shortDir(t)
	f := &lookups{}
	f.set(true, filepath.Join(dir, "host"), filepath.Join(dir, "jump"))
	gated(l, f, time.Hour, time.Hour, LoginWatch)
	listenAt(t, filepath.Join(dir, "jump"))
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 1 {
		t.Fatalf("step %+v, %d rounds; want the jump host's master to admit it", o, runs.Load())
	}
}

// TestGateIncompleteLookupHolds: an ssh -G that did not answer for every hop
// holds, is asked again, and once it answers a listening master admits.
func TestGateIncompleteLookupHolds(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	sock := filepath.Join(shortDir(t), "m")
	listenAt(t, sock)
	f := &lookups{}
	f.set(false, sock) // the host answered, a hop did not
	gated(l, f, time.Hour, 0, LoginWatch)
	for range 2 {
		if _, o := l.step(t.Context(), l.dirs[1]); o.Code != CodeNoMaster {
			t.Fatalf("step %+v, want a hold", o)
		}
	}
	if runs.Load() != 0 || f.count() < 2 {
		t.Fatalf("%d rounds, %d lookups; want none, and ssh -G asked again", runs.Load(), f.count())
	}
	f.set(true, sock)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 1 {
		t.Fatalf("step %+v, %d rounds; want a round once ssh -G answers", o, runs.Load())
	}
}

// TestGateNoControlPathHolds: ssh -G naming no ControlPath holds too, warns
// once, and a ControlPath added later is followed.
func TestGateNoControlPathHolds(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	var log bytes.Buffer // steps run on this goroutine, so no lock
	l.opt.Log = slog.New(slog.NewTextHandler(&log, nil))
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	f := &lookups{}
	f.set(true)
	gated(l, f, time.Hour, 0, LoginWatch)
	for range 3 {
		if _, o := l.step(t.Context(), l.dirs[1]); o.Code != CodeNoMaster {
			t.Fatalf("step %+v, want a hold", o)
		}
	}
	warned := strings.Count(log.String(), "names no ControlPath")
	if runs.Load() != 0 || warned != 1 {
		t.Fatalf("%d rounds, warned %d times; want none, once", runs.Load(), warned)
	}
	sock := filepath.Join(shortDir(t), "m")
	listenAt(t, sock)
	f.set(true, sock)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 1 {
		t.Fatalf("step %+v, %d rounds; want a round on the new ControlPath", o, runs.Load())
	}
}

// TestGateLookupOutsideSlot: a slow ssh -G holds no round slot, so another
// link runs meanwhile; and both directions share one failed try.
func TestGateLookupOutsideSlot(t *testing.T) {
	skipWindows(t)
	sem := make(chan struct{}, 1)
	slow, _ := testLink(t, newClock())
	slow.opt.Sem = sem
	f := &lookups{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	f.set(true, filepath.Join(shortDir(t), "m"))
	gated(slow, f, time.Hour, time.Hour, LoginWatch)
	other, _ := testLink(t, newClock())
	other.opt.Sem = sem
	var runs atomic.Int32
	other.runRound = counted(&runs, idle)

	done := make(chan round.Outcome)
	go func() { _, o := slow.step(t.Context(), slow.dirs[1]); done <- o }()
	<-f.started
	ran := make(chan struct{})
	go func() { other.step(t.Context(), other.dirs[1]); close(ran) }()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("a slow ssh -G held up another link's round")
	}
	close(f.gate)
	if o := <-done; o.Code != CodeNoMaster {
		t.Fatalf("slow link: %+v, want a hold", o)
	}

	// No master: the other direction reuses the try within lookupReuse.
	slow.step(t.Context(), slow.dirs[0])
	if n := f.count(); n != 1 {
		t.Fatalf("ssh -G asked %d times for both directions, want once", n)
	}
}

// TestGateRechecksAfterSlot: a master that goes away while the round waits
// for a slot admits nothing; the slot is given back and the link looks again.
func TestGateRechecksAfterSlot(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	sem := make(chan struct{}, 1)
	l.opt.Sem = sem
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	sock := filepath.Join(shortDir(t), "m")
	ln := listenAt(t, sock)
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, time.Hour, LoginWatch)

	sem <- struct{}{}
	done := make(chan struct {
		wait time.Duration
		o    round.Outcome
	})
	go func() {
		w, o := l.step(t.Context(), l.dirs[1])
		done <- struct {
			wait time.Duration
			o    round.Outcome
		}{w, o}
	}()
	waitFor(t, "the round to look for its master", func() bool { return f.count() == 1 })
	time.Sleep(50 * time.Millisecond)
	ln.Close()
	<-sem
	r := <-done
	if r.o.Code != CodeNoMaster || r.wait != 0 || runs.Load() != 0 {
		t.Fatalf("step %v %+v, %d rounds; want no round and a look again at once", r.wait, r.o, runs.Load())
	}
	if len(sem) != 0 {
		t.Fatal("the slot was not given back")
	}
}

// TestGateStopsBeforeRound: shutting down, or the other direction stopping
// the link, while a round waits for its slot starts no round.
func TestGateStopsBeforeRound(t *testing.T) {
	skipWindows(t)
	for _, tc := range []struct {
		name string
		want round.Class
		act  func(l *Link, cancel context.CancelFunc)
	}{
		{"shutdown", round.Stopped, func(_ *Link, cancel context.CancelFunc) { cancel() }},
		{"the other direction stops the link", round.NeedsHuman, func(l *Link, _ context.CancelFunc) {
			l.mu.Lock()
			l.st.NeedsHuman = true
			l.st.Outbound.Class = string(round.Auth)
			l.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := testLink(t, newClock())
			sem := make(chan struct{}, 1)
			l.opt.Sem = sem
			var runs atomic.Int32
			l.runRound = counted(&runs, idle)
			sock := filepath.Join(shortDir(t), "m")
			listenAt(t, sock)
			f := &lookups{}
			f.set(true, sock)
			gated(l, f, time.Hour, time.Hour, LoginWatch)
			sem <- struct{}{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan round.Outcome)
			go func() { _, o := l.turn(ctx, ctx, l.dirs[1]); done <- o }()
			waitFor(t, "the round to look for its master", func() bool { return f.count() == 1 })
			tc.act(l, cancel)
			<-sem
			if o := <-done; o.Class != tc.want || runs.Load() != 0 {
				t.Fatalf("turn %+v, %d rounds; want %s and none", o, runs.Load(), tc.want)
			}
		})
	}
}

// TestGateHeldAfterFailedWait: a relay wait that fails because the master
// went away is followed by a hold at once, not by a poll; when the master is
// back the next held look runs the round.
func TestGateHeldAfterFailedWait(t *testing.T) {
	skipWindows(t)
	w := newWaiter(waitFailed)
	w.delay = 50 * time.Millisecond
	l := noSleep(waitLink(t, newClock(), w))
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	sock := filepath.Join(shortDir(t), "m")
	ln := listenAt(t, sock)
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, 0, 20*time.Millisecond)
	l.dirs[1].settled = true
	go func() { <-w.started; ln.Close() }()
	if d := timedPause(t, l); d > l.dirs[1].poll/2 {
		t.Fatalf("the pause took %v, as long as a poll", d)
	}
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code != CodeNoMaster {
		t.Fatalf("step %+v, want a hold", o)
	}
	listenAt(t, sock)
	if !l.pause(t.Context(), 1, l.dirs[1], l.loginInterval()) {
		t.Fatal("pause reported a cancelled context")
	}
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 1 {
		t.Fatalf("step %+v, %d rounds; want the round on the next held look", o, runs.Load())
	}
}

// TestAwaitSkipsWithoutMaster: a settled inbound direction whose master went
// away starts no relay wait; its round holds, and runs when the master is back.
func TestAwaitSkipsWithoutMaster(t *testing.T) {
	skipWindows(t)
	w := newWaiter()
	l := noSleep(waitLink(t, newClock(), w))
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	sock := filepath.Join(shortDir(t), "m")
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, 0, 20*time.Millisecond)
	l.dirs[1].settled = true
	if d := timedPause(t, l); d > l.dirs[1].poll/2 {
		t.Fatalf("the pause took %v", d)
	}
	if calls, _ := w.count(); calls != 0 {
		t.Fatalf("%d relay waits with no master", calls)
	}
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code != CodeNoMaster {
		t.Fatalf("step %+v, want a hold", o)
	}
	l.mu.Lock()
	held, waiting := l.dirs[1].held(), l.st.Inbound.WaitingSince
	l.mu.Unlock()
	if !held || !waiting.IsZero() {
		t.Fatalf("held %v, waiting since %v; want held, not waiting", held, waiting)
	}
	listenAt(t, sock)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 1 {
		t.Fatalf("step %+v, %d rounds; want a round", o, runs.Load())
	}
}

// TestAwaitRechecksAfterLookup: a stop or a shutdown during the inbound
// look for a master starts no relay wait and records no wait.
func TestAwaitRechecksAfterLookup(t *testing.T) {
	skipWindows(t)
	for _, tc := range []struct {
		name     string
		shutdown bool
	}{{"stopped", false}, {"shutdown", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaiter()
			l := noSleep(waitLink(t, newClock(), w))
			sock := filepath.Join(shortDir(t), "m")
			listenAt(t, sock)
			f := &lookups{gate: make(chan struct{}), started: make(chan struct{}, 1)}
			f.set(true, sock)
			gated(l, f, time.Hour, 0, LoginWatch)
			l.dirs[1].settled = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan bool)
			go func() { done <- l.await(ctx, 1, l.dirs[1]) }()
			<-f.started
			if tc.shutdown {
				cancel()
			} else {
				l.mu.Lock()
				l.st.NeedsHuman = true
				l.mu.Unlock()
			}
			close(f.gate)
			if got := <-done; got == tc.shutdown {
				t.Fatalf("await = %v", got)
			}
			l.mu.Lock()
			waiting := l.st.Inbound.WaitingSince
			l.mu.Unlock()
			if calls, _ := w.count(); calls != 0 || !waiting.IsZero() {
				t.Fatalf("%d relay waits, waiting since %v", calls, waiting)
			}
		})
	}
}

// TestGateHonorsNotBefore: the round a master admits after a hold keeps the
// next-not-before it returns.
func TestGateHonorsNotBefore(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.now = time.Now
	l.tick = 10 * time.Millisecond
	sock := filepath.Join(shortDir(t), "m")
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, 0, 20*time.Millisecond)
	var runs atomic.Int32
	var first atomic.Value
	l.runRound = func(context.Context, *round.Engine, round.Direction, round.Input) round.Outcome {
		if runs.Add(1) == 1 {
			nb := time.Now().Add(400 * time.Millisecond)
			first.Store(nb)
			return round.Outcome{Class: round.Idle, Contact: true, NotBefore: nb}
		}
		return idle
	}
	l.dirs[0].poll = time.Hour             // only the inbound direction is watched
	l.dirs[1].poll = 50 * time.Millisecond // shorter than the not-before, which must win
	l.st.Outbound.NotBefore = time.Now().Add(time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the inbound hold", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.dirs[1].held()
	})
	listenAt(t, sock)
	waitFor(t, "the admitted round", func() bool { return runs.Load() >= 1 })
	nb := first.Load().(time.Time)
	for time.Now().Before(nb.Add(-50 * time.Millisecond)) {
		if n := runs.Load(); n != 1 {
			t.Fatalf("%d rounds before its not-before", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitFor(t, "a round after the not-before", func() bool { return runs.Load() >= 2 })
}

// TestGateRestartHonorsNotBefore: a stored next-not-before delays the first
// look for a master, then the round runs.
func TestGateRestartHonorsNotBefore(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.now = time.Now
	l.tick = 10 * time.Millisecond
	sock := filepath.Join(shortDir(t), "m")
	listenAt(t, sock)
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, 0, 20*time.Millisecond)
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	nb := time.Now().Add(300 * time.Millisecond)
	l.st.Outbound.NotBefore, l.st.Inbound.NotBefore = nb, nb
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for time.Now().Before(nb.Add(-50 * time.Millisecond)) {
		if f.count() != 0 || runs.Load() != 0 {
			t.Fatalf("before the not-before: %d lookups, %d rounds", f.count(), runs.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitFor(t, "rounds after the not-before", func() bool { return runs.Load() >= 2 })
}

// TestGateMasterCountsAsTried: a master that admitted a round which then
// failed over credentials does not resume the link; a new one does, once.
func TestGateMasterCountsAsTried(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.runRound = always(hostKey)
	sock := filepath.Join(shortDir(t), "m")
	ln := listenAt(t, sock)
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, time.Hour, LoginWatch)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Class != round.Auth || !l.stopped() {
		t.Fatalf("step %+v, stopped %v; want the auth stop", o, l.stopped())
	}
	m, ok := listening(t.Context(), sock)
	if !ok {
		t.Fatal("no master")
	}
	if l.resumeOnLogin(m, l.resumes); !l.stopped() {
		t.Fatal("the master that admitted the failed round resumed the link")
	}
	ln.Close()
	listenAt(t, sock)
	m, _ = listening(t.Context(), sock)
	if l.resumeOnLogin(m, l.resumes); l.stopped() {
		t.Fatal("a new master did not resume the link")
	}
	if l.resumes != 1 {
		t.Fatalf("%d resumes, want 1", l.resumes)
	}
}

// TestStopRefreshesLookup: a stop drops the gate's answer, so the next look
// asks ssh -G again even within lookupReuse.
func TestStopRefreshesLookup(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.runRound = always(hostKey)
	sock := filepath.Join(shortDir(t), "m")
	listenAt(t, sock)
	f := &lookups{}
	f.set(true, sock)
	gated(l, f, time.Hour, time.Hour, LoginWatch)
	l.step(t.Context(), l.dirs[1])
	if !l.stopped() || f.count() != 1 {
		t.Fatalf("stopped %v, %d lookups", l.stopped(), f.count())
	}
	l.gate.controlPaths(t.Context())
	if n := f.count(); n != 2 {
		t.Fatalf("%d lookups after the stop, want a new one", n)
	}
}

// TestStopDiscardsInFlightLookup: an answer being asked when the gate is
// invalidated is used once and not kept.
func TestStopDiscardsInFlightLookup(t *testing.T) {
	g := make(chan struct{})
	f := &lookups{gate: g, started: make(chan struct{}, 1)}
	f.set(true, "/tmp/sb-none")
	gate := &masterGate{lookup: f.lookup, fresh: time.Hour, reuse: time.Hour}
	done := make(chan struct{})
	go func() { gate.controlPaths(t.Context()); close(done) }()
	<-f.started
	gate.invalidate()
	close(g)
	<-done
	f.mu.Lock()
	f.gate, f.started = nil, nil
	f.mu.Unlock()
	gate.controlPaths(t.Context())
	if n := f.count(); n != 2 {
		t.Fatalf("%d lookups, want the one cut by the stop asked again", n)
	}
}

// TestWatchLoginRetriesIncompleteLookup: a link that starts stopped over
// credentials, whose first ssh -G fails, resumes once a later one finds a
// master.
func TestWatchLoginRetriesIncompleteLookup(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.now = time.Now
	l.runRound = always(idle)
	l.st.NeedsHuman = true
	l.st.Inbound.Class = string(round.Auth)
	sock := filepath.Join(shortDir(t), "m")
	listenAt(t, sock)
	f := &lookups{}
	f.set(false)
	gated(l, f, time.Hour, 0, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "ssh -G asked again", func() bool { return f.count() >= 2 })
	if !l.stopped() {
		t.Fatal("resumed with no answer")
	}
	f.set(true, sock)
	waitFor(t, "the resume", func() bool { return !l.stopped() })
}

// TestWatchLoginSkipsTriedMaster: a master already tried that still listens
// does not hide a new one on another path, which resumes the link once.
func TestWatchLoginSkipsTriedMaster(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	l.now = time.Now
	l.runRound = always(hostKey)
	dir := shortDir(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	listenAt(t, a)
	ma, _ := listening(t.Context(), a)
	l.resumedFor = append(l.resumedFor, ma)
	l.st.NeedsHuman = true
	l.st.Inbound.Class = string(round.Auth)
	f := &lookups{}
	f.set(true, a, b)
	gated(l, f, time.Hour, 0, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { l.watchLogin(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(60 * time.Millisecond)
	if !l.stopped() {
		t.Fatal("the tried master resumed the link")
	}
	listenAt(t, b)
	waitFor(t, "the new master to resume the link", func() bool { return !l.stopped() })
	time.Sleep(60 * time.Millisecond)
	l.mu.Lock()
	resumes := l.resumes
	l.mu.Unlock()
	if resumes != 1 {
		t.Fatalf("%d resumes, want 1", resumes)
	}
}

// TestGateFollowsChangedControlPath: with the old master still listening, a
// ControlPath changed in ssh_config is followed once the answer expires;
// until then the old master admits rounds.
func TestGateFollowsChangedControlPath(t *testing.T) {
	skipWindows(t)
	l, _ := testLink(t, newClock())
	var runs atomic.Int32
	l.runRound = counted(&runs, idle)
	dir := shortDir(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	listenAt(t, a)
	f := &lookups{}
	f.set(true, a)
	gated(l, f, 200*time.Millisecond, 0, LoginWatch)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster {
		t.Fatalf("step %+v, want A to admit", o)
	}
	f.set(true, b)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 2 {
		t.Fatalf("step %+v, want A to admit until the answer expires", o)
	}
	time.Sleep(250 * time.Millisecond)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code != CodeNoMaster {
		t.Fatalf("step %+v, want a hold: B does not listen", o)
	}
	listenAt(t, b)
	if _, o := l.step(t.Context(), l.dirs[1]); o.Code == CodeNoMaster || runs.Load() != 3 {
		t.Fatalf("step %+v, %d rounds; want B to admit", o, runs.Load())
	}
}

// TestOpenRefusesWaitForMasterOnWindows: Windows OpenSSH shares no
// connections, so a link that waits for a master is refused. Open asks for
// the gate before it runs anything.
func TestOpenRefusesWaitForMasterOnWindows(t *testing.T) {
	cfg := config.Link{SSH: &config.SSH{Host: "vm", Pager: "/p", WaitForMaster: true}}
	if _, err := newMasterGate(transport.SSHEndpoint{SSH: "ssh", Host: "vm", Pager: "/p", Windows: true}, cfg); !errors.Is(err, errMasterWindows) {
		t.Fatalf("Windows: %v, want errMasterWindows", err)
	}
	if g, err := newMasterGate(transport.SSHEndpoint{SSH: "ssh", Host: "vm", Pager: "/p"}, cfg); g == nil || err != nil {
		t.Fatalf("elsewhere: %v %v, want a gate", g, err)
	}
	cfg.SSH.WaitForMaster = false
	if g, err := newMasterGate(transport.SSHEndpoint{SSH: "ssh", Host: "vm", Pager: "/p", Windows: true}, cfg); g != nil || err != nil {
		t.Fatalf("not waiting: %v %v, want no gate", g, err)
	}
}

// TestOpenClearsStaleMasterWait: a hold stored by a process before this one
// is cleared, and saved, at Open; the rest of the state stays.
func TestOpenClearsStaleMasterWait(t *testing.T) {
	s := testenv.NewStores(t)
	opt := Options{
		Name:     "vm",
		Pager:    config.Pager{Path: s.Pager, DB: s.A},
		StateDir: t.TempDir(),
		Engine:   round.Engine{Runner: pagercli.Runner{Timeout: time.Minute}},
		Config: config.Link{Peer: "vm", RemotePeer: "laptop", PollOutbound: 5 * time.Second, PollInbound: 30 * time.Second,
			Exec: &config.Exec{Argv: []string{s.Pager}, Env: map[string]string{"PAGER_DB": s.B}}},
	}
	key := state.Key(strings.TrimSpace(string(s.Run(t, s.A, "relay", "id"))), "vm")
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	before := state.Link{NeedsHuman: true,
		Outbound: state.Direction{MasterWaitSince: at, NotBefore: at.Add(time.Hour)},
		Inbound:  state.Direction{MasterWaitSince: at, PendingAck: []string{"r"}}}
	if err := state.Save(opt.StateDir, key, before); err != nil {
		t.Fatal(err)
	}
	l, err := Open(t.Context(), opt)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	saved, err := state.Load(opt.StateDir, key)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Outbound.MasterWaitSince.IsZero() || !saved.Inbound.MasterWaitSince.IsZero() {
		t.Fatalf("stored holds %v %v, want none", saved.Outbound.MasterWaitSince, saved.Inbound.MasterWaitSince)
	}
	if !saved.NeedsHuman || !saved.Outbound.NotBefore.Equal(at.Add(time.Hour)) || len(saved.Inbound.PendingAck) != 1 {
		t.Fatalf("stored %+v, want the rest kept", saved)
	}
}
