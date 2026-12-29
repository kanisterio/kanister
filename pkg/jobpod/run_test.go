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
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kandopipe"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

type RunSuite struct {
	undo []func()
	s3   *fakes3.Server
}

var _ = check.Suite(&RunSuite{})

func (s *RunSuite) SetUpTest(c *check.C) {
	s.undo = []func(){
		setEnv(c, kube.PodNSEnvVar, "kanister"),
		setEnv(c, kube.PodReadyWaitTimeoutEnv, "1"),
		settingsFile(c, "namespace: backups"),
	}
	s.s3 = fakes3.New("bucket")
}

func (s *RunSuite) TearDownTest(*check.C) {
	s.s3.Close()
	for _, undo := range s.undo {
		undo()
	}
}

func (s *RunSuite) settings(c *check.C, yaml string) {
	s.undo = append(s.undo, settingsFile(c, yaml))
}

func (s *RunSuite) params() param.TemplateParams {
	return param.TemplateParams{
		Target:    crv1alpha1.ObjectReference{Kind: "StatefulSet", Name: "orders", Namespace: "orders"},
		ActionSet: &param.ActionSetParams{Name: "as", Namespace: "kanister", UID: "as-uid", Action: "backup"},
		Profile: &param.Profile{
			Location: crv1alpha1.Location{Type: crv1alpha1.LocationTypeS3Compliant, Bucket: "bucket", Endpoint: s.s3.URL, Region: "us-east-1", Prefix: "prefix"},
			Credential: param.Credential{
				Type:    param.CredentialTypeKeyPair,
				KeyPair: &param.KeyPair{ID: fakes3.AccessKeyID, Secret: fakes3.SecretAccessKey},
			},
		},
	}
}

// fakePod is one run in a cluster that is only simulated.
type fakePod struct {
	*run
	cli     *fake.Clientset
	reports []crv1alpha1.PhaseRun
	ctx     context.Context
	// states are the states of the pod that one Get after the other returns.
	// The last one stays.
	states []func(*corev1.Pod)
	// log and previous are what kando printed.
	log, previous string

	mu sync.Mutex
}

func (s *RunSuite) newPod(c *check.C, op kandojob.Operation, text string, states ...func(*corev1.Pod)) *fakePod {
	stream := StreamStdout
	if op == kandojob.OperationRestore {
		stream = StreamStdin
	}
	f := &fakePod{cli: fake.NewClientset(appObjects()...), states: states}
	f.run = newRun(f.cli, Request{Spec: specOf(op, stream, args(c, text)), Params: s.params(), Path: "dump", PodLabels: map[string]string{"mine": "x", LabelAppNamespace: "other"}})
	f.poll = time.Millisecond
	f.kandoLog = func(_ context.Context, previous bool) ([]byte, error) {
		if previous {
			return []byte(f.previous), nil
		}
		return []byte(f.log), nil
	}
	f.ctx = WithReporter(context.Background(), func(_ context.Context, r crv1alpha1.PhaseRun) error {
		f.reports = append(f.reports, r)
		return nil
	})
	f.cli.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).UID = "pod-uid"
		return false, nil, nil
	})
	f.cli.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		get, ok := a.(k8stesting.GetAction)
		if !ok {
			return false, nil, nil // It is for the log.
		}
		o, err := f.cli.Tracker().Get(get.GetResource(), get.GetNamespace(), get.GetName())
		if err != nil || len(f.states) == 0 {
			return true, o, err
		}
		pod := o.(*corev1.Pod).DeepCopy()
		f.states[0](pod)
		if len(f.states) > 1 {
			f.states = f.states[1:]
		}
		return true, pod, nil
	})
	return f
}

func (f *fakePod) saves(srv *fakes3.Server) func(*corev1.Pod) {
	return func(*corev1.Pod) { srv.Put("bucket", "prefix/dump", []byte("new")) }
}

func result(r kandojob.Result) string {
	var b bytes.Buffer
	_ = kandojob.WriteResult(&b, &r)
	return "noise\n" + b.String()
}

func running(p *corev1.Pod) {
	p.Status.Phase = corev1.PodRunning
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: kandoContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: p.Spec.Containers[0].Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
}

func exited(code int32) func(*corev1.Pod) { return exitedWith(code, "", "") }

func exitedWith(code int32, reason, message string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		running(p)
		p.Status.Phase = corev1.PodSucceeded
		if code != 0 {
			p.Status.Phase = corev1.PodFailed
		}
		p.Status.InitContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: reason, Message: message}}
	}
}

func with(changes ...func(*corev1.Pod)) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		for _, change := range changes {
			change(p)
		}
	}
}

func (f *fakePod) check(c *check.C, reason Reason, message string) *RunError {
	_, err := f.do(f.ctx)
	var re *RunError
	c.Assert(errors.As(err, &re), check.Equals, true, check.Commentf("%v", err))
	c.Assert(re.Reason, check.Equals, reason, check.Commentf("%v", err))
	c.Assert(re.Message, check.Matches, message)
	c.Assert(err.Error(), check.Equals, string(reason)+": "+re.Message)
	last := f.reports[len(f.reports)-1]
	c.Assert(last.Reason, check.Equals, string(reason))
	c.Assert(last.EndTime, check.NotNil)
	// Nothing secret stays in the backup namespace, whatever happened.
	secrets, err := f.cli.CoreV1().Secrets("backups").List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(secrets.Items, check.HasLen, 0)
	return re
}

func (f *fakePod) pods(c *check.C) []corev1.Pod {
	list, err := f.cli.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	return list.Items
}

func (s *RunSuite) TestBackup(c *check.C) {
	var pod *corev1.Pod
	var secrets []corev1.Secret
	var configMaps []corev1.ConfigMap
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, func(*corev1.Pod) {}, running, exited(0))
	f.log = result(kandojob.Result{Path: "dump", Size: 7})
	f.kandoLog = func(context.Context, bool) ([]byte, error) {
		pod = &f.pods(c)[0]
		sl, _ := f.cli.CoreV1().Secrets("backups").List(f.ctx, metav1.ListOptions{})
		cl, _ := f.cli.CoreV1().ConfigMaps("backups").List(f.ctx, metav1.ListOptions{})
		secrets, configMaps = sl.Items, cl.Items
		return []byte(f.log), nil
	}
	res, err := f.do(f.ctx)
	c.Assert(err, check.IsNil)
	c.Assert(res, check.DeepEquals, &kandojob.Result{Path: "dump", Size: 7})
	c.Assert(f.pods(c), check.HasLen, 0)

	c.Assert(pod.Namespace, check.Equals, "backups")
	c.Assert(pod.Labels["mine"], check.Equals, "x")
	c.Assert(pod.Labels[LabelAppNamespace], check.Equals, "orders")
	c.Assert(pod.Labels[LabelActionSetUID], check.Equals, "as-uid")
	c.Assert(pod.Labels[LabelControllerNamespace], check.Equals, "kanister")
	c.Assert(pod.Annotations[AnnotationActionSet], check.Equals, "kanister/as")
	c.Assert(*pod.Spec.ActiveDeadlineSeconds, check.Equals, int64(24*3600))
	c.Assert(secrets, check.HasLen, 2)
	c.Assert(configMaps, check.HasLen, 2)
	for _, o := range append([]metav1.OwnerReference{}, append(secrets[0].OwnerReferences, configMaps[0].OwnerReferences...)...) {
		c.Assert(o.Name, check.Equals, pod.Name)
		c.Assert(string(o.UID), check.Equals, "pod-uid")
	}
	for _, m := range configMaps {
		for _, v := range m.Data {
			c.Assert(strings.Contains(v, fakes3.SecretAccessKey), check.Equals, false)
		}
	}

	c.Assert(f.reports, check.HasLen, 2)
	c.Assert(f.reports[0].EndTime, check.IsNil)
	c.Assert(f.reports[0].PodName, check.Equals, pod.Name)
	c.Assert(f.reports[0].Namespace, check.Equals, "backups")
	c.Assert(f.reports[0].Path, check.Equals, "dump")
	c.Assert(f.reports[0].Operation, check.Equals, "backup")
	c.Assert(f.reports[1].EndTime, check.NotNil)
	c.Assert(f.reports[1].Reason, check.Equals, "")
}

func (s *RunSuite) TestRestoreInTheNamespaceOfTheApp(c *check.C) {
	f := s.newPod(c, kandojob.OperationRestore, goodSpec, exited(0))
	f.Params.JobNamespace = "orders"
	f.Params.ActionSet = nil
	f.Timeout = time.Minute
	f.log = result(kandojob.Result{Size: 7})
	_, err := f.do(context.Background())
	c.Assert(err, check.IsNil)
	secrets, err := f.cli.CoreV1().Secrets("orders").List(f.ctx, metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(secrets.Items, check.HasLen, 2) // Those of the app.
}

func (s *RunSuite) TestFailuresBeforeThePod(c *check.C) {
	ok := `{container: {image: a, command: [b]}}`
	for _, tc := range []struct {
		change  func(*fakePod)
		text    string
		reason  Reason
		message string
	}{
		{func(f *fakePod) { s.settings(c, "nonsense: 1") }, ok, ReasonInternalError, ".*settings.*"},
		{func(f *fakePod) { f.Params.JobNamespace = "billing" }, ok, ReasonPodRejected, ".*jobNamespace can't be billing.*"},
		{func(f *fakePod) { f.Params.JobNamespace = "kanister"; f.Params.Target.Namespace = "kanister" }, ok, ReasonPodRejected, ".*namespace of Kanister itself.*"},
		{func(f *fakePod) { s.settings(c, "") }, ok, ReasonPodRejected, ".*no backup namespace is set.*"},
		{func(f *fakePod) { f.Params.Profile = nil }, ok, ReasonPodRejected, ".*needs a profile.*"},
		{func(f *fakePod) { f.Params.Profile.Location.Type = crv1alpha1.LocationTypeKopia }, ok, ReasonPodRejected, ".*needs format: kopia"},
		{func(f *fakePod) { f.Params.Profile.Location.Type = "tape" }, ok, ReasonPodRejected, ".*location of the type tape"},
		{func(f *fakePod) { f.Path = "" }, ok, ReasonPodRejected, "the path of the backup is empty"},
		{func(f *fakePod) { f.Timeout = time.Millisecond }, ok, ReasonPodRejected, "timeout.*"},
		{func(f *fakePod) { f.Params.PodOverride = map[string]any{"volumes": nil} }, ok, ReasonPodRejected, ".*podOverride.*"},
		{func(f *fakePod) { s.settings(c, "{namespace: b, allowedImages: [none]}") }, ok, ReasonPodRejected, ".*approved images.*"},
		{func(f *fakePod) {}, `{container: {image: a}, pod: {hostPID: true, hostIPC: true}}`, ReasonPodRejected, ".*hostIPC.*; .*hostPID.*"},
		{func(f *fakePod) {}, `{container: {image: a, command: [b], envFrom: [{secretRef: {name: gone}}]}}`, ReasonInputNotReadable, ".*Secret gone.*"},
		{func(f *fakePod) { f.Params.Profile.Credential.Type = "none" }, ok, ReasonUploadFailed, ".*credentials.*"},
		{func(f *fakePod) {
			f.Params.Secrets = map[string]corev1.Secret{"x": {ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "billing"}}}
		}, ok, ReasonPodRejected, ".*Secret x is in the namespace billing.*"},
	} {
		s.settings(c, "namespace: backups")
		f := s.newPod(c, kandojob.OperationBackup, tc.text)
		tc.change(f)
		_ = f.check(c, tc.reason, tc.message)
		c.Assert(f.reports, check.HasLen, 1)
		c.Assert(f.pods(c), check.HasLen, 0)
	}
	s.settings(c, "namespace: backups")
	f := s.newPod(c, kandojob.OperationRestore, ok)
	f.Params.Profile.Credential.Type = "none"
	_ = f.check(c, ReasonDownloadFailed, ".*credentials.*")
}

func (s *RunSuite) TestSameNamespaceRule(c *check.C) {
	secret := map[string]corev1.Secret{"x": {ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "billing"}}}
	config := map[string]corev1.ConfigMap{"x": {ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "billing"}}}
	for _, tp := range []param.TemplateParams{
		{ConfigMaps: config},
		{Phases: map[string]*param.Phase{"p": {Secrets: secret}}},
		{Phases: map[string]*param.Phase{"p": {ConfigMaps: config}}},
		{DeferPhase: &param.Phase{Secrets: secret}},
		{Target: crv1alpha1.ObjectReference{Kind: "Namespace", Name: "billing", Namespace: "orders"}},
	} {
		c.Assert(checkSameNamespace(tp, "orders"), check.NotNil)
	}
	c.Assert(checkSameNamespace(param.TemplateParams{Phases: map[string]*param.Phase{"p": {Secrets: secret}}}, "billing"), check.IsNil)
}

func (s *RunSuite) TestUnknownControllerNamespace(c *check.C) {
	undo := setEnv(c, kube.PodNSEnvVar, "")
	defer undo()
	f := s.newPod(c, kandojob.OperationBackup, goodSpec)
	unsetEnv(kube.PodNSEnvVar)
	_ = f.check(c, ReasonInternalError, "the namespace of Kanister isn't known")
}

func (s *RunSuite) TestPodThatCannotBeCreated(c *check.C) {
	pods := corev1.Resource("pods")
	for _, tc := range []struct {
		err     error
		reason  Reason
		message string
	}{
		{apierrors.NewForbidden(pods, "x", errors.New("violates PodSecurity")), ReasonPodRejected, ".*violates PodSecurity.*"},
		{apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "x", nil), ReasonPodRejected, ".*refused.*"},
		{apierrors.NewNotFound(corev1.Resource("namespaces"), "backups"), ReasonPodRejected, "the namespace backups doesn't exist"},
		{errors.New("network"), ReasonInternalError, ".*couldn't be created.*"},
	} {
		f := s.newPod(c, kandojob.OperationBackup, goodSpec)
		f.cli.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
		_ = f.check(c, tc.reason, tc.message)
	}
}

func (s *RunSuite) TestReportFails(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec)
	_, err := f.do(WithReporter(f.ctx, func(context.Context, crv1alpha1.PhaseRun) error { return errors.New("no") }))
	c.Assert(err, check.ErrorMatches, "InternalError: the run couldn't be recorded.*")
	c.Assert(f.pods(c), check.HasLen, 0)
}

func (s *RunSuite) TestInputsThatCannotBeCreated(c *check.C) {
	for _, resource := range []string{"secrets", "configmaps"} {
		f := s.newPod(c, kandojob.OperationBackup, goodSpec)
		f.cli.PrependReactor("create", resource, func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
		_ = f.check(c, ReasonInternalError, "the inputs of the pod couldn't be created.*")
		c.Assert(f.pods(c), check.HasLen, 0)
	}
}

func (s *RunSuite) TestInjectedContainer(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec)
	f.cli.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "mesh"})
		return true, pod, f.cli.Tracker().Add(pod)
	})
	f.cli.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		c.Error("a Secret was copied")
		return false, nil, nil
	})
	_ = f.check(c, ReasonPodRejected, ".*added the containers mesh.*podAnnotations.*")
	c.Assert(f.pods(c), check.HasLen, 0)
}

func (s *RunSuite) TestFailedCommands(c *check.C) {
	saved := result(kandojob.Result{Path: "dump", Size: 1})
	for _, tc := range []struct {
		state   func(*corev1.Pod)
		log     string
		reason  Reason
		message string
		exit    int32
	}{
		{exited(3), result(kandojob.Result{Reason: kandojob.ReasonStreamBroken}), ReasonCommandFailed, "the backup command exited with code 3", 3},
		{exited(3), saved, ReasonCommandFailed, "the backup command exited with code 3", 3},
		{exited(3), "", ReasonCommandFailed, "the backup command exited with code 3", 3},
		{exited(1), result(kandojob.Result{Reason: kandojob.ReasonUploadFailed, Message: "bucket"}), ReasonUploadFailed, "the storage didn't take the backup.*", 1},
		{exited(1), result(kandojob.Result{Reason: kandojob.ReasonInternal}), ReasonKandoFailed, ".*", 1},
		{exited(0), "", ReasonNoDataSaved, ".*sent no data", 0},
		{exited(0), result(kandojob.Result{Reason: kandojob.ReasonNoData}), ReasonNoDataSaved, ".*sent no data", 0},
		{exitedWith(1, "Error", kandopipe.NothingPrinted), "", ReasonNoDataSaved, ".*sent no data", 1},
		{exitedWith(137, reasonOOMKilled, ""), saved, ReasonCommandOutOfMemory, ".*ran out of memory", 137},
		{exitedWith(0, reasonOOMKilled, ""), saved, ReasonCommandOutOfMemory, ".*ran out of memory", 0},
		{exitedWith(137, "Error", ""), "", ReasonCommandFailed, ".*was killed .exit code 137.. It may have run out of memory", 137},
		{exitedWith(128, reasonStartError, ""), "", ReasonCommandFailed, "the backup command couldn't be started", 128},
		{with(exited(1), func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].RestartCount = 1 }), "", ReasonKandoFailed, ".*crashed during the run", 1},
		{with(exited(1), func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].State.Terminated.Reason = reasonOOMKilled }), "", ReasonKandoFailed, ".*crashed during the run", 1},
		{with(exited(1), func(p *corev1.Pod) { p.Status.InitContainerStatuses = nil }), "", ReasonCommandFailed, ".*", 1},
		{with(exited(137), func(p *corev1.Pod) { p.Status.Reason = reasonDeadlineExceeded }), "", ReasonTimedOut, ".*longer than its timeout", 137},
		{with(exited(137), func(p *corev1.Pod) { p.Status.Reason = "Evicted" }), "", ReasonPodLost, ".*Evicted", 137},
	} {
		f := s.newPod(c, kandojob.OperationBackup, goodSpec, running, tc.state)
		f.log = tc.log
		if tc.log == saved {
			s.s3.Put("bucket", "prefix/dump", nil)
		}
		re := f.check(c, tc.reason, tc.message)
		c.Assert(*re.ExitCode, check.Equals, tc.exit)
		c.Assert(*f.reports[1].ExitCode, check.Equals, tc.exit)
		c.Assert(f.reports[1].LeftBehind, check.Equals, false)
		// The object is gone, and the pod stays for its logs.
		c.Assert(s.s3.Keys("bucket"), check.HasLen, 0)
		c.Assert(f.pods(c), check.HasLen, 1)
	}
}

func (s *RunSuite) TestFailuresBeforeTheCommand(c *check.C) {
	failed := func(reason string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Status.Phase, p.Status.Reason = corev1.PodFailed, reason }
	}
	waiting := func(reason string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: kandoContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "backup", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}}
		}
	}
	unschedulable := func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady}, {Type: corev1.PodScheduled, Status: corev1.ConditionFalse}}
	}
	crashing := func(p *corev1.Pod) {
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: kandoContainer, RestartCount: 3, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	}
	for _, tc := range []struct {
		state   func(*corev1.Pod)
		reason  Reason
		message string
		kept    int
	}{
		{failed(""), ReasonKandoFailed, "the pod ended before the backup container started", 1},
		{failed("OutOfmemory"), ReasonPodNotStarted, ".*refused the pod: OutOfmemory", 1},
		{waiting("ErrImagePull"), ReasonPodNotStarted, ".*ErrImagePull in the container backup", 0},
		{waiting("PodInitializing"), ReasonPodNotStarted, "the backup container didn't start in time", 0},
		{unschedulable, ReasonPodNotStarted, ".*no node fits the pod", 0},
		{crashing, ReasonKandoFailed, ".*crashed 3 times.*", 0},
	} {
		f := s.newPod(c, kandojob.OperationBackup, goodSpec, tc.state)
		undo := setEnv(c, kube.PodReadyWaitTimeoutEnv, "0")
		re := f.check(c, tc.reason, tc.message)
		undo()
		c.Assert(re.ExitCode, check.IsNil)
		c.Assert(f.pods(c), check.HasLen, tc.kept)
	}
}

func (s *RunSuite) TestFailedRestore(c *check.C) {
	f := s.newPod(c, kandojob.OperationRestore, goodSpec, exited(1))
	f.log = result(kandojob.Result{Reason: kandojob.ReasonDownloadFailed})
	_ = f.check(c, ReasonDownloadFailed, ".*couldn't be read.*The target may be partly restored")
	f = s.newPod(c, kandojob.OperationRestore, goodSpec, exited(0))
	s.s3.Put("bucket", "prefix/dump", nil)
	_ = f.check(c, ReasonCommandFailed, ".*without reading the whole backup.*")
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 1)
}

func (s *RunSuite) TestResultFromBeforeARestart(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, with(exited(0), func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].RestartCount = 1 }))
	f.previous = result(kandojob.Result{Path: "dump"})
	_, err := f.do(f.ctx)
	c.Assert(err, check.IsNil)
}

func (s *RunSuite) TestUnreadableLog(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, exited(0))
	f.kandoLog = func(context.Context, bool) ([]byte, error) { return nil, errors.New("no") }
	_ = f.check(c, ReasonInternalError, ".*")
	f = s.newPod(c, kandojob.OperationBackup, goodSpec, exited(0))
	f.log = strings.Replace(result(kandojob.Result{}), "{", "{{", 1)
	_ = f.check(c, ReasonInternalError, ".*")
	// The log of a real pod is read with the API.
	r := newRun(f.cli, f.Request)
	r.pod = f.pod
	data, err := r.kandoLog(f.ctx, false)
	c.Assert(err, check.IsNil)
	c.Assert(string(data), check.Equals, "fake logs")
}

func (s *RunSuite) TestLostPod(c *check.C) {
	// Someone deletes the pod.
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, running)
	remove := func(p *corev1.Pod) {
		_ = f.cli.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), p.Namespace, p.Name)
	}
	f.states = append(f.states, with(running, f.saves(s.s3), remove))
	_ = f.check(c, ReasonPodLost, "the pod was deleted, or its node failed")
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 0)

	// The node is gone, so the pod is never removed.
	f = s.newPod(c, kandojob.OperationBackup, goodSpec, with(running, func(p *corev1.Pod) {
		p.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	}))
	_ = f.check(c, ReasonPodLost, ".*")
	c.Assert(f.pods(c), check.HasLen, 0)
}

func (s *RunSuite) TestStuckPodMayLeaveData(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, with(running, func(p *corev1.Pod) {
		p.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	}))
	f.cli.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	c.Assert(f.prepare(f.ctx, "job"), check.IsNil)
	_, failure := f.execute(f.ctx)
	c.Assert(failure.Reason, check.Equals, ReasonPodLost)
	f.cleanup(ctx, nil, failure)
	c.Assert(f.status.LeftBehind, check.Equals, true)
}

func (s *RunSuite) TestTimeWithoutTheAPI(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, running)
	gets := 0
	f.cli.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if gets++; gets == 3 {
			// Time passes, but the pod goes on.
			f.states = []func(*corev1.Pod){exited(0)}
		}
		return gets < 5, nil, errors.New("no connection")
	})
	f.log = result(kandojob.Result{Path: "dump"})
	_, err := f.do(f.ctx)
	c.Assert(err, check.IsNil)
}

func (s *RunSuite) TestExplain(c *check.C) {
	op := kandojob.OperationBackup
	c.Assert(explain(op, outcome{late: true}, nil).Reason, check.Equals, ReasonTimedOut)
	c.Assert(explain(op, outcome{stuck: true}, nil).Reason, check.Equals, ReasonPodNotStarted)
	c.Assert(evaluate(op, outcome{lost: true}, nil).ExitCode, check.IsNil)
	re := fail(ReasonInternalError, errors.New("detail"), "message")
	c.Assert(re.Cause(), check.ErrorMatches, "detail")
	c.Assert(Reasons(), check.HasLen, 20)
}

func (s *RunSuite) TestCanceled(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, running)
	ctx, cancel := context.WithCancel(f.ctx)
	f.states = append(f.states, with(running, f.saves(s.s3), func(*corev1.Pod) { cancel() }))
	f.ctx = ctx
	_ = f.check(c, ReasonCanceled, "the ActionSet was deleted during the run")
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 0)
	c.Assert(f.pods(c), check.HasLen, 0)
}

func (s *RunSuite) TestOlderBackupIsKept(c *check.C) {
	s.s3.Put("bucket", "prefix/dump", []byte("old"))
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, running, exited(1))
	_ = f.check(c, ReasonCommandFailed, ".*")
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 1)
}

func (s *RunSuite) TestDataThatCannotBeRemoved(c *check.C) {
	deny := func(method string) {
		s.s3.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != method {
				return false
			}
			fakes3.Fail(w, http.StatusForbidden, "AccessDenied")
			return true
		}
	}
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, exited(1))
	f.log = result(kandojob.Result{Path: "dump"})
	deny(http.MethodDelete)
	_ = f.check(c, ReasonCommandFailed, ".*Data may be left at dump and has to be removed")
	c.Assert(f.reports[1].LeftBehind, check.Equals, true)
	// It isn't known whether there is any data.
	f = s.newPod(c, kandojob.OperationBackup, goodSpec, exited(1))
	deny(http.MethodHead)
	_ = f.check(c, ReasonCommandFailed, ".*Data may be left.*")
}

func (s *RunSuite) TestCredentialsAreRenewed(c *check.C) {
	f := s.newPod(c, kandojob.OperationBackup, goodSpec, running)
	c.Assert(f.prepare(f.ctx, "job"), check.IsNil)
	soon := time.Now().Add(20 * time.Millisecond)
	f.credentials.Expires = &soon
	f.Params.Profile.Credential.KeyPair.Secret = "renewed"
	updated := make(chan *corev1.Secret, 1)
	f.cli.PrependReactor("update", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		updated <- a.(k8stesting.UpdateAction).GetObject().(*corev1.Secret)
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		_, _ = f.execute(ctx)
		close(done)
	}()
	secret := <-updated
	c.Assert(secret.Name, check.Equals, "job-storage")
	c.Assert(secret.OwnerReferences, check.HasLen, 1)
	c.Assert(strings.Contains(string(secret.Data[kandojob.CredentialsFile]), "renewed"), check.Equals, true)
	cancel()
	<-done

	// It goes on if a renewal fails.
	f.Params.Profile.Credential.Type = "none"
	c.Assert(f.renewOnce(f.ctx, f.pod), check.NotNil)
	f.Params.Profile.Credential.Type = param.CredentialTypeKeyPair
	f.cli.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	c.Assert(f.renewOnce(f.ctx, f.pod), check.NotNil)
	soon = time.Now()
	f.credentials.Expires = &soon
	ctx, cancel = context.WithTimeout(f.ctx, 20*time.Millisecond)
	defer cancel()
	f.renewCredentials(ctx, f.pod)
}

func (s *RunSuite) TestAzureIdentity(c *check.C) {
	var got objectstore.AzureSASPermissions
	old := mintSAS
	defer func() { mintSAS = old }()
	mintSAS = func(_ context.Context, account, container string, p objectstore.AzureSASPermissions) (string, error) {
		got = p
		if container != "bucket" {
			return "", errors.New("no")
		}
		return "sas-" + account, nil
	}
	profile := &param.Profile{
		Location: crv1alpha1.Location{Type: crv1alpha1.LocationTypeAzure, Bucket: "bucket"},
		Credential: param.Credential{Type: param.CredentialTypeSecret, Secret: &corev1.Secret{
			Type: "secrets.kanister.io/azure",
			Data: map[string][]byte{"azure_storage_account_id": []byte("acct"), "azure_federated_identity": []byte("true")},
		}},
	}
	credentials := func(op kandojob.Operation) (*kandojob.Credentials, error) {
		r := newRun(nil, Request{Spec: Spec{Operation: op}, Params: param.TemplateParams{Profile: profile}})
		return r.jobCredentials(context.Background())
	}
	creds, err := credentials(kandojob.OperationRestore)
	c.Assert(err, check.IsNil)
	c.Assert(creds.Storage.Azure.SASToken, check.Equals, "sas-acct")
	c.Assert(time.Until(*creds.Expires) > 24*time.Hour, check.Equals, true)
	c.Assert(got, check.Equals, objectstore.AzureSASPermissions{Read: true, List: true})
	_, err = credentials(kandojob.OperationBackup)
	c.Assert(err, check.IsNil)
	c.Assert(got.Write, check.Equals, true)
	profile.Location.Bucket = "other"
	_, err = credentials(kandojob.OperationBackup)
	c.Assert(err, check.NotNil)
}

func (s *RunSuite) TestImageVolumes(c *check.C) {
	cli := fake.NewClientset()
	d := cli.Discovery().(*fakediscovery.FakeDiscovery)
	for v, want := range map[string]bool{"v1.36.0": true, "v1.37.1+k3s1": true, "v1.35.9": false, "x": false} {
		d.FakedServerVersion = &version.Info{GitVersion: v}
		c.Assert(supportsImageVolumes(cli), check.Equals, want)
	}
	cli.PrependReactor("get", "version", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	c.Assert(supportsImageVolumes(cli), check.Equals, false)
}

func (s *RunSuite) TestRunUsesTheAPI(c *check.C) {
	req := Request{Spec: Spec{Operation: kandojob.OperationBackup}, Params: s.params()}
	_, err := Run(context.Background(), fake.NewClientset(), req)
	c.Assert(err, check.ErrorMatches, "PodRejected: the path of the backup is empty")
}
