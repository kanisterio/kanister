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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kandopipe"
)

const (
	// kandoRestartLimit is how often kando may crash before the user's command
	// starts. The pod would otherwise wait until its timeout.
	kandoRestartLimit = 3

	seeKandoLog      = "The log of the kando container says why"
	seeControllerLog = "The log of the controller says why"

	reasonOOMKilled        = "OOMKilled"
	reasonDeadlineExceeded = "DeadlineExceeded"
	reasonStartError       = "StartError"

	// exitKilled is the exit code of a command that was stopped with SIGKILL. The
	// kernel does so when memory runs out. Kubernetes sets reasonOOMKilled only if
	// it learns about that before the container has ended.
	exitKilled = 137
)

func containerStatus(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range statuses {
		if statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

// kandoStatus returns the status of the kando container. It is the only container
// if there is no command.
func kandoStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	if s := containerStatus(pod.Status.InitContainerStatuses, kandoContainer); s != nil {
		return s
	}
	return containerStatus(pod.Status.ContainerStatuses, kandoContainer)
}

// commandStatus returns the status of the container with the user's command. It
// is the only one that isn't an init container.
func commandStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	if len(pod.Status.ContainerStatuses) == 0 {
		return nil
	}
	return &pod.Status.ContainerStatuses[0]
}

func commandStarted(pod *corev1.Pod) bool {
	s := commandStatus(pod)
	return s != nil && (s.State.Running != nil || s.State.Terminated != nil)
}

func finished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// deletedLongAgo returns whether a pod that someone deleted should be gone by
// now. It never goes if its node has failed.
func deletedLongAgo(pod *corev1.Pod) bool {
	// The timestamp includes the grace period.
	return pod.DeletionTimestamp != nil && time.Since(pod.DeletionTimestamp.Time) > 30*time.Second
}

func kandoKeepsCrashing(pod *corev1.Pod) bool {
	s := containerStatus(pod.Status.InitContainerStatuses, kandoContainer)
	return s != nil && s.RestartCount >= kandoRestartLimit && !commandStarted(pod)
}

// evaluate decides whether a run succeeded. That takes both the exit code of the
// command and the result of kando, because either alone can look fine after a
// failure.
func evaluate(op kandojob.Operation, o outcome, result *kandojob.Result) *RunError {
	failure := explain(op, o, result)
	if failure == nil {
		return nil
	}
	if o.pod != nil && commandStarted(o.pod) && !kandoOnly(op) {
		if t := commandStatus(o.pod).State.Terminated; t != nil && failure.ExitCode == nil {
			failure.ExitCode = &t.ExitCode
		}
		if op == kandojob.OperationRestore {
			failure.Message += ". The target may be partly restored"
		}
	}
	return failure
}

func explain(op kandojob.Operation, o outcome, result *kandojob.Result) *RunError {
	if o.pod != nil && finished(o.pod) {
		return explainFinished(op, o.pod, result, o.logErr)
	}
	switch {
	case o.canceled:
		return fail(ReasonCanceled, nil, "the ActionSet was deleted during the run")
	case o.crashing:
		return fail(ReasonKandoFailed, nil, "the kando container crashed %d times before it was ready", kandoRestartLimit)
	case o.stuck && o.noVolume:
		return fail(ReasonVolumeNotReady, nil, "the volume of the pod wasn't created in time")
	case o.stuck:
		return fail(ReasonPodNotStarted, nil, "the %s container didn't start in time%s", mainContainer(op), waitingFor(o.pod))
	case o.late:
		return fail(ReasonTimedOut, nil, "the pod didn't end in time")
	default:
		return fail(ReasonPodLost, nil, "the pod was deleted, or its node failed")
	}
}

// waitingFor returns the reasons that Kubernetes gives for a pod that doesn't
// start. They are codes such as ErrImagePull.
func waitingFor(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range statuses {
			if w := statuses[i].State.Waiting; w != nil && w.Reason != "" && w.Reason != "PodInitializing" {
				return ": " + w.Reason + " in the container " + statuses[i].Name
			}
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return ": no node fits the pod"
		}
	}
	return ""
}

func explainFinished(op kandojob.Operation, pod *corev1.Pod, result *kandojob.Result, logErr error) *RunError {
	var exit *corev1.ContainerStateTerminated
	if s := commandStatus(pod); s != nil {
		exit = s.State.Terminated
	}
	switch {
	case exit != nil && exit.ExitCode == 0 && exit.Reason != reasonOOMKilled && result.Succeeded():
		return nil
	case pod.Status.Reason == reasonDeadlineExceeded:
		return fail(ReasonTimedOut, nil, "the run took longer than its timeout")
	case pod.Status.Reason != "" && !commandStarted(pod):
		return fail(ReasonPodNotStarted, nil, "the node refused the pod: %s", pod.Status.Reason)
	case pod.Status.Reason != "":
		return fail(ReasonPodLost, nil, "the node stopped the pod: %s", pod.Status.Reason)
	case exit == nil:
		return fail(ReasonKandoFailed, nil, "the pod ended before the %s container started", mainContainer(op))
	}
	if failure := explainKando(result); failure != nil {
		return failure
	}
	if kandoOnly(op) {
		return explainKandoExit(exit, logErr)
	}
	return explainCommand(op, pod, exit, result, logErr)
}

// explainKandoExit is for pods in which only kando runs, and gave no reason.
func explainKandoExit(exit *corev1.ContainerStateTerminated, logErr error) *RunError {
	if exit.Reason == reasonOOMKilled {
		return fail(ReasonKandoFailed, logErr, "the kando container ran out of memory")
	}
	return fail(ReasonKandoFailed, logErr, "the kando container ended without a result")
}

func explainCommand(op kandojob.Operation, pod *corev1.Pod, exit *corev1.ContainerStateTerminated, result *kandojob.Result, logErr error) *RunError {
	switch {
	case exit.Reason == reasonOOMKilled:
		return fail(ReasonCommandOutOfMemory, nil, "the %s container ran out of memory", op)
	case result == nil && kandoCrashed(pod):
		return fail(ReasonKandoFailed, nil, "the kando container crashed during the run")
	case exit.Reason == reasonStartError:
		return fail(ReasonCommandFailed, nil, "the %s command couldn't be started", op)
	case exit.ExitCode == exitKilled:
		return fail(ReasonCommandFailed, nil, "the %s command was killed (exit code %d). It may have run out of memory", op, exit.ExitCode)
	case exit.ExitCode != 0 && !strings.Contains(exit.Message, kandopipe.NothingPrinted):
		return fail(ReasonCommandFailed, nil, "the %s command exited with code %d", op, exit.ExitCode)
	case logErr != nil:
		return fail(ReasonInternalError, logErr, "the result in the log of the kando container couldn't be read")
	case op == kandojob.OperationRestore:
		return fail(ReasonCommandFailed, nil, "the restore command ended without reading the whole backup")
	default:
		return fail(ReasonNoDataSaved, nil, "the backup command succeeded, but it sent no data")
	}
}

// explainKando reports what kando knows better than the command, which also fails
// if the storage does.
func explainKando(result *kandojob.Result) *RunError {
	if result == nil {
		return nil
	}
	switch result.Reason {
	case kandojob.ReasonUploadFailed:
		return fail(ReasonUploadFailed, nil, "the storage didn't take the backup. "+seeKandoLog)
	case kandojob.ReasonDownloadFailed:
		return fail(ReasonDownloadFailed, nil, "the backup couldn't be read. "+seeKandoLog)
	case kandojob.ReasonRepositoryUnavailable:
		return fail(ReasonRepositoryUnavailable, nil, "the Kopia repository can't be opened. "+seeKandoLog)
	case kandojob.ReasonDeleteFailed:
		return fail(ReasonDeleteFailed, nil, "the snapshot couldn't be deleted. "+seeKandoLog)
	case kandojob.ReasonFilesUnreadable:
		return fail(ReasonFilesUnreadable, nil, "kando can't read all files of the volume%s. Check runAs", firstFiles(result))
	case kandojob.ReasonFilesNotRestored:
		return fail(ReasonFilesNotRestored, nil, "kando can't write all files, or can't give them their owners%s. Check runAs. "+seeKandoLog, firstFiles(result))
	case kandojob.ReasonInternal:
		return fail(ReasonKandoFailed, nil, "the kando container failed. "+seeKandoLog)
	default:
		return nil
	}
}

func firstFiles(result *kandojob.Result) string {
	if len(result.Files) == 0 {
		return ""
	}
	return ", for example " + strings.Join(result.Files, ", ")
}

func kandoCrashed(pod *corev1.Pod) bool {
	s := kandoStatus(pod)
	if s == nil {
		return false
	}
	return s.RestartCount > 0 || s.State.Terminated != nil && s.State.Terminated.Reason == reasonOOMKilled
}
