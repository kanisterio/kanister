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
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/kanisterio/errkit"
	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/kanisterio/kanister/pkg/kandojob"
	kubesnapshot "github.com/kanisterio/kanister/pkg/kube/snapshot"
	"github.com/kanisterio/kanister/pkg/log"
)

const (
	// LabelJob is on every snapshot and volume of a run until it is no longer
	// temporary. Its value is the name of the pod.
	LabelJob = "kanister.io/job"
	// annotationReclaimPolicy keeps the reclaim policy of a restored volume while
	// the volume moves to another namespace.
	annotationReclaimPolicy = "kanister.io/reclaim-policy"
	// annotationProvisioner is what Kubernetes adds to a claim once it creates the
	// volume. With some storage classes, that only starts after a node was chosen.
	annotationProvisioner = "volume.kubernetes.io/storage-provisioner"

	filesVolume = reservedNamePrefix + "files"
	filesPath   = "/volume"

	// snapshotErrorLimit is how long a snapshot can have an error. The storage
	// driver tries again, and may succeed.
	snapshotErrorLimit = 2 * time.Minute
	// volumeStepTimeout limits the steps that only change objects in Kubernetes.
	volumeStepTimeout = 2 * time.Minute
)

// FileVolume is what the arguments of BackupVolume and RestoreVolume say about the
// volume. The claims are in the namespace of the app.
type FileVolume struct {
	// VolumeClaim is the claim to back up, or the new one for a restore.
	VolumeClaim string `json:"volumeClaim"`
	// SnapshotClass is only for a backup.
	SnapshotClass string `json:"snapshotClass,omitempty"`
	// StorageClass and Size are only for a restore. Without a class, the default
	// one of the cluster applies.
	StorageClass string             `json:"storageClass,omitempty"`
	Size         *resource.Quantity `json:"size,omitempty"`
	// RunAs is the owner of the files.
	RunAs *RunAs `json:"runAs,omitempty"`
}

// RunAs is the user and the group that kando has while it uses a volume.
type RunAs struct {
	User  *ID `json:"user"`
	Group *ID `json:"group"`
}

// ID is the number of a user or group. A template always gives a string.
type ID int64

// UnmarshalJSON implements json.Unmarshaler.
func (id *ID) UnmarshalJSON(data []byte) error {
	n, err := strconv.ParseInt(strings.Trim(string(data), `"`), 10, 32)
	if err != nil || n < 0 {
		return errkit.New("a user or group has to be a number")
	}
	*id = ID(n)
	return nil
}

// ValidateVolume checks the arguments of a Blueprint, in which values can still be
// templates.
func ValidateVolume(arg any) error {
	return decode("the volume", withoutTemplates(arg), &FileVolume{})
}

func parseVolume(op kandojob.Operation, arg any) (*FileVolume, error) {
	v := &FileVolume{}
	if err := decode("the volume", arg, v); err != nil {
		return nil, err
	}
	switch {
	case v.VolumeClaim == "":
		return nil, errkit.New("volumeClaim is required")
	case op == kandojob.OperationBackupVolume && v.SnapshotClass == "":
		return nil, errkit.New("snapshotClass is required")
	case op == kandojob.OperationRestoreVolume && (v.Size == nil || v.Size.Sign() <= 0):
		return nil, errkit.New("size is required")
	case v.RunAs == nil || v.RunAs.User == nil || v.RunAs.Group == nil:
		return nil, errkit.New("runAs needs a user and a group")
	case *v.RunAs.User == 0:
		return nil, errkit.New("runAs.user can't be root")
	}
	return v, nil
}

func usesVolume(op kandojob.Operation) bool {
	return op == kandojob.OperationBackupVolume || op == kandojob.OperationRestoreVolume
}

// prepareVolume checks the arguments for a volume.
func (r *run) prepareVolume() error {
	if !usesVolume(r.Operation) {
		return nil
	}
	if !r.settings.FileBackups {
		return errkit.New("file backups are turned off. An admin can turn them on with the setting jobPods.fileBackups")
	}
	if r.Kopia == nil {
		return errkit.New("file backups need the argument kopia")
	}
	v, err := parseVolume(r.Operation, r.Volume)
	r.volume = v
	return err
}

// volumeSource names a volume in the repository, in the same way for every run.
func (r *run) volumeSource() string {
	return "volumes/" + r.Params.Target.Namespace + "/" + r.volume.VolumeClaim
}

// ownNamespace says whether the job runs in the namespace of the app, where it can
// use the snapshot and the new claim directly.
func (r *run) ownNamespace() bool {
	return r.pod.Namespace == r.Params.Target.Namespace
}

// jobClaim returns the name of the claim that the pod uses.
func (r *run) jobClaim(podName, namespace string) string {
	if r.Operation == kandojob.OperationRestoreVolume && namespace == r.Params.Target.Namespace {
		return r.volume.VolumeClaim
	}
	return podName
}

func (r *run) volumeLabels() map[string]string {
	labels := map[string]string{LabelJob: r.pod.Name}
	for _, key := range inputLabels {
		if v, ok := r.pod.Labels[key]; ok {
			labels[key] = v
		}
	}
	return labels
}

func (r *run) volumeAnnotations() map[string]string {
	annotations := map[string]string{}
	if v, ok := r.pod.Annotations[AnnotationActionSet]; ok {
		annotations[AnnotationActionSet] = v
	}
	return annotations
}

// provideVolume creates the volume that the pod will use.
func (r *run) provideVolume(ctx context.Context) *RunError {
	limited, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	var failure *RunError
	if r.Operation == kandojob.OperationBackupVolume {
		failure = r.snapshotVolume(limited)
	} else {
		failure = r.newVolume(limited)
	}
	switch {
	case failure == nil:
		return nil
	case ctx.Err() != nil:
		return fail(ReasonCanceled, failure.cause, "the ActionSet was deleted during the run")
	case limited.Err() != nil:
		return fail(ReasonTimedOut, failure.cause, "%s before the timeout", failure.Message)
	}
	return failure
}

// apiProblem explains an error of the API server without details.
func apiProblem(err error) string {
	switch {
	case apierrors.IsNotFound(err):
		return "it doesn't exist"
	case apierrors.IsForbidden(err):
		// This is also what a quota says.
		return "Kanister isn't allowed to, or a quota is used up"
	case apierrors.IsAlreadyExists(err):
		return "it already exists"
	default:
		return "the log of the controller says why"
	}
}

// snapshotVolume takes a snapshot of the app's volume, and creates a temporary
// volume from it.
func (r *run) snapshotVolume(ctx context.Context) *RunError {
	app, v := r.Params.Target.Namespace, r.volume
	class := &snapv1.VolumeSnapshotClass{}
	if err := r.getSnapshotObject(ctx, kubesnapshot.VolSnapClassGVR, "", v.SnapshotClass, class); err != nil {
		return fail(ReasonSnapshotFailed, err, "the snapshot class %s can't be read: %s", v.SnapshotClass, apiProblem(err))
	}
	if class.DeletionPolicy != snapv1.VolumeSnapshotContentDelete {
		return fail(ReasonSnapshotFailed, nil, "the snapshot class %s has to have the deletion policy Delete. Otherwise the snapshot of every run would stay in the storage", v.SnapshotClass)
	}
	claim, err := r.cli.CoreV1().PersistentVolumeClaims(app).Get(ctx, v.VolumeClaim, metav1.GetOptions{})
	if err != nil {
		return fail(ReasonSnapshotFailed, err, "the volume claim %s can't be read: %s", v.VolumeClaim, apiProblem(err))
	}
	if m := claim.Spec.VolumeMode; m != nil && *m != corev1.PersistentVolumeFilesystem {
		return fail(ReasonSnapshotFailed, nil, "the volume of the claim %s has no file system", v.VolumeClaim)
	}

	name := r.pod.Name
	r.volumesExist = true
	meta := kubesnapshot.ObjectMeta{Name: name, Namespace: app, Labels: r.volumeLabels(), Annotations: r.volumeAnnotations()}
	object := kubesnapshot.UnstructuredVolumeSnapshot(kubesnapshot.VolSnapGVR, v.VolumeClaim, v.SnapshotClass, meta, kubesnapshot.ObjectMeta{})
	if _, err := r.Dynamic.Resource(kubesnapshot.VolSnapGVR).Namespace(app).Create(ctx, object, metav1.CreateOptions{}); err != nil {
		return fail(ReasonSnapshotFailed, err, "the snapshot of the claim %s couldn't be created: %s", v.VolumeClaim, apiProblem(err))
	}
	snapshot, failure := r.waitForSnapshot(ctx, app)
	if failure != nil {
		return failure
	}
	if !r.ownNamespace() {
		if failure := r.copySnapshot(ctx, snapshot); failure != nil {
			return failure
		}
	}
	return r.createClaim(ctx, corev1.PersistentVolumeClaimSpec{
		StorageClassName: claim.Spec.StorageClassName,
		Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: volumeSize(claim, snapshot)}},
		DataSource: &corev1.TypedLocalObjectReference{
			APIGroup: ptr(kubesnapshot.GroupName),
			Kind:     kubesnapshot.VolSnapKind,
			Name:     name,
		},
	})
}

func ptr[T any](v T) *T { return &v }

// volumeSize returns how large a volume has to be to hold a snapshot.
func volumeSize(claim *corev1.PersistentVolumeClaim, snapshot *snapv1.VolumeSnapshot) resource.Quantity {
	size := claim.Spec.Resources.Requests[corev1.ResourceStorage]
	if capacity := claim.Status.Capacity[corev1.ResourceStorage]; capacity.Cmp(size) > 0 {
		size = capacity
	}
	if restore := snapshot.Status.RestoreSize; restore != nil && restore.Cmp(size) > 0 {
		size = *restore
	}
	return size
}

// waitForSnapshot returns the snapshot of this run in a namespace once it can be
// used.
func (r *run) waitForSnapshot(ctx context.Context, namespace string) (*snapv1.VolumeSnapshot, *RunError) {
	var failing time.Time
	for {
		snapshot := &snapv1.VolumeSnapshot{}
		err := r.getSnapshotObject(ctx, kubesnapshot.VolSnapGVR, namespace, r.pod.Name, snapshot)
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return nil, fail(ReasonSnapshotFailed, err, "the snapshot can't be read: %s", apiProblem(err))
		}
		status := snapshot.Status
		switch {
		case err != nil || status == nil:
			// Nothing new is known.
		case status.ReadyToUse != nil && *status.ReadyToUse && status.BoundVolumeSnapshotContentName != nil:
			return snapshot, nil
		case status.Error == nil:
			failing = time.Time{}
		case failing.IsZero():
			failing = time.Now()
		case time.Since(failing) > r.snapshotErrorLimit:
			message := ""
			if status.Error.Message != nil {
				message = *status.Error.Message
			}
			return nil, fail(ReasonSnapshotFailed, errkit.New(message), "the storage driver couldn't take the snapshot. "+seeControllerLog)
		}
		select {
		case <-ctx.Done():
			return nil, fail(ReasonSnapshotFailed, ctx.Err(), "the snapshot wasn't ready")
		case <-time.After(r.poll):
		}
	}
}

// copySnapshot creates a second object for the same snapshot in the namespace of
// the job. Its content is retained, so that deleting it doesn't delete the snapshot.
func (r *run) copySnapshot(ctx context.Context, snapshot *snapv1.VolumeSnapshot) *RunError {
	name, namespace := r.pod.Name, r.pod.Namespace
	content := &snapv1.VolumeSnapshotContent{}
	if err := r.getSnapshotObject(ctx, kubesnapshot.VolSnapContentGVR, "", *snapshot.Status.BoundVolumeSnapshotContentName, content); err != nil {
		return fail(ReasonSnapshotFailed, err, "the content of the snapshot can't be read: %s", apiProblem(err))
	}
	if content.Status == nil || content.Status.SnapshotHandle == nil {
		return fail(ReasonSnapshotFailed, nil, "the content of the snapshot doesn't say where it is")
	}
	contentMeta := kubesnapshot.ObjectMeta{Name: name, Labels: r.volumeLabels(), Annotations: r.volumeAnnotations()}
	meta := contentMeta
	meta.Namespace = namespace
	copied := kubesnapshot.UnstructuredVolumeSnapshotContent(kubesnapshot.VolSnapContentGVR, name, namespace, string(snapv1.VolumeSnapshotContentRetain),
		content.Spec.Driver, *content.Status.SnapshotHandle, r.volume.SnapshotClass, contentMeta)
	object := kubesnapshot.UnstructuredVolumeSnapshot(kubesnapshot.VolSnapGVR, "", r.volume.SnapshotClass, meta, contentMeta)
	_, err := r.Dynamic.Resource(kubesnapshot.VolSnapContentGVR).Create(ctx, copied, metav1.CreateOptions{})
	if err == nil {
		_, err = r.Dynamic.Resource(kubesnapshot.VolSnapGVR).Namespace(namespace).Create(ctx, object, metav1.CreateOptions{})
	}
	if err != nil {
		return fail(ReasonSnapshotFailed, err, "the snapshot couldn't be opened in the namespace %s: %s", namespace, apiProblem(err))
	}
	_, failure := r.waitForSnapshot(ctx, namespace)
	return failure
}

// newVolume creates the empty volume of a restore.
func (r *run) newVolume(ctx context.Context) *RunError {
	app, name := r.Params.Target.Namespace, r.volume.VolumeClaim
	switch _, err := r.cli.CoreV1().PersistentVolumeClaims(app).Get(ctx, name, metav1.GetOptions{}); {
	case err == nil:
		return fail(ReasonVolumeNotReady, nil, "the volume claim %s already exists. A restore always needs a new one", name)
	case !apierrors.IsNotFound(err):
		return fail(ReasonVolumeNotReady, err, "it isn't known whether the volume claim %s exists: %s", name, apiProblem(err))
	}
	spec := corev1.PersistentVolumeClaimSpec{
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: *r.volume.Size}},
	}
	if r.volume.StorageClass != "" {
		spec.StorageClassName = &r.volume.StorageClass
	}
	return r.createClaim(ctx, spec)
}

func (r *run) createClaim(ctx context.Context, spec corev1.PersistentVolumeClaimSpec) *RunError {
	spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	namespace := r.pod.Namespace
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        r.jobClaim(r.pod.Name, namespace),
			Namespace:   namespace,
			Labels:      r.volumeLabels(),
			Annotations: r.volumeAnnotations(),
		},
		Spec: spec,
	}
	r.volumesExist = true
	if _, err := r.cli.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		return fail(ReasonVolumeNotReady, err, "the temporary volume couldn't be created in the namespace %s: %s", namespace, apiProblem(err))
	}
	return nil
}

// volumeState is what is known about the claim of the pod.
type volumeState int

const (
	volumeUnknown volumeState = iota
	// volumeWaiting means that nothing creates the volume.
	volumeWaiting
	// volumeCreating can take long, because some storage copies all data.
	volumeCreating
	volumeBound
)

func (r *run) volumeState(ctx context.Context) volumeState {
	claim, err := r.cli.CoreV1().PersistentVolumeClaims(r.pod.Namespace).Get(ctx, r.jobClaim(r.pod.Name, r.pod.Namespace), metav1.GetOptions{})
	switch {
	case err != nil:
		return volumeUnknown
	case claim.Status.Phase == corev1.ClaimBound:
		return volumeBound
	case claim.Annotations[annotationProvisioner] != "":
		return volumeCreating
	default:
		return volumeWaiting
	}
}

// finishVolume makes the volume of a restore belong to the app.
func (r *run) finishVolume(ctx context.Context) *RunError {
	if r.Operation != kandojob.OperationRestoreVolume {
		return nil
	}
	name := r.volume.VolumeClaim
	if r.ownNamespace() {
		// It isn't temporary anymore.
		if err := r.unmarkClaim(ctx, name); err != nil {
			return fail(ReasonVolumeNotReady, err, "the volume claim %s has all files, but couldn't be changed: %s", name, apiProblem(err))
		}
		return nil
	}
	if err := r.handOver(ctx); err != nil {
		return fail(ReasonVolumeNotReady, err, "the volume with the restored files couldn't be given to the claim %s: %s", name, apiProblem(err))
	}
	return nil
}

func (r *run) unmarkClaim(ctx context.Context, name string) error {
	patch := mergePatch(map[string]any{"metadata": map[string]any{"labels": map[string]any{LabelJob: nil}}})
	_, err := r.cli.CoreV1().PersistentVolumeClaims(r.Params.Target.Namespace).Patch(ctx, name, mergePatchType, patch, metav1.PatchOptions{})
	return err
}

// handOver moves the volume from the temporary claim to a new one in the namespace
// of the app. A volume isn't in any namespace, but a claim is.
func (r *run) handOver(ctx context.Context) error {
	app, claims, volumes := r.Params.Target.Namespace, r.cli.CoreV1().PersistentVolumeClaims(r.pod.Namespace), r.cli.CoreV1().PersistentVolumes()
	old, err := claims.Get(ctx, r.pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	volume, err := volumes.Get(ctx, old.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	// Without this, Kubernetes would delete the volume with its claim.
	keep := map[string]any{
		"metadata": map[string]any{
			"labels":      map[string]any{LabelJob: r.pod.Name, LabelControllerNamespace: r.controller},
			"annotations": map[string]any{annotationReclaimPolicy: string(volume.Spec.PersistentVolumeReclaimPolicy)},
		},
		"spec": map[string]any{"persistentVolumeReclaimPolicy": corev1.PersistentVolumeReclaimRetain},
	}
	if _, err := volumes.Patch(ctx, volume.Name, mergePatchType, mergePatch(keep), metav1.PatchOptions{}); err != nil {
		return err
	}
	// A claim stays as long as a pod uses it.
	r.podExists = !r.deletePod(ctx)
	if err := deleteClaim(ctx, r.cli, r.pod.Namespace, old.Name, r.poll); err != nil {
		return err
	}
	reserve := map[string]any{"spec": map[string]any{"claimRef": map[string]any{
		"namespace": app, "name": r.volume.VolumeClaim, "uid": nil, "resourceVersion": nil,
	}}}
	if _, err := volumes.Patch(ctx, volume.Name, mergePatchType, mergePatch(reserve), metav1.PatchOptions{}); err != nil {
		return err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: r.volume.VolumeClaim, Namespace: app, Labels: r.volumeLabels(), Annotations: r.volumeAnnotations()},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      old.Spec.AccessModes,
			StorageClassName: old.Spec.StorageClassName,
			VolumeMode:       old.Spec.VolumeMode,
			Resources:        old.Spec.Resources,
			VolumeName:       volume.Name,
		},
	}
	if _, err := r.cli.CoreV1().PersistentVolumeClaims(app).Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		return err
	}
	if err := r.waitUntilBound(ctx, app, claim.Name); err != nil {
		return err
	}
	if err := r.unmarkClaim(ctx, claim.Name); err != nil {
		return err
	}
	restore := map[string]any{
		"metadata": map[string]any{"labels": map[string]any{LabelJob: nil, LabelControllerNamespace: nil}, "annotations": map[string]any{annotationReclaimPolicy: nil}},
		"spec":     map[string]any{"persistentVolumeReclaimPolicy": volume.Spec.PersistentVolumeReclaimPolicy},
	}
	_, err = volumes.Patch(ctx, volume.Name, mergePatchType, mergePatch(restore), metav1.PatchOptions{})
	return err
}

func (r *run) waitUntilBound(ctx context.Context, namespace, name string) error {
	return pollUntil(ctx, r.poll, func(ctx context.Context) (bool, error) {
		claim, err := r.cli.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
		return err == nil && claim.Status.Phase == corev1.ClaimBound, err
	})
}

// pollUntil waits a limited time for a change in Kubernetes.
func pollUntil(ctx context.Context, interval time.Duration, done func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, volumeStepTimeout)
	defer cancel()
	for {
		if ok, err := done(ctx); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return errkit.Wrap(ctx.Err(), "Kubernetes took too long")
		case <-time.After(interval):
		}
	}
}

func mergePatch(v any) []byte {
	data, _ := json.Marshal(v) //nolint:errchkjson // It is made of strings.
	return data
}

// cleanupVolumes removes everything temporary and returns whether that worked.
func (r *run) cleanupVolumes(ctx context.Context) bool {
	if !r.volumesExist {
		return true
	}
	t := &temporaryVolumes{
		cli: r.cli, dyn: r.Dynamic, poll: r.poll,
		job: r.pod.Name, namespace: r.pod.Namespace, app: r.Params.Target.Namespace, operation: r.Operation,
	}
	if err := t.remove(ctx); err != nil {
		log.Error().WithContext(ctx).WithError(err).Print("The temporary snapshots or volumes of a job couldn't be deleted")
		return false
	}
	return true
}

// getSnapshotObject reads an object of the snapshot API into target.
func (r *run) getSnapshotObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, target metav1.Object) error {
	return getSnapshotObject(ctx, r.Dynamic, gvr, namespace, name, target)
}

// deadClaim returns the reference to a claim that doesn't exist, so that Kubernetes
// deletes the volume.
func deadClaim(ref *corev1.ObjectReference) map[string]any {
	uid := uuid.NewUUID()
	if ref != nil && ref.UID != "" {
		uid = ref.UID
	}
	return map[string]any{"uid": string(uid)}
}
