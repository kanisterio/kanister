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

package kando

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"gopkg.in/check.v1"
)

// PullSuite runs the pull commands against a small stand-in for S3.
type PullSuite struct {
	server  *httptest.Server
	profile string
}

var _ = check.Suite(&PullSuite{})

const oldContent = "the old content"

func (s *PullSuite) SetUpSuite(c *check.C) {
	objects := map[string]string{
		"/bucket":         "",
		"/bucket/shorter": "new",
		"/bucket/longer":  "the new content, and more of it",
		"/bucket/empty":   "",
		"/bucket/broken":  "never sent",
	}
	for _, name := range []string{"shorter", "longer", "empty", "broken", "missing"} {
		// A chronicle manifest holds the name of the object with the data
		objects["/bucket/manifest-"+name] = name
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, ok := objects[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"etag"`)
		if r.Method == http.MethodGet && r.URL.Path == "/bucket/broken" {
			// Drop the connection after the headers, before the first byte
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, content)
	}))
	s.profile = fmt.Sprintf(`{"Location":{"type":"s3Compliant","bucket":"bucket","endpoint":%q,"region":"us-east-1"},`+
		`"Credential":{"Type":"keyPair","KeyPair":{"ID":"id","Secret":"secret"}}}`, s.server.URL)
}

func (s *PullSuite) TearDownSuite(c *check.C) {
	s.server.Close()
}

func runPull(command, profile, path, target string) error {
	if command == "chronicle" {
		path = "manifest-" + path
	}
	root := newRootCommand()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetArgs([]string{command, "pull", "--profile", profile, "--path", path, target})
	return root.Execute()
}

func (s *PullSuite) TestPullToExistingFile(c *check.C) {
	for _, command := range []string{"location", "chronicle"} {
		for _, tc := range []struct {
			path     string
			profile  string
			expected string
			fails    bool
		}{
			{path: "shorter", profile: s.profile, expected: "new"},
			{path: "longer", profile: s.profile, expected: "the new content, and more of it"},
			{path: "empty", profile: s.profile, expected: ""},
			{path: "missing", profile: s.profile, expected: oldContent, fails: true},
			{path: "no-manifest", profile: s.profile, expected: oldContent, fails: true},
			{path: "broken", profile: s.profile, expected: oldContent, fails: true},
			{path: "shorter", profile: "{", expected: oldContent, fails: true},
			{path: "shorter", profile: "{}", expected: oldContent, fails: true},
		} {
			comment := check.Commentf("%s pull of %q, profile %s", command, tc.path, tc.profile)
			target := filepath.Join(c.MkDir(), "dump.sql")
			c.Assert(os.WriteFile(target, []byte(oldContent), 0600), check.IsNil)

			err := runPull(command, tc.profile, tc.path, target)
			c.Check(err != nil, check.Equals, tc.fails, comment)

			got, err := os.ReadFile(target)
			c.Assert(err, check.IsNil)
			c.Check(string(got), check.Equals, tc.expected, comment)
		}
	}
}

func (s *PullSuite) TestPullToOtherTargets(c *check.C) {
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()

	for _, command := range []string{"location", "chronicle"} {
		// A file that is not there yet
		target := filepath.Join(c.MkDir(), "dump.sql")
		c.Assert(runPull(command, s.profile, "shorter", target), check.IsNil)
		got, err := os.ReadFile(target)
		c.Assert(err, check.IsNil)
		c.Check(string(got), check.Equals, "new")

		// A named pipe
		pipe := filepath.Join(c.MkDir(), "pipe")
		c.Assert(syscall.Mkfifo(pipe, 0600), check.IsNil)
		r, err := os.OpenFile(pipe, os.O_RDWR, 0)
		c.Assert(err, check.IsNil)
		c.Assert(runPull(command, s.profile, "shorter", pipe), check.IsNil)
		buf := make([]byte, 10)
		n, err := r.Read(buf)
		c.Assert(err, check.IsNil)
		c.Check(string(buf[:n]), check.Equals, "new")
		c.Assert(r.Close(), check.IsNil)

		// Stdout sent to a file that another command wrote to first
		log, err := os.CreateTemp(c.MkDir(), "log")
		c.Assert(err, check.IsNil)
		_, err = log.WriteString("first line\n")
		c.Assert(err, check.IsNil)
		os.Stdout = log
		c.Assert(runPull(command, s.profile, "shorter", "-"), check.IsNil)
		// This is what /dev/stdout opens
		c.Assert(runPull(command, s.profile, "shorter", log.Name()), check.IsNil)
		got, err = os.ReadFile(log.Name())
		c.Assert(err, check.IsNil)
		c.Check(string(got), check.Equals, "newst line\nnew")
		c.Assert(log.Close(), check.IsNil)
		os.Stdout = stdout
	}
}

func (s *PullSuite) TestPullWhenStdoutCannotBeDescribed(c *check.C) {
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	closed, err := os.CreateTemp(c.MkDir(), "closed")
	c.Assert(err, check.IsNil)
	c.Assert(closed.Close(), check.IsNil)
	os.Stdout = closed

	for _, command := range []string{"location", "chronicle"} {
		// There is no telling whether a file is the one stdout goes to, so
		// the pull fails and the file is left as it was
		target := filepath.Join(c.MkDir(), "dump.sql")
		c.Assert(os.WriteFile(target, []byte(oldContent), 0600), check.IsNil)
		err := runPull(command, s.profile, "shorter", target)
		c.Check(err, check.ErrorMatches, "(?s).*failed to describe file stdout.*")
		got, err := os.ReadFile(target)
		c.Assert(err, check.IsNil)
		c.Check(string(got), check.Equals, oldContent)

		// A pipe is never cut, so it needs no look at stdout
		pipe := filepath.Join(c.MkDir(), "pipe")
		c.Assert(syscall.Mkfifo(pipe, 0600), check.IsNil)
		r, err := os.OpenFile(pipe, os.O_RDWR, 0)
		c.Assert(err, check.IsNil)
		c.Assert(runPull(command, s.profile, "shorter", pipe), check.IsNil)
		buf := make([]byte, 10)
		n, err := r.Read(buf)
		c.Assert(err, check.IsNil)
		c.Check(string(buf[:n]), check.Equals, "new")
		c.Assert(r.Close(), check.IsNil)
	}
}
