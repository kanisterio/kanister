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
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/location"
	"github.com/kanisterio/kanister/pkg/log"
)

// maxKeptLog is how much of kando's log goes to the log of the controller.
const maxKeptLog = 8 << 10

// cleanup removes what a run leaves behind. A failed pod can be kept for its
// logs, but never its Secrets.
func (r *run) cleanup(ctx context.Context, result *kandojob.Result, failure *RunError) {
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, cleanupTimeout)
	defer cancel()
	gone := !r.podExists
	if r.podExists && !r.keepPod(failure) {
		gone = r.deletePod(ctx)
	}
	partial := failure != nil && r.Operation.IsBackup() && r.mayHaveData
	if partial && r.kopia == nil {
		r.status.LeftBehind = !r.removePartial(ctx, result, gone)
	}
	for _, name := range r.secrets {
		if err := deleteSecret(ctx, r.cli, r.pod.Namespace, name); err != nil {
			log.Error().WithContext(ctx).WithError(err).Print("A Secret of a job couldn't be deleted")
		}
	}
	// kando saves no snapshot if it reports a failure. Unused data stays in the
	// repository until its maintenance runs.
	if partial && r.kopia != nil && (result == nil || result.Succeeded()) {
		err := r.removeSnapshot(parent)
		if err != nil {
			log.Error().WithContext(ctx).WithError(err).Print("The snapshot of a failed job couldn't be deleted")
		}
		r.status.LeftBehind = err != nil || !gone && !r.ended
	}
}

// keepPod returns whether the pod of a run is kept. Only a pod that has ended has
// a log that is worth reading, and no longer uses the credentials. A pod with a
// temporary volume always goes, because Kubernetes keeps a volume, and with it a
// copy of the app's files, until no pod refers to it.
func (r *run) keepPod(failure *RunError) bool {
	if failure == nil || !r.ended || r.volume != nil {
		return false
	}
	return r.settings.FailedPods.keepsAny()
}

// keepKandoLog copies the end of kando's log to the one of the controller, because
// the pod is gone.
func (r *run) keepKandoLog(ctx context.Context, failure *RunError) {
	failure.Message = strings.ReplaceAll(failure.Message, seeKandoLog, seeControllerLog)
	if text := r.lastLog; len(text) > 0 {
		text = text[max(0, len(text)-maxKeptLog):]
		log.Info().WithContext(ctx).Print("The end of the log of a failed job", field.M{"KandoLog": string(text)})
	}
}

func (s FailedPodSettings) keepsAny() bool {
	if s.Policy == FailedPodsLast {
		return *s.Keep > 0
	}
	return s.TTL.Duration > 0
}

// deletePod deletes the pod and returns whether it is gone. kando can still
// finish an upload while it stops.
func (r *run) deletePod(ctx context.Context) bool {
	pods := r.cli.CoreV1().Pods(r.pod.Namespace)
	if err := pods.Delete(ctx, r.pod.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		log.Error().WithContext(ctx).WithError(err).Print("A job pod couldn't be deleted")
	}
	if r.ended {
		return true
	}
	limit := time.Now().Add(terminationGracePeriod*time.Second + 30*time.Second)
	for time.Now().Before(limit) {
		if _, err := pods.Get(ctx, r.pod.Name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.poll):
		}
	}
	return false
}

// removePartial deletes the object of a failed backup. It returns false if one may
// be left. An object that was there before the run isn't touched, because it can
// be a good backup.
func (r *run) removePartial(ctx context.Context, result *kandojob.Result, gone bool) bool {
	if result != nil && !result.Succeeded() {
		// kando has removed what it had stored.
		return true
	}
	if result == nil {
		after, err := location.ObjectVersion(ctx, *r.Params.Profile, r.credentials.Storage, r.Path)
		if err != nil || r.beforeErr != nil {
			log.Error().WithContext(ctx).WithError(err).Print("It isn't known whether a failed job has left data")
			return false
		}
		if after == "" || after == r.before {
			// A pod on a node without a connection can still store its data.
			return gone || r.ended
		}
	}
	if err := location.DeleteObject(ctx, *r.Params.Profile, r.credentials.Storage, r.Path); err != nil {
		log.Error().WithContext(ctx).WithError(err).Print("The data of a failed job couldn't be deleted")
		return false
	}
	return gone || r.ended
}

func deleteSecret(ctx context.Context, cli kubernetes.Interface, namespace, name string) error {
	err := cli.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// CleanupInterrupted deletes the pod and the Secrets of a run whose controller
// stopped.
//
// It also deletes the temporary snapshots and volumes. The namespace of the app is
// needed to find them.
func CleanupInterrupted(ctx context.Context, cli kubernetes.Interface, dyn dynamic.Interface, run crv1alpha1.PhaseRun, app string) error {
	if err := cleanupInterruptedPod(ctx, cli, run); err != nil {
		return err
	}
	if operation := kandojob.Operation(run.Operation); usesVolume(operation) {
		t := &temporaryVolumes{
			cli: cli, dyn: dyn, poll: defaultPollInterval,
			job: run.PodName, namespace: run.Namespace, app: app, operation: operation,
		}
		return t.remove(ctx)
	}
	return nil
}

func cleanupInterruptedPod(ctx context.Context, cli kubernetes.Interface, run crv1alpha1.PhaseRun) error {
	pod, err := cli.CoreV1().Pods(run.Namespace).Get(ctx, run.PodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// The Secrets belong to the pod, so Kubernetes deletes them.
		return nil
	}
	if err != nil {
		return err
	}
	if pod.Labels[LabelJobPod] == "" {
		// The status of an ActionSet can be edited to name any pod.
		return nil
	}
	if err := deletePodSecrets(ctx, cli, pod); err != nil {
		return err
	}
	err = cli.CoreV1().Pods(run.Namespace).Delete(ctx, run.PodName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// deletePodSecrets deletes the Secrets that a pod mounts or reads and that were
// made for it.
func deletePodSecrets(ctx context.Context, cli kubernetes.Interface, pod *corev1.Pod) error {
	names := map[string]bool{}
	for i := range pod.Spec.Volumes {
		if s := pod.Spec.Volumes[i].Secret; s != nil {
			names[s.SecretName] = true
		}
	}
	for i := range pod.Spec.Containers {
		for _, e := range pod.Spec.Containers[i].EnvFrom {
			if e.SecretRef != nil {
				names[e.SecretRef.Name] = true
			}
		}
		for _, e := range pod.Spec.Containers[i].Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				names[e.ValueFrom.SecretKeyRef.Name] = true
			}
		}
	}
	for name := range names {
		if !isPerRun(pod.Name, name) {
			continue
		}
		if err := deleteSecret(ctx, cli, pod.Namespace, name); err != nil {
			return err
		}
	}
	return nil
}

// DeleteOldPods deletes the pods of earlier runs in a namespace, according to the
// settings of the admin.
func DeleteOldPods(ctx context.Context, cli kubernetes.Interface, namespace string) error {
	settings, err := LoadSettings()
	if err != nil {
		return err
	}
	controller, err := kube.GetControllerNamespace()
	if err != nil {
		return err
	}
	list, err := cli.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: map[string]string{
			LabelJobPod:              "true",
			LabelControllerNamespace: controller,
		}}),
	})
	if err != nil {
		return err
	}
	pods := slices.DeleteFunc(list.Items, func(p corev1.Pod) bool {
		_, isActive := active.Load(p.Name)
		return isActive || !finished(&p)
	})
	for _, p := range oldPods(settings.FailedPods, pods, time.Now()) {
		if err := deletePodSecrets(ctx, cli, p); err != nil {
			return err
		}
		if err := cli.CoreV1().Pods(namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// oldPods returns the pods that an admin doesn't want to keep.
func oldPods(settings FailedPodSettings, pods []corev1.Pod, now time.Time) []*corev1.Pod {
	slices.SortFunc(pods, func(a, b corev1.Pod) int {
		return cmp.Compare(endOf(&b).UnixNano(), endOf(&a).UnixNano())
	})
	var old []*corev1.Pod
	kept := map[string]int{}
	for i := range pods {
		p := &pods[i]
		keep := now.Sub(endOf(p)) < settings.TTL.Duration
		if settings.Policy == FailedPodsLast {
			group := p.Labels[LabelJobGroup]
			kept[group]++
			keep = kept[group] <= *settings.Keep
		}
		if !keep {
			old = append(old, p)
		}
	}
	return old
}

// endOf returns when the last container of a pod ended.
func endOf(pod *corev1.Pod) time.Time {
	end := pod.CreationTimestamp.Time
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range statuses {
			if t := statuses[i].State.Terminated; t != nil && t.FinishedAt.After(end) {
				end = t.FinishedAt.Time
			}
		}
	}
	return end
}
