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

package kube

import (
	"context"
	"errors"
	"os"
	"path"
	"sync/atomic"
	"time"

	"github.com/kanisterio/errkit"
	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"

	"github.com/kanisterio/kanister/pkg/consts"
	"github.com/kanisterio/kanister/pkg/field"
)

type PodRunnerTestSuite struct{}

var _ = check.Suite(&PodRunnerTestSuite{})

const (
	podRunnerNS = "pod-runner-test"
	podName     = "test-pod"
)

func (s *PodRunnerTestSuite) SetUpSuite(c *check.C) {
	err := os.Setenv("POD_NAMESPACE", podRunnerNS)
	c.Assert(err, check.IsNil)
}

func (s *PodRunnerTestSuite) TestPodRunnerContextCanceled(c *check.C) {
	ctx, cancel := context.WithCancel(context.Background())
	cli := fake.NewClientset()
	cli.PrependReactor("create", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		return false, nil, nil
	})
	cli.PrependReactor("get", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		p := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}
		return true, p, nil
	})
	deleted := make(chan struct{})
	cli.PrependReactor("delete", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		c.Log("Pod deleted due to Context Cancelled")
		close(deleted)
		return true, nil, nil
	})
	pr := NewPodRunner(cli, &PodOptions{
		Namespace: podRunnerNS,
		Name:      podName,
	})
	returned := make(chan struct{})
	go func() {
		_, err := pr.Run(ctx, makePodRunnerTestFunc(deleted))
		c.Assert(err, check.IsNil)
		close(returned)
	}()
	cancel()
	<-deleted
	<-returned
}

func (s *PodRunnerTestSuite) TestPodRunnerForSuccessCase(c *check.C) {
	ctx, cancel := context.WithCancel(context.Background())
	cli := fake.NewClientset()
	cli.PrependReactor("create", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		return false, nil, nil
	})
	cli.PrependReactor("get", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		p := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}
		return true, p, nil
	})
	deleted := make(chan struct{})
	cli.PrependReactor("delete", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		c.Log("Pod deleted due to Context Cancelled")
		close(deleted)
		return true, nil, nil
	})
	pr := NewPodRunner(cli, &PodOptions{
		Namespace: podRunnerNS,
		Name:      podName,
		Command:   []string{"sh", "-c", "tail -f /dev/null"},
	})
	returned := make(chan struct{})
	go func() {
		_, err := pr.Run(ctx, makePodRunnerTestFunc(deleted))
		c.Assert(err, check.IsNil)
		close(returned)
	}()
	deleted <- struct{}{}
	<-returned
	cancel()
}

// TestPodRunnerWithDebugLabelForSuccessCase adds a debug entry into the context and verifies the
// pod got created with corresponding label using the entry or not.
func (s *PodRunnerTestSuite) TestPodRunnerWithDebugLabelForSuccessCase(c *check.C) {
	jobIDSuffix := consts.LabelSuffixJobID
	for _, tc := range []struct {
		name            string
		targetKey       string
		contextKey      string
		contextValue    string
		isLabelExpected bool
	}{
		{
			name:            "target key (kanister.io/JobID) present in pod labels",
			targetKey:       path.Join(consts.LabelPrefix, jobIDSuffix),
			contextKey:      path.Join(consts.LabelPrefix, jobIDSuffix),
			contextValue:    "xyz123",
			isLabelExpected: true,
		},
		{
			name:            "target key (kanister.io/JobID) not present in pod labels",
			targetKey:       path.Join(consts.LabelPrefix, jobIDSuffix),
			contextKey:      path.Join(consts.LabelPrefix, "NonJobID"),
			contextValue:    "some-other-value",
			isLabelExpected: false,
		},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		ctx = field.Context(ctx, tc.contextKey, tc.contextValue)
		cli := fake.NewClientset()
		cli.PrependReactor("create", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
			return false, nil, nil
		})
		cli.PrependReactor("get", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
			p := &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			}
			return true, p, nil
		})
		po := &PodOptions{
			Namespace: podRunnerNS,
			Name:      podName,
			Command:   []string{"sh", "-c", "tail -f /dev/null"},
		}
		deleted := make(chan struct{})
		cli.PrependReactor("delete", "pods", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
			c.Log("Pod deleted due to Context Cancelled")
			close(deleted)
			return true, nil, nil
		})
		AddLabelsToPodOptionsFromContext(ctx, po, tc.targetKey)
		pr := NewPodRunner(cli, po)
		errorCh := make(chan error)
		go func() {
			_, err := pr.Run(ctx, afterPodRunTestKeyPresentFunc(tc.targetKey, tc.contextValue, tc.isLabelExpected, deleted))
			errorCh <- err
		}()
		deleted <- struct{}{}
		c.Assert(<-errorCh, check.IsNil)
		cancel()
	}
}

func makePodRunnerTestFunc(ch chan struct{}) func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
	return func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
		<-ch
		return nil, nil
	}
}

func afterPodRunTestKeyPresentFunc(labelKey, expectedLabelValue string, isLabelExpected bool, ch chan struct{}) func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
	return func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
		<-ch
		labelValue, found := pc.Pod().Labels[labelKey]
		if found != isLabelExpected {
			return nil, errkit.New("Got different label than expected")
		}
		if isLabelExpected && labelValue != expectedLabelValue {
			return nil, errkit.New("Found label doesn't match with expected label")
		}
		return nil, nil
	}
}

type stopRetryFakePodController struct {
	*FakePodController
	pod       *corev1.Pod
	stopPodFn func(ctx context.Context, stopTimeout time.Duration, gracePeriodSeconds int64) error
}

func (f *stopRetryFakePodController) Pod() *corev1.Pod {
	return f.pod
}

func (f *stopRetryFakePodController) StopPod(ctx context.Context, stopTimeout time.Duration, gracePeriodSeconds int64) error {
	return f.stopPodFn(ctx, stopTimeout, gracePeriodSeconds)
}

func newTestRunningPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: podRunnerNS,
			Name:      podName,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "container"},
			},
		},
	}
}

func (s *PodRunnerTestSuite) TestPodRunnerStopPodRetriesOnTransientFailure(c *check.C) {
	var attempts atomic.Int32
	deleted := make(chan struct{})

	fpc := &stopRetryFakePodController{
		FakePodController: &FakePodController{},
		pod:               newTestRunningPod(),
		stopPodFn: func(ctx context.Context, stopTimeout time.Duration, gracePeriodSeconds int64) error {
			if attempts.Add(1) < 3 {
				return errors.New("connect: connection refused")
			}
			close(deleted)
			return nil
		},
	}

	pr := &podRunner{
		pc:                fpc,
		stopPodTimeout:    2 * time.Second,
		stopPodBackoffMin: 5 * time.Millisecond,
		stopPodBackoffMax: 20 * time.Millisecond,
	}

	_, err := pr.Run(context.Background(), func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
		return nil, nil
	})
	c.Assert(err, check.IsNil)

	select {
	case <-deleted:
	case <-time.After(2 * time.Second):
		c.Fatal("timed out waiting for StopPod retry to succeed")
	}
	c.Assert(attempts.Load(), check.Equals, int32(3))
}

func (s *PodRunnerTestSuite) TestPodRunnerStopPodNotFoundDoesNotRetry(c *check.C) {
	var attempts atomic.Int32
	called := make(chan struct{}, 1)

	fpc := &stopRetryFakePodController{
		FakePodController: &FakePodController{},
		pod:               newTestRunningPod(),
		stopPodFn: func(ctx context.Context, stopTimeout time.Duration, gracePeriodSeconds int64) error {
			attempts.Add(1)
			select {
			case called <- struct{}{}:
			default:
			}
			return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName)
		},
	}

	pr := &podRunner{
		pc:                fpc,
		stopPodTimeout:    2 * time.Second,
		stopPodBackoffMin: 5 * time.Millisecond,
		stopPodBackoffMax: 10 * time.Millisecond,
	}

	_, err := pr.Run(context.Background(), func(ctx context.Context, pc PodController) (map[string]interface{}, error) {
		return nil, nil
	})
	c.Assert(err, check.IsNil)

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		c.Fatal("timed out waiting for StopPod to be called")
	}
	// Give enough time for a retry to occur if NotFound were erroneously retried.
	time.Sleep(40 * time.Millisecond)
	c.Assert(attempts.Load(), check.Equals, int32(1))
}

func (s *PodRunnerTestSuite) TestPodRunnerStopPodPersistentErrorExitsOnTimeout(c *check.C) {
	var attempts atomic.Int32

	fpc := &stopRetryFakePodController{
		FakePodController: &FakePodController{},
		pod:               newTestRunningPod(),
		stopPodFn: func(ctx context.Context, stopTimeout time.Duration, gracePeriodSeconds int64) error {
			attempts.Add(1)
			return errors.New("connect: connection refused")
		},
	}

	pr := &podRunner{
		pc:                fpc,
		stopPodTimeout:    80 * time.Millisecond,
		stopPodBackoffMin: 5 * time.Millisecond,
		stopPodBackoffMax: 15 * time.Millisecond,
	}

	start := time.Now()
	err := pr.stopPodWithRetry(podName)
	elapsed := time.Since(start)

	c.Assert(err, check.NotNil)
	c.Assert(errors.Is(err, context.DeadlineExceeded), check.Equals, true)
	c.Assert(attempts.Load() >= 2, check.Equals, true)
	c.Assert(elapsed < time.Second, check.Equals, true)
}
