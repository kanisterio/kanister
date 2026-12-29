package kube

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

type scaleDeploymentTestCase struct {
	name        string
	failure     error
	replaced    bool
	wantUpdates int
	wantErr     bool
}

func TestScaleDeploymentRetries(t *testing.T) {
	resource := schema.GroupResource{Group: "apps", Resource: "deployments"}
	conflict := apierrors.NewConflict(resource, "app", errors.New("resource version changed"))

	for _, tc := range []scaleDeploymentTestCase{
		{name: "success", wantUpdates: 1},
		{
			name:        "internal error",
			failure:     apierrors.NewInternalError(errors.New("temporary failure")),
			wantUpdates: 2,
		},
		{
			name:        "conflict",
			failure:     conflict,
			wantUpdates: 2,
		},
		{
			name:        "forbidden",
			failure:     apierrors.NewForbidden(resource, "app", errors.New("denied")),
			wantUpdates: 1,
			wantErr:     true,
		},
		{
			name:        "replacement deployment",
			failure:     conflict,
			replaced:    true,
			wantUpdates: 1,
			wantErr:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testScaleDeploymentRetry(t, tc)
		})
	}
}

func testScaleDeploymentRetry(t *testing.T, tc scaleDeploymentTestCase) {
	t.Helper()

	ctx := context.Background()
	zero := int32(0)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "app",
			Namespace:       "ns",
			UID:             "original",
			ResourceVersion: "1",
		},
		Spec: appsv1.DeploymentSpec{Replicas: &zero},
	}

	client := fake.NewSimpleClientset(deployment)
	gets, updates := 0, 0

	client.PrependReactor("get", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		gets++
		d := deployment.DeepCopy()
		if gets > 1 {
			d.ResourceVersion = "2"
			if tc.replaced {
				d.UID = "replacement"
			}
		}
		return true, d, nil
	})

	client.PrependReactor("update", "deployments", func(a ktesting.Action) (bool, runtime.Object, error) {
		updates++
		d := a.(ktesting.UpdateAction).GetObject().(*appsv1.Deployment)
		if d.UID != deployment.UID {
			t.Errorf("updated replacement deployment %q", d.UID)
		}
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
			t.Error("expected one replica")
		}
		if updates == 1 && tc.failure != nil {
			return true, nil, tc.failure
		}
		if updates > 1 && d.ResourceVersion != "2" {
			t.Error("retry used a stale resource version")
		}
		return true, d, nil
	})

	err := ScaleDeployment(ctx, client, "ns", "app", 1, false)
	if (err != nil) != tc.wantErr {
		t.Errorf("ScaleDeployment() error = %v, wantErr %v", err, tc.wantErr)
	}
	if updates != tc.wantUpdates {
		t.Errorf("got %d updates, want %d", updates, tc.wantUpdates)
	}
	if tc.replaced && gets != 2 {
		t.Errorf("got %d reads, want 2", gets)
	}
	if apierrors.IsForbidden(tc.failure) && !apierrors.IsForbidden(err) {
		t.Errorf("expected forbidden error, got %v", err)
	}
}
