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

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kanisterio/kanister/pkg/kandojob"
)

type InputsSuite struct{}

var _ = check.Suite(&InputsSuite{})

const inputSpec = `
container:
  image: a
  env:
  - {name: LITERAL, value: "$(X)"}
  - {name: EMPTY}
  - {name: USER, valueFrom: {secretKeyRef: {name: db, key: username}}}
  - {name: MAYBE, valueFrom: {secretKeyRef: {name: db, key: other, optional: true}}}
  - {name: HOST, valueFrom: {configMapKeyRef: {name: db, key: host}}}
  - {name: NONE, valueFrom: {configMapKeyRef: {name: none, key: host, optional: true}}}
  - {name: NODE, valueFrom: {fieldRef: {fieldPath: spec.nodeName}}}
  envFrom:
  - secretRef: {name: all}
  - configMapRef: {name: all}
pod:
  volumes:
  - {name: v1, secret: {secretName: db, items: [{key: password, path: pw}]}}
  - {name: v2, configMap: {name: files}}
  - {name: v3, emptyDir: {sizeLimit: 1}}
`

func appObjects() []runtime.Object {
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "orders"} }
	return []runtime.Object{
		&corev1.Secret{ObjectMeta: meta("db"), Data: map[string][]byte{"username": []byte("u"), "password": []byte("p"), "admin": []byte("no")}},
		&corev1.Secret{ObjectMeta: meta("all"), Data: map[string][]byte{"A": []byte("a"), "B": []byte("b")}},
		&corev1.ConfigMap{ObjectMeta: meta("db"), Data: map[string]string{"host": "h", "unused": "x"}},
		&corev1.ConfigMap{ObjectMeta: meta("all"), Data: map[string]string{"C": "c"}},
		&corev1.ConfigMap{ObjectMeta: meta("files"), Data: map[string]string{"f": "text"}, BinaryData: map[string][]byte{"b": {1}}},
	}
}

func mergedSpec(c *check.C, text string) *corev1.PodSpec {
	p, err := specOf(kandojob.OperationBackup, StreamSocket, args(c, text)).parse()
	c.Assert(err, check.IsNil)
	spec, err := p.merge(parseSettings(c, ""), nil)
	c.Assert(err, check.IsNil)
	return spec
}

func (s *InputsSuite) TestCopies(c *check.C) {
	spec := mergedSpec(c, inputSpec)
	in := takeInputs(spec, "job", "orders", true)
	c.Assert(in.read(context.Background(), fake.NewClientset(appObjects()...)), check.IsNil)
	secrets, configMaps := in.objects(func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} })
	data := map[string]map[string]string{}
	for _, o := range secrets {
		data[o.Name] = map[string]string{}
		for k, v := range o.Data {
			data[o.Name][k] = string(v)
		}
	}
	for _, o := range configMaps {
		data[o.Name] = map[string]string{}
		for k, v := range o.Data {
			data[o.Name][k] = v
		}
		for k := range o.BinaryData {
			data[o.Name][k] = "binary"
		}
	}
	env := spec.Containers[0].Env
	literal := env[0].ValueFrom.ConfigMapKeyRef
	c.Assert(env[0].Value, check.Equals, "")
	c.Assert(data[literal.Name][literal.Key], check.Equals, "$(X)")
	empty := env[1].ValueFrom.ConfigMapKeyRef
	c.Assert(data[empty.Name][empty.Key], check.Equals, "")
	// Only the keys that are used are copied.
	db := env[2].ValueFrom.SecretKeyRef
	c.Assert(db.Key, check.Equals, "username")
	c.Assert(data[db.Name], check.DeepEquals, map[string]string{"username": "u", "password": "p"})
	c.Assert(env[3].ValueFrom.SecretKeyRef.Name, check.Equals, db.Name)
	c.Assert(spec.Volumes[0].Secret.SecretName, check.Equals, db.Name)
	c.Assert(data[env[4].ValueFrom.ConfigMapKeyRef.Name], check.DeepEquals, map[string]string{"host": "h"})
	c.Assert(data[env[5].ValueFrom.ConfigMapKeyRef.Name], check.DeepEquals, map[string]string{})
	c.Assert(env[6].ValueFrom.FieldRef.FieldPath, check.Equals, "spec.nodeName")
	c.Assert(data[spec.Containers[0].EnvFrom[0].SecretRef.Name], check.DeepEquals, map[string]string{"A": "a", "B": "b"})
	c.Assert(data[spec.Containers[0].EnvFrom[1].ConfigMapRef.Name], check.DeepEquals, map[string]string{"C": "c"})
	c.Assert(data[spec.Volumes[1].ConfigMap.Name], check.DeepEquals, map[string]string{"f": "text", "b": "binary"})
	for name := range data {
		c.Assert(isPerRun("job", name), check.Equals, true)
	}
}

func (s *InputsSuite) TestNoCopiesInTheNamespaceOfTheApp(c *check.C) {
	spec := mergedSpec(c, inputSpec)
	in := takeInputs(spec, "job", "orders", false)
	c.Assert(in.read(context.Background(), fake.NewClientset(appObjects()...)), check.IsNil)
	secrets, configMaps := in.objects(func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} })
	c.Assert(secrets, check.HasLen, 0)
	c.Assert(configMaps, check.HasLen, 1)
	c.Assert(spec.Containers[0].Env[2].ValueFrom.SecretKeyRef.Name, check.Equals, "db")
	c.Assert(spec.Volumes[1].ConfigMap.Name, check.Equals, "files")
}

func (s *InputsSuite) TestUnreadable(c *check.C) {
	env := func(kind, name, key string, optional string) string {
		return `{container: {image: a, env: [{name: A, valueFrom: {` + kind + `: {name: ` + name + `, key: ` + key + optional + `}}}]}}`
	}
	for _, tc := range []struct {
		text string
		err  error
		want string
	}{
		{env("secretKeyRef", "gone", "a", ""), nil, "the Secret gone doesn't exist in the namespace orders"},
		{env("configMapKeyRef", "gone", "a", ""), nil, "the ConfigMap gone doesn't exist in the namespace orders"},
		{env("secretKeyRef", "db", "nokey", ""), nil, "the Secret db in the namespace orders has no key nokey"},
		{env("secretKeyRef", `""`, "a", ""), nil, "a reference to a Secret has no name"},
		{env("secretKeyRef", "db", "a", ", optional: true"), apierrors.NewForbidden(corev1.Resource("secrets"), "db", nil), "Kanister isn't allowed to read the Secret db in the namespace orders"},
		{env("secretKeyRef", "db", "a", ""), errors.New("broken: secret detail"), "the Secret db in the namespace orders couldn't be read"},
	} {
		cli := fake.NewClientset(appObjects()...)
		if tc.err != nil {
			cli.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
		}
		in := takeInputs(mergedSpec(c, tc.text), "job", "orders", true)
		c.Assert(in.read(context.Background(), cli), check.ErrorMatches, tc.want)
	}
}

func (s *InputsSuite) TestOneUseCanNeedAnOptionalKey(c *check.C) {
	for _, order := range [][]string{{"true", "false"}, {"false", "true"}} {
		in := takeInputs(mergedSpec(c, `{container: {image: a, env: [
{name: A, valueFrom: {secretKeyRef: {name: db, key: x, optional: `+order[0]+`}}},
{name: B, valueFrom: {secretKeyRef: {name: db, key: x, optional: `+order[1]+`}}}]}}`), "job", "orders", true)
		c.Assert(in.read(context.Background(), fake.NewClientset(appObjects()...)), check.ErrorMatches, ".*has no key x")
	}
}
