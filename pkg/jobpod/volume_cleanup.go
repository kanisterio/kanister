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
	"errors"
	"time"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/kanisterio/kanister/pkg/kandojob"
	kubesnapshot "github.com/kanisterio/kanister/pkg/kube/snapshot"
)

const mergePatchType = types.MergePatchType

// temporaryVolumes are the snapshots and volumes of one run. All of them have the
// label LabelJob, so they can be found even after a restart of the controller.
type temporaryVolumes struct {
	cli  kubernetes.Interface
	dyn  dynamic.Interface
	poll time.Duration
	// job is the name of the pod, and namespace the one of the pod.
	job, namespace, app string
	operation           kandojob.Operation
}

// remove deletes everything that is still there. The snapshot comes last, because
// some storage can't delete it while a volume is based on it.
func (t *temporaryVolumes) remove(ctx context.Context) error {
	var errs []error
	namespaces := []string{t.namespace}
	restore := t.operation == kandojob.OperationRestoreVolume
	if restore && t.app != t.namespace {
		// The new claim is temporary, too, until it has its volume.
		namespaces = append(namespaces, t.app)
	}
	for _, namespace := range namespaces {
		errs = append(errs, errkit.Wrap(t.removeClaims(ctx, namespace), "Failed to delete the temporary volume claim"))
	}
	if restore && t.app != t.namespace {
		errs = append(errs, errkit.Wrap(t.removeVolumes(ctx), "Failed to delete the restored volume"))
	}
	if !restore && errors.Join(errs...) == nil {
		if t.app != t.namespace {
			errs = append(errs,
				errkit.Wrap(t.removeSnapshotObject(ctx, kubesnapshot.VolSnapGVR, t.namespace), "Failed to delete the copy of the snapshot"),
				errkit.Wrap(t.removeSnapshotObject(ctx, kubesnapshot.VolSnapContentGVR, ""), "Failed to delete the content of the copy"))
		}
		errs = append(errs, errkit.Wrap(t.removeSnapshotObject(ctx, kubesnapshot.VolSnapGVR, t.app), "Failed to delete the snapshot"))
	}
	return errors.Join(errs...)
}

func (t *temporaryVolumes) selector() metav1.ListOptions {
	return metav1.ListOptions{LabelSelector: LabelJob + "=" + t.job}
}

func (t *temporaryVolumes) removeClaims(ctx context.Context, namespace string) error {
	list, err := t.cli.CoreV1().PersistentVolumeClaims(namespace).List(ctx, t.selector())
	if err != nil {
		return err
	}
	for i := range list.Items {
		claim := &list.Items[i]
		if claim.Spec.VolumeName != "" && t.app != t.namespace {
			// Kubernetes only deletes the volume if its storage class says so. In
			// the namespace of the app, Kanister has no access to volumes.
			if err := t.deleteWithClaim(ctx, claim.Spec.VolumeName); err != nil {
				return err
			}
		}
		if err := deleteClaim(ctx, t.cli, namespace, claim.Name, t.poll); err != nil {
			return err
		}
	}
	return nil
}

func (t *temporaryVolumes) deleteWithClaim(ctx context.Context, name string) error {
	volumes := t.cli.CoreV1().PersistentVolumes()
	volume, err := volumes.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil || volume.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimDelete {
		return err
	}
	patch := mergePatch(map[string]any{"spec": map[string]any{"persistentVolumeReclaimPolicy": corev1.PersistentVolumeReclaimDelete}})
	_, err = volumes.Patch(ctx, name, mergePatchType, patch, metav1.PatchOptions{})
	return err
}

// removeVolumes deletes a volume that was on its way to the app. It has no claim.
func (t *temporaryVolumes) removeVolumes(ctx context.Context) error {
	list, err := t.cli.CoreV1().PersistentVolumes().List(ctx, t.selector())
	if err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		v := &list.Items[i]
		patch := mergePatch(map[string]any{"spec": map[string]any{
			"persistentVolumeReclaimPolicy": corev1.PersistentVolumeReclaimDelete,
			"claimRef":                      deadClaim(v.Spec.ClaimRef),
		}})
		if _, err := t.cli.CoreV1().PersistentVolumes().Patch(ctx, v.Name, mergePatchType, patch, metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeSnapshotObject deletes a snapshot or its content if it belongs to the job.
func (t *temporaryVolumes) removeSnapshotObject(ctx context.Context, gvr schema.GroupVersionResource, namespace string) error {
	resource := t.dyn.Resource(gvr).Namespace(namespace)
	object, err := resource.Get(ctx, t.job, metav1.GetOptions{})
	if err == nil && object.GetLabels()[LabelJob] == t.job {
		err = resource.Delete(ctx, t.job, metav1.DeleteOptions{})
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// deleteClaim deletes a claim and waits until it is gone.
func deleteClaim(ctx context.Context, cli kubernetes.Interface, namespace, name string, poll time.Duration) error {
	claims := cli.CoreV1().PersistentVolumeClaims(namespace)
	if err := claims.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return pollUntil(ctx, poll, func(ctx context.Context) (bool, error) {
		_, err := claims.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

func getSnapshotObject(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, namespace, name string, target metav1.Object) error {
	if dyn == nil {
		return errkit.New("There is no client for snapshots")
	}
	object, err := dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return kubesnapshot.TransformUnstructured(object, target)
}
