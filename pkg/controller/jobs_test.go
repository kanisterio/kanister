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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	crfake "github.com/kanisterio/kanister/pkg/client/clientset/versioned/fake"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/param"
)

// JobsSuite needs no cluster.
type JobsSuite struct {
	c      *Controller
	cr     *crfake.Clientset
	cli    *fake.Clientset
	events *record.FakeRecorder
	reg    *prometheus.Registry
}

var _ = check.Suite(&JobsSuite{})

func (s *JobsSuite) SetUpTest(c *check.C) {
	c.Assert(os.Setenv(kube.PodNSEnvVar, "kanister"), check.IsNil)
	s.reg = prometheus.NewRegistry()
	s.setUp()
}

func (s *JobsSuite) TearDownTest(c *check.C) {
	_ = os.Unsetenv(kube.PodNSEnvVar)
	_ = os.Unsetenv(jobpod.SettingsFileEnv)
}

func (s *JobsSuite) setUp(objects ...runtime.Object) {
	s.cr, s.cli, s.events = crfake.NewClientset(objects...), fake.NewClientset(), record.NewFakeRecorder(20)
	s.c = New(nil, s.reg)
	s.c.crClient, s.c.clientset, s.c.recorder = s.cr, s.cli, s.events
}

func (s *JobsSuite) settings(c *check.C, yaml string) {
	path := filepath.Join(c.MkDir(), "settings")
	c.Assert(os.WriteFile(path, []byte(yaml), 0o600), check.IsNil)
	c.Assert(os.Setenv(jobpod.SettingsFileEnv, path), check.IsNil)
}

func (s *JobsSuite) get(c *check.C, name string) *crv1alpha1.ActionSet {
	as, err := s.cr.CrV1alpha1().ActionSets("kanister").Get(context.Background(), name, metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	return as
}

func (s *JobsSuite) nextEvent() string {
	select {
	case e := <-s.events.Events:
		return e
	default:
		return ""
	}
}

func actionSet(name string, state crv1alpha1.State, phases ...crv1alpha1.Phase) *crv1alpha1.ActionSet {
	target := crv1alpha1.ObjectReference{Kind: "StatefulSet", Name: "orders", Namespace: "orders"}
	return &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kanister"},
		Spec:       &crv1alpha1.ActionSetSpec{Actions: []crv1alpha1.ActionSpec{{Name: "backup", Blueprint: "bp", Object: target}}},
		Status: &crv1alpha1.ActionSetStatus{State: state, Actions: []crv1alpha1.ActionStatus{{
			Name: "backup", Blueprint: "bp", Object: target, Phases: phases,
			DeferPhase: crv1alpha1.Phase{Name: "last", State: crv1alpha1.StatePending},
		}}},
	}
}

func backupRun(start int64, end int64, reason jobpod.Reason) *crv1alpha1.PhaseRun {
	r := &crv1alpha1.PhaseRun{Operation: "backup", PodName: "job", Namespace: "backups", Path: "dump", Reason: string(reason)}
	r.StartTime = &metav1.Time{Time: time.Unix(start, 0)}
	if end != 0 {
		r.EndTime = &metav1.Time{Time: time.Unix(end, 0)}
	}
	return r
}

func (s *JobsSuite) TestRunsAreRecorded(c *check.C) {
	as := actionSet("as", crv1alpha1.StateRunning, crv1alpha1.Phase{Name: "dump", State: crv1alpha1.StateRunning}, crv1alpha1.Phase{Name: "other", State: crv1alpha1.StatePending})
	s.setUp(as)
	tp := &param.TemplateParams{
		Target: as.Spec.Actions[0].Object,
		Object: map[string]any{"kind": "StatefulSet", "apiVersion": "apps/v1", "metadata": map[string]any{"uid": "u"}},
	}
	report := func(phase string, run *crv1alpha1.PhaseRun) error {
		return jobpod.Report(s.c.recordRuns(context.Background(), as, 0, phase, tp), *run)
	}
	c.Assert(report("dump", backupRun(1, 0, "")), check.IsNil)
	phases := s.get(c, "as").Status.Actions[0].Phases
	c.Assert(phases[0].Run.PodName, check.Equals, "job")
	c.Assert(phases[0].Run.EndTime, check.IsNil)
	c.Assert(phases[1].Run, check.IsNil)
	c.Assert(s.nextEvent(), check.Equals, "")

	c.Assert(report("dump", backupRun(1, 60, "")), check.IsNil)
	c.Assert(s.nextEvent(), check.Equals, "")
	c.Assert(testutil.ToFloat64(s.c.metrics.lastBackup.WithLabelValues("orders")), check.Equals, 60.0)
	c.Assert(testutil.ToFloat64(s.c.metrics.jobRuns.WithLabelValues("backup", "success", "")), check.Equals, 1.0)

	c.Assert(report("last", backupRun(61, 70, jobpod.ReasonCommandFailed)), check.IsNil)
	c.Assert(s.get(c, "as").Status.Actions[0].DeferPhase.Run.Reason, check.Equals, "CommandFailed")
	c.Assert(s.nextEvent(), check.Equals, "Warning CommandFailed Kanister backup failed: CommandFailed")
	c.Assert(testutil.ToFloat64(s.c.metrics.lastBackup.WithLabelValues("orders")), check.Equals, 60.0)
	c.Assert(testutil.ToFloat64(s.c.metrics.jobRuns.WithLabelValues("backup", "failure", "CommandFailed")), check.Equals, 1.0)
	// Every reason has a counter from the start.
	c.Assert(testutil.ToFloat64(s.c.metrics.jobRuns.WithLabelValues("restore", "failure", "PodLost")), check.Equals, 0.0)

	s.settings(c, "appEvents: false")
	c.Assert(report("dump", backupRun(61, 70, jobpod.ReasonCommandFailed)), check.IsNil)
	c.Assert(s.nextEvent(), check.Equals, "")
	s.settings(c, "nonsense: 1")
	c.Assert(report("dump", backupRun(61, 70, jobpod.ReasonCommandFailed)), check.IsNil)
	c.Assert(s.nextEvent(), check.Equals, "")

	s.c.metrics = nil
	c.Assert(report("dump", backupRun(61, 80, "")), check.IsNil)
}

func (s *JobsSuite) TestTargetReference(c *check.C) {
	target := crv1alpha1.ObjectReference{Kind: "statefulset", Name: "a", Namespace: "b"}
	ref := targetReference(target, map[string]any{"kind": "StatefulSet", "apiVersion": "apps/v1", "metadata": map[string]any{"uid": "u"}})
	c.Assert(ref, check.DeepEquals, &corev1.ObjectReference{Kind: "StatefulSet", Name: "a", Namespace: "b", APIVersion: "apps/v1", UID: "u"})
	c.Assert(targetReference(target, nil).Kind, check.Equals, "statefulset")
}

func (s *JobsSuite) TestLogRunError(c *check.C) {
	s.c.logRunError(context.Background(), &jobpod.RunError{Reason: jobpod.ReasonNoDataSaved, Message: "nothing"}, actionSet("as", ""))
	c.Assert(s.nextEvent(), check.Equals, "Warning NoDataSaved nothing")
}

func (s *JobsSuite) TestInterruptedRuns(c *check.C) {
	done := crv1alpha1.Phase{Name: "first", State: crv1alpha1.StateComplete, Run: backupRun(1, 50, "")}
	restore := backupRun(1, 0, "")
	restore.Operation = "restore"
	noStatus := actionSet("new", "")
	noStatus.Status = nil
	s.setUp(
		actionSet("interrupted", crv1alpha1.StateRunning, done, crv1alpha1.Phase{Name: "dump", State: crv1alpha1.StateRunning, Run: backupRun(60, 0, "")}),
		actionSet("restoring", crv1alpha1.StateRunning, crv1alpha1.Phase{Name: "load", State: crv1alpha1.StateRunning, Run: restore}),
		actionSet("between", crv1alpha1.StateRunning, done, crv1alpha1.Phase{Name: "other", State: crv1alpha1.StateRunning}),
		actionSet("old-function", crv1alpha1.StateRunning, crv1alpha1.Phase{Name: "task", State: crv1alpha1.StateRunning}),
		actionSet("complete", crv1alpha1.StateComplete, crv1alpha1.Phase{Name: "dump", State: crv1alpha1.StateComplete, Run: backupRun(1, 40, "")}),
		actionSet("failed", crv1alpha1.StateFailed, crv1alpha1.Phase{Name: "dump", State: crv1alpha1.StateFailed, Run: backupRun(1, 99, jobpod.ReasonTimedOut)}),
		noStatus,
	)
	pods := s.cli.CoreV1().Pods("backups")
	_, err := pods.Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "job", Labels: map[string]string{jobpod.LabelJobPod: "true"}}}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(s.c.recoverRuns(context.Background(), "kanister"), check.IsNil)

	as := s.get(c, "interrupted")
	c.Assert(as.Status.State, check.Equals, crv1alpha1.StateFailed)
	c.Assert(as.Status.Error.Message, check.Equals, "ControllerRestarted: the controller stopped before the ActionSet was finished. Data may be left at dump and has to be removed")
	first, dump := as.Status.Actions[0].Phases[0], as.Status.Actions[0].Phases[1]
	c.Assert(first.State, check.Equals, crv1alpha1.StateComplete)
	c.Assert(dump.State, check.Equals, crv1alpha1.StateFailed)
	c.Assert(dump.Run.Reason, check.Equals, "ControllerRestarted")
	c.Assert(dump.Run.LeftBehind, check.Equals, true)
	c.Assert(dump.Run.EndTime, check.NotNil)
	_, err = pods.Get(context.Background(), "job", metav1.GetOptions{})
	c.Assert(apierrors.IsNotFound(err), check.Equals, true)

	c.Assert(s.get(c, "restoring").Status.Actions[0].Phases[0].Run.LeftBehind, check.Equals, false)
	c.Assert(strings.Contains(s.get(c, "restoring").Status.Error.Message, "Data may"), check.Equals, false)
	c.Assert(s.get(c, "between").Status.State, check.Equals, crv1alpha1.StateFailed)
	c.Assert(s.get(c, "between").Status.Actions[0].Phases[1].State, check.Equals, crv1alpha1.StateFailed)
	c.Assert(s.get(c, "old-function").Status.State, check.Equals, crv1alpha1.StateRunning)
	c.Assert(testutil.ToFloat64(s.c.metrics.lastBackup.WithLabelValues("orders")), check.Equals, 50.0)
	c.Assert(testutil.ToFloat64(s.c.metrics.jobRuns.WithLabelValues("backup", "failure", "ControllerRestarted")), check.Equals, 1.0)
	c.Assert(s.nextEvent(), check.Equals, "Warning ControllerRestarted Kanister backup failed: ControllerRestarted")
}

func (s *JobsSuite) TestRecoveryErrors(c *check.C) {
	refuse := func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") }
	s.cr.PrependReactor("list", "actionsets", refuse)
	c.Assert(s.c.recoverRuns(context.Background(), "kanister"), check.NotNil)

	// One ActionSet that can't be handled doesn't stop the others.
	running := func() *crv1alpha1.ActionSet {
		return actionSet("as", crv1alpha1.StateRunning, crv1alpha1.Phase{Name: "dump", State: crv1alpha1.StateRunning, Run: backupRun(1, 0, "")})
	}
	s.setUp(running())
	s.cr.PrependReactor("update", "actionsets", refuse)
	c.Assert(s.c.recoverRuns(context.Background(), "kanister"), check.IsNil)
	c.Assert(s.c.failInterrupted(context.Background(), running()), check.NotNil)

	s.setUp(running())
	s.cli.PrependReactor("get", "pods", refuse)
	c.Assert(s.c.failInterrupted(context.Background(), running()), check.ErrorMatches, "Failed to delete the job pod.*")
}

func (s *JobsSuite) TestOldPodsAreDeleted(c *check.C) {
	s.settings(c, "{namespace: backups, failedPods: {ttl: 0s}}")
	labels := map[string]string{jobpod.LabelJobPod: "true", jobpod.LabelControllerNamespace: "kanister"}
	ctx, cancel := context.WithCancel(context.Background())
	for _, ns := range []string{"backups", "orders", "other"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "job", Labels: labels}, Status: corev1.PodStatus{Phase: corev1.PodFailed}}
		_, err := s.cli.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
		c.Assert(err, check.IsNil)
	}
	s.c.jobNamespaces.Store("orders", true)
	lists := 0
	s.cli.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		lists++
		if lists == 1 {
			return true, nil, errors.New("no") // The next round tries again.
		}
		if lists == 6 {
			cancel()
		}
		return false, nil, nil
	})
	s.c.deleteOldPods(ctx, time.Millisecond)
	left, err := s.cli.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(left.Items, check.HasLen, 1)
	c.Assert(left.Items[0].Namespace, check.Equals, "other")
}
