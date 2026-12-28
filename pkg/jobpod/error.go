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

package jobpod

import (
	"context"
	"fmt"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

// Reason says why a run failed. It is part of the status of an ActionSet and a
// label of a metric, so the list is fixed.
type Reason string

const (
	// ReasonInputNotReadable means that a Secret or ConfigMap is missing, or
	// that Kanister isn't allowed to read it.
	ReasonInputNotReadable Reason = "InputNotReadable"
	// ReasonPodRejected means that Kanister or Kubernetes refused the pod.
	ReasonPodRejected Reason = "PodRejected"
	// ReasonPodNotStarted means that the user's container didn't start in time.
	ReasonPodNotStarted Reason = "PodNotStarted"
	// ReasonCommandFailed means that the user's command exited non-zero.
	ReasonCommandFailed Reason = "CommandFailed"
	// ReasonCommandOutOfMemory means that the user's container ran out of memory.
	ReasonCommandOutOfMemory Reason = "CommandOutOfMemory"
	// ReasonNoDataSaved means that the command succeeded without sending data.
	ReasonNoDataSaved Reason = "NoDataSaved"
	// ReasonUploadFailed means that the storage didn't take the backup.
	ReasonUploadFailed Reason = "UploadFailed"
	// ReasonRepositoryUnavailable means that the Kopia repository can't be used.
	ReasonRepositoryUnavailable Reason = "RepositoryUnavailable"
	// ReasonDownloadFailed means that the backup couldn't be read.
	ReasonDownloadFailed Reason = "DownloadFailed"
	// ReasonDeleteFailed means that a snapshot couldn't be deleted.
	ReasonDeleteFailed Reason = "DeleteFailed"
	// ReasonSnapshotFailed means that the app's volume has no usable snapshot.
	ReasonSnapshotFailed Reason = "SnapshotFailed"
	// ReasonVolumeNotReady means that a volume couldn't be created or handed over.
	ReasonVolumeNotReady Reason = "VolumeNotReady"
	// ReasonFilesUnreadable means that kando can't read all files of a volume.
	ReasonFilesUnreadable Reason = "FilesUnreadable"
	// ReasonFilesNotRestored means that kando can't write all files of a backup, or
	// can't give them their owners.
	ReasonFilesNotRestored Reason = "FilesNotRestored"
	// ReasonKandoFailed means that the kando container crashed.
	ReasonKandoFailed Reason = "KandoFailed"
	// ReasonTimedOut means that the run took longer than its timeout.
	ReasonTimedOut Reason = "TimedOut"
	// ReasonPodLost means that the pod was deleted or evicted, or its node failed.
	ReasonPodLost Reason = "PodLost"
	// ReasonControllerRestarted means that the controller stopped during the run.
	ReasonControllerRestarted Reason = "ControllerRestarted"
	// ReasonCanceled means that the ActionSet was deleted during the run.
	ReasonCanceled Reason = "Canceled"
	// ReasonInternalError covers problems of Kanister itself.
	ReasonInternalError Reason = "InternalError"
)

// Reasons returns all reasons.
func Reasons() []Reason {
	return []Reason{
		ReasonInputNotReadable, ReasonPodRejected, ReasonPodNotStarted, ReasonCommandFailed,
		ReasonCommandOutOfMemory, ReasonNoDataSaved, ReasonUploadFailed, ReasonRepositoryUnavailable,
		ReasonDownloadFailed, ReasonDeleteFailed, ReasonSnapshotFailed, ReasonVolumeNotReady,
		ReasonFilesUnreadable, ReasonFilesNotRestored, ReasonKandoFailed, ReasonTimedOut, ReasonPodLost,
		ReasonControllerRestarted, ReasonCanceled, ReasonInternalError,
	}
}

// RunError is why a run failed. Its message is made of fixed text and the names
// of objects, so it can be shown to anyone who may read the ActionSet.
type RunError struct {
	Reason  Reason
	Message string
	// ExitCode is that of the user's container, if it exited.
	ExitCode *int32

	// cause goes to the log of the controller. It never has the output of a
	// container.
	cause error
}

func (e *RunError) Error() string {
	return fmt.Sprintf("%s: %s", e.Reason, e.Message)
}

// Cause returns the error behind the failure, which can be nil. It can have
// details that don't belong in an ActionSet.
func (e *RunError) Cause() error {
	return e.cause
}

func fail(reason Reason, cause error, format string, args ...any) *RunError {
	return &RunError{Reason: reason, Message: fmt.Sprintf(format, args...), cause: cause}
}

// Reporter records the state of a run. The first call is before the pod is
// created, and the run doesn't start if it fails. The second is at the end.
type Reporter func(ctx context.Context, run crv1alpha1.PhaseRun) error

type reporterKey struct{}

// WithReporter returns a context whose runs are reported.
func WithReporter(ctx context.Context, r Reporter) context.Context {
	return context.WithValue(ctx, reporterKey{}, r)
}

// Report records the state of a run with the Reporter of the context, if it has one.
func Report(ctx context.Context, run crv1alpha1.PhaseRun) error {
	if r, ok := ctx.Value(reporterKey{}).(Reporter); ok {
		return r(ctx, run)
	}
	return nil
}
