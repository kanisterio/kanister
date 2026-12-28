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
	"fmt"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	kindSecret    = "Secret"
	kindConfigMap = "ConfigMap"
)

// inputs are the Secrets and ConfigMaps of a run. References in a Blueprint mean
// objects in the namespace of the app. If the pod runs elsewhere, it gets copies.
type inputs struct {
	pod          string
	appNamespace string
	copies       bool
	sources      []*source
	// literals are the values that a Blueprint wrote into env.
	literals map[string]string
}

// source is a Secret or ConfigMap that a pod refers to.
type source struct {
	kind, name string
	// copy is the name of the copy.
	copy string
	// keys has the keys that are used, and whether each is optional.
	keys map[string]bool
	// all says that every key is used.
	all bool
	// optional says that the object doesn't have to exist.
	optional bool

	data       map[string][]byte
	stringData map[string]string
}

// takeInputs finds the inputs of a pod and points the pod at the copies.
func takeInputs(spec *corev1.PodSpec, pod, appNamespace string, copies bool) *inputs {
	in := &inputs{pod: pod, appNamespace: appNamespace, copies: copies, literals: map[string]string{}}
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		if s := v.Secret; s != nil {
			s.SecretName = in.add(kindSecret, s.SecretName, s.Optional, itemKeys(s.Items)...)
		}
		if m := v.ConfigMap; m != nil {
			m.Name = in.add(kindConfigMap, m.Name, m.Optional, itemKeys(m.Items)...)
		}
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		for j := range c.EnvFrom {
			if s := c.EnvFrom[j].SecretRef; s != nil {
				s.Name = in.add(kindSecret, s.Name, s.Optional)
			}
			if m := c.EnvFrom[j].ConfigMapRef; m != nil {
				m.Name = in.add(kindConfigMap, m.Name, m.Optional)
			}
		}
		for j := range c.Env {
			in.takeEnv(&c.Env[j], fmt.Sprintf("env-%d", j))
		}
	}
	return in
}

func (in *inputs) takeEnv(e *corev1.EnvVar, key string) {
	if e.ValueFrom == nil {
		// A literal value would show in the pod, and Kubernetes would
		// replace $(NAME) in it.
		in.literals[key] = e.Value
		e.Value = ""
		e.ValueFrom = &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: literalsName(in.pod)},
			Key:                  key,
		}}
		return
	}
	if s := e.ValueFrom.SecretKeyRef; s != nil {
		s.Name = in.add(kindSecret, s.Name, s.Optional, s.Key)
	}
	if m := e.ValueFrom.ConfigMapKeyRef; m != nil {
		m.Name = in.add(kindConfigMap, m.Name, m.Optional, m.Key)
	}
}

func itemKeys(items []corev1.KeyToPath) []string {
	keys := make([]string, len(items))
	for i := range items {
		keys[i] = items[i].Key
	}
	return keys
}

// add records that a pod needs an object, or only the given keys of it, and
// returns the name that the pod must use.
func (in *inputs) add(kind, name string, optional *bool, keys ...string) string {
	isOptional := optional != nil && *optional
	var s *source
	for _, known := range in.sources {
		if known.kind == kind && known.name == name {
			s = known
		}
	}
	if s == nil {
		s = &source{kind: kind, name: name, keys: map[string]bool{}, optional: true}
		s.copy = fmt.Sprintf("%s-input-%d", in.pod, len(in.sources))
		in.sources = append(in.sources, s)
	}
	s.optional = s.optional && isOptional
	s.all = s.all || len(keys) == 0
	for _, key := range keys {
		known, ok := s.keys[key]
		s.keys[key] = isOptional && (known || !ok)
	}
	if in.copies {
		return s.copy
	}
	return name
}

// read gets the inputs from the namespace of the app.
func (in *inputs) read(ctx context.Context, cli kubernetes.Interface) error {
	for _, s := range in.sources {
		if s.name == "" {
			return errkit.New(fmt.Sprintf("a reference to a %s has no name", s.kind))
		}
		err := s.get(ctx, cli, in.appNamespace)
		switch {
		case apierrors.IsNotFound(err) && s.optional:
			// The copy stays empty.
		case apierrors.IsNotFound(err):
			return errkit.New(fmt.Sprintf("the %s %s doesn't exist in the namespace %s", s.kind, s.name, in.appNamespace))
		case apierrors.IsForbidden(err):
			return errkit.New(fmt.Sprintf("Kanister isn't allowed to read the %s %s in the namespace %s", s.kind, s.name, in.appNamespace))
		case err != nil:
			return errkit.New(fmt.Sprintf("the %s %s in the namespace %s couldn't be read", s.kind, s.name, in.appNamespace))
		default:
			if err := s.checkKeys(in.appNamespace); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *source) get(ctx context.Context, cli kubernetes.Interface, namespace string) error {
	if s.kind == kindSecret {
		secret, err := cli.CoreV1().Secrets(namespace).Get(ctx, s.name, metav1.GetOptions{})
		if err == nil {
			s.data = secret.Data
		}
		return err
	}
	cm, err := cli.CoreV1().ConfigMaps(namespace).Get(ctx, s.name, metav1.GetOptions{})
	if err == nil {
		s.data, s.stringData = cm.BinaryData, cm.Data
	}
	return err
}

// checkKeys looks for missing keys, and drops those that nothing uses.
func (s *source) checkKeys(namespace string) error {
	for key, optional := range s.keys {
		_, isData := s.data[key]
		_, isString := s.stringData[key]
		if !isData && !isString && !optional {
			return errkit.New(fmt.Sprintf("the %s %s in the namespace %s has no key %s", s.kind, s.name, namespace, key))
		}
	}
	if !s.all {
		s.data = pick(s.data, s.keys)
		s.stringData = pick(s.stringData, s.keys)
	}
	return nil
}

func pick[V any](data map[string]V, keys map[string]bool) map[string]V {
	picked := map[string]V{}
	for key := range keys {
		if v, ok := data[key]; ok {
			picked[key] = v
		}
	}
	return picked
}

// objects returns the Secrets and ConfigMaps to create for the pod.
func (in *inputs) objects(meta func(name string) metav1.ObjectMeta) ([]*corev1.Secret, []*corev1.ConfigMap) {
	var secrets []*corev1.Secret
	var configMaps []*corev1.ConfigMap
	if len(in.literals) > 0 {
		configMaps = append(configMaps, &corev1.ConfigMap{ObjectMeta: meta(literalsName(in.pod)), Data: in.literals})
	}
	if !in.copies {
		return nil, configMaps
	}
	for _, s := range in.sources {
		if s.kind == kindSecret {
			secrets = append(secrets, &corev1.Secret{ObjectMeta: meta(s.copy), Data: s.data})
		} else {
			configMaps = append(configMaps, &corev1.ConfigMap{ObjectMeta: meta(s.copy), Data: s.stringData, BinaryData: s.data})
		}
	}
	return secrets, configMaps
}
