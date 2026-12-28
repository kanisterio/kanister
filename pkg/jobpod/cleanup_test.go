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
	"fmt"
	"os"
	"slices"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kube"
)

type CleanupSuite struct{}

var _ = check.Suite(&CleanupSuite{})

func unsetEnv(name string) { _ = os.Unsetenv(name) }

// jobPod returns a pod that ended some time ago.
func jobPod(name, group string, age time.Duration, phase corev1.PodPhase) *corev1.Pod {
	secretRef := func(name string) corev1.LocalObjectReference { return corev1.LocalObjectReference{Name: name} }
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "backups", Labels: map[string]string{
			LabelJobPod: "true", LabelJobGroup: group, LabelControllerNamespace: "kanister",
		}},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name + "-storage"}}}, {}},
			Containers: []corev1.Container{{
				EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: secretRef(name + "-input-0")}}, {}},
				Env: []corev1.EnvVar{
					{Name: "A"},
					{Name: "B", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: secretRef("app-secret")}}},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(time.Now().Add(-age))}},
		}}},
	}
}

func secretsOf(names ...string) []runtime.Object {
	var objects []runtime.Object
	for _, name := range names {
		objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "backups"}})
	}
	return objects
}

func names(c *check.C, cli *fake.Clientset) (pods, secrets []string) {
	pl, err := cli.CoreV1().Pods("backups").List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	for _, p := range pl.Items {
		pods = append(pods, p.Name)
	}
	sl, err := cli.CoreV1().Secrets("backups").List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	for _, s := range sl.Items {
		secrets = append(secrets, s.Name)
	}
	slices.Sort(pods)
	return pods, secrets
}

func (s *CleanupSuite) TestOldPods(c *check.C) {
	defer setEnv(c, kube.PodNSEnvVar, "kanister")()
	objects := func() []runtime.Object {
		other := jobPod("other-controller", "a", 48*time.Hour, corev1.PodFailed)
		other.Labels[LabelControllerNamespace] = "kanister-2"
		return append(secretsOf("app-secret"),
			jobPod("a-old", "a", 3*time.Hour, corev1.PodFailed),
			jobPod("a-new", "a", 2*time.Hour, corev1.PodFailed),
			jobPod("b", "b", time.Minute, corev1.PodFailed),
			jobPod("running", "a", 48*time.Hour, corev1.PodRunning),
			jobPod("active", "a", 48*time.Hour, corev1.PodFailed),
			other,
		)
	}
	active.Store("active", true)
	defer active.Delete("active")
	for settings, want := range map[string][]string{
		"":                               {"active", "b", "other-controller", "running"},
		"failedPods: {ttl: 150m}":        {"a-new", "active", "b", "other-controller", "running"},
		"failedPods: {ttl: 0s}":          {"active", "other-controller", "running"},
		"failedPods: {policy: keepLast}": {"a-new", "active", "b", "other-controller", "running"},
		"failedPods: {policy: keepLast, keep: 2}": {"a-new", "a-old", "active", "b", "other-controller", "running"},
	} {
		undo := settingsFile(c, settings)
		cli := fake.NewClientset(objects()...)
		c.Assert(DeleteOldPods(context.Background(), cli, "backups"), check.IsNil)
		pods, secrets := names(c, cli)
		c.Assert(pods, check.DeepEquals, want, check.Commentf(settings))
		c.Assert(secrets, check.DeepEquals, []string{"app-secret"})
		undo()
	}
}

func (s *CleanupSuite) TestOldPodErrors(c *check.C) {
	defer setEnv(c, kube.PodNSEnvVar, "kanister")()
	for _, verb := range []string{"list pods", "delete pods", "delete secrets"} {
		var v, resource string
		_, _ = fmt.Sscan(verb, &v, &resource)
		cli := fake.NewClientset(jobPod("a", "a", 3*time.Hour, corev1.PodFailed))
		cli.PrependReactor(v, resource, func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
		c.Assert(DeleteOldPods(context.Background(), cli, "backups"), check.NotNil)
	}
	unsetEnv(kube.PodNSEnvVar)
	c.Assert(DeleteOldPods(context.Background(), fake.NewClientset(), "backups"), check.NotNil)
	defer settingsFile(c, "nonsense: 1")()
	c.Assert(DeleteOldPods(context.Background(), fake.NewClientset(), "backups"), check.NotNil)
}

func (s *CleanupSuite) TestInterruptedRun(c *check.C) {
	ctx := context.Background()
	run := crv1alpha1.PhaseRun{PodName: "job", Namespace: "backups"}
	cli := fake.NewClientset(append(secretsOf("job-storage", "job-input-0", "app-secret"), jobPod("job", "a", 0, corev1.PodRunning))...)
	c.Assert(CleanupInterrupted(ctx, cli, nil, run, "orders"), check.IsNil)
	pods, secrets := names(c, cli)
	c.Assert(pods, check.HasLen, 0)
	c.Assert(secrets, check.DeepEquals, []string{"app-secret"})
	c.Assert(CleanupInterrupted(ctx, cli, nil, run, "orders"), check.IsNil)

	// A pod that isn't a job is left alone.
	database := jobPod("job", "a", 0, corev1.PodRunning)
	database.Labels = nil
	cli = fake.NewClientset(database)
	c.Assert(CleanupInterrupted(ctx, cli, nil, run, "orders"), check.IsNil)
	pods, _ = names(c, cli)
	c.Assert(pods, check.HasLen, 1)

	for _, verb := range [][2]string{{"get", "pods"}, {"delete", "secrets"}, {"delete", "pods"}} {
		cli = fake.NewClientset(jobPod("job", "a", 0, corev1.PodRunning))
		cli.PrependReactor(verb[0], verb[1], func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
		c.Assert(CleanupInterrupted(ctx, cli, nil, run, "orders"), check.NotNil)
	}
}
