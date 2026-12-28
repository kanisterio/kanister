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
	"fmt"
	"strings"
	"time"

	"github.com/kanisterio/errkit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kopia/snapshot"
	"github.com/kanisterio/kanister/pkg/log"
)

// deletionTimeout limits the pod that deletes the snapshot of a failed run.
const deletionTimeout = 10 * time.Minute

// Kopia is the kopia argument of a phase.
type Kopia struct {
	// RepositoryPath is the folder of the repository, below the prefix of the
	// Profile. PasswordSecret is always in the namespace of the controller. Both
	// aren't used if the Profile is for a Kopia server.
	RepositoryPath string     `json:"repositoryPath,omitempty"`
	PasswordSecret *SecretKey `json:"passwordSecret,omitempty"`
	// Snapshot is the kopiaSnapshot output of the backup.
	Snapshot string `json:"snapshot,omitempty"`
}

// SecretKey names one key of a Secret.
type SecretKey struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// usesSnapshot says whether the operation needs an existing snapshot.
func usesSnapshot(op kandojob.Operation) bool {
	return op == kandojob.OperationRestore || op == kandojob.OperationDelete
}

// ValidateKopia checks the kopia argument of a Blueprint, in which values can
// still be templates.
func ValidateKopia(op kandojob.Operation, arg any) error {
	var k Kopia
	if err := decode("kopia", withoutTemplates(arg), &k); err != nil {
		return err
	}
	fields, _ := stringKeys(arg).(map[string]any)
	if fields["snapshot"] == nil == usesSnapshot(op) {
		if usesSnapshot(op) {
			return errkit.New("kopia.snapshot is required")
		}
		return errkit.New("kopia.snapshot isn't an argument of a backup")
	}
	return nil
}

// parseKopia checks the arguments of a phase, and returns the ID of the snapshot.
func (r *run) parseKopia() (*Kopia, string, error) {
	k := &Kopia{}
	if err := decode("kopia", r.Kopia, k); err != nil {
		return nil, "", err
	}
	if r.failedJob != "" {
		// These are the arguments of the backup.
		return k, "", nil
	}
	server := r.Params.Profile.Location.Type == crv1alpha1.LocationTypeKopia
	switch {
	case server && (k.RepositoryPath != "" || k.PasswordSecret != nil):
		return nil, "", errkit.New("kopia.repositoryPath and kopia.passwordSecret can't be used with the profile of a Kopia server, which knows the repository")
	case !server && r.Path != "":
		return nil, "", errkit.New("path can't be used with Kopia, only kopia.repositoryPath")
	case !server && k.RepositoryPath == "":
		return nil, "", errkit.New("kopia.repositoryPath is required")
	case !server && (k.PasswordSecret == nil || k.PasswordSecret.Name == "" || k.PasswordSecret.Key == ""):
		return nil, "", errkit.New("kopia.passwordSecret needs a name and a key")
	}
	if !usesSnapshot(r.Operation) {
		return k, "", nil
	}
	info, err := snapshot.UnmarshalKopiaSnapshot(k.Snapshot)
	if err != nil {
		return nil, "", errkit.New("kopia.snapshot isn't the kopiaSnapshot output of a backup")
	}
	return k, info.ID, nil
}

// prepareKopia finds out which repository to use.
func (r *run) prepareKopia(name string) error {
	k, id, err := r.parseKopia()
	if err != nil {
		return err
	}
	if k.RepositoryPath != "" {
		r.Path = k.RepositoryPath
	}
	r.passwordSecret = k.PasswordSecret
	r.kopia = &kandojob.Kopia{Snapshot: id, Job: r.failedJob}
	if r.Operation == kandojob.OperationBackup {
		r.kopia.Job = name
		if as := r.Params.ActionSet; as != nil {
			r.kopia.ActionSet = as.Namespace + "/" + as.Name
		}
	}
	if c := r.Params.Profile.Credential.KopiaServerSecret; c != nil {
		r.kopia.Username, r.kopia.Hostname = c.Username, c.Hostname
	}
	return nil
}

// password reads the password of the repository.
func (r *run) password(ctx context.Context) (string, error) {
	s := r.passwordSecret
	secret, err := r.cli.CoreV1().Secrets(r.controller).Get(ctx, s.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return "", errkit.New(fmt.Sprintf("the Secret %s with the password of the Kopia repository doesn't exist in the namespace %s", s.Name, r.controller))
	case apierrors.IsForbidden(err):
		return "", errkit.New(fmt.Sprintf("Kanister isn't allowed to read the Secret %s with the password of the Kopia repository in its own namespace", s.Name))
	case err != nil:
		return "", errkit.New(fmt.Sprintf("the Secret %s with the password of the Kopia repository couldn't be read", s.Name))
	case len(secret.Data[s.Key]) == 0:
		return "", errkit.New(fmt.Sprintf("the Secret %s with the password of the Kopia repository has no key %s", s.Name, s.Key))
	}
	return string(secret.Data[s.Key]), nil
}

// addKopiaCredentials adds what the repository needs to the credentials.
func (r *run) addKopiaCredentials(c *kandojob.Credentials) {
	if r.kopia == nil {
		return
	}
	c.KopiaPassword = r.repositoryPassword
	if s := r.Params.Profile.Credential.KopiaServerSecret; s != nil {
		c.KopiaPassword, c.KopiaCert = s.Password, s.Cert
	}
}

// removeSnapshot deletes the snapshot of a failed run, if there is one. The
// controller can't do that itself, so it needs another pod.
func (r *run) removeSnapshot(ctx context.Context) error {
	name := podNamePrefix + rand.String(10)
	ctx = field.Context(ctx, "JobPod", name)
	log.WithContext(ctx).Print("Deleting what a failed job has left behind", field.M{"FailedJobPod": r.pod.Name})
	d := newRun(r.cli, Request{
		Spec:           Spec{Operation: kandojob.OperationDelete, Kopia: r.Kopia, KandoResources: r.KandoResources},
		Params:         r.Params,
		Timeout:        deletionTimeout,
		PodLabels:      r.PodLabels,
		PodAnnotations: r.PodAnnotations,
	})
	if r.Params.Profile.Location.Type == crv1alpha1.LocationTypeKopia {
		d.Path = r.Path
	}
	d.poll, d.failedJob = r.poll, r.pod.Name
	if r.deletionLog != nil {
		d.kandoLog = r.deletionLog
	}
	active.Store(name, true)
	defer active.Delete(name)
	result, failure := d.attempt(ctx, name)
	d.cleanup(ctx, result, failure)
	if failure != nil {
		return errors.Join(failure, failure.cause)
	}
	return nil
}

// checkPath refuses names that would leave the prefix of the Profile.
func checkPath(path string) error {
	if strings.Trim(path, "/.") == "" {
		return errkit.New("the path of the backup is empty")
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return errkit.New("the path of the backup can't contain ..")
		}
	}
	return nil
}
