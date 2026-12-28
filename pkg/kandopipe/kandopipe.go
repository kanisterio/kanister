// Copyright 2026 The Kanister Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package kandopipe runs a command and connects its standard output or input to
// the data socket of the kando container. A backup is only finished if the
// command succeeds, which a shell pipe can't guarantee.
package kandopipe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kanisterio/kanister/pkg/datasocket"
)

const (
	// Name is the file name of the program.
	Name = "kando-pipe"
	// NothingPrinted is in the termination message of the container if the
	// command of a backup succeeded without any output.
	NothingPrinted = "kando-pipe: the command printed nothing"

	// defaultTerminationLog is where Kubernetes puts that file.
	defaultTerminationLog = "/dev/termination-log"

	usage = `Usage:
  kando-pipe send -- COMMAND [ARG...]     Back up what COMMAND prints
  kando-pipe receive -- COMMAND [ARG...]  Restore by giving COMMAND the backup as input
  kando-pipe install DIRECTORY            Copy this program into DIRECTORY
`

	exitFailed       = 1
	exitUsage        = 2
	exitCannotRun    = 126
	exitNotFound     = 127
	exitSignalOffset = 128

	defaultStopGrace = 10 * time.Second
)

// forwarded are the signals that are passed on to the command.
var forwarded = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}

// Pipe runs commands. The zero value isn't usable, see New.
type Pipe struct {
	// Socket is the path of the data socket.
	Socket string
	// Stdin, Stdout and Stderr are used for whatever isn't the backup.
	Stdin          *os.File
	Stdout, Stderr io.Writer
	// StopGrace is how long a command may take to stop before it is killed.
	StopGrace time.Duration
	// TerminationLog is a file that Kubernetes copies to the status of the pod.
	TerminationLog string
}

// New returns a Pipe for the current process.
func New() *Pipe {
	return &Pipe{
		Socket:         os.Getenv(datasocket.EnvSocket),
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		StopGrace:      defaultStopGrace,
		TerminationLog: defaultTerminationLog,
	}
}

// Main runs the program with the given arguments and returns its exit code.
func (p *Pipe) Main(args []string) int {
	if len(args) < 2 {
		return p.usage()
	}
	mode, rest := args[0], args[1:]
	if mode == "install" {
		if len(rest) != 1 {
			return p.usage()
		}
		if err := Install(rest[0]); err != nil {
			return p.fail(err)
		}
		return 0
	}
	if rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return p.usage()
	}
	if p.Socket == "" {
		return p.fail(errors.New(datasocket.EnvSocket + " is not set"))
	}
	switch mode {
	case "send":
		return p.Send(rest)
	case "receive":
		return p.Receive(rest)
	default:
		return p.usage()
	}
}

func (p *Pipe) usage() int {
	_, _ = io.WriteString(p.Stderr, usage)
	return exitUsage
}

func (p *Pipe) fail(err error) int {
	_, _ = fmt.Fprintf(p.Stderr, "%s: %v\n", Name, err)
	return exitFailed
}

// Install copies the running program into dir.
func Install(dir string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close() //nolint:errcheck
	// The file is written under another name first, so that it is never
	// started half-written.
	target := filepath.Join(dir, Name)
	dst, err := os.OpenFile(target+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755) //nolint:gosec // The backup container runs it as another user.
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	// The mode is set again because of the umask.
	if err := errors.Join(err, dst.Chmod(0o755), dst.Close()); err != nil {
		return err
	}
	return os.Rename(target+".tmp", target)
}

// Send runs a command and uploads its output.
func (p *Pipe) Send(args []string) int {
	out, in, err := os.Pipe()
	if err != nil {
		return p.fail(err)
	}
	defer out.Close() //nolint:errcheck
	cmd, code := p.start(args, p.Stdin, in)
	_ = in.Close()
	if cmd == nil {
		return code
	}
	defer cmd.release()
	src := &commandOutput{cmd: cmd, out: out}
	// Background processes can keep the output open. After a failure there is
	// nothing left to wait for.
	cmd.onFailure(func() { _ = src.Close() })

	// The upload starts with the first byte, so that a command that fails at
	// once, or prints nothing, doesn't create a backup.
	first := make([]byte, 1)
	if _, err := io.ReadFull(src, first); err != nil {
		if code := cmd.wait(); code != 0 {
			return code
		}
		// The exit code alone can't tell this from a command that failed.
		_ = os.WriteFile(p.TerminationLog, []byte(NothingPrinted), 0o600)
		return p.fail(errors.New("the command printed nothing, so there is no backup"))
	}
	src.first = first
	if err := datasocket.NewClient(p.Socket).Upload(context.Background(), src); err != nil {
		if code, exited := cmd.exited(); exited && code != 0 {
			return code
		}
		p.stop(cmd)
		return p.fail(err)
	}
	return cmd.wait()
}

// commandOutput reads what a command prints. It returns io.EOF only once the
// command has succeeded.
type commandOutput struct {
	cmd   *command
	out   *os.File
	first []byte
}

// Close makes a waiting Read return.
func (o *commandOutput) Close() error {
	return o.out.SetReadDeadline(time.Now())
}

func (o *commandOutput) Read(p []byte) (int, error) {
	if len(o.first) > 0 && len(p) > 0 {
		n := copy(p, o.first)
		o.first = o.first[n:]
		return n, nil
	}
	n, err := o.out.Read(p)
	if n > 0 || err == nil {
		return n, nil
	}
	if !errors.Is(err, io.EOF) {
		return 0, err
	}
	if code := o.cmd.wait(); code != 0 {
		return 0, fmt.Errorf("the command exited with code %d", code)
	}
	return 0, io.EOF
}

// Receive downloads a backup and runs a command with it as input.
func (p *Pipe) Receive(args []string) int {
	// The command isn't started unless there is something to restore.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, err := datasocket.NewClient(p.Socket).Download(ctx)
	if err != nil {
		return p.fail(err)
	}
	defer body.Close() //nolint:errcheck
	out, in, err := os.Pipe()
	if err != nil {
		return p.fail(err)
	}
	defer in.Close() //nolint:errcheck
	cmd, code := p.start(args, out, p.Stdout)
	_ = out.Close()
	if cmd == nil {
		return code
	}
	defer cmd.release()
	// There is no reason to finish the download for a command that failed.
	cmd.onFailure(cancel)

	src := &trackingReader{Reader: body}
	_, err = io.Copy(in, src)
	if err != nil && src.err == nil {
		// The command stopped reading, which many tools do once they have what
		// they need. The rest is still read, because the restore only counts
		// if the whole backup could be downloaded.
		_, _ = io.Copy(io.Discard, src)
	}
	if code, exited := cmd.exited(); exited && code != 0 {
		return code
	}
	if src.err != nil {
		// The input must stay open until the command has stopped. Otherwise it
		// could take the part that has arrived for the whole backup.
		p.stop(cmd)
		return p.fail(fmt.Errorf("the download broke off: %w", src.err))
	}
	_ = in.Close()
	return cmd.wait()
}

// trackingReader remembers why reading failed, to tell it from a failure to write.
type trackingReader struct {
	io.Reader
	err error
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		t.err = err
	}
	return n, err
}

// command is a running command.
type command struct {
	process *os.Process
	done    chan struct{}
	code    int
	signals chan os.Signal
}

// start runs a command. If that fails, it returns nil and the exit code.
func (p *Pipe) start(args []string, stdin *os.File, stdout io.Writer) (*command, int) {
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // Running the given command is the purpose.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, p.Stderr
	// This matters only if Stdout or Stderr isn't a file. Then a background
	// process could keep Wait from returning.
	cmd.WaitDelay = p.StopGrace
	c := &command{done: make(chan struct{}), signals: make(chan os.Signal, 8)}
	// Signals are collected before the command starts, so that none is lost.
	signal.Notify(c.signals, forwarded...)
	if err := cmd.Start(); err != nil {
		c.release()
		p.fail(err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, exitNotFound
		}
		return nil, exitCannotRun
	}
	c.process = cmd.Process
	go func() {
		_ = cmd.Wait()
		c.code = exitCode(cmd.ProcessState)
		close(c.done)
	}()
	go func() {
		for {
			select {
			case s := <-c.signals:
				_ = c.process.Signal(s)
			case <-c.done:
				return
			}
		}
	}()
	return c, 0
}

func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return exitSignalOffset + int(status.Signal())
	}
	return state.ExitCode()
}

func (c *command) release() {
	signal.Stop(c.signals)
}

// wait returns the exit code once the command has ended.
func (c *command) wait() int {
	<-c.done
	return c.code
}

func (c *command) exited() (int, bool) {
	select {
	case <-c.done:
		return c.code, true
	default:
		return 0, false
	}
}

// onFailure calls f if the command fails.
func (c *command) onFailure(f func()) {
	go func() {
		if c.wait() != 0 {
			f()
		}
	}()
}

// stop asks a command to end, and kills it if it doesn't.
func (p *Pipe) stop(c *command) {
	_ = c.process.Signal(syscall.SIGTERM)
	select {
	case <-c.done:
	case <-time.After(p.StopGrace):
		_ = c.process.Kill()
		<-c.done
	}
}
