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

	kanister "github.com/kanisterio/kanister/pkg"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/utils"
)

const (
	// BackupVolumeFuncName gives the function name
	BackupVolumeFuncName = "BackupVolume"
	// RestoreVolumeFuncName gives the function name
	RestoreVolumeFuncName = "RestoreVolume"

	// VolumeClaimArg names the volume claim, in the namespace of the app
	VolumeClaimArg = "volumeClaim"
	// VolumeSnapshotClassArg is the VolumeSnapshotClass for a backup
	VolumeSnapshotClassArg = "snapshotClass"
	// VolumeStorageClassArg is the StorageClass of a restored volume
	VolumeStorageClassArg = "storageClass"
	// VolumeSizeArg is the size of a restored volume
	VolumeSizeArg = "size"
	// VolumeRunAsArg has the user and the group that own the files
	VolumeRunAsArg = "runAs"
)

func init() {
	_ = kanister.Register(&volumeFunc{streamFunc: streamFunc{name: BackupVolumeFuncName, operation: kandojob.OperationBackupVolume}})
	_ = kanister.Register(&volumeFunc{streamFunc: streamFunc{name: RestoreVolumeFuncName, operation: kandojob.OperationRestoreVolume}})
}

var (
	_ kanister.Func            = (*volumeFunc)(nil)
	_ kanister.RawArgValidator = (*volumeFunc)(nil)
)

// volumeFunc copies the files on a volume to a Kopia repository, or back to a new
// volume. It needs no image of the user.
type volumeFunc struct {
	streamFunc
}

// volumeArgs returns the arguments that describe the volume.
func (f *volumeFunc) volumeArgs() []string {
	if f.operation == kandojob.OperationBackupVolume {
		return []string{VolumeClaimArg, VolumeSnapshotClassArg, VolumeRunAsArg}
	}
	return []string{VolumeClaimArg, VolumeStorageClassArg, VolumeSizeArg, VolumeRunAsArg}
}

func (f *volumeFunc) RequiredArgs() []string {
	if f.operation == kandojob.OperationBackupVolume {
		return f.volumeArgs()
	}
	return []string{VolumeClaimArg, VolumeSizeArg, VolumeRunAsArg, StreamKopiaArg}
}

func (f *volumeFunc) Arguments() []string {
	return append(f.volumeArgs(), StreamKopiaArg, StreamTimeoutArg, StreamKandoResourcesArg, PodLabelsArg, PodAnnotationsArg)
}

func (f *volumeFunc) Validate(args map[string]any) error {
	if err := ValidatePodLabelsAndAnnotations(f.Name(), args); err != nil {
		return err
	}
	if err := utils.CheckSupportedArgs(f.Arguments(), args); err != nil {
		return err
	}
	if err := utils.CheckRequiredArgs(f.RequiredArgs(), args); err != nil {
		return err
	}
	if err := validateTimeout(args); err != nil {
		return err
	}
	spec := f.spec(args)
	if err := jobpod.ValidateKopia(f.operation, spec.Kopia); err != nil {
		return err
	}
	if err := jobpod.ValidateVolume(spec.Volume); err != nil {
		return err
	}
	return spec.Validate()
}

// ValidateRawArgs implements kanister.RawArgValidator. There is no command, so
// every argument can have templates.
func (*volumeFunc) ValidateRawArgs(map[string]any) error { return nil }

func (f *volumeFunc) spec(args map[string]any) jobpod.Spec {
	volume := map[string]any{}
	for _, name := range f.volumeArgs() {
		if v, ok := args[name]; ok {
			volume[name] = v
		}
	}
	// The profile of a Kopia server needs no more settings.
	kopiaArg := args[StreamKopiaArg]
	if kopiaArg == nil {
		kopiaArg = map[string]any{}
	}
	return jobpod.Spec{
		Operation:      f.operation,
		KandoResources: args[StreamKandoResourcesArg],
		Kopia:          kopiaArg,
		Volume:         volume,
	}
}

func (f *volumeFunc) Exec(ctx context.Context, tp param.TemplateParams, args map[string]any) (map[string]any, error) {
	return f.run(ctx, args, jobpod.Request{Spec: f.spec(args), Params: tp})
}
