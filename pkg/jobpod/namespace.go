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
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"

	"github.com/kanisterio/kanister/pkg/param"
)

// jobNamespace returns the namespace for the pod of a run. An ActionSet can only
// choose between the backup namespace and that of its app. Otherwise the
// credentials of one app could be copied to where another app's admin reads them.
func jobNamespace(settings *Settings, requested, app, controller string) (string, error) {
	ns := requested
	switch {
	case ns == "" && settings.Namespace == "":
		return "", errkit.New("no backup namespace is set. An admin can set one with the Helm value jobPods.namespace")
	case ns == "":
		ns = settings.Namespace
	case ns != settings.Namespace && ns != app:
		return "", errkit.New(fmt.Sprintf("jobNamespace can't be %s: only the backup namespace and the namespace of the app are allowed", ns))
	}
	if ns == controller {
		return "", errkit.New(fmt.Sprintf("jobs can't run in %s, because that is the namespace of Kanister itself", ns))
	}
	return ns, nil
}

// checkSameNamespace makes sure that an action uses nothing from the namespace of
// another app.
func checkSameNamespace(tp param.TemplateParams, app string) error {
	if o := tp.Target; strings.EqualFold(o.Kind, param.NamespaceKind) && o.Name != o.Namespace {
		return errkit.New("the name and the namespace of the target have to be the same if it is a Namespace")
	}
	check := func(kind, name, ns string) error {
		if ns == app {
			return nil
		}
		return errkit.New(fmt.Sprintf("the %s %s is in the namespace %s, but only the namespace of the app (%s) is allowed", kind, name, ns, app))
	}
	secrets := []map[string]corev1.Secret{tp.Secrets}
	configMaps := []map[string]corev1.ConfigMap{tp.ConfigMaps}
	phases := slices.Collect(maps.Values(tp.Phases))
	if tp.DeferPhase != nil {
		phases = append(phases, tp.DeferPhase)
	}
	for _, p := range phases {
		secrets = append(secrets, p.Secrets)
		configMaps = append(configMaps, p.ConfigMaps)
	}
	for _, m := range secrets {
		for _, s := range m {
			if err := check(kindSecret, s.Name, s.Namespace); err != nil {
				return err
			}
		}
	}
	for _, m := range configMaps {
		for _, c := range m {
			if err := check(kindConfigMap, c.Name, c.Namespace); err != nil {
				return err
			}
		}
	}
	return nil
}
