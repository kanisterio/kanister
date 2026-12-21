// Copyright 2019 The Kanister Authors.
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

package reconcile

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	k8stesting "k8s.io/client-go/testing"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	crfake "github.com/kanisterio/kanister/pkg/client/clientset/versioned/fake"
	crclientv1alpha1 "github.com/kanisterio/kanister/pkg/client/clientset/versioned/typed/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/param"
)

// Hook up gocheck into the "go test" runner.
func Test(t *testing.T) { check.TestingT(t) }

type ReconcileSuite struct {
	cli       kubernetes.Interface
	crCli     crclientv1alpha1.CrV1alpha1Interface
	namespace string
	as        *crv1alpha1.ActionSet
}

var _ = check.Suite(&ReconcileSuite{})

func (s *ReconcileSuite) SetUpSuite(c *check.C) {
	// Setup Clients
	config, err := kube.LoadConfig()
	c.Assert(err, check.IsNil)
	cli, err := kubernetes.NewForConfig(config)
	c.Assert(err, check.IsNil)
	s.cli = cli

	crCli, err := crclientv1alpha1.NewForConfig(config)
	c.Assert(err, check.IsNil)
	s.crCli = crCli

	// Create Namespace
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "reconciletest-",
		},
	}
	cns, err := cli.CoreV1().Namespaces().Create(context.TODO(), ns, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	s.namespace = cns.Name

	// Create ActionSet
	as := &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "reconciletest-",
		},
		Spec: &crv1alpha1.ActionSetSpec{
			Actions: []crv1alpha1.ActionSpec{
				{
					Object: crv1alpha1.ObjectReference{
						Name: "foo",
						Kind: param.StatefulSetKind,
					},
				},
			},
		},
		Status: &crv1alpha1.ActionSetStatus{
			Actions: []crv1alpha1.ActionStatus{
				{
					Phases: []crv1alpha1.Phase{
						{
							State: crv1alpha1.StatePending,
						},
						{
							State: crv1alpha1.StatePending,
						},
					},
				},
			},
			State: crv1alpha1.StatePending,
		},
	}
	as, err = s.crCli.ActionSets(s.namespace).Create(context.TODO(), as, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	s.as = as
}

func (s *ReconcileSuite) TearDownSuite(c *check.C) {
	if s.namespace != "" {
		_ = s.cli.CoreV1().Namespaces().Delete(context.TODO(), s.namespace, metav1.DeleteOptions{})
	}
}

func (s *ReconcileSuite) TestSetFailed(c *check.C) {
	ctx := context.Background()
	err := ActionSet(ctx, s.crCli, s.namespace, s.as.GetName(), func(as *crv1alpha1.ActionSet) error {
		as.Status.Actions[0].Phases[0].State = crv1alpha1.StateFailed
		as.Status.State = crv1alpha1.StateFailed
		return nil
	})
	c.Assert(err, check.IsNil)

	as, err := s.crCli.ActionSets(s.namespace).Get(ctx, s.as.GetName(), metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(as.Status.State, check.Equals, crv1alpha1.StateFailed)
}

// Tested with 30, but it took 20 seconds to run. This takes 2 seconds and we
// still see conflicts.
const numParallel = 5

func (s *ReconcileSuite) TestHandleConflict(c *check.C) {
	ctx := context.Background()
	wg := sync.WaitGroup{}
	for range make([]struct{}, numParallel) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := ActionSet(ctx, s.crCli, s.namespace, s.as.GetName(), func(as *crv1alpha1.ActionSet) error {
				as.Status.Actions[0].Phases[0].State = crv1alpha1.StateFailed
				as.Status.State = crv1alpha1.StateFailed
				return nil
			})
			c.Assert(err, check.IsNil)
		}()
	}
	wg.Wait()
}

type ReconcileUnitSuite struct{}

var _ = check.Suite(&ReconcileUnitSuite{})

func newValidTestActionSet(ns, name string) *crv1alpha1.ActionSet {
	return &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: &crv1alpha1.ActionSetSpec{
			Actions: []crv1alpha1.ActionSpec{
				{
					Object: crv1alpha1.ObjectReference{
						Name: "foo",
						Kind: param.StatefulSetKind,
					},
				},
			},
		},
		Status: &crv1alpha1.ActionSetStatus{
			Actions: []crv1alpha1.ActionStatus{
				{
					Phases: []crv1alpha1.Phase{
						{
							State: crv1alpha1.StateRunning,
						},
					},
				},
			},
			State: crv1alpha1.StateRunning,
		},
	}
}

func connRefusedErr() error {
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: syscall.ECONNREFUSED,
	}
}

func (s *ReconcileUnitSuite) TestRetryTransientErrorOnUpdate(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as"
	)
	cli := crfake.NewClientset(newValidTestActionSet(ns, name))

	var updateAttempts atomic.Int32
	cli.PrependReactor("update", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		n := updateAttempts.Add(1)
		switch n {
		case 1:
			return true, nil, connRefusedErr()
		case 2:
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		default:
			return false, nil, nil
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := ActionSet(ctx, cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		as.Status.Actions[0].Phases[0].State = crv1alpha1.StateComplete
		as.Status.State = crv1alpha1.StateComplete
		return nil
	})
	c.Assert(err, check.IsNil)
	c.Assert(updateAttempts.Load(), check.Equals, int32(3))

	got, err := cli.CrV1alpha1().ActionSets(ns).Get(ctx, name, metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(got.Status.State, check.Equals, crv1alpha1.StateComplete)
	c.Assert(got.Status.Actions[0].Phases[0].State, check.Equals, crv1alpha1.StateComplete)
}

func (s *ReconcileUnitSuite) TestRetryTransientErrorOnGet(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as-get"
	)
	cli := crfake.NewClientset(newValidTestActionSet(ns, name))

	var getAttempts atomic.Int32
	cli.PrependReactor("get", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		n := getAttempts.Add(1)
		switch n {
		case 1:
			return true, nil, apierrors.NewServerTimeout(schema.GroupResource{Group: "cr.kanister.io", Resource: "actionsets"}, "get", 1)
		case 2:
			return true, nil, apierrors.NewTooManyRequests("rate limited", 1)
		default:
			return false, nil, nil
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := ActionSet(ctx, cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		as.Status.State = crv1alpha1.StateFailed
		return nil
	})
	c.Assert(err, check.IsNil)
	c.Assert(getAttempts.Load(), check.Equals, int32(3))

	got, err := cli.CrV1alpha1().ActionSets(ns).Get(ctx, name, metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	c.Assert(got.Status.State, check.Equals, crv1alpha1.StateFailed)
}

func (s *ReconcileUnitSuite) TestNoRetryOnMutateError(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as-mutate-err"
	)
	cli := crfake.NewClientset(newValidTestActionSet(ns, name))

	var getAttempts, updateAttempts atomic.Int32
	cli.PrependReactor("get", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAttempts.Add(1)
		return false, nil, nil
	})
	cli.PrependReactor("update", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateAttempts.Add(1)
		return false, nil, nil
	})

	wantErr := errors.New("mutate failed")
	err := ActionSet(context.Background(), cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		return wantErr
	})
	c.Assert(errors.Is(err, wantErr), check.Equals, true)
	c.Assert(getAttempts.Load(), check.Equals, int32(1))
	c.Assert(updateAttempts.Load(), check.Equals, int32(0))
}

func (s *ReconcileUnitSuite) TestNoRetryOnValidationError(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as-invalid"
	)
	invalidAS := &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
	}
	cli := crfake.NewClientset(invalidAS)

	var getAttempts, updateAttempts atomic.Int32
	cli.PrependReactor("get", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAttempts.Add(1)
		return false, nil, nil
	})
	cli.PrependReactor("update", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateAttempts.Add(1)
		return false, nil, nil
	})

	err := ActionSet(context.Background(), cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		return nil
	})
	c.Assert(err, check.NotNil)
	c.Assert(getAttempts.Load(), check.Equals, int32(1))
	c.Assert(updateAttempts.Load(), check.Equals, int32(0))
}

func (s *ReconcileUnitSuite) TestNoRetryOnNonTransientUpdateError(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as-forbidden"
	)
	cli := crfake.NewClientset(newValidTestActionSet(ns, name))

	var updateAttempts atomic.Int32
	cli.PrependReactor("update", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateAttempts.Add(1)
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "cr.kanister.io", Resource: "actionsets"}, name, errors.New("denied"))
	})

	err := ActionSet(context.Background(), cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		as.Status.Actions[0].Phases[0].State = crv1alpha1.StateComplete
		as.Status.State = crv1alpha1.StateComplete
		return nil
	})
	c.Assert(err, check.NotNil)
	c.Assert(updateAttempts.Load(), check.Equals, int32(1))
}

func (s *ReconcileUnitSuite) TestPersistentTransientErrorStopsOnContextDeadline(c *check.C) {
	const (
		ns   = "test-ns"
		name = "test-as-timeout"
	)
	cli := crfake.NewClientset(newValidTestActionSet(ns, name))

	var updateAttempts atomic.Int32
	cli.PrependReactor("update", "actionsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateAttempts.Add(1)
		return true, nil, connRefusedErr()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := ActionSet(ctx, cli.CrV1alpha1(), ns, name, func(as *crv1alpha1.ActionSet) error {
		as.Status.Actions[0].Phases[0].State = crv1alpha1.StateComplete
		as.Status.State = crv1alpha1.StateComplete
		return nil
	})
	elapsed := time.Since(start)

	c.Assert(err, check.NotNil)
	c.Assert(errors.Is(err, context.DeadlineExceeded), check.Equals, true)
	c.Assert(updateAttempts.Load() >= 2, check.Equals, true)
	c.Assert(elapsed < 2*time.Second, check.Equals, true)
}
