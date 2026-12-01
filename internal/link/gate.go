package link

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iMUngHee/switchboard/internal/config"
	"github.com/iMUngHee/switchboard/internal/round"
	"github.com/iMUngHee/switchboard/internal/transport"
)

// Waiting for an ssh master (wait_for_master). Some far sides take a second
// factor that only a person's `ssh HOST` gives, and the master that login
// leaves behind is what lets the link's batch-mode ssh in. Without one, every
// ssh the link runs is bound to fail, often first with the machine's network
// still coming up after a boot, then over credentials, which stops the link
// and tells a person. A link with wait_for_master runs no ssh until a master
// listens on a ControlPath of the host or of a hop of its ProxyJump: it holds
// each direction quietly, rechecking every LoginWatch.
//
// Finding the ControlPaths takes `ssh -G`, which connects to nothing but does
// evaluate ssh_config, a Match exec included. Its answer is kept while a
// master listens on it, for up to lookupFresh, so a ControlPath changed in
// ssh_config while the old master still listens is followed only then; a
// round in between may fail over credentials as before. With no master, or
// an answer that was not complete, it is asked again at the next look, but
// not twice within lookupReuse, so both directions share one try.
const (
	lookupFresh = 10 * time.Minute
	lookupReuse = LoginWatch / 2

	// CodeNoMaster is the code of a round that did not run because the link
	// waits for an ssh master.
	CodeNoMaster = "no-master"
)

// errMasterWindows: Windows OpenSSH shares no connections, so no master can
// ever listen for the link.
var errMasterWindows = errors.New("wait_for_master needs ssh connection sharing, which Windows OpenSSH does not have")

// masterGate finds the ControlPaths a link's ssh may share a master on. Its
// mutex serializes the lookups, so the directions and the login watcher never
// run ssh -G side by side. An invalidation bumps gen without waiting: an
// answer asked under an older gen is neither kept nor reused.
type masterGate struct {
	lookup func(ctx context.Context) (paths []string, complete bool)
	fresh  time.Duration // how long an answer that found a master is kept
	reuse  time.Duration // how long any last answer is reused
	gen    atomic.Uint64

	mu      sync.Mutex
	paths   []string
	ok      bool      // complete, and naming at least one ControlPath
	at      time.Time // when paths were asked; zero: ask at the next look
	atGen   uint64    // gen when paths were asked
	stale   bool      // no master listened on paths at the last look
	unnamed bool      // a complete answer named no ControlPath; logged once
}

// newMasterGate is the gate for a link to far configured with cfg, or nil
// when the link does not wait for a master.
func newMasterGate(far transport.Endpoint, cfg config.Link) (*masterGate, error) {
	s, ok := far.(transport.SSHEndpoint)
	if !ok || cfg.SSH == nil || !cfg.SSH.WaitForMaster {
		return nil, nil
	}
	if s.Windows {
		return nil, errMasterWindows
	}
	return &masterGate{
		lookup: func(ctx context.Context) ([]string, bool) { return sshControlPaths(ctx, s, masterCheck) },
		fresh:  lookupFresh, reuse: lookupReuse,
	}, nil
}

// MasterProblem says, as a sentence for a person, why a link to far
// configured with cfg would hold for an ssh master now, or "" when it would
// not, or does not wait for one. It reaches nothing beyond this machine.
func MasterProblem(ctx context.Context, far transport.Endpoint, cfg config.Link) string {
	g, err := newMasterGate(far, cfg)
	if err != nil {
		return err.Error()
	}
	if g == nil {
		return ""
	}
	host := cfg.SSH.Host
	paths, complete := g.lookup(ctx)
	switch {
	case !complete:
		return fmt.Sprintf("wait_for_master: ssh -G did not answer for %s or a hop of its ProxyJump", host)
	case len(paths) == 0:
		return fmt.Sprintf("wait_for_master needs a ControlPath in ssh_config for %s or a hop of its ProxyJump", host)
	}
	for _, p := range paths {
		if _, up := listening(ctx, p); up {
			return ""
		}
	}
	return fmt.Sprintf("no ssh master listens for %s: run `ssh %s` once, then check again", host, host)
}

// controlPaths returns the ControlPaths to look at and whether they are
// usable: from a complete answer that named some. noneNamed reports a
// complete answer that named none, the first time only.
func (g *masterGate) controlPaths(ctx context.Context) (paths []string, ok, noneNamed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current() {
		return g.paths, g.ok, false
	}
	gen := g.gen.Load()
	paths, complete := g.lookup(ctx)
	g.at, g.atGen, g.stale = time.Now(), gen, false
	if g.gen.Load() != gen {
		g.at = time.Time{} // invalidated meanwhile: this once only
	}
	g.ok = complete && len(paths) > 0
	g.paths = nil
	if g.ok {
		g.paths = paths
	}
	if complete && len(paths) == 0 && !g.unnamed {
		g.unnamed, noneNamed = true, true
	}
	return g.paths, g.ok, noneNamed
}

// current says whether the last answer may be used without asking again.
// The caller holds g.mu.
func (g *masterGate) current() bool {
	if g.at.IsZero() || g.atGen != g.gen.Load() {
		return false
	}
	age := time.Since(g.at)
	return age < g.reuse || (g.ok && !g.stale && age < g.fresh)
}

// valid says whether a master found on the last answer may still admit a
// round: the answer was neither invalidated nor let expire.
func (g *masterGate) valid() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ok && g.current()
}

// noMaster records that no master listened on the paths last returned, so
// the next look past lookupReuse asks ssh -G again.
func (g *masterGate) noMaster() {
	g.mu.Lock()
	g.stale = true
	g.mu.Unlock()
}

// invalidate drops the answer, and one being asked now, so the next look
// asks again at once.
func (g *masterGate) invalidate() { g.gen.Add(1) }

// master returns the path and socket of a master that listens for the link,
// if any. Without a gate every link counts as having one.
func (l *Link) master(ctx context.Context) (string, os.FileInfo, bool) {
	if l.gate == nil {
		return "", nil, true
	}
	paths, ok, noneNamed := l.gate.controlPaths(ctx)
	if noneNamed {
		l.opt.Log.Warn("wait_for_master is set, but ssh -G names no ControlPath for the host or its ProxyJump; holding", "link", l.opt.Name)
	}
	if !ok {
		return "", nil, false
	}
	for _, p := range paths {
		if m, up := listening(ctx, p); up {
			return p, m, true
		}
	}
	l.gate.noMaster()
	return "", nil, false
}

// stillUp says, inside a round slot, whether the master found at path before
// it still listens there and the answer that named path still holds.
func (l *Link) stillUp(ctx context.Context, path string) (os.FileInfo, bool) {
	if !l.gate.valid() {
		return nil, false
	}
	return listening(ctx, path)
}

// hold marks d as waiting for a master and returns how long until it looks
// again. Nothing about the link's health changes: no round ran.
func (l *Link) hold(d *direction) (time.Duration, round.Outcome) {
	l.mu.Lock()
	first := d.st.MasterWaitSince.IsZero()
	if first {
		d.st.MasterWaitSince = l.now()
		// A relay wait that ended without a round leaves its mark; status
		// must not show it waiting for mail through the hold.
		d.st.WaitingSince = time.Time{}
		l.save()
	}
	l.mu.Unlock()
	if first {
		l.opt.Log.Info("waiting for an ssh master", "link", l.opt.Name, "direction", d.name)
	}
	return l.jitter(l.loginInterval()), round.Outcome{Class: round.Idle, Code: CodeNoMaster}
}

// admit ends d's hold, if any, and remembers master m as one the link has
// tried, so a stop over credentials while it listens is not resumed for it.
func (l *Link) admit(d *direction, m os.FileInfo) {
	l.mu.Lock()
	held := !d.st.MasterWaitSince.IsZero()
	d.st.MasterWaitSince = time.Time{}
	if m != nil {
		l.tried(m)
	}
	l.mu.Unlock()
	if held {
		l.opt.Log.Info("ssh master up", "link", l.opt.Name, "direction", d.name)
	}
}

// held says whether d waits for a master. The caller holds l.mu.
func (d *direction) held() bool { return !d.st.MasterWaitSince.IsZero() }
