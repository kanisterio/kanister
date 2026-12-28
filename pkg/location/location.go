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

// Package location provides utilities for interacting with object storage
// locations such as AWS S3, Google Cloud Storage, and Azure Blob Storage.
package location

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kanisterio/errkit"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/aws"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/secrets"
)

const (
	AWSAccessKeyID      = "AWS_ACCESS_KEY_ID"
	AWSSecretAccessKey  = "AWS_SECRET_ACCESS_KEY"
	AWSSessionToken     = "AWS_SESSION_TOKEN"
	GoogleCloudCreds    = "GOOGLE_APPLICATION_CREDENTIALS"
	GoogleProjectID     = "GOOGLE_PROJECT_ID"
	AzureStorageAccount = "AZURE_ACCOUNT_NAME"
	AzureStorageKey     = "AZURE_ACCOUNT_KEY"

	// AzureSASTokenFileEnv names a file holding a pre-minted, container-scoped
	// user-delegation SAS token, injected into the worker pod by the K10
	// controller (see K10-38332). The worker pod holds no Azure identity of its
	// own and relies entirely on this injected token.
	AzureSASTokenFileEnv = "AZURE_SAS_TOKEN_FILE"
)

// Write pipes data from `in` into the location specified by `profile` and `suffix`.
func Write(ctx context.Context, in io.Reader, profile param.Profile, suffix string) error {
	osType, err := getProviderType(profile.Location.Type)
	if err != nil {
		return err
	}
	path := ObjectName(profile.Location, suffix)
	return writeData(ctx, osType, profile, in, path)
}

// Read pipes data from `in` into the location specified by `profile` and `suffix`.
func Read(ctx context.Context, out io.Writer, profile param.Profile, suffix string) error {
	osType, err := getProviderType(profile.Location.Type)
	if err != nil {
		return err
	}
	path := ObjectName(profile.Location, suffix)
	return readData(ctx, osType, profile, out, path)
}

// Delete data from location specified by `profile` and `suffix`.
func Delete(ctx context.Context, profile param.Profile, suffix string) error {
	osType, err := getProviderType(profile.Location.Type)
	if err != nil {
		return err
	}
	path := ObjectName(profile.Location, suffix)
	return deleteData(ctx, osType, profile, path)
}

func readData(ctx context.Context, pType objectstore.ProviderType, profile param.Profile, out io.Writer, path string) error {
	bucket, err := getBucket(ctx, pType, profile)
	if err != nil {
		return err
	}

	r, _, err := bucket.Get(ctx, path)
	if err != nil {
		return err
	}
	defer r.Close() //nolint:errcheck
	_, err = io.Copy(out, r)
	return err
}

// writeData uploads in as it arrives. It doesn't use objectstore.Bucket, which
// holds a whole S3 object in memory, and stores a slow stream in Azure as blocks
// so small that large backups run out of them.
func writeData(ctx context.Context, pType objectstore.ProviderType, profile param.Profile, in io.Reader, path string) error {
	pc, secret, err := providerConfigAndSecret(ctx, pType, profile)
	if err != nil {
		return err
	}
	streamer, err := objectstore.NewStreamer(ctx, pc, profile.Location.Bucket, objectstore.StaticSecret(secret))
	if err != nil {
		return err
	}
	if _, err := streamer.Upload(ctx, path, in); err != nil {
		return errkit.Wrap(err, fmt.Sprintf("failed to write contents to bucket '%s'", profile.Location.Bucket))
	}
	return nil
}

func deleteData(ctx context.Context, pType objectstore.ProviderType, profile param.Profile, path string) error {
	bucket, err := getBucket(ctx, pType, profile)
	if err != nil {
		return err
	}
	return bucket.DeleteAllWithPrefix(ctx, path)
}

func getProviderType(lType crv1alpha1.LocationType) (objectstore.ProviderType, error) {
	switch lType {
	case crv1alpha1.LocationTypeS3Compliant:
		return objectstore.ProviderTypeS3, nil
	case crv1alpha1.LocationTypeGCS:
		return objectstore.ProviderTypeGCS, nil
	case crv1alpha1.LocationTypeAzure:
		return objectstore.ProviderTypeAzure, nil
	default:
		return "", errkit.New(fmt.Sprintf("Unsupported Location type: %s", lType))
	}
}

// ProviderConfig returns the settings of the object store of a location.
func ProviderConfig(location crv1alpha1.Location, skipSSLVerify bool) (objectstore.ProviderConfig, error) {
	pType, err := getProviderType(location.Type)
	if err != nil {
		return objectstore.ProviderConfig{}, err
	}
	return objectstore.ProviderConfig{
		Type:          pType,
		Endpoint:      location.Endpoint,
		Region:        location.Region,
		SkipSSLVerify: skipSSLVerify,
	}, nil
}

// ObjectName returns the full name of an object, given its path below the prefix
// of the location.
func ObjectName(location crv1alpha1.Location, path string) string {
	return filepath.Join(location.Prefix, path)
}

// Secret returns the credentials of a Profile. If they stop working at some time,
// that is returned too, otherwise the zero time.
func Secret(ctx context.Context, profile param.Profile) (*objectstore.Secret, time.Time, error) {
	pType, err := getProviderType(profile.Location.Type)
	if err != nil {
		return nil, time.Time{}, err
	}
	return osSecret(ctx, pType, profile.Credential, profile.Location.Region)
}

// DeleteObject deletes exactly one object. Delete, in contrast, deletes every
// object whose name starts with the suffix.
func DeleteObject(ctx context.Context, profile param.Profile, secret *objectstore.Secret, suffix string) error {
	s, err := newStreamer(ctx, profile, secret)
	if err != nil {
		return err
	}
	return s.Remove(ctx, ObjectName(profile.Location, suffix))
}

// ObjectVersion returns a value that changes when an object is replaced. It is
// empty if the object doesn't exist.
func ObjectVersion(ctx context.Context, profile param.Profile, secret *objectstore.Secret, suffix string) (string, error) {
	s, err := newStreamer(ctx, profile, secret)
	if err != nil {
		return "", err
	}
	return s.Version(ctx, ObjectName(profile.Location, suffix))
}

func newStreamer(ctx context.Context, profile param.Profile, secret *objectstore.Secret) (objectstore.Streamer, error) {
	pc, err := ProviderConfig(profile.Location, profile.SkipSSLVerify)
	if err != nil {
		return nil, err
	}
	return objectstore.NewStreamer(ctx, pc, profile.Location.Bucket, objectstore.StaticSecret(secret))
}

// providerConfigAndSecret converts a Profile to the settings and credentials that
// the objectstore package takes.
func providerConfigAndSecret(ctx context.Context, pType objectstore.ProviderType, profile param.Profile) (objectstore.ProviderConfig, *objectstore.Secret, error) {
	pc, err := ProviderConfig(profile.Location, profile.SkipSSLVerify)
	if err != nil {
		return pc, nil, err
	}
	secret, err := getOSSecret(ctx, pType, profile.Credential, profile.Location.Region)
	if err != nil {
		return pc, nil, err
	}
	// Azure workload (federated) identity has no storage key. The controller
	// mints a short-lived, container-scoped user-delegation SAS and projects it
	// into this pod as a file; read it and hand it to the provider via the secret.
	if pType == objectstore.ProviderTypeAzure && secret.Azure != nil && secret.Azure.FederatedIdentity {
		sasToken, err := azureSASTokenFromFile()
		if err != nil {
			return pc, nil, err
		}
		secret.Azure.SASToken = sasToken
	}
	return pc, secret, nil
}

func getBucket(ctx context.Context, pType objectstore.ProviderType, profile param.Profile) (objectstore.Bucket, error) {
	pc, secret, err := providerConfigAndSecret(ctx, pType, profile)
	if err != nil {
		return nil, err
	}
	provider, err := objectstore.NewProvider(ctx, pc, secret)
	if err != nil {
		return nil, err
	}
	return provider.GetBucket(ctx, profile.Location.Bucket)
}

// azureSASTokenFromFile reads the container-scoped user-delegation SAS token
// that the K10 controller minted and projected into the worker pod as a file
// named by AZURE_SAS_TOKEN_FILE. The worker pod holds no Azure identity of its
// own, so the token must be present.
func azureSASTokenFromFile() (string, error) {
	path := os.Getenv(AzureSASTokenFileEnv)
	if path == "" {
		return "", errkit.New("AZURE_SAS_TOKEN_FILE is not set: the SAS token must be injected by the controller for Azure workload-identity profiles")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errkit.Wrap(err, "Failed to read Azure SAS token file")
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errkit.New(fmt.Sprintf("Azure SAS token file %q is empty", path))
	}
	return token, nil
}

func getOSSecret(ctx context.Context, pType objectstore.ProviderType, cred param.Credential, region string) (*objectstore.Secret, error) {
	secret, _, err := osSecret(ctx, pType, cred, region)
	return secret, err
}

func osSecret(ctx context.Context, pType objectstore.ProviderType, cred param.Credential, region string) (*objectstore.Secret, time.Time, error) {
	secret := &objectstore.Secret{}
	switch pType {
	case objectstore.ProviderTypeS3:
		return getAWSSecret(ctx, cred, region)
	case objectstore.ProviderTypeGCS:
		secret.Type = objectstore.SecretTypeGcpServiceAccountKey
		secret.Gcp = &objectstore.SecretGcp{
			ProjectID:  cred.KeyPair.ID,
			ServiceKey: cred.KeyPair.Secret,
		}
	case objectstore.ProviderTypeAzure:
		secret, err := getAzureSecret(cred)
		return secret, time.Time{}, err
	default:
		return nil, time.Time{}, errkit.New(fmt.Sprintf("unknown or unsupported provider type '%s'", pType))
	}
	return secret, time.Time{}, nil
}

func getAzureSecret(cred param.Credential) (*objectstore.Secret, error) {
	os := &objectstore.Secret{
		Type: objectstore.SecretTypeAzStorageAccount,
	}
	switch cred.Type {
	case param.CredentialTypeKeyPair:
		os.Azure = &objectstore.SecretAzure{
			StorageAccount: cred.KeyPair.ID,
			StorageKey:     cred.KeyPair.Secret,
		}

	case param.CredentialTypeSecret:
		azSecret, err := secrets.ExtractAzureCredentials(cred.Secret)
		if err != nil {
			return nil, errkit.Wrap(err, "Failed to extract azure credentials")
		}
		os.Azure = azSecret
	}
	return os, nil
}

func getAWSSecret(ctx context.Context, cred param.Credential, region string) (*objectstore.Secret, time.Time, error) {
	os := &objectstore.Secret{
		Type: objectstore.SecretTypeAwsAccessKey,
	}
	switch cred.Type {
	case param.CredentialTypeKeyPair:
		os.Aws = &objectstore.SecretAws{
			AccessKeyID:     cred.KeyPair.ID,
			SecretAccessKey: cred.KeyPair.Secret,
		}
		return os, time.Time{}, nil
	case param.CredentialTypeSecret:
		creds, err := secrets.ExtractAWSCredentials(ctx, cred.Secret, aws.AssumeRoleDurationDefault, region)
		if err != nil {
			return nil, time.Time{}, err
		}
		os.Aws = &objectstore.SecretAws{
			AccessKeyID:     creds.AccessKeyID,
			SecretAccessKey: creds.SecretAccessKey,
			SessionToken:    creds.SessionToken,
		}
		return os, creds.Expires, nil
	default:
		return nil, time.Time{}, errkit.New(fmt.Sprintf("Unsupported type '%s' for credential", cred.Type))
	}
}
