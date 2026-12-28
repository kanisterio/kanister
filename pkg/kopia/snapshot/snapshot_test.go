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

package snapshot

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/upload"
	"gopkg.in/check.v1"
)

func Test(t *testing.T) { check.TestingT(t) }

type SnapshotSuite struct{}

var _ = check.Suite(&SnapshotSuite{})

func newRepository(c *check.C) repo.Repository {
	ctx := context.Background()
	storage, err := filesystem.New(ctx, &filesystem.Options{Path: c.MkDir()}, true)
	c.Assert(err, check.IsNil)
	c.Assert(repo.Initialize(ctx, storage, &repo.NewRepositoryOptions{}, "password"), check.IsNil)
	config := filepath.Join(c.MkDir(), "repository.config")
	c.Assert(repo.Connect(ctx, config, storage, "password", &repo.ConnectOptions{
		CachingOptions: content.CachingOptions{CacheDirectory: c.MkDir()},
	}), check.IsNil)
	rep, err := repo.Open(ctx, config, "password", &repo.Options{})
	c.Assert(err, check.IsNil)
	return rep
}

func (s *SnapshotSuite) TestOnlyCompleteSnapshotsAreSaved(c *check.C) {
	ctx := context.Background()
	rep := newRepository(c)
	defer rep.Close(ctx) //nolint:errcheck
	info := snapshot.SourceInfo{UserName: "u", Host: "h", Path: "/x"}
	save := func(in io.Reader) (id string, size int64, err error) {
		_, w, err := rep.NewWriter(ctx, repo.WriteSessionOptions{})
		c.Assert(err, check.IsNil)
		defer w.Close(ctx) //nolint:errcheck
		root := virtualfs.NewStaticDirectory("x", []fs.Entry{virtualfs.StreamingFileFromReader("data", io.NopCloser(in))})
		return SnapshotSource(ctx, w, upload.NewUploader(w), info, root, "test")
	}
	saved := func() int {
		c.Assert(rep.Refresh(ctx), check.IsNil)
		all, err := snapshot.ListSnapshots(ctx, rep, info)
		c.Assert(err, check.IsNil)
		return len(all)
	}
	_, _, err := save(io.MultiReader(strings.NewReader("begin"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	c.Assert(err, check.ErrorMatches, "(?s).*unexpected EOF.*")
	c.Assert(saved(), check.Equals, 0)
	id, size, err := save(strings.NewReader("data"))
	c.Assert(err, check.IsNil)
	c.Assert(id == "", check.Equals, false)
	c.Assert(size, check.Equals, int64(4))
	c.Assert(saved(), check.Equals, 1)

	c.Assert(checkComplete(&snapshot.Manifest{IncompleteReason: "canceled"}), check.ErrorMatches, ".*incomplete.*")
}
