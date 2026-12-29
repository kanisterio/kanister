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

// Package kandojob is what kando does in the pod of a StreamBackup,
// StreamRestore or related job. It also defines the files that the controller
// passes to that pod, and the result that the controller reads from its log.
package kandojob

import (
	"encoding/json"
	"os"
	"time"

	"github.com/kanisterio/errkit"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/objectstore"
)

const (
	// ConfigFile is the name of the file with a Config, in a ConfigMap.
	ConfigFile = "job.json"
	// CredentialsFile is the name of the file with Credentials, in a Secret.
	CredentialsFile = "credentials.json"
)

// Operation is what a job does.
type Operation string

const (
	// OperationBackup stores the stream that arrives on the socket.
	OperationBackup Operation = "backup"
	// OperationRestore sends a backup to the socket.
	OperationRestore Operation = "restore"
	// OperationDelete deletes a Kopia snapshot. It doesn't use the socket.
	OperationDelete Operation = "delete"
	// OperationBackupVolume saves the files on a volume as a Kopia snapshot.
	OperationBackupVolume Operation = "backupVolume"
	// OperationRestoreVolume writes the files of a Kopia snapshot to a volume.
	OperationRestoreVolume Operation = "restoreVolume"
)

// IsBackup says whether the operation creates a backup.
func (o Operation) IsBackup() bool {
	return o == OperationBackup || o == OperationBackupVolume
}

// IsRestore says whether the operation only reads a backup.
func (o Operation) IsRestore() bool {
	return o == OperationRestore || o == OperationRestoreVolume
}

// UsesStream says whether another container sends or gets the data. Without one,
// kando does the job alone.
func (o Operation) UsesStream() bool {
	return o == OperationBackup || o == OperationRestore
}

// Operations returns all operations.
func Operations() []Operation {
	return []Operation{OperationBackup, OperationRestore, OperationDelete, OperationBackupVolume, OperationRestoreVolume}
}

// Config describes a job. It holds nothing secret.
type Config struct {
	Operation Operation           `json:"operation"`
	Location  crv1alpha1.Location `json:"location"`
	// SkipSSLVerify turns off the verification of the storage's certificate.
	SkipSSLVerify bool `json:"skipSSLVerify,omitempty"`
	// Path is the name of the object, below the prefix of the location.
	Path string `json:"path,omitempty"`
	// Kopia says that the backup is a Kopia snapshot instead of an object.
	Kopia *Kopia `json:"kopia,omitempty"`
	// Volume is only for the operations with a volume.
	Volume *Volume `json:"volume,omitempty"`
}

// Volume says which files belong to a job.
type Volume struct {
	// Folder is where the volume is mounted.
	Folder string `json:"folder"`
	// Source names the volume in the repository. It has to stay the same, because
	// Kopia finds unchanged files only in earlier snapshots of the same source.
	Source string `json:"source,omitempty"`
}

// Kopia describes a snapshot. The repository is in the folder Path of the
// location, or on a server if the location is of the type kopia.
type Kopia struct {
	// Username and Hostname are for a server.
	Username string `json:"username,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	// Snapshot is the ID of the snapshot to restore or delete.
	Snapshot string `json:"snapshot,omitempty"`
	// Job marks a new snapshot. Without Snapshot, OperationDelete deletes what a
	// failed job with this name has left behind.
	Job string `json:"job,omitempty"`
	// ActionSet is another mark, for people who look for snapshots.
	ActionSet string `json:"actionSet,omitempty"`
}

// Credentials are what a job needs to use the storage.
type Credentials struct {
	Storage *objectstore.Secret `json:"storage,omitempty"`
	// KopiaPassword opens the repository, or is for the user of a server.
	KopiaPassword string `json:"kopiaPassword,omitempty"`
	// KopiaCert is the certificate of a server.
	KopiaCert string `json:"kopiaCert,omitempty"`
	// Expires is when Storage stops working. The controller replaces the file
	// before that.
	Expires *time.Time `json:"expires,omitempty"`
}

// ReadConfig reads a Config from a file.
func ReadConfig(path string) (*Config, error) {
	config := &Config{}
	return config, readJSON(path, config)
}

// ReadCredentials reads Credentials from a file.
func ReadCredentials(path string) (*Credentials, error) {
	creds := &Credentials{}
	return creds, readJSON(path, creds)
}

func readJSON(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return errkit.Wrap(err, "Failed to read a job file")
	}
	// The error of json.Unmarshal can quote the content, which may be secret.
	if json.Unmarshal(data, target) != nil {
		return errkit.New("The job file isn't valid", "path", path)
	}
	return nil
}
