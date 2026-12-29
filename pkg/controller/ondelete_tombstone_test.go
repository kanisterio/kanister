// Copyright 2026 by contributors to the Kanister project.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"testing"

	"gopkg.in/tomb.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

func TestOnDeleteMissedActionSet(t *testing.T) {
	ctrl := &Controller{}
	tb, _ := tomb.WithContext(context.Background())
	ctrl.actionSetTombMap.Store("missed-as", tb)

	as := &crv1alpha1.ActionSet{ObjectMeta: metav1.ObjectMeta{Name: "missed-as", Namespace: "default"}}
	ctrl.onDelete(cache.DeletedFinalStateUnknown{Key: "default/missed-as", Obj: as})

	_, ok := ctrl.actionSetTombMap.Load("missed-as")
	if ok {
		t.Error("ActionSet entry was not removed from actionSetTombMap")
	}
	if tb.Alive() {
		t.Error("ActionSet was not cancelled")
	}
}
