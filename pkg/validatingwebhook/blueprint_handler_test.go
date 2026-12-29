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

package validatingwebhook

import (
	"context"
	"encoding/json"
	"testing"

	"gopkg.in/check.v1"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

func Test(t *testing.T) { check.TestingT(t) }

type HandlerSuite struct{}

var _ = check.Suite(&HandlerSuite{})

func (s *HandlerSuite) TestHandle(c *check.C) {
	scheme := runtime.NewScheme()
	c.Assert(crv1alpha1.AddToScheme(scheme), check.IsNil)
	decoder := admission.NewDecoder(scheme)
	v := &BlueprintValidator{}
	c.Assert(v.InjectDecoder(&decoder), check.IsNil)
	handle := func(raw []byte) admission.Response {
		return v.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Object: runtime.RawExtension{Raw: raw}}})
	}
	c.Assert(handle([]byte("{")).Allowed, check.Equals, false)

	for command, want := range map[string]int{"date": 0, "push '{{ toJson .Profile }}'": 1} {
		args := map[string]any{"image": "a", "namespace": "b", "command": []any{"sh", "-c", command}}
		bp := &crv1alpha1.Blueprint{
			TypeMeta: metav1.TypeMeta{APIVersion: crv1alpha1.SchemeGroupVersion.String(), Kind: "Blueprint"},
			Actions:  map[string]*crv1alpha1.BlueprintAction{"backup": {Phases: []crv1alpha1.BlueprintPhase{{Name: "dump", Func: "KubeTask", Args: args}}}},
		}
		raw, err := json.Marshal(bp)
		c.Assert(err, check.IsNil)
		response := handle(raw)
		c.Assert(response.Allowed, check.Equals, true)
		c.Assert(response.Warnings, check.HasLen, want)

		bp.Actions["backup"].Phases[0].Func = "Unknown"
		raw, err = json.Marshal(bp)
		c.Assert(err, check.IsNil)
		response = handle(raw)
		c.Assert(response.Allowed, check.Equals, false)
		c.Assert(response.Result.Message, check.Matches, "(?s)Invalid blueprint.*Unknown.*")
	}
}
