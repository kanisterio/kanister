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

package kandopipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/check.v1"

	"github.com/kanisterio/kanister/pkg/datasocket"
)

// TestMain lets the test program act as kando-pipe, to test an installed copy.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == Name {
		os.Exit(New().Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func Test(t *testing.T) { check.TestingT(t) }

type PipeSuite struct{}

var _ = check.Suite(&PipeSuite{})

// run is one run with a data socket and a kando-pipe that uses it.
type run struct {
	pipe    *Pipe
	stderr  *syncBuffer
	stdout  *syncBuffer
	saved   []byte
	saveErr error
	streams int
	sent    chan error
	stop    func()
}

type syncBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func newRun(c *check.C, configure func(r *run, s *datasocket.Service)) *run {
	dir := c.MkDir()
	r := &run{stderr: &syncBuffer{}, stdout: &syncBuffer{}, sent: make(chan error, 1)}
	r.pipe = &Pipe{Socket: filepath.Join(dir, "data.sock"), Stdout: r.stdout, Stderr: r.stderr, StopGrace: 200 * time.Millisecond, TerminationLog: filepath.Join(dir, "termination-log")}
	s := &datasocket.Service{
		Socket: r.pipe.Socket,
		Marker: filepath.Join(dir, "started"),
		Save: func(_ context.Context, in io.Reader) error {
			r.streams++
			r.saved, r.saveErr = io.ReadAll(in)
			return r.saveErr
		},
		Sent:          func(_ int64, err error) { r.sent <- err },
		ShutdownGrace: 5 * time.Second,
	}
	if configure != nil {
		configure(r, s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for i := 0; datasocket.NewClient(s.Socket).Health(ctx) != nil; i++ {
		c.Assert(i < 500, check.Equals, true)
		time.Sleep(10 * time.Millisecond)
	}
	r.stop = func() {
		cancel()
		c.Assert(<-done, check.IsNil)
	}
	return r
}

func restoreFrom(open func() io.Reader) func(*run, *datasocket.Service) {
	return func(_ *run, s *datasocket.Service) {
		s.Save = nil
		s.Open = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(open()), nil }
	}
}

func sh(script string) []string { return []string{"--", "sh", "-c", script} }

func (r *run) main(mode string, args ...string) int {
	return r.pipe.Main(append([]string{mode}, args...))
}

func (s *PipeSuite) TestSendSavesTheOutput(c *check.C) {
	r := newRun(c, nil)
	code := r.main("send", "--", "printf", "%s %s", "a b", "$HOME `id`")
	r.stop()
	c.Assert(code, check.Equals, 0)
	c.Assert(string(r.saved), check.Equals, "a b $HOME `id`")
	c.Assert(r.saveErr, check.IsNil)
}

func (s *PipeSuite) TestSendLargeOutput(c *check.C) {
	r := newRun(c, nil)
	code := r.main("send", sh("echo working >&2; head -c 20000000 /dev/zero")...)
	r.stop()
	c.Assert(code, check.Equals, 0)
	c.Assert(r.saved, check.HasLen, 20000000)
	c.Assert(r.stderr.String(), check.Equals, "working\n")
}

func (s *PipeSuite) TestSendCancelsTheUploadOfAFailedCommand(c *check.C) {
	for _, script := range []string{
		"echo part; exit 3",
		"head -c 1000000 /dev/zero; exit 3",
		// The failure comes long after the output was closed.
		"echo part; exec >&-; sleep 0.2; exit 3",
		// A background process keeps the output open.
		"echo part; sleep 60 & exit 3",
	} {
		r := newRun(c, nil)
		start := time.Now()
		code := r.main("send", sh(script)...)
		r.stop()
		c.Assert(code, check.Equals, 3, check.Commentf(script))
		// If the command fails soon enough, there isn't even a request.
		c.Assert(r.streams == 0 || r.saveErr != nil, check.Equals, true)
		c.Assert(time.Since(start) < 30*time.Second, check.Equals, true)
	}
}

func (s *PipeSuite) TestSendWithoutOutputStartsNoUpload(c *check.C) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{sh("exit 0"), 1},
		{sh("exit 4"), 4},
		{sh("kill -9 $$"), 128 + 9},
		{[]string{"--", "no-such-command"}, 127},
		{[]string{"--", "/no/such/command"}, 127},
		{[]string{"--", "/etc/passwd"}, 126},
	} {
		r := newRun(c, nil)
		c.Check(r.main("send", tc.args...), check.Equals, tc.code, check.Commentf("%v", tc.args))
		r.stop()
		c.Check(r.streams, check.Equals, 0)
	}
}

func (s *PipeSuite) TestSendStopsTheCommandIfTheUploadFails(c *check.C) {
	fail := func(_ *run, s *datasocket.Service) {
		s.Save = func(_ context.Context, in io.Reader) error {
			_, _ = io.ReadFull(in, make([]byte, 10))
			return errors.New("no space left")
		}
	}
	marker := filepath.Join(c.MkDir(), "stopped")
	for _, script := range []string{
		// This command cleans up when it is asked to stop.
		"trap 'echo x >" + marker + "; exit 9' TERM; while :; do echo data; sleep 0.01; done",
		// This one has to be killed.
		"trap '' TERM; while :; do echo data; sleep 0.01; done",
		// This one has already finished.
		"echo data data data",
	} {
		r := newRun(c, fail)
		c.Check(r.main("send", sh(script)...), check.Equals, 1)
		r.stop()
		c.Check(r.stderr.String(), check.Matches, "(?s).*Upload failed.*")
	}
	_, err := os.Stat(marker)
	c.Assert(err, check.IsNil)
}

func (s *PipeSuite) TestSendReportsThatNothingWasPrinted(c *check.C) {
	for script, want := range map[string]string{"true": NothingPrinted, "exit 1": ""} {
		r := newRun(c, nil)
		c.Assert(r.main("send", sh(script)...), check.Equals, 1)
		r.stop()
		message, _ := os.ReadFile(r.pipe.TerminationLog)
		c.Assert(string(message), check.Equals, want)
	}
}

func (s *PipeSuite) TestSendWithoutAService(c *check.C) {
	r := &run{stderr: &syncBuffer{}}
	r.pipe = &Pipe{Socket: filepath.Join(c.MkDir(), "none"), Stderr: r.stderr, StopGrace: time.Second}
	c.Assert(r.main("send", "--", "echo", "data"), check.Equals, 1)
	c.Assert(r.main("receive", "--", "cat"), check.Equals, 1)
}

func (s *PipeSuite) TestSignalsReachTheCommand(c *check.C) {
	r := newRun(c, nil)
	ready := filepath.Join(c.MkDir(), "ready")
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code := r.main("send", sh("trap 'exit 7' TERM; echo part; touch "+ready+"; while :; do sleep 0.01; done")...)
	r.stop()
	c.Assert(code, check.Equals, 7)
	c.Assert(r.streams == 0 || r.saveErr != nil, check.Equals, true)
}

func (s *PipeSuite) TestReceive(c *check.C) {
	want := strings.Repeat("backup data ", 100000)
	for _, tc := range []struct {
		data, script, out string
		code              int
	}{
		{want, "cat", want, 0},
		{"", "cat; echo end", "end\n", 0},
		{want, "cat >/dev/null; exit 5", "", 5},
		// The command stops reading early, but is satisfied.
		{want, "head -c 6", "backup", 0},
	} {
		r := newRun(c, restoreFrom(func() io.Reader { return strings.NewReader(tc.data) }))
		c.Check(r.main("receive", sh(tc.script)...), check.Equals, tc.code)
		c.Check(r.stdout.String() == tc.out, check.Equals, true)
		c.Check(<-r.sent, check.IsNil)
		r.stop()
	}
}

func (s *PipeSuite) TestReceiveOfABrokenDownload(c *check.C) {
	done := filepath.Join(c.MkDir(), "restored")
	broken := restoreFrom(func() io.Reader {
		return io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errors.New("connection lost")))
	})
	for _, script := range []string{
		// The command must never see the end of its input.
		"cat; touch " + done,
		"trap '' TERM; cat; touch " + done,
		// The command has stopped reading, but the backup is still broken.
		"exec <&-; sleep 60",
	} {
		r := newRun(c, broken)
		c.Check(r.main("receive", sh(script)...), check.Equals, 1)
		c.Check(<-r.sent, check.NotNil)
		r.stop()
	}
	_, err := os.Stat(done)
	c.Assert(os.IsNotExist(err), check.Equals, true)
}

func (s *PipeSuite) TestReceiveStopsDownloadingIfTheCommandFails(c *check.C) {
	r := newRun(c, restoreFrom(func() io.Reader { return neverEnding{} }))
	c.Assert(r.main("receive", sh("head -c 10 >/dev/null; exit 6")...), check.Equals, 6)
	c.Assert(<-r.sent, check.NotNil)
	r.stop()
}

type neverEnding struct{}

func (neverEnding) Read(p []byte) (int, error) { return len(p), nil }

func (s *PipeSuite) TestReceiveWithoutABackupStartsNothing(c *check.C) {
	r := newRun(c, func(_ *run, s *datasocket.Service) {
		s.Save = nil
		s.Open = func(context.Context) (io.ReadCloser, error) { return nil, errors.New("no such object") }
	})
	marker := filepath.Join(c.MkDir(), "started")
	c.Assert(r.main("receive", "--", "touch", marker), check.Equals, 1)
	r.stop()
	_, err := os.Stat(marker)
	c.Assert(os.IsNotExist(err), check.Equals, true)

	r = newRun(c, restoreFrom(func() io.Reader { return strings.NewReader("data") }))
	c.Assert(r.main("receive", "--", "no-such-command"), check.Equals, 127)
	r.stop()
}

func (s *PipeSuite) TestInstall(c *check.C) {
	dir := c.MkDir()
	r := &run{stderr: &syncBuffer{}}
	r.pipe = &Pipe{Stderr: r.stderr}
	c.Assert(r.main("install", dir), check.Equals, 0)
	info, err := os.Stat(filepath.Join(dir, Name))
	c.Assert(err, check.IsNil)
	c.Assert(info.Mode().Perm(), check.Equals, os.FileMode(0o755))
	c.Assert(r.main("install", filepath.Join(dir, "missing")), check.Equals, 1)

	// The copy works as the program.
	r = newRun(c, nil)
	cmd, code := r.pipe.start([]string{"env", datasocket.EnvSocket + "=" + r.pipe.Socket, filepath.Join(dir, Name), "send", "--", "echo", "data"}, nil, r.stdout)
	c.Assert(code, check.Equals, 0)
	c.Assert(cmd.wait(), check.Equals, 0)
	cmd.release()
	r.stop()
	c.Assert(string(r.saved), check.Equals, "data\n")
}

func (s *PipeSuite) TestUsage(c *check.C) {
	for _, args := range [][]string{nil, {"send"}, {"send", "--"}, {"serve", "--", "x"}, {"install", "a", "b"}} {
		p := &Pipe{Socket: "x", Stderr: &syncBuffer{}}
		c.Check(p.Main(args), check.Equals, exitUsage, check.Commentf("%v", args))
	}
	p := &Pipe{Stderr: &syncBuffer{}}
	c.Check(p.Main([]string{"send", "echo", "x"}), check.Equals, exitFailed)
}
