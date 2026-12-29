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

package kandojob

import (
	"context"
	"os"
	"path/filepath"
	"syscall"

	"gopkg.in/check.v1"
)

func (s *JobSuite) TestVolume(c *check.C) {
	run := func(op Operation, kopia Kopia, folder string) *Result {
		job, log := s.newKopiaJob(c, op, kopia)
		job.Config.Volume = &Volume{Folder: folder, Source: "orders/uploads"}
		_ = job.Run(context.Background())
		result, err := FindResult(log)
		c.Assert(err, check.IsNil)
		return result
	}
	from := c.MkDir()
	c.Assert(os.WriteFile(filepath.Join(from, "file"), []byte("content"), 0o640), check.IsNil)
	saved := run(OperationBackupVolume, Kopia{Job: "one"}, from)
	c.Assert(saved.Snapshot == "", check.Equals, false)
	c.Assert(saved, check.DeepEquals, &Result{Path: "kopia/orders", Size: 7, Snapshot: saved.Snapshot})

	to := c.MkDir()
	restored := run(OperationRestoreVolume, Kopia{Snapshot: saved.Snapshot}, to)
	c.Assert(restored, check.DeepEquals, saved)
	data, err := os.ReadFile(filepath.Join(to, "file"))
	c.Assert(err, check.IsNil)
	c.Assert(string(data), check.Equals, "content")

	c.Assert(run(OperationRestoreVolume, Kopia{Snapshot: "none"}, to).Reason, check.Equals, ReasonDownloadFailed)
	c.Assert(run(OperationBackupVolume, Kopia{Job: "two"}, filepath.Join(from, "none")).Reason, check.Equals, ReasonUploadFailed)
	// The folder isn't one, so nothing can be written to it.
	res := run(OperationRestoreVolume, Kopia{Snapshot: saved.Snapshot}, filepath.Join(from, "file", "x"))
	c.Assert(res.Reason, check.Equals, ReasonFilesNotRestored, check.Commentf("%+v", res))

	for _, op := range []Operation{OperationBackupVolume, OperationRestoreVolume} {
		job, log := s.newKopiaJob(c, op, Kopia{Snapshot: "x"})
		c.Assert(job.Run(context.Background()), check.NotNil)
		res, err := FindResult(log)
		c.Assert(err, check.IsNil)
		c.Assert(res.Reason, check.Equals, ReasonInternal)
		// There is no place for the cache.
		job, log = s.newKopiaJob(c, op, Kopia{Snapshot: "x"})
		job.Config.Volume = &Volume{Folder: from}
		job.CacheDir = filepath.Join(from, "none")
		c.Assert(job.Run(context.Background()), check.NotNil)
		res, err = FindResult(log)
		c.Assert(err, check.IsNil)
		c.Assert(res.Succeeded(), check.Equals, false)
	}
}

func (s *JobSuite) TestUnreadableFilesAreNamed(c *check.C) {
	base := c.MkDir()
	from, cache := filepath.Join(base, "from"), filepath.Join(base, "cache")
	c.Assert(os.Mkdir(from, 0o755), check.IsNil)
	c.Assert(os.Mkdir(cache, 0o755), check.IsNil)
	private := filepath.Join(from, "private")
	c.Assert(os.WriteFile(private, nil, 0), check.IsNil)
	job, log := s.newKopiaJob(c, OperationBackupVolume, Kopia{Job: "one"})
	job.Config.Volume = &Volume{Folder: from, Source: "x"}
	job.CacheDir = cache
	creds, err := ReadCredentials(job.CredentialsPath)
	c.Assert(err, check.IsNil)
	job.CredentialsPath = filepath.Join(base, CredentialsFile)
	writeJSON(c, job.CredentialsPath, creds)
	if os.Geteuid() == 0 {
		// Root could read the file.
		c.Assert(os.Chmod(filepath.Dir(base), 0o755), check.IsNil)
		c.Assert(os.Chmod(base, 0o755), check.IsNil)
		c.Assert(os.Chown(cache, 65532, 65532), check.IsNil)
		c.Assert(os.Chown(job.CredentialsPath, 65532, 65532), check.IsNil)
		c.Assert(syscall.Seteuid(65532), check.IsNil)
		defer syscall.Seteuid(0) //nolint:errcheck
	}
	c.Assert(job.Run(context.Background()), check.NotNil)
	res, err := FindResult(log)
	c.Assert(err, check.IsNil)
	c.Assert(res.Reason, check.Equals, ReasonFilesUnreadable)
	c.Assert(res.Files, check.DeepEquals, []string{"private"})
}

func (s *JobSuite) TestOperations(c *check.C) {
	for _, op := range Operations() {
		c.Assert(op.IsBackup() && op.IsRestore(), check.Equals, false)
		c.Assert(op.UsesStream(), check.Equals, op == OperationBackup || op == OperationRestore)
	}
	c.Assert(OperationBackupVolume.IsBackup(), check.Equals, true)
	c.Assert(OperationRestoreVolume.IsRestore(), check.Equals, true)
}
