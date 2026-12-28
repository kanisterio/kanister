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

package function

import (
	"context"
	"os"
	"strings"

	"gopkg.in/check.v1"

	kanister "github.com/kanisterio/kanister/pkg"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/param"
)

const (
	backupVolumeArgs  = "volumeClaim: a\nsnapshotClass: b\nrunAs: {user: '{{ .Options.user }}', group: 2}\n"
	restoreVolumeArgs = "volumeClaim: a\nsize: '{{ .Options.size }}'\nrunAs: {user: 1, group: 2}\n"
	volumeRepository  = "kopia: {repositoryPath: a, passwordSecret: {name: b, key: c}}\n"
	volumeSnapshot    = "kopia: {repositoryPath: a, passwordSecret: {name: b, key: c}, snapshot: '{{ .ArtifactsIn.x.KopiaSnapshot }}'}\n"
)

func volumeFunctions(c *check.C) (backup, restore *volumeFunc) {
	backup = &volumeFunc{streamFunc: streamFunc{name: BackupVolumeFuncName, operation: kandojob.OperationBackupVolume}}
	restore = &volumeFunc{streamFunc: streamFunc{name: RestoreVolumeFuncName, operation: kandojob.OperationRestoreVolume}}
	c.Assert(backup.Name(), check.Equals, "BackupVolume")
	c.Assert(restore.Name(), check.Equals, "RestoreVolume")
	return backup, restore
}

func (s *StreamArgsSuite) TestValidateVolume(c *check.C) {
	backup, restore := volumeFunctions(c)
	for _, tc := range []struct {
		f    *volumeFunc
		text string
		want string
	}{
		{backup, backupVolumeArgs + volumeRepository, ""},
		{backup, backupVolumeArgs + volumeRepository + "timeout: 2h\nkandoResources: {limits: {memory: 1Gi}}\npodLabels: {a: b}\npodAnnotations: {a: b}", ""},
		// The repository can come from the Profile.
		{backup, backupVolumeArgs, ""},
		{backup, backupVolumeArgs + volumeSnapshot, ".*isn't an argument of a backup.*"},
		{backup, strings.Replace(backupVolumeArgs, "snapshotClass: b", "", 1) + volumeRepository, ".*snapshotClass.*"},
		{backup, strings.Replace(backupVolumeArgs, "group: 2", "group: me", 1) + volumeRepository, ".*has to be a number.*"},
		{backup, backupVolumeArgs + volumeRepository + "container: {image: a}", ".*container.*"},
		{backup, backupVolumeArgs + volumeRepository + "size: 1Gi", ".*size.*"},
		{backup, backupVolumeArgs + volumeRepository + "timeout: soon", ".*timeout isn't a valid duration.*"},
		{backup, backupVolumeArgs + volumeRepository + "podLabels: {'a b': c}", ".*(?i)label.*"},
		{backup, backupVolumeArgs + volumeRepository + "kandoResources: {memory: 1Gi}", ".*kandoResources.*"},
		{restore, restoreVolumeArgs + volumeSnapshot, ""},
		{restore, restoreVolumeArgs + volumeSnapshot + "storageClass: d", ""},
		{restore, restoreVolumeArgs + volumeRepository, ".*kopia.snapshot is required.*"},
		{restore, restoreVolumeArgs, ".*kopia.*"},
		{restore, strings.Replace(restoreVolumeArgs, "size:", "storageClass:", 1) + volumeSnapshot, ".*size.*"},
	} {
		err := tc.f.Validate(streamArgs(c, tc.text))
		if tc.want == "" {
			c.Assert(err, check.IsNil, check.Commentf("%s", tc.text))
		} else {
			c.Assert(err, check.ErrorMatches, "(?s)"+tc.want, check.Commentf("%s", tc.text))
		}
	}
	c.Assert(backup.ValidateRawArgs(nil), check.IsNil)
}

func (s *StreamArgsSuite) TestVolumeSpec(c *check.C) {
	backup, restore := volumeFunctions(c)
	spec := backup.spec(streamArgs(c, "volumeClaim: a\nsnapshotClass: b\nrunAs: {user: 1}\nkandoResources: {limits: {}}"))
	c.Assert(spec.Volume, check.DeepEquals, map[string]any{"volumeClaim": "a", "snapshotClass": "b", "runAs": map[string]any{"user": 1.0}})
	c.Assert(spec.Kopia, check.DeepEquals, map[string]any{})
	c.Assert(spec.KandoResources, check.NotNil)
	c.Assert(spec.Operation, check.Equals, kandojob.OperationBackupVolume)
	spec = restore.spec(streamArgs(c, "volumeClaim: a\nstorageClass: b\nsize: 1Gi\nkopia: {snapshot: c}"))
	c.Assert(spec.Volume, check.DeepEquals, map[string]any{"volumeClaim": "a", "storageClass": "b", "size": "1Gi"})
	c.Assert(spec.Kopia, check.DeepEquals, map[string]any{"snapshot": "c"})
	c.Assert(spec.Operation, check.Equals, kandojob.OperationRestoreVolume)
}

func (s *StreamArgsSuite) TestVolumeNeedsACluster(c *check.C) {
	backup, _ := volumeFunctions(c)
	defer os.Setenv("KUBECONFIG", os.Getenv("KUBECONFIG")) //nolint:errcheck
	c.Assert(os.Setenv("KUBECONFIG", "/does/not/exist"), check.IsNil)
	_, err := backup.Exec(context.Background(), param.TemplateParams{}, streamArgs(c, backupVolumeArgs))
	c.Assert(err, check.ErrorMatches, ".*Failed to create Kubernetes client.*")
}

func (s *StreamArgsSuite) TestVolumeOutput(c *check.C) {
	backup, restore := volumeFunctions(c)
	result := &kandojob.Result{Path: "p", Size: 3, Snapshot: "id"}
	out, err := backup.output(requestOf(backup), result)
	c.Assert(err, check.IsNil)
	c.Assert(out, check.DeepEquals, map[string]any{
		"size": int64(3), "repositoryPath": "p", "kopiaSnapshot": `{"id":"id","logicalSize":3,"physicalSize":0}`,
		FunctionOutputVersion: kanister.DefaultVersion,
	})
	out, err = restore.output(requestOf(restore), result)
	c.Assert(err, check.IsNil)
	c.Assert(out, check.DeepEquals, map[string]any{"size": int64(3), FunctionOutputVersion: kanister.DefaultVersion})
}

func requestOf(f *volumeFunc) jobpod.Request { return jobpod.Request{Spec: f.spec(map[string]any{})} }
