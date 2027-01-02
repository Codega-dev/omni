package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// timeLimit is how long a git command may take, and the setting that says so.
type timeLimit struct {
	time    time.Duration
	setting string
}

// A command runs with the repository's lock held, so one that hangs, on an origin that
// stopped answering for instance, would hold up everybody. A read has a limit too: a
// partial clone may have to fetch for it.
var (
	commandLimit = timeLimit{2 * time.Minute, "GIT_COMMAND_TIMEOUT"}
	// cloneLimit is for a command that fetches a whole history.
	cloneLimit = timeLimit{30 * time.Minute, "GIT_CLONE_TIMEOUT"}
)

// SetLimits changes how long a git command may take, and one that fetches a whole history.
//
// **Requires:** both are positive, and no Repo is open yet.
func SetLimits(command, clone time.Duration) {
	commandLimit.time, cloneLimit.time = command, clone
}

// stopTime is how long a command that was told to stop has for it: git takes its lock files
// away then.
var stopTime = 5 * time.Second

// withTimeout is context.WithTimeout; a test says itself when the time is over.
var withTimeout = context.WithTimeout

// errTooLong is a git command that was stopped at its limit.
var errTooLong = errors.New("it took too long and was stopped")

// command is a git command with a limit. After that git is told to stop, together with the
// programs that it started (ssh, git-remote-https), and what is left of them after stopTime
// is killed; the error is errTooLong then.
type command struct {
	*exec.Cmd
	ctx    context.Context
	cancel context.CancelFunc
	limit  timeLimit
	kill   *time.Timer // set once it was told to stop
	ended  atomic.Bool // by Stop, and not at its limit
	done   chan struct{}
}

// errStopped is a git command that was stopped because the program ends.
var errStopped = errors.New("it was stopped: the program ends")

// running are the git commands that run.
var running = struct {
	sync.Mutex
	of map[*command]bool
}{of: map[*command]bool{}}

// Stop stops the git commands that run, as at their limit, and waits until they are gone.
// It is for a program that was told to end: a signal from its terminal does not reach git,
// which is in a session of its own (see ownGroup).
func Stop() {
	running.Lock()
	var told []*command
	for c := range running.of {
		c.ended.Store(true)
		c.cancel()
		told = append(told, c)
	}
	running.Unlock()
	for _, c := range told {
		<-c.done
	}
}

func gitCommand(limit timeLimit, args ...string) *command {
	c := &command{limit: limit, done: make(chan struct{})}
	c.ctx, c.cancel = withTimeout(context.Background(), limit.time)
	c.Cmd = exec.CommandContext(c.ctx, "git", args...)
	c.WaitDelay = stopTime
	ownGroup(c.Cmd)
	c.Cancel = func() error {
		c.kill = time.AfterFunc(stopTime, func() { killGroup(c.Cmd) })
		return stopGroup(c.Cmd)
	}
	return c
}

// Run starts the command and waits for it.
func (c *command) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

// Start starts the command. After an error there is nothing to wait for.
func (c *command) Start() error {
	running.Lock()
	err := c.Cmd.Start()
	if err == nil {
		running.of[c] = true
	}
	running.Unlock()
	if err == nil {
		return nil
	}
	defer c.cancel()
	if c.ctx.Err() != nil {
		return c.tooLong()
	}
	return err
}

func (c *command) tooLong() error {
	return fmt.Errorf("%w (%s allows %s)", errTooLong, c.limit.setting, c.limit.time)
}

// Wait waits for a command that was started.
func (c *command) Wait() error {
	defer func() {
		c.cancel()
		running.Lock()
		delete(running.of, c)
		running.Unlock()
		close(c.done)
	}()
	err := c.Cmd.Wait()
	if c.kill != nil {
		c.kill.Stop()
	}
	switch {
	case err == nil:
		return nil
	case c.ctx.Err() != nil:
		killGroup(c.Cmd)
		if c.ended.Load() {
			return errStopped
		}
		return c.tooLong()
	case errors.Is(err, exec.ErrWaitDelay):
		// git itself is done, and well; a program that it left running, such as an ssh that
		// keeps its connection for the next command, still has the output open.
		return nil
	}
	return err
}

// fetch is `git fetch args...` in the clone at mainDir.
func fetch(mainDir string, args ...string) error { return fetchFor(commandLimit, mainDir, args...) }

func fetchFor(limit timeLimit, mainDir string, args ...string) error {
	return keepNoParts(mainDir, func() error {
		_, err := runFor(limit, mainDir, append([]string{"fetch"}, args...)...)
		return err
	})
}

// keepNoParts takes away what get, a fetch into the clone at mainDir, had received when it
// was stopped. git leaves that in the clone for two weeks, and a pull that is always too
// slow would add to it every few minutes. A git of somebody else's that receives or packs
// something here at the same moment may fail for it; nothing that is in the clone is lost.
func keepNoParts(mainDir string, get func() error) error {
	parts := func() []string {
		found, _ := filepath.Glob(filepath.Join(mainDir, ".git", "objects", "pack", "tmp_*"))
		return found
	}
	before := parts()
	err := get()
	if errors.Is(err, errTooLong) {
		for _, p := range parts() {
			if !slices.Contains(before, p) {
				_ = os.Remove(p)
			}
		}
	}
	return err
}
