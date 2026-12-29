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

package direct

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gopkg.in/check.v1"

	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

// unprivileged gives up the rights of root until the returned function is called,
// so that permissions matter in a test.
func unprivileged(c *check.C) func() {
	if os.Geteuid() != 0 {
		return func() {}
	}
	c.Assert(syscall.Setegid(testUser), check.IsNil)
	c.Assert(syscall.Seteuid(testUser), check.IsNil)
	return func() {
		c.Assert(syscall.Seteuid(0), check.IsNil)
		c.Assert(syscall.Setegid(0), check.IsNil)
	}
}

const testUser = 65532

// newFolder returns a folder that an unprivileged test can use.
func newFolder(c *check.C) string {
	folder, err := os.MkdirTemp("", "folder-")
	c.Assert(err, check.IsNil)
	return folder
}

func write(c *check.C, folder, name, content string, mode os.FileMode) {
	path := filepath.Join(folder, name)
	c.Assert(os.MkdirAll(filepath.Dir(path), 0o755), check.IsNil)
	c.Assert(os.WriteFile(path, []byte(content), 0o600), check.IsNil)
	c.Assert(os.Chmod(path, mode), check.IsNil)
}

func (s *DirectSuite) TestFolder(c *check.C) {
	defer unprivileged(c)()
	ctx := context.Background()
	from, to, dir := newFolder(c), newFolder(c), newFolder(c)
	defer os.RemoveAll(from) //nolint:errcheck
	defer os.RemoveAll(to)   //nolint:errcheck
	defer os.RemoveAll(dir)  //nolint:errcheck
	// Kopia would leave out all of these by default.
	write(c, from, ".kopiaignore", "*.txt\n", 0o644)
	write(c, from, "ignored.txt", "text", 0o640)
	write(c, from, "cache/CACHEDIR.TAG", "Signature: 8a477f597d28d172789f06886806bc55", 0o644)
	write(c, from, "cache/data", "cached", 0o400)
	write(c, from, "a/b/c/deep", strings.Repeat("deep", 1000), 0o755)
	write(c, from, "a/empty", "", 0o644)
	c.Assert(os.Symlink("../nowhere", filepath.Join(from, "a/link")), check.IsNil)
	c.Assert(os.Mkdir(filepath.Join(from, "nothing"), 0o700), check.IsNil)
	// This has no content.
	c.Assert(syscall.Mkfifo(filepath.Join(from, "pipe"), 0o600), check.IsNil)
	old := time.Date(2020, 1, 2, 3, 4, 5, 6000, time.UTC)
	c.Assert(os.Chtimes(filepath.Join(from, "a/b/c/deep"), old, old), check.IsNil)
	c.Assert(os.Chmod(filepath.Join(from, "a/b/c"), 0o500), check.IsNil)
	defer os.Chmod(filepath.Join(from, "a/b/c"), 0o700) //nolint:errcheck

	r := s.mustOpen(c, Options{Create: true, Dir: dir})
	defer r.Close(ctx) //nolint:errcheck
	first, err := r.SaveFolder(ctx, "orders/uploads", map[string]string{"job": "one"}, from)
	c.Assert(err, check.IsNil)

	size, err := r.RestoreFolder(ctx, first.ID, to)
	c.Assert(err, check.IsNil)
	defer os.Chmod(filepath.Join(to, "a/b/c"), 0o700) //nolint:errcheck
	c.Assert(size, check.Equals, first.Size)
	count := 0
	c.Assert(filepath.Walk(from, func(path string, want os.FileInfo, err error) error {
		c.Assert(err, check.IsNil)
		name, _ := filepath.Rel(from, path)
		if name == "." || name == "pipe" {
			return nil
		}
		count++
		got, err := os.Lstat(filepath.Join(to, name))
		c.Assert(err, check.IsNil)
		c.Assert(got.Mode(), check.Equals, want.Mode(), check.Commentf(name))
		// Kopia gives a folder the time of its newest file.
		if want.Mode().IsRegular() {
			c.Assert(got.ModTime().Equal(want.ModTime()), check.Equals, true, check.Commentf(name))
			a, err := os.ReadFile(path)
			c.Assert(err, check.IsNil)
			b, err := os.ReadFile(filepath.Join(to, name))
			c.Assert(err, check.IsNil)
			c.Assert(string(a) == string(b), check.Equals, true, check.Commentf(name))
		}
		return nil
	}), check.IsNil)
	c.Assert(count, check.Equals, 12)
	link, err := os.Readlink(filepath.Join(to, "a/link"))
	c.Assert(err, check.IsNil)
	c.Assert(link, check.Equals, "../nowhere")
	_, err = os.Lstat(filepath.Join(to, "pipe"))
	c.Assert(os.IsNotExist(err), check.Equals, true)

	// Nothing is replaced.
	_, err = r.RestoreFolder(ctx, first.ID, to)
	c.Assert(err, check.NotNil)
	_, err = r.RestoreFolder(ctx, "none", to)
	c.Assert(err, check.Equals, ErrNoSnapshot)
	_, err = r.SaveFolder(ctx, "x", nil, filepath.Join(from, "none"))
	c.Assert(err, check.ErrorMatches, "Failed to open the folder.*")
}

func (s *DirectSuite) TestFilesOfOthers(c *check.C) {
	ctx := context.Background()
	from, to := newFolder(c), newFolder(c)
	defer os.RemoveAll(from) //nolint:errcheck
	defer os.RemoveAll(to)   //nolint:errcheck
	if os.Geteuid() == 0 {
		c.Assert(os.Mkdir(filepath.Join(from, lostAndFound), 0o700), check.IsNil)
	}
	for _, folder := range []string{from, to} {
		c.Assert(os.Chmod(folder, 0o777), check.IsNil)
	}
	undo := unprivileged(c)
	dir := newFolder(c)
	defer os.RemoveAll(dir) //nolint:errcheck
	r := s.mustOpen(c, Options{Create: true, Dir: dir})
	defer r.Close(ctx) //nolint:errcheck
	write(c, from, "good", "good", 0o644)
	good, err := r.SaveFolder(ctx, "x", nil, from)
	c.Assert(err, check.IsNil)
	for _, name := range []string{"1", "2", "3", "4", "5", "6", "7"} {
		write(c, from, "private/"+name, "secret", 0)
	}
	_, err = r.SaveFolder(ctx, "x", nil, from)
	var unreadable *UnreadableError
	c.Assert(errors.As(err, &unreadable), check.Equals, true, check.Commentf("%v", err))
	c.Assert(unreadable.Count, check.Equals, 7)
	c.Assert(unreadable.Files, check.HasLen, maxNamedFiles)
	c.Assert(unreadable.Files[0], check.Matches, "private/.")
	c.Assert(os.Chmod(filepath.Join(from, "private"), 0), check.IsNil)
	_, err = r.SaveFolder(ctx, "x", nil, from)
	c.Assert(errors.As(err, &unreadable), check.Equals, true, check.Commentf("%v", err))
	c.Assert(unreadable.Files, check.DeepEquals, []string{"private"})
	c.Assert(os.Chmod(filepath.Join(from, "private"), 0o700), check.IsNil)
	undo()

	// The volume can't be written.
	c.Assert(os.Chmod(to, 0o555), check.IsNil)
	undo = unprivileged(c)
	_, err = r.RestoreFolder(ctx, good.ID, to)
	undo()
	var writeErr *WriteError
	c.Assert(errors.As(err, &writeErr), check.Equals, true, check.Commentf("%v", err))
	c.Assert(writeErr.File, check.Equals, "good")
	c.Assert(err, check.ErrorMatches, "(?s)the files couldn't be written: .*permission denied.*")

	// Only root can give files to somebody else.
	if os.Geteuid() != 0 {
		return
	}
	c.Assert(os.Chmod(to, 0o777), check.IsNil)
	c.Assert(os.RemoveAll(filepath.Join(from, "private")), check.IsNil)
	c.Assert(os.Chown(filepath.Join(from, "good"), 1234, 1234), check.IsNil)
	other, err := r.SaveFolder(ctx, "x", nil, from)
	c.Assert(err, check.IsNil)
	undo = unprivileged(c)
	_, err = r.RestoreFolder(ctx, other.ID, to)
	undo()
	c.Assert(errors.As(err, &writeErr), check.Equals, true, check.Commentf("%v", err))
	c.Assert(writeErr.File, check.Equals, "good")
	c.Assert(err, check.ErrorMatches, "(?s).*could not change owner.*")

	// The owner of a link fails in another way.
	links := newFolder(c)
	defer os.RemoveAll(links) //nolint:errcheck
	c.Assert(os.Symlink("nowhere", filepath.Join(links, "link")), check.IsNil)
	c.Assert(os.Lchown(filepath.Join(links, "link"), 1234, 1234), check.IsNil)
	other, err = r.SaveFolder(ctx, "x", nil, links)
	c.Assert(err, check.IsNil)
	undo = unprivileged(c)
	_, err = r.RestoreFolder(ctx, other.ID, to)
	undo()
	c.Assert(errors.As(err, &writeErr), check.Equals, true, check.Commentf("%v", err))
	c.Assert(writeErr.File, check.Equals, "link")
}

func (s *DirectSuite) TestNoFolder(c *check.C) {
	ctx := context.Background()
	r := s.mustOpen(c, Options{Create: true})
	_, err := r.SaveFolder(ctx, "x", nil, filepath.Join(c.MkDir(), "missing"))
	c.Assert(err, check.ErrorMatches, "(?s)Failed to open the folder.*")
	_, err = r.RestoreFolder(ctx, "missing", c.MkDir())
	c.Assert(err, check.NotNil)
	// The target is a file.
	from := c.MkDir()
	write(c, from, "file", "content", 0o644)
	saved, err := r.SaveFolder(ctx, "x", nil, from)
	c.Assert(err, check.IsNil)
	_, err = r.RestoreFolder(ctx, saved.ID, filepath.Join(from, "file"))
	c.Assert(err, check.ErrorMatches, "(?s).*already exists and it is not a directory.*")
	content, err := os.ReadFile(filepath.Join(from, "file"))
	c.Assert(err, check.IsNil)
	c.Assert(string(content), check.Equals, "content")
}

func (s *DirectSuite) TestFolderAndBrokenStorage(c *check.C) {
	ctx := context.Background()
	from := c.MkDir()
	write(c, from, "file", "content", 0o644)
	r := s.mustOpen(c, Options{Create: true})
	saved, err := r.SaveFolder(ctx, "x", nil, from)
	c.Assert(err, check.IsNil)
	c.Assert(r.Close(ctx), check.IsNil)
	r = s.mustOpen(c, Options{})
	s.server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Fail(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err = r.RestoreFolder(ctx, saved.ID, c.MkDir())
	c.Assert(err, check.NotNil)
	var writeErr *WriteError
	c.Assert(errors.As(err, &writeErr), check.Equals, false)

	// Kopia reports a failure of the storage as one of a file, too.
	st := &storage{failure: errors.New("access denied")}
	r = &Repository{storage: st}
	for message, want := range map[string]bool{"write error: access denied": true, "permission denied": false} {
		err := r.withStorageFailure(&UnreadableError{Count: 1, Files: []string{"a"}, errors: []string{message}})
		c.Assert(errors.Is(err, ErrStorage), check.Equals, want)
		c.Assert(errors.Is(r.restoreError("/", errors.New(message)), ErrStorage), check.Equals, want)
	}
	c.Assert(r.withStorageFailure(nil), check.IsNil)
	st.failure = nil
	unreadable := &UnreadableError{}
	c.Assert(r.withStorageFailure(unreadable), check.Equals, unreadable)
}
