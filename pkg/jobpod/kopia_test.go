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
	"errors"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/param"
)

const goodKopia = "{repositoryPath: kopia/orders, passwordSecret: {name: orders-kopia, key: password}}"

// newKopiaPod returns a run that stores its backup with Kopia, and collects what
// the pods of kando get.
func (s *RunSuite) newKopiaPod(c *check.C, op kandojob.Operation, kopia string, states ...func(*corev1.Pod)) (*fakePod, *[]kandojob.Config, *[]kandojob.Credentials) {
	f := s.newPod(c, op, goodSpec, states...)
	if kandoOnly(op) {
		f.Container, f.Pod = nil, nil
	}
	f.Path = ""
	f.Kopia = args(c, kopia)
	_, err := f.cli.CoreV1().Secrets("kanister").Create(f.ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "orders-kopia"}, Data: map[string][]byte{"password": []byte("repository-password"), "empty": {}},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	configs, credentials := &[]kandojob.Config{}, &[]kandojob.Credentials{}
	f.cli.PrependReactor("create", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		switch o := a.(k8stesting.CreateAction).GetObject().(type) {
		case *corev1.ConfigMap:
			if text, ok := o.Data[kandojob.ConfigFile]; ok {
				c.Check(contains(text, "repository-password"), check.Equals, false)
				var config kandojob.Config
				c.Check(json.Unmarshal([]byte(text), &config), check.IsNil)
				*configs = append(*configs, config)
			}
		case *corev1.Secret:
			if data, ok := o.Data[kandojob.CredentialsFile]; ok {
				var creds kandojob.Credentials
				c.Check(json.Unmarshal(data, &creds), check.IsNil)
				*credentials = append(*credentials, creds)
			}
		}
		return false, nil, nil
	})
	return f, configs, credentials
}

func contains(text, part string) bool {
	for i := range text {
		if len(text)-i >= len(part) && text[i:i+len(part)] == part {
			return true
		}
	}
	return false
}

const snapshotArg = `{repositoryPath: kopia/orders, passwordSecret: {name: orders-kopia, key: password}, snapshot: '{"id":"abc","logicalSize":1,"physicalSize":0}'}`

func (s *RunSuite) TestKopiaBackup(c *check.C) {
	var pod *corev1.Pod
	f, configs, credentials := s.newKopiaPod(c, kandojob.OperationBackup, goodKopia, running, with(exited(0), func(p *corev1.Pod) { pod = p }))
	f.log = result(kandojob.Result{Path: "kopia/orders", Size: 7, Snapshot: "abc"})
	res, err := f.do(f.ctx)
	c.Assert(err, check.IsNil)
	c.Assert(res.Snapshot, check.Equals, "abc")
	c.Assert(f.reports[0].Path, check.Equals, "kopia/orders")
	c.Assert(*configs, check.HasLen, 1)
	c.Assert((*configs)[0].Path, check.Equals, "kopia/orders")
	c.Assert((*configs)[0].Kopia, check.DeepEquals, &kandojob.Kopia{Job: f.pod.Name, ActionSet: "kanister/as"})
	c.Assert((*credentials)[0].KopiaPassword, check.Equals, "repository-password")
	c.Assert((*credentials)[0].Storage, check.NotNil)

	kando := pod.Spec.InitContainers[1]
	c.Assert(kando.Command[len(kando.Command)-1], check.Equals, "--cache-dir=/var/cache/kanister")
	c.Assert(kando.VolumeMounts[len(kando.VolumeMounts)-1], check.DeepEquals, corev1.VolumeMount{Name: "kanister-cache", MountPath: "/var/cache/kanister"})
}

func (s *RunSuite) TestKopiaRestoreAndDelete(c *check.C) {
	for _, op := range []kandojob.Operation{kandojob.OperationRestore, kandojob.OperationDelete} {
		var pod *corev1.Pod
		f, configs, _ := s.newKopiaPod(c, op, snapshotArg, running, with(exited(0), func(p *corev1.Pod) { pod = p }))
		f.log = result(kandojob.Result{Path: "kopia/orders"})
		_, err := f.do(f.ctx)
		c.Assert(err, check.IsNil)
		c.Assert((*configs)[0].Kopia, check.DeepEquals, &kandojob.Kopia{Snapshot: "abc"})
		if op == kandojob.OperationRestore {
			continue
		}
		// There is only kando, and the pod ends with it.
		c.Assert(pod.Spec.InitContainers, check.HasLen, 0)
		c.Assert(pod.Spec.Containers, check.HasLen, 1)
		kando := pod.Spec.Containers[0]
		c.Assert(kando.Name, check.Equals, "kando")
		c.Assert(kando.RestartPolicy, check.IsNil)
		c.Assert(kando.StartupProbe, check.IsNil)
		c.Assert(*kando.SecurityContext.RunAsNonRoot, check.Equals, true)
	}
}

// kopiaServer changes the Profile of a run.
func kopiaServer(f *fakePod) {
	f.Params.Profile = &param.Profile{
		Location: crv1alpha1.Location{Type: crv1alpha1.LocationTypeKopia, Endpoint: "https://kopia"},
		Credential: param.Credential{Type: param.CredentialTypeKopia, KopiaServerSecret: &param.KopiaServerCreds{
			Username: "user", Hostname: "host", Password: "user-password", Cert: "cert",
		}},
	}
}

func (s *RunSuite) TestKopiaServer(c *check.C) {
	f, configs, credentials := s.newKopiaPod(c, kandojob.OperationBackup, "{}", exited(0))
	kopiaServer(f)
	f.Path = "orders"
	f.log = result(kandojob.Result{Path: "orders", Snapshot: "abc"})
	_, err := f.do(f.ctx)
	c.Assert(err, check.IsNil)
	c.Assert((*configs)[0].Path, check.Equals, "orders")
	c.Assert((*configs)[0].Kopia, check.DeepEquals, &kandojob.Kopia{Username: "user", Hostname: "host", Job: f.pod.Name, ActionSet: "kanister/as"})
	c.Assert((*credentials)[0], check.DeepEquals, kandojob.Credentials{KopiaPassword: "user-password", KopiaCert: "cert"})

	// The path isn't needed to find a snapshot, but it is for a new one.
	f, _, _ = s.newKopiaPod(c, kandojob.OperationDelete, `{snapshot: '{"id":"abc"}'}`, exited(0))
	kopiaServer(f)
	f.log = result(kandojob.Result{})
	_, err = f.do(f.ctx)
	c.Assert(err, check.IsNil)
	f, _, _ = s.newKopiaPod(c, kandojob.OperationBackup, "{}")
	kopiaServer(f)
	_ = f.check(c, ReasonPodRejected, "the path of the backup is empty")
	f, _, _ = s.newKopiaPod(c, kandojob.OperationBackup, goodKopia)
	kopiaServer(f)
	_ = f.check(c, ReasonPodRejected, ".*can't be used with the profile of a Kopia server.*")
}

func (s *RunSuite) TestWrongKopiaArguments(c *check.C) {
	for _, tc := range []struct {
		op      kandojob.Operation
		kopia   string
		path    string
		reason  Reason
		message string
	}{
		{kandojob.OperationBackup, "{path: a}", "", ReasonPodRejected, ".*kopia has a field.*path.*"},
		{kandojob.OperationBackup, goodKopia, "a", ReasonPodRejected, "path can't be used with Kopia.*"},
		{kandojob.OperationBackup, "{}", "", ReasonPodRejected, "kopia.repositoryPath is required"},
		{kandojob.OperationBackup, "{repositoryPath: a}", "", ReasonPodRejected, "kopia.passwordSecret needs.*"},
		{kandojob.OperationBackup, "{repositoryPath: ../a, passwordSecret: {name: orders-kopia, key: password}}", "", ReasonPodRejected, ".*can't contain .."},
		{kandojob.OperationBackup, "{repositoryPath: /, passwordSecret: {name: orders-kopia, key: password}}", "", ReasonPodRejected, ".*is empty"},
		{kandojob.OperationRestore, goodKopia, "", ReasonPodRejected, "kopia.snapshot isn't.*"},
		{kandojob.OperationBackup, "{repositoryPath: a, passwordSecret: {name: none, key: password}}", "", ReasonInputNotReadable, "the Secret none .* doesn't exist in the namespace kanister"},
		{kandojob.OperationBackup, "{repositoryPath: a, passwordSecret: {name: orders-kopia, key: empty}}", "", ReasonInputNotReadable, ".*has no key empty"},
	} {
		f, _, _ := s.newKopiaPod(c, tc.op, tc.kopia)
		f.Path = tc.path
		_ = f.check(c, tc.reason, tc.message)
		c.Assert(f.pods(c), check.HasLen, 0)
	}
	for err, message := range map[error]string{
		apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "orders-kopia", nil): "Kanister isn't allowed to read the Secret orders-kopia .*",
		errors.New("no connection"): ".*couldn't be read",
	} {
		f, _, _ := s.newKopiaPod(c, kandojob.OperationBackup, goodKopia)
		f.cli.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			return a.GetNamespace() == "kanister", nil, err
		})
		_ = f.check(c, ReasonInputNotReadable, message)
	}
}

func (s *RunSuite) TestSnapshotOfAFailedRunIsDeleted(c *check.C) {
	// The command fails after the snapshot was saved.
	exits := func(command, deletion int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			if p.Spec.Containers[0].Name == kandoContainer {
				exited(deletion)(p)
				return
			}
			exited(command)(p)
		}
	}
	f, configs, _ := s.newKopiaPod(c, kandojob.OperationBackup, goodKopia, exits(4, 0))
	f.log = result(kandojob.Result{Path: "kopia/orders", Snapshot: "abc"})
	f.deletionLog = func(context.Context, bool) ([]byte, error) { return []byte(result(kandojob.Result{})), nil }
	_ = f.check(c, ReasonCommandFailed, "the backup command exited with code 4")
	c.Assert(f.reports, check.HasLen, 2)
	c.Assert(f.reports[1].LeftBehind, check.Equals, false)
	c.Assert(*configs, check.HasLen, 2)
	c.Assert((*configs)[1].Operation, check.Equals, kandojob.OperationDelete)
	c.Assert((*configs)[1].Path, check.Equals, "kopia/orders")
	c.Assert((*configs)[1].Kopia, check.DeepEquals, &kandojob.Kopia{Job: f.pod.Name})
	// Only the failed pod is kept.
	c.Assert(f.pods(c), check.HasLen, 1)

	f, _, _ = s.newKopiaPod(c, kandojob.OperationBackup, "{}", exits(4, 1))
	kopiaServer(f)
	f.Path = "orders"
	f.deletionLog = func(context.Context, bool) ([]byte, error) {
		return []byte(result(kandojob.Result{Reason: kandojob.ReasonDeleteFailed})), nil
	}
	_ = f.check(c, ReasonCommandFailed, ".*Data may be left at orders and has to be removed")
	c.Assert(f.reports[1].LeftBehind, check.Equals, true)

	// kando has saved nothing if it reports a failure.
	f, configs, _ = s.newKopiaPod(c, kandojob.OperationBackup, goodKopia, exits(4, 1))
	f.log = result(kandojob.Result{Reason: kandojob.ReasonStreamBroken})
	_ = f.check(c, ReasonCommandFailed, "the backup command exited with code 4")
	c.Assert(*configs, check.HasLen, 1)
}

func (s *RunSuite) TestFailedDeletion(c *check.C) {
	for _, tc := range []struct {
		state   func(*corev1.Pod)
		log     string
		reason  Reason
		message string
	}{
		{exited(1), result(kandojob.Result{Reason: kandojob.ReasonRepositoryUnavailable}), ReasonRepositoryUnavailable, "the Kopia repository can't be opened.*"},
		{exited(1), result(kandojob.Result{Reason: kandojob.ReasonDeleteFailed}), ReasonDeleteFailed, "the snapshot couldn't be deleted.*"},
		{exitedWith(137, "OOMKilled", ""), "", ReasonKandoFailed, "the kando container ran out of memory"},
		{exited(1), "", ReasonKandoFailed, "the kando container ended without a result"},
		{func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }, "", ReasonKandoFailed, "the pod ended before the kando container started"},
	} {
		f, _, _ := s.newKopiaPod(c, kandojob.OperationDelete, snapshotArg, tc.state)
		f.log = tc.log
		_ = f.check(c, tc.reason, tc.message)
	}
	f, _, _ := s.newKopiaPod(c, kandojob.OperationDelete, snapshotArg)
	f.Params.Profile.Credential.Type = "none"
	_ = f.check(c, ReasonDeleteFailed, ".*credentials.*")
	f, _, _ = s.newKopiaPod(c, kandojob.OperationDelete, snapshotArg)
	f.KandoResources = args(c, "{limits: 1}")
	_ = f.check(c, ReasonPodRejected, ".*kandoResources.*")
}
