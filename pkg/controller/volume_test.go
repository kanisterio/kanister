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

package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/kube/snapshot"
)

// These name the classes of a storage driver that supports snapshots. The driver
// has to mount its volumes for real, like the one that demo/job-pods installs.
const (
	testStorageClassEnv       = "TEST_CSI_STORAGE_CLASS"
	testRetainStorageClassEnv = "TEST_CSI_RETAIN_STORAGE_CLASS"
	testSnapshotClassEnv      = "TEST_CSI_SNAPSHOT_CLASS"
	testRetainSnapshotEnv     = "TEST_CSI_RETAIN_SNAPSHOT_CLASS"

	uploads = "uploads"
	// listsFiles prints everything that a backup has to keep.
	listsFiles = `cd /data && find . ! -name lost+found ! -path . -exec stat -c '%n %a %u:%g' {} + | sort; find . -type f | sort | xargs md5sum; readlink dir/link`
	makesFiles = `cd /data && mkdir -p dir/deep empty && echo one > dir/deep/one && echo '*' > .kopiaignore && head -c 5000000 /dev/urandom > big && chmod 600 big && chmod 550 dir/deep && ln -s nowhere dir/link; `
)

func (s *StreamSuite) needsVolumes(c *check.C) dynamic.Interface {
	if os.Getenv(testStorageClassEnv) == "" || os.Getenv(testSnapshotClassEnv) == "" {
		c.Skip(testStorageClassEnv + " or " + testSnapshotClassEnv + " isn't set")
	}
	dyn, err := kube.NewDynamicClient()
	c.Assert(err, check.IsNil)
	return dyn
}

// onVolume runs a script in a pod that mounts a claim of the app, and returns its
// output.
func (s *StreamSuite) onVolume(c *check.C, claim, script string) string {
	ctx := context.Background()
	user := int64(1234)
	// The new volume of the app belongs to root. The restored ones have to be
	// readable without a group from Kubernetes, which changes the permissions.
	security := &corev1.PodSecurityContext{RunAsUser: &user, RunAsGroup: &user}
	if claim == uploads {
		security.FSGroup = &user
	}
	pod, err := s.cli.CoreV1().Pods(s.app).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "volume-"},
		Spec: corev1.PodSpec{
			RestartPolicy:   corev1.RestartPolicyNever,
			SecurityContext: security,
			Containers: []corev1.Container{{
				Name: "main", Image: testToolsImage, Command: []string{"sh", "-c", script},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
			}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	defer s.cli.CoreV1().Pods(s.app).Delete(ctx, pod.Name, metav1.DeleteOptions{}) //nolint:errcheck
	for limit := time.Now().Add(runTimeout); time.Now().Before(limit); time.Sleep(200 * time.Millisecond) {
		pod, err = s.cli.CoreV1().Pods(s.app).Get(ctx, pod.Name, metav1.GetOptions{})
		c.Assert(err, check.IsNil)
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			break
		}
	}
	output, err := s.cli.CoreV1().Pods(s.app).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	c.Assert(err, check.IsNil)
	c.Assert(pod.Status.Phase, check.Equals, corev1.PodSucceeded, check.Commentf("%s", output))
	return string(output)
}

func (s *StreamSuite) createClaim(c *check.C, name, class string) {
	_, err := s.cli.CoreV1().PersistentVolumeClaims(s.app).Create(context.Background(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Mi")}},
		},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
}

// checkNothingTemporary makes sure that a run left no snapshot and no volume.
func (s *StreamSuite) checkNothingTemporary(c *check.C, dyn dynamic.Interface, claims ...string) {
	ctx := context.Background()
	job := metav1.ListOptions{LabelSelector: jobpod.LabelJob}
	for limit := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		var left []string
		for _, namespace := range []string{s.app, s.backups} {
			list, err := s.cli.CoreV1().PersistentVolumeClaims(namespace).List(ctx, job)
			c.Assert(err, check.IsNil)
			for i := range list.Items {
				left = append(left, "claim "+list.Items[i].Name)
			}
			snapshots, err := dyn.Resource(snapshot.VolSnapGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
			c.Assert(err, check.IsNil)
			for i := range snapshots.Items {
				left = append(left, "snapshot "+snapshots.Items[i].GetName())
			}
		}
		contents, err := dyn.Resource(snapshot.VolSnapContentGVR).List(ctx, metav1.ListOptions{})
		c.Assert(err, check.IsNil)
		for i := range contents.Items {
			ref := fmt.Sprint(contents.Items[i].Object["spec"])
			if strings.Contains(ref, s.app) || strings.Contains(ref, s.backups) {
				left = append(left, "content "+contents.Items[i].GetName())
			}
		}
		volumes, err := s.cli.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
		c.Assert(err, check.IsNil)
		found := 0
		for i := range volumes.Items {
			v := &volumes.Items[i]
			if ref := v.Spec.ClaimRef; ref != nil && ref.Namespace == s.app && v.Labels[jobpod.LabelJob] == "" {
				found++
			} else if ref != nil && (ref.Namespace == s.app || ref.Namespace == s.backups) {
				left = append(left, "volume "+v.Name)
			}
		}
		if len(left) == 0 && found == len(claims) {
			break
		}
		c.Assert(time.Now().Before(limit), check.Equals, true, check.Commentf("left: %v, %d volumes", left, found))
	}
	for _, name := range claims {
		claim, err := s.cli.CoreV1().PersistentVolumeClaims(s.app).Get(ctx, name, metav1.GetOptions{})
		c.Assert(err, check.IsNil)
		volume, err := s.cli.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
		c.Assert(err, check.IsNil)
		want := corev1.PersistentVolumeReclaimDelete
		if *claim.Spec.StorageClassName == os.Getenv(testRetainStorageClassEnv) {
			want = corev1.PersistentVolumeReclaimRetain
		}
		c.Assert(volume.Spec.PersistentVolumeReclaimPolicy, check.Equals, want)
		c.Assert(volume.Annotations["kanister.io/reclaim-policy"], check.Equals, "")
	}
}

func (s *StreamSuite) removeClaims(c *check.C) {
	ctx := context.Background()
	claims, err := s.cli.CoreV1().PersistentVolumeClaims(s.app).List(ctx, metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.Spec.VolumeName != "" {
			_, err = s.cli.CoreV1().PersistentVolumes().Patch(ctx, claim.Spec.VolumeName, "application/merge-patch+json",
				[]byte(`{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}`), metav1.PatchOptions{})
			c.Assert(err, check.IsNil)
		}
		c.Assert(s.cli.CoreV1().PersistentVolumeClaims(s.app).Delete(ctx, claim.Name, metav1.DeleteOptions{}), check.IsNil)
	}
}

func backupVolume(class string, user int, more string) string {
	return fmt.Sprintf("volumeClaim: %s\nsnapshotClass: %s\nrunAs: {user: %d, group: %d}\n%s", uploads, class, user, user, more)
}

func restoreVolume(claim, class string, user int, more string) string {
	return fmt.Sprintf("volumeClaim: %s\nstorageClass: %s\nsize: 100Mi\nrunAs: {user: \"%d\", group: %d}\n%s", claim, class, user, user, more)
}

func volumeKopia(snapshot string) string {
	_, args, _ := strings.Cut(kopiaArgs("kopia/uploads", "password", snapshot), "\n")
	return args
}

func (s *StreamSuite) TestVolumes(c *check.C) {
	dyn := s.needsVolumes(c)
	defer s.removeClaims(c)
	class, retainClass := os.Getenv(testStorageClassEnv), os.Getenv(testRetainStorageClassEnv)
	snapshots := os.Getenv(testSnapshotClassEnv)
	s.settings(c, "fileBackups: true")
	s.createClaim(c, uploads, class)
	want := s.onVolume(c, uploads, makesFiles+listsFiles)

	claims := []string{uploads}
	var lastSnapshot string
	for _, tc := range []struct{ name, class, namespace string }{
		{"restored", class, ""},
		{"restored-in-place", class, s.app},
		{"restored-retain", retainClass, ""},
	} {
		if tc.class == "" {
			continue
		}
		change := func(a *crv1alpha1.ActionSpec) { a.JobNamespace = tc.namespace }
		phase := s.succeeds(c, "BackupVolume", backupVolume(snapshots, 1234, volumeKopia("")), change)
		c.Assert(phase.Output["repositoryPath"], check.Equals, "kopia/uploads")
		s.checkNothingTemporary(c, dyn, claims...)

		lastSnapshot = fmt.Sprint(phase.Output["kopiaSnapshot"])
		s.succeeds(c, "RestoreVolume", restoreVolume(tc.name, tc.class, 1234, volumeKopia(lastSnapshot)), change)
		claims = append(claims, tc.name)
		s.checkNothingTemporary(c, dyn, claims...)
		c.Assert(s.onVolume(c, tc.name, listsFiles), check.Equals, want)
	}
	s.fails(c, jobpod.ReasonVolumeNotReady, ".*restored already exists.*", "RestoreVolume",
		restoreVolume("restored", class, 1234, volumeKopia(lastSnapshot)), nil)
	s.checkNothingTemporary(c, dyn, claims...)
	s.succeeds(c, "StreamDelete", kopiaArgs("kopia/uploads", "password", lastSnapshot), nil)
}

func (s *StreamSuite) TestVolumeFailures(c *check.C) {
	dyn := s.needsVolumes(c)
	defer s.removeClaims(c)
	class, snapshots := os.Getenv(testStorageClassEnv), os.Getenv(testSnapshotClassEnv)
	s.createClaim(c, uploads, class)
	s.onVolume(c, uploads, makesFiles)
	good := backupVolume(snapshots, 1234, volumeKopia(""))
	s.fails(c, jobpod.ReasonPodRejected, ".*file backups are turned off.*", "BackupVolume", good, nil)

	s.settings(c, "fileBackups: true")
	backup := func(reason jobpod.Reason, message, arguments string) {
		s.fails(c, reason, message, "BackupVolume", arguments, nil)
		s.checkNothingTemporary(c, dyn, uploads)
	}
	if retain := os.Getenv(testRetainSnapshotEnv); retain != "" {
		backup(jobpod.ReasonSnapshotFailed, ".*deletion policy Delete.*", backupVolume(retain, 1234, volumeKopia("")))
	}
	backup(jobpod.ReasonSnapshotFailed, ".*none.* it doesn't exist", backupVolume("none", 1234, volumeKopia("")))
	backup(jobpod.ReasonFilesUnreadable, ".*for example big.*", backupVolume(snapshots, 4321, volumeKopia("")))
	backup(jobpod.ReasonRepositoryUnavailable, ".*", backupVolume(snapshots, 1234, strings.Replace(volumeKopia(""), "key: password", "key: wrong", 1)))

	phase := s.succeeds(c, "BackupVolume", good, nil)
	saved := volumeKopia(fmt.Sprint(phase.Output["kopiaSnapshot"]))
	for _, namespace := range []string{"", s.app} {
		change := func(a *crv1alpha1.ActionSpec) { a.JobNamespace = namespace }
		s.fails(c, jobpod.ReasonFilesNotRestored, ".*owners, for example.*", "RestoreVolume", restoreVolume("other-user", class, 4321, saved), change)
		s.checkNothingTemporary(c, dyn, uploads)
	}
}

func (s *StreamSuite) TestInterruptedVolumeRun(c *check.C) {
	dyn := s.needsVolumes(c)
	defer s.removeClaims(c)
	s.settings(c, "fileBackups: true\nkando: {image: "+testToolsImage+"}")
	s.createClaim(c, uploads, os.Getenv(testStorageClassEnv))
	s.onVolume(c, uploads, makesFiles)
	// The image has no kando, so the pod never gets any further.
	name := s.launch(c, "BackupVolume", backupVolume(os.Getenv(testSnapshotClassEnv), 1234, volumeKopia("")), nil)
	as := s.waitFor(c, name, func(as *crv1alpha1.ActionSet) bool {
		run := as.Status.Actions[0].Phases[0].Run
		if run == nil {
			return false
		}
		_, err := s.cli.CoreV1().Pods(run.Namespace).Get(context.Background(), run.PodName, metav1.GetOptions{})
		return err == nil
	})
	stop := s.start(c)
	defer stop()
	as, err := s.crCli.ActionSets(s.controller).Get(context.Background(), as.Name, metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(as.Status.Error.Message, check.Matches, "ControllerRestarted: .*")
	s.checkNothingTemporary(c, dyn, uploads)
}
