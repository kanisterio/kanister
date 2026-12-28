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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/log"
)

// renewRetryInterval is how long to wait after a failed renewal.
const renewRetryInterval = time.Minute

func (r *run) credentialsSecret(pod *corev1.Pod, credentials *kandojob.Credentials) (*corev1.Secret, error) {
	data, err := json.Marshal(credentials)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		ObjectMeta: r.inputMeta(pod, credentialsName(pod.Name)),
		Data:       map[string][]byte{kandojob.CredentialsFile: data},
	}, nil
}

// renewCredentials replaces storage credentials that expire, until ctx is
// canceled. It does so after half of their time, because it takes a while until
// the new ones reach the pod. If it fails for too long, the upload fails.
func (r *run) renewCredentials(ctx context.Context, pod *corev1.Pod) {
	for r.credentials.Expires != nil {
		wait := time.Until(*r.credentials.Expires) / 2
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			err := r.renewOnce(ctx, pod)
			if err == nil {
				break
			}
			log.Error().WithContext(ctx).WithError(err).Print("The storage credentials of a job couldn't be renewed")
			wait = renewRetryInterval
		}
	}
}

func (r *run) renewOnce(ctx context.Context, pod *corev1.Pod) error {
	credentials, err := jobCredentials(ctx, *r.Params.Profile, r.Operation)
	if err != nil {
		return err
	}
	secret, err := r.credentialsSecret(pod, credentials)
	if err != nil {
		return err
	}
	// Only the controller writes this Secret, so there is no version to check.
	if _, err := r.cli.CoreV1().Secrets(pod.Namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return err
	}
	r.credentials = credentials
	return nil
}
