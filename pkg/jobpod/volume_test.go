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
	"strings"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kube"
	kubesnapshot "github.com/kanisterio/kanister/pkg/kube/snapshot"
)

const (
	goodBackup  = `{volumeClaim: uploads, snapshotClass: fast, runAs: {user: "1000", group: 1001}}`
	goodRestore = `{volumeClaim: restored, storageClass: disks, size: 2Gi, runAs: {user: 1000, group: 1001}}`
)

// fakeVolumes adds simulated storage to a simulated cluster.
type fakeVolumes struct {
	*fakePod
	dyn     *dynamicfake.FakeDynamicClient
	configs *[]kandojob.Config
	// status changes the status of a snapshot, by default one that is ready.
	status map[string]any
	// policy is the reclaim policy of new volumes.
	policy corev1.PersistentVolumeReclaimPolicy
	// unbound leaves new claims without a volume.
	unbound bool
	// mounted is the pod as it ran.
	mounted *corev1.Pod
}

func snapshotClass(name, policy string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotClass",
		"metadata": map[string]any{"name": name}, "driver": "csi.example.com", "deletionPolicy": policy,
	}}
}

func (s *RunSuite) newVolumePod(c *check.C, op kandojob.Operation, volume, jobNamespace string) *fakeVolumes {
	s.settings(c, "namespace: backups\nfileBackups: true")
	kopia := goodKopia
	if op == kandojob.OperationRestoreVolume {
		kopia = snapshotArg
	}
	v := &fakeVolumes{policy: corev1.PersistentVolumeReclaimDelete}
	end := with(exited(0), func(p *corev1.Pod) { v.mounted = p })
	v.fakePod, v.configs, _ = s.newKopiaPod(c, op, kopia, running, end)
	v.log = result(kandojob.Result{Path: "kopia/orders", Snapshot: "abc"})
	v.Params.JobNamespace = jobNamespace
	v.Volume = args(c, volume)
	v.Timeout = time.Minute
	v.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		kubesnapshot.VolSnapGVR:        "VolumeSnapshotList",
		kubesnapshot.VolSnapContentGVR: "VolumeSnapshotContentList",
		kubesnapshot.VolSnapClassGVR:   "VolumeSnapshotClassList",
	}, snapshotClass("fast", "Delete"), snapshotClass("keeps", "Retain"))
	v.Dynamic = v.dyn
	v.status = map[string]any{"readyToUse": true, "boundVolumeSnapshotContentName": "content", "restoreSize": "3Gi"}
	block := corev1.PersistentVolumeBlock
	size := corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}
	for _, claim := range []*corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "uploads", Namespace: "orders"},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr("disks"), Resources: size},
			Status:     corev1.PersistentVolumeClaimStatus{Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
		},
		{ObjectMeta: metav1.ObjectMeta{Name: "raw", Namespace: "orders"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeMode: &block}},
	} {
		c.Assert(v.cli.Tracker().Add(claim), check.IsNil)
	}
	v.dyn.PrependReactor("create", "volumesnapshots", func(a k8stesting.Action) (bool, runtime.Object, error) {
		object := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if v.status == nil {
			return false, nil, nil
		}
		object.Object["status"] = runtime.DeepCopyJSON(v.status)
		if a.GetNamespace() == "orders" {
			content := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotContent",
				"metadata": map[string]any{"name": "content"},
				"spec":     map[string]any{"driver": "csi.example.com", "deletionPolicy": "Delete"},
				"status":   map[string]any{"snapshotHandle": "handle"},
			}}
			c.Check(v.dyn.Tracker().Create(kubesnapshot.VolSnapContentGVR, content, ""), check.IsNil)
		}
		return false, nil, nil
	})
	v.cli.PrependReactor("create", "persistentvolumeclaims", func(a k8stesting.Action) (bool, runtime.Object, error) {
		claim := a.(k8stesting.CreateAction).GetObject().(*corev1.PersistentVolumeClaim)
		if v.unbound {
			return false, nil, nil
		}
		claim.Status.Phase = corev1.ClaimBound
		if claim.Spec.VolumeName == "" {
			claim.Spec.VolumeName = "pv"
			c.Check(v.cli.Tracker().Add(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv"},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeReclaimPolicy: v.policy,
					ClaimRef:                      &corev1.ObjectReference{Namespace: a.GetNamespace(), Name: claim.Name, UID: "claim-uid"},
				},
			}), check.IsNil)
		}
		return false, nil, nil
	})
	return v
}

func (v *fakeVolumes) volume(c *check.C) *corev1.PersistentVolume {
	volume, err := v.cli.CoreV1().PersistentVolumes().Get(context.Background(), "pv", metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	return volume
}

// left lists what exists besides what was there from the start.
func (v *fakeVolumes) left(c *check.C) []string {
	left := []string{}
	ctx := context.Background()
	claims, err := v.cli.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	for i := range claims.Items {
		if name := claims.Items[i].Name; name != "uploads" && name != "raw" {
			left = append(left, "claim "+claims.Items[i].Namespace)
		}
	}
	for _, gvr := range []schema.GroupVersionResource{kubesnapshot.VolSnapGVR, kubesnapshot.VolSnapContentGVR} {
		list, err := v.dyn.Resource(gvr).List(ctx, metav1.ListOptions{})
		c.Assert(err, check.IsNil)
		for i := range list.Items {
			// Kubernetes deletes the first content with its snapshot.
			if o := &list.Items[i]; o.GetName() != "content" {
				left = append(left, gvr.Resource+" "+o.GetNamespace())
			}
		}
	}
	return left
}

type reactor interface {
	PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
}

// breaks lets all calls of one kind fail.
func breaks(cli reactor, verb, res, namespace string, err error) {
	cli.PrependReactor(verb, res, func(a k8stesting.Action) (bool, runtime.Object, error) {
		return namespace == "" || a.GetNamespace() == namespace, nil, err
	})
}

func forbidden() error {
	return apierrors.NewForbidden(schema.GroupResource{}, "x", errors.New("secret detail"))
}

func (s *RunSuite) TestVolumeArguments(c *check.C) {
	for text, message := range map[string]string{
		`{volumeClaim: "{{ .Object.x }}", size: "{{ .Options.size }}", runAs: {user: "{{ .Options.user }}", group: 1}}`: "",
		`{volumeClaim: x, runAs: {user: "me", group: 1}}`:                                                               ".*a user or group has to be a number.*",
		`{volumeClaim: x, runAs: {user: -1, group: 1}}`:                                                                 ".*a user or group has to be a number.*",
		`{volumeClaim: x, image: y}`:                                                                                    ".*image.*",
		`{volumeClaim: x, size: much}`:                                                                                  ".*quantities.*",
	} {
		if err := ValidateVolume(args(c, text)); message == "" {
			c.Check(err, check.IsNil)
		} else {
			c.Check(err, check.ErrorMatches, message)
		}
	}
	backup, restore := kandojob.OperationBackupVolume, kandojob.OperationRestoreVolume
	for _, tc := range []struct {
		op            kandojob.Operation
		text, message string
	}{
		{backup, `{snapshotClass: fast}`, "volumeClaim is required"},
		{backup, `{volumeClaim: x}`, "snapshotClass is required"},
		{backup, `{volumeClaim: x, snapshotClass: fast}`, "runAs needs a user and a group"},
		{backup, `{volumeClaim: x, snapshotClass: fast, runAs: {}}`, "runAs needs a user and a group"},
		{backup, `{volumeClaim: x, snapshotClass: fast, runAs: {user: 1}}`, "runAs needs a user and a group"},
		{backup, `{volumeClaim: x, snapshotClass: fast, runAs: {user: 0, group: 0}}`, "runAs.user can't be root"},
		{restore, `{volumeClaim: x}`, "size is required"},
		{restore, `{volumeClaim: x, size: 0}`, "size is required"},
		{restore, `{volumeClaim: x, unknown: 1}`, ".*unknown.*"},
	} {
		v := s.newVolumePod(c, tc.op, tc.text, "")
		_ = v.check(c, ReasonPodRejected, tc.message)
		c.Assert(v.left(c), check.HasLen, 0)
	}

	v := s.newVolumePod(c, backup, goodBackup, "")
	v.Kopia = nil
	_ = v.check(c, ReasonPodRejected, "file backups need the argument kopia")
	v = s.newVolumePod(c, backup, goodBackup, "")
	s.settings(c, "namespace: backups")
	_ = v.check(c, ReasonPodRejected, "file backups are turned off.*jobPods.fileBackups")
}

func (s *RunSuite) TestBackupVolume(c *check.C) {
	for _, tc := range []struct {
		namespace, job string
		policy, after  corev1.PersistentVolumeReclaimPolicy
	}{
		{"", "backups", corev1.PersistentVolumeReclaimDelete, corev1.PersistentVolumeReclaimDelete},
		{"", "backups", corev1.PersistentVolumeReclaimRetain, corev1.PersistentVolumeReclaimDelete},
		// Kanister may not change volumes if it only has access to the app.
		{"orders", "orders", corev1.PersistentVolumeReclaimRetain, corev1.PersistentVolumeReclaimRetain},
	} {
		v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, tc.namespace)
		v.policy = tc.policy
		var claim *corev1.PersistentVolumeClaim
		v.cli.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			// The client is locked during a call.
			got, err := v.cli.Tracker().Get(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), tc.job, v.pod.Name)
			c.Check(err, check.IsNil)
			claim, _ = got.(*corev1.PersistentVolumeClaim)
			return false, nil, nil
		})
		var contents []*unstructured.Unstructured
		v.dyn.PrependReactor("create", "volumesnapshotcontents", func(a k8stesting.Action) (bool, runtime.Object, error) {
			contents = append(contents, a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured))
			return false, nil, nil
		})
		res, err := v.do(v.ctx)
		c.Assert(err, check.IsNil)
		c.Assert(res.Snapshot, check.Equals, "abc")
		c.Assert(v.left(c), check.HasLen, 0)
		c.Assert(v.pods(c), check.HasLen, 0)
		c.Assert(v.volume(c).Spec.PersistentVolumeReclaimPolicy, check.Equals, tc.after)

		c.Assert(*claim.Spec.StorageClassName, check.Equals, "disks")
		c.Assert(claim.Spec.Resources.Requests.Storage().String(), check.Equals, "3Gi")
		c.Assert(claim.Spec.DataSource.Name, check.Equals, v.pod.Name)
		c.Assert(claim.Labels[LabelJob], check.Equals, v.pod.Name)
		c.Assert(claim.Labels[LabelAppNamespace], check.Equals, "orders")
		c.Assert(claim.Annotations[AnnotationActionSet], check.Equals, "kanister/as")
		if tc.job == "orders" {
			c.Assert(contents, check.HasLen, 0)
		} else {
			c.Assert(contents, check.HasLen, 1)
			c.Assert(contents[0].Object["spec"].(map[string]any)["deletionPolicy"], check.Equals, "Retain")
			c.Assert(contents[0].Object["spec"].(map[string]any)["source"], check.DeepEquals, map[string]any{"snapshotHandle": "handle"})
		}

		c.Assert((*v.configs)[0].Volume, check.DeepEquals, &kandojob.Volume{Folder: "/volume", Source: "volumes/orders/uploads"})
		c.Assert(v.mounted.Spec.Containers, check.HasLen, 1)
		c.Assert(v.mounted.Spec.SecurityContext.FSGroup, check.IsNil)
		security := v.mounted.Spec.Containers[0].SecurityContext
		c.Assert([]int64{*security.RunAsUser, *security.RunAsGroup}, check.DeepEquals, []int64{1000, 1001})
	}
}

func (s *RunSuite) TestVolumeWithAKopiaServer(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, "")
	v.Kopia, v.Path = map[string]any{}, ""
	kopiaServer(v.fakePod)
	_, err := v.do(v.ctx)
	c.Assert(err, check.IsNil)
	c.Assert(v.reports[0].Path, check.Equals, "volumes/orders/uploads")
	c.Assert((*v.configs)[0].Volume.Source, check.Equals, "volumes/orders/uploads")
}

func snapshotOf(restoreSize string) *snapv1.VolumeSnapshot {
	snapshot := &snapv1.VolumeSnapshot{Status: &snapv1.VolumeSnapshotStatus{}}
	if restoreSize != "" {
		snapshot.Status.RestoreSize = ptr(resource.MustParse(restoreSize))
	}
	return snapshot
}

func (s *RunSuite) TestVolumeSize(c *check.C) {
	for _, tc := range []struct{ request, capacity, restore, want string }{
		{"1Gi", "2Gi", "3Gi", "3Gi"}, {"1Gi", "2Gi", "1Gi", "2Gi"}, {"4Gi", "2Gi", "", "4Gi"},
	} {
		claim := &corev1.PersistentVolumeClaim{}
		claim.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(tc.request)}
		claim.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(tc.capacity)}
		snapshot := snapshotOf(tc.restore)
		size := volumeSize(claim, snapshot)
		c.Assert(size.String(), check.Equals, tc.want)
	}
}

func (s *RunSuite) TestRestoreVolume(c *check.C) {
	for _, policy := range []corev1.PersistentVolumeReclaimPolicy{corev1.PersistentVolumeReclaimDelete, corev1.PersistentVolumeReclaimRetain} {
		for _, namespace := range []string{"", "orders"} {
			v := s.newVolumePod(c, kandojob.OperationRestoreVolume, goodRestore, namespace)
			v.policy = policy
			_, err := v.do(v.ctx)
			c.Assert(err, check.IsNil)
			c.Assert(v.left(c), check.DeepEquals, []string{"claim orders"})
			c.Assert(v.pods(c), check.HasLen, 0)
			claim, err := v.cli.CoreV1().PersistentVolumeClaims("orders").Get(v.ctx, "restored", metav1.GetOptions{})
			c.Assert(err, check.IsNil)
			c.Assert(claim.Labels[LabelJob], check.Equals, "")
			c.Assert(claim.Spec.VolumeName, check.Equals, "pv")
			c.Assert(*claim.Spec.StorageClassName, check.Equals, "disks")
			c.Assert(claim.Spec.Resources.Requests.Storage().String(), check.Equals, "2Gi")
			volume := v.volume(c)
			c.Assert(volume.Spec.PersistentVolumeReclaimPolicy, check.Equals, policy)
			c.Assert(volume.Labels, check.HasLen, 0)
			c.Assert(volume.Annotations, check.HasLen, 0)
			c.Assert(volume.Spec.ClaimRef.Namespace, check.Equals, "orders")
			c.Assert(volume.Spec.ClaimRef.Name, check.Equals, "restored")
			c.Assert(*v.mounted.Spec.SecurityContext.FSGroup, check.Equals, int64(1001))
		}
	}
	// Without a class, the cluster chooses one.
	v := s.newVolumePod(c, kandojob.OperationRestoreVolume, `{volumeClaim: restored, size: 1Gi, runAs: {user: 1, group: 1}}`, "orders")
	_, err := v.do(v.ctx)
	c.Assert(err, check.IsNil)
	claim, err := v.cli.CoreV1().PersistentVolumeClaims("orders").Get(v.ctx, "restored", metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(claim.Spec.StorageClassName, check.IsNil)
}

func (s *RunSuite) TestSnapshotFailures(c *check.C) {
	replace := func(old, new string) string { return strings.Replace(goodBackup, old, new, 1) }
	for _, tc := range []struct {
		volume  string
		reason  Reason
		message string
		change  func(*fakeVolumes)
	}{
		{replace("fast", "none"), ReasonSnapshotFailed, "the snapshot class none can't be read: it doesn't exist", nil},
		{replace("fast", "keeps"), ReasonSnapshotFailed, ".*keeps has to have the deletion policy Delete.*", nil},
		{replace("uploads", "none"), ReasonSnapshotFailed, "the volume claim none can't be read: it doesn't exist", nil},
		{replace("uploads", "raw"), ReasonSnapshotFailed, "the volume of the claim raw has no file system", nil},
		{goodBackup, ReasonSnapshotFailed, "the snapshot class fast can't be read: the log of the controller says why", func(v *fakeVolumes) { v.Dynamic = nil }},
		{goodBackup, ReasonSnapshotFailed, ".*couldn't be created: Kanister isn't allowed to, or a quota is used up", func(v *fakeVolumes) {
			breaks(v.dyn, "create", "volumesnapshots", "", forbidden())
		}},
		{goodBackup, ReasonSnapshotFailed, "the snapshot can't be read: Kanister isn't allowed to.*", func(v *fakeVolumes) {
			breaks(v.dyn, "get", "volumesnapshots", "", forbidden())
		}},
		{goodBackup, ReasonSnapshotFailed, "the storage driver couldn't take the snapshot. The log of the controller says why", func(v *fakeVolumes) {
			v.snapshotErrorLimit = 10 * time.Millisecond
			v.status = map[string]any{"error": map[string]any{"message": "secret detail"}}
		}},
		{goodBackup, ReasonSnapshotFailed, "the storage driver couldn't take the snapshot.*", func(v *fakeVolumes) {
			v.snapshotErrorLimit = 10 * time.Millisecond
			v.status = map[string]any{"error": map[string]any{}}
		}},
		{goodBackup, ReasonTimedOut, "the snapshot wasn't ready before the timeout", func(v *fakeVolumes) {
			v.Timeout, v.status = time.Second, nil
		}},
		{goodBackup, ReasonSnapshotFailed, "the content of the snapshot can't be read: it doesn't exist", func(v *fakeVolumes) {
			v.status["boundVolumeSnapshotContentName"] = "other"
		}},
		{goodBackup, ReasonSnapshotFailed, "the content of the snapshot doesn't say where it is", func(v *fakeVolumes) {
			v.dyn.PrependReactor("get", "volumesnapshotcontents", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "content"}}}, nil
			})
		}},
		{goodBackup, ReasonSnapshotFailed, "the snapshot couldn't be opened in the namespace backups: Kanister isn't allowed to.*", func(v *fakeVolumes) {
			breaks(v.dyn, "create", "volumesnapshotcontents", "", forbidden())
		}},
		{goodBackup, ReasonSnapshotFailed, "the snapshot couldn't be opened in the namespace backups: .*", func(v *fakeVolumes) {
			breaks(v.dyn, "create", "volumesnapshots", "backups", forbidden())
		}},
		{goodBackup, ReasonVolumeNotReady, "the temporary volume couldn't be created in the namespace backups: Kanister isn't allowed to.*", func(v *fakeVolumes) {
			breaks(v.cli, "create", "persistentvolumeclaims", "", forbidden())
		}},
	} {
		v := s.newVolumePod(c, kandojob.OperationBackupVolume, tc.volume, "")
		if tc.change != nil {
			tc.change(v)
		}
		_ = v.check(c, tc.reason, tc.message)
		if strings.HasPrefix(tc.message, "the snapshot can't be read") {
			// Kanister doesn't delete what it can't look at.
			c.Assert(v.left(c), check.DeepEquals, []string{"volumesnapshots orders"})
			c.Assert(v.reports[len(v.reports)-1].LeftBehind, check.Equals, true)
			continue
		}
		c.Assert(v.left(c), check.HasLen, 0, check.Commentf("%s", tc.message))
		c.Assert(v.pods(c), check.HasLen, 0)
	}
}

// A driver can report an error and then succeed.
func (s *RunSuite) TestSnapshotErrorThatPasses(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, "")
	reads := 0
	v.dyn.PrependReactor("get", "volumesnapshots", func(a k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		status := map[string]any{"readyToUse": false}
		if reads == 1 {
			status["error"] = map[string]any{"message": "try again"}
		}
		if reads == 2 {
			return true, nil, errors.New("no connection")
		}
		return reads < 4, &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "x"}, "status": status}}, nil
	})
	_, err := v.do(v.ctx)
	c.Assert(err, check.IsNil)
}

func (s *RunSuite) TestVolumeRunIsCanceled(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, "")
	ctx, cancel := context.WithCancel(v.ctx)
	v.ctx, v.status = ctx, nil
	v.dyn.PrependReactor("get", "volumesnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})
	_ = v.check(c, ReasonCanceled, "the ActionSet was deleted during the run")
	c.Assert(v.left(c), check.HasLen, 0)
}

func (s *RunSuite) TestRestoreVolumeFailures(c *check.C) {
	const notGiven = "the volume with the restored files couldn't be given to the claim restored: .*"
	for _, tc := range []struct {
		namespace, message string
		change             func(*fakeVolumes)
	}{
		{"", "the volume claim restored already exists. A restore always needs a new one", func(v *fakeVolumes) {
			_ = v.cli.Tracker().Add(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "orders"}})
		}},
		{"", "it isn't known whether the volume claim restored exists: Kanister isn't.*", func(v *fakeVolumes) {
			breaks(v.cli, "get", "persistentvolumeclaims", "orders", forbidden())
		}},
		{"orders", "the temporary volume couldn't be created in the namespace orders: it already exists", func(v *fakeVolumes) {
			breaks(v.cli, "create", "persistentvolumeclaims", "", apierrors.NewAlreadyExists(schema.GroupResource{}, "x"))
		}},
		{"orders", "the volume claim restored has all files, but couldn't be changed: Kanister isn't.*", func(v *fakeVolumes) {
			breaks(v.cli, "patch", "persistentvolumeclaims", "", forbidden())
		}},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "get", "persistentvolumes", 0) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "patch", "persistentvolumes", 0) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "patch", "persistentvolumes", 1) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "patch", "persistentvolumes", 2) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "create", "persistentvolumeclaims", 1) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "delete", "persistentvolumeclaims", 0) }},
		{"", notGiven, func(v *fakeVolumes) { breaksOnce(v.cli, "patch", "persistentvolumeclaims", 0) }},
	} {
		v := s.newVolumePod(c, kandojob.OperationRestoreVolume, goodRestore, tc.namespace)
		tc.change(v)
		_ = v.check(c, ReasonVolumeNotReady, tc.message)
		c.Assert(v.pods(c), check.HasLen, 0)
		if strings.Contains(tc.message, "already exists. A") {
			c.Assert(v.left(c), check.DeepEquals, []string{"claim orders"}) // It isn't touched.
			continue
		}
		if tc.message == notGiven && len(v.left(c)) > 0 {
			// Only after its label is gone, a claim isn't temporary anymore.
			c.Assert(v.left(c), check.DeepEquals, []string{"claim orders"})
			c.Assert(v.volume(c).Annotations[annotationReclaimPolicy], check.Equals, "Delete")
		}
		if tc.namespace == "" && v.volumesExist && len(v.left(c)) == 0 {
			// Without its claim, Kubernetes deletes the volume.
			c.Assert(v.volume(c).Spec.PersistentVolumeReclaimPolicy, check.Equals, corev1.PersistentVolumeReclaimDelete)
		}
	}
}

// breaksOnce lets only the call number n fail.
func breaksOnce(cli reactor, verb, res string, n int) {
	cli.PrependReactor(verb, res, func(k8stesting.Action) (bool, runtime.Object, error) {
		n--
		return n == -1, nil, forbidden()
	})
}

func (s *RunSuite) TestFailedVolumeJob(c *check.C) {
	for _, tc := range []struct {
		op      kandojob.Operation
		result  kandojob.Result
		reason  Reason
		message string
	}{
		{kandojob.OperationBackupVolume, kandojob.Result{Reason: kandojob.ReasonFilesUnreadable, Files: []string{"a", "b"}}, ReasonFilesUnreadable,
			"kando can't read all files of the volume, for example a, b. Check runAs"},
		{kandojob.OperationBackupVolume, kandojob.Result{Reason: kandojob.ReasonUploadFailed}, ReasonUploadFailed, ".*The log of the controller says why"},
		{kandojob.OperationRestoreVolume, kandojob.Result{Reason: kandojob.ReasonFilesNotRestored}, ReasonFilesNotRestored,
			"kando can't write all files, or can't give them their owners. Check runAs. The log of the controller says why"},
	} {
		text := goodBackup
		if tc.op == kandojob.OperationRestoreVolume {
			text = goodRestore
		}
		v := s.newVolumePod(c, tc.op, text, "")
		v.states = []func(*corev1.Pod){running, exited(1)}
		v.log = strings.Repeat("x", 2*maxKeptLog) + "\n" + result(tc.result)
		_ = v.check(c, tc.reason, tc.message)
		// A pod would keep the volume.
		c.Assert(v.pods(c), check.HasLen, 0)
		c.Assert(v.left(c), check.HasLen, 0)
	}
}

func (s *RunSuite) TestVolumeThatCannotBeRemoved(c *check.C) {
	for _, tc := range []struct {
		op     kandojob.Operation
		change func(*fakeVolumes)
	}{
		{kandojob.OperationBackupVolume, func(v *fakeVolumes) { breaks(v.cli, "list", "persistentvolumeclaims", "", forbidden()) }},
		{kandojob.OperationBackupVolume, func(v *fakeVolumes) { breaks(v.cli, "get", "persistentvolumes", "", forbidden()) }},
		{kandojob.OperationBackupVolume, func(v *fakeVolumes) { breaks(v.cli, "delete", "persistentvolumeclaims", "", forbidden()) }},
		{kandojob.OperationBackupVolume, func(v *fakeVolumes) { breaks(v.dyn, "delete", "volumesnapshots", "", forbidden()) }},
		{kandojob.OperationRestoreVolume, func(v *fakeVolumes) { breaks(v.cli, "list", "persistentvolumes", "", forbidden()) }},
	} {
		v := s.newVolumePod(c, tc.op, map[bool]string{true: goodBackup, false: goodRestore}[tc.op == kandojob.OperationBackupVolume], "")
		v.states = []func(*corev1.Pod){running, exited(1)}
		v.log = result(kandojob.Result{Reason: kandojob.ReasonRepositoryUnavailable})
		tc.change(v)
		_ = v.check(c, ReasonRepositoryUnavailable, ".*Snapshots or volumes with the label kanister.io/job=kanister-job-.* may be left and have to be removed")
		c.Assert(v.reports[len(v.reports)-1].LeftBehind, check.Equals, true)
	}
	// It doesn't make a good backup fail.
	v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, "")
	breaks(v.dyn, "delete", "volumesnapshots", "", forbidden())
	_, err := v.do(v.ctx)
	c.Assert(err, check.IsNil)
	c.Assert(v.reports[len(v.reports)-1].LeftBehind, check.Equals, true)
}

// waiting is a pod whose volume isn't there yet.
func waiting(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }

func (s *RunSuite) TestVolumeThatIsNotCreated(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationRestoreVolume, goodRestore, "")
	s.undo = append(s.undo, setEnv(c, kube.PodReadyWaitTimeoutEnv, "0"))
	v.unbound = true
	v.states = []func(*corev1.Pod){waiting}
	_ = v.check(c, ReasonVolumeNotReady, ".*")
	c.Assert(v.left(c), check.HasLen, 0)
}

// A storage that copies all data can take longer than a pod may otherwise need to
// start.
func (s *RunSuite) TestSlowVolume(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationRestoreVolume, goodRestore, "orders")
	s.undo = append(s.undo, setEnv(c, kube.PodReadyWaitTimeoutEnv, "0"))
	started := time.Now()
	v.cli.PrependReactor("get", "persistentvolumeclaims", func(a k8stesting.Action) (bool, runtime.Object, error) {
		o, err := v.cli.Tracker().Get(a.GetResource(), a.GetNamespace(), a.(k8stesting.GetAction).GetName())
		if err != nil {
			return true, nil, err
		}
		claim := o.(*corev1.PersistentVolumeClaim).DeepCopy()
		if time.Since(started) < 10*time.Second {
			claim.Status.Phase = corev1.ClaimPending
			claim.Annotations[annotationProvisioner] = "csi.example.com"
		}
		return true, claim, nil
	})
	v.states = []func(*corev1.Pod){func(p *corev1.Pod) {
		if time.Since(started) < 200*time.Millisecond {
			waiting(p)
			return
		}
		exited(0)(p)
	}}
	_, err := v.do(v.ctx)
	c.Assert(err, check.IsNil)
}

func (s *RunSuite) TestVolumeState(c *check.C) {
	v := s.newVolumePod(c, kandojob.OperationBackupVolume, goodBackup, "")
	v.pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "backups"}}
	c.Assert(v.volumeState(v.ctx), check.Equals, volumeUnknown)
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "backups"}}
	c.Assert(v.cli.Tracker().Add(claim), check.IsNil)
	c.Assert(v.volumeState(v.ctx), check.Equals, volumeWaiting)
	claim.Status.Phase = corev1.ClaimBound
	c.Assert(v.cli.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, "backups"), check.IsNil)
	c.Assert(v.volumeState(v.ctx), check.Equals, volumeBound)
}

func (s *RunSuite) TestPollUntil(c *check.C) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := pollUntil(ctx, time.Millisecond, func(context.Context) (bool, error) { return false, nil })
	c.Assert(err, check.ErrorMatches, ".*Kubernetes took too long.*")
}

func (s *RunSuite) TestInterruptedVolumeRun(c *check.C) {
	labels := map[string]string{LabelJob: "job"}
	run := crv1alpha1.PhaseRun{Namespace: "backups", PodName: "job"}
	for _, op := range []kandojob.Operation{kandojob.OperationBackupVolume, kandojob.OperationRestoreVolume, kandojob.OperationBackup} {
		v := s.newVolumePod(c, op, goodBackup, "")
		run.Operation = string(op)
		c.Assert(v.cli.Tracker().Add(&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "backups", Labels: labels}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "gone"},
		}), check.IsNil)
		c.Assert(v.cli.Tracker().Add(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", Labels: labels}}), check.IsNil)
		// This has the name of the job, but isn't from Kanister.
		c.Assert(v.dyn.Tracker().Create(kubesnapshot.VolSnapGVR, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshot", "metadata": map[string]any{"name": "job", "namespace": "orders"},
		}}, "orders"), check.IsNil)
		c.Assert(CleanupInterrupted(v.ctx, v.cli, v.dyn, run, "orders"), check.IsNil)
		if op == kandojob.OperationBackup {
			c.Assert(v.left(c), check.DeepEquals, []string{"claim backups", "volumesnapshots orders"})
			continue
		}
		c.Assert(v.left(c), check.DeepEquals, []string{"volumesnapshots orders"})
		if volume := v.volume(c); op == kandojob.OperationRestoreVolume {
			// Kubernetes deletes a volume whose claim is gone.
			c.Assert(volume.Spec.PersistentVolumeReclaimPolicy, check.Equals, corev1.PersistentVolumeReclaimDelete)
			c.Assert(string(volume.Spec.ClaimRef.UID), check.Not(check.Equals), "")
		} else {
			c.Assert(volume.Spec.ClaimRef, check.IsNil)
		}
	}
	v := s.newVolumePod(c, kandojob.OperationRestoreVolume, goodRestore, "")
	c.Assert(v.cli.Tracker().Add(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", Labels: labels}}), check.IsNil)
	breaks(v.cli, "patch", "persistentvolumes", "", forbidden())
	run.Operation = string(kandojob.OperationRestoreVolume)
	c.Assert(CleanupInterrupted(v.ctx, v.cli, v.dyn, run, "orders"), check.ErrorMatches, "Failed to delete the restored volume.*")
}
