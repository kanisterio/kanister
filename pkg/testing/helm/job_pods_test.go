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

package helm

import (
	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/kanisterio/kanister/pkg/helm"
	"github.com/kanisterio/kanister/pkg/jobpod"
)

const (
	localChart = "../../../helm/kanister-operator"
	fullName   = "kanister-kanister-operator"
)

// JobPodsSuite renders the local chart. It needs no released chart.
type JobPodsSuite struct{}

var _ = check.Suite(&JobPodsSuite{})

func render(c *check.C, values map[string]string) string {
	values["bpValidatingWebhook.enabled"] = "false"
	app, err := NewHelmApp(values, kanisterName, localChart, kanisterName, "", true)
	c.Assert(err, check.IsNil)
	out, err := app.Install()
	c.Assert(err, check.IsNil, check.Commentf("%s", out))
	return out
}

func objects[T runtime.Object](c *check.C, manifest string, kind helm.K8sObjectType) map[string]T {
	resources := helm.ResourcesFromRenderedManifest(manifest, func(k helm.K8sObjectType) bool { return k == kind })
	objs, err := helm.K8sObjectsFromRenderedResources[T](resources)
	c.Assert(err, check.IsNil)
	return objs
}

// allows reports whether one of the rules covers the resource.
func allows(rules []rbacv1.PolicyRule, group string) bool {
	for _, r := range rules {
		for _, g := range r.APIGroups {
			if g == group {
				return true
			}
		}
	}
	return false
}

func (s *JobPodsSuite) TestDefaults(c *check.C) {
	out := render(c, map[string]string{})
	settings, err := jobpod.ParseSettings([]byte(objects[*corev1.ConfigMap](c, out, "configmap")[fullName+"-job-pods"].Data["settings.yaml"]))
	c.Assert(err, check.IsNil)
	c.Assert(settings.Namespace, check.Equals, "")
	c.Assert(settings.FileBackups, check.Equals, false)
	c.Assert(settings.AppEventsEnabled(), check.Equals, true)
	c.Assert(settings.PipeDelivery, check.Equals, jobpod.PipeDeliveryInitContainer)

	// Installations that use other functions keep the access that they need.
	c.Assert(objects[*rbacv1.RoleBinding](c, out, "rolebinding"), check.HasLen, 0)
	c.Assert(objects[*rbacv1.ClusterRoleBinding](c, out, "clusterrolebinding"), check.HasLen, 2)
	role := objects[*rbacv1.ClusterRole](c, out, "clusterrole")[fullName+"-cluster-role"]
	c.Assert(allows(role.Rules, "cr.kanister.io"), check.Equals, true)
	c.Assert(allows(role.Rules, "snapshot.storage.k8s.io"), check.Equals, true)
}

func (s *JobPodsSuite) TestBackupNamespace(c *check.C) {
	out := render(c, map[string]string{
		"jobPods.namespace":                      "backups",
		"jobPods.createNamespace":                "true",
		"jobPods.maxResources.memory":            "4Gi",
		"jobPods.allowedImages[0]":               "registry.example.com/*",
		"jobPods.defaults.pod.nodeSelector.role": "backup",
		"jobPods.pod.dnsPolicy":                  "Default",
		"jobPods.failedPods.policy":              "keepLast",
	})
	settings, err := jobpod.ParseSettings([]byte(objects[*corev1.ConfigMap](c, out, "configmap")[fullName+"-job-pods"].Data["settings.yaml"]))
	c.Assert(err, check.IsNil)
	c.Assert(settings.Namespace, check.Equals, "backups")
	c.Assert(settings.MaxResources.Memory().String(), check.Equals, "4Gi")
	c.Assert(settings.AllowedImages, check.DeepEquals, []string{"registry.example.com/*"})
	c.Assert(settings.Defaults.Pod.NodeSelector, check.DeepEquals, map[string]string{"role": "backup"})
	c.Assert(settings.Pod.DNSPolicy, check.Equals, corev1.DNSDefault)
	c.Assert(settings.FailedPods.Policy, check.Equals, jobpod.FailedPodsLast)

	ns := objects[*corev1.Namespace](c, out, "namespace")["backups"]
	c.Assert(ns, check.NotNil)
	c.Assert(ns.Labels["pod-security.kubernetes.io/enforce"], check.Equals, "restricted")
	binding := objects[*rbacv1.RoleBinding](c, out, "rolebinding")[fullName+"-job-pods"]
	c.Assert(binding, check.NotNil)
	c.Assert(binding.Namespace, check.Equals, "backups")
	c.Assert(binding.RoleRef.Name, check.Equals, fullName+"-job-pods")
	c.Assert(helm.ResourcesFromRenderedManifest(out, func(k helm.K8sObjectType) bool {
		return k == "validatingadmissionpolicy" || k == "validatingadmissionpolicybinding"
	}), check.HasLen, 2)
}

func (s *JobPodsSuite) TestNarrowAccess(c *check.C) {
	out := render(c, map[string]string{
		"jobPods.namespace":          "backups",
		"jobPods.onlyController":     "false",
		"rbac.clusterWide.resources": "false",
		"rbac.clusterWide.volumes":   "false",
		"rbac.storageSecrets[0]":     "storage",
	})
	c.Assert(objects[*corev1.Namespace](c, out, "namespace"), check.HasLen, 0)
	c.Assert(helm.ResourcesFromRenderedManifest(out, func(k helm.K8sObjectType) bool {
		return k == "validatingadmissionpolicy"
	}), check.HasLen, 0)
	c.Assert(objects[*rbacv1.ClusterRoleBinding](c, out, "clusterrolebinding"), check.HasLen, 1)
	role := objects[*rbacv1.ClusterRole](c, out, "clusterrole")[fullName+"-cluster-role"]
	c.Assert(allows(role.Rules, "cr.kanister.io"), check.Equals, false)
	c.Assert(allows(role.Rules, "snapshot.storage.k8s.io"), check.Equals, false)
	own := objects[*rbacv1.Role](c, out, "role")[fullName+"-own-namespace"]
	c.Assert(own, check.NotNil)
	c.Assert(own.Namespace, check.Equals, kanisterName)
	c.Assert(allows(own.Rules, "cr.kanister.io"), check.Equals, true)
	c.Assert(own.Rules[len(own.Rules)-1], check.DeepEquals, rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"storage"}, Verbs: []string{"get"},
	})
}

func rule(group, resource string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: verbs}
}

func (s *JobPodsSuite) TestFileBackups(c *check.C) {
	const snapshots = "snapshot.storage.k8s.io"
	classes := rule(snapshots, "volumesnapshotclasses", "get")
	for namespace, want := range map[string][]rbacv1.PolicyRule{
		// Nothing has to be moved if jobs run beside the app.
		"": {classes},
		"backups": {
			classes,
			rule(snapshots, "volumesnapshotcontents", "get", "create", "delete"),
			rule("", "persistentvolumes", "get", "list", "patch"),
		},
	} {
		out := render(c, map[string]string{"jobPods.namespace": namespace, "jobPods.fileBackups": "true", "rbac.clusterWide.volumes": "false"})
		settings, err := jobpod.ParseSettings([]byte(objects[*corev1.ConfigMap](c, out, "configmap")[fullName+"-job-pods"].Data["settings.yaml"]))
		c.Assert(err, check.IsNil)
		c.Assert(settings.FileBackups, check.Equals, true)
		roles := objects[*rbacv1.ClusterRole](c, out, "clusterrole")
		c.Assert(roles[fullName+"-file-backups"].Rules, check.DeepEquals, want)
		binding := objects[*rbacv1.ClusterRoleBinding](c, out, "clusterrolebinding")[fullName+"-file-backups"]
		c.Assert(binding, check.NotNil)
		c.Assert(binding.RoleRef.Name, check.Equals, fullName+"-file-backups")
		c.Assert(binding.Subjects, check.HasLen, 1)
		jobs := roles[fullName+"-job-pods"].Rules
		c.Assert(jobs[len(jobs)-2:], check.DeepEquals, []rbacv1.PolicyRule{
			rule("", "persistentvolumeclaims", "get", "list", "create", "patch", "delete"),
			rule(snapshots, "volumesnapshots", "get", "create", "delete"),
		})
	}

	out := render(c, map[string]string{"jobPods.namespace": "backups"})
	roles := objects[*rbacv1.ClusterRole](c, out, "clusterrole")
	c.Assert(roles[fullName+"-file-backups"], check.IsNil)
	c.Assert(allows(roles[fullName+"-job-pods"].Rules, snapshots), check.Equals, false)
}

func (s *JobPodsSuite) TestNamespaceOfKanisterIsRefused(c *check.C) {
	app, err := NewHelmApp(map[string]string{"jobPods.namespace": kanisterName}, kanisterName, localChart, kanisterName, "", true)
	c.Assert(err, check.IsNil)
	_, err = app.Install()
	c.Assert(err, check.NotNil)
}
