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

package location

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing/iotest"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/secrets"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

// LocalLocationSuite needs no cloud account, unlike LocationSuite.
type LocalLocationSuite struct {
	s3      *fakes3.Server
	profile param.Profile
}

var _ = check.Suite(&LocalLocationSuite{})

func (s *LocalLocationSuite) SetUpTest(c *check.C) {
	s.s3 = fakes3.New("bucket")
	s.profile = param.Profile{
		Location: crv1alpha1.Location{
			Type:     crv1alpha1.LocationTypeS3Compliant,
			Bucket:   "bucket",
			Endpoint: s.s3.URL,
			Prefix:   "prefix",
		},
		Credential: param.Credential{
			Type:    param.CredentialTypeKeyPair,
			KeyPair: &param.KeyPair{ID: fakes3.AccessKeyID, Secret: fakes3.SecretAccessKey},
		},
	}
}

func (s *LocalLocationSuite) TearDownTest(c *check.C) {
	s.s3.Close()
}

func (s *LocalLocationSuite) TestWriteReadsAPipeToItsEnd(c *check.C) {
	ctx := context.Background()
	want := strings.Repeat("data", 1000)
	// A pipe returns less than was asked for.
	c.Assert(Write(ctx, iotest.HalfReader(strings.NewReader(want)), s.profile, "a/b"), check.IsNil)
	c.Assert(s.s3.Keys("bucket"), check.DeepEquals, []string{"prefix/a/b"})
	var got bytes.Buffer
	c.Assert(Read(ctx, &got, s.profile, "a/b"), check.IsNil)
	c.Assert(got.String(), check.Equals, want)
}

func (s *LocalLocationSuite) TestWriteOfABrokenSourceStoresNothing(c *check.C) {
	err := Write(context.Background(), io.MultiReader(strings.NewReader("data"), iotest.ErrReader(io.ErrUnexpectedEOF)), s.profile, "a")
	c.Assert(err, check.NotNil)
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 0)
}

func (s *LocalLocationSuite) TestDeleteObject(c *check.C) {
	ctx := context.Background()
	for _, key := range []string{"prefix/dump", "prefix/dump-2", "prefix/dump/3"} {
		s.s3.Put("bucket", key, nil)
	}
	secret, expires, err := Secret(ctx, s.profile)
	c.Assert(err, check.IsNil)
	c.Assert(expires.IsZero(), check.Equals, true)
	version, err := ObjectVersion(ctx, s.profile, secret, "dump")
	c.Assert(err, check.IsNil)
	c.Assert(version == "", check.Equals, false)
	_, err = ObjectVersion(ctx, s.profile, nil, "dump")
	c.Assert(err, check.NotNil)
	c.Assert(DeleteObject(ctx, s.profile, secret, "dump"), check.IsNil)
	c.Assert(s.s3.Keys("bucket"), check.DeepEquals, []string{"prefix/dump-2", "prefix/dump/3"})
	c.Assert(DeleteObject(ctx, s.profile, nil, "dump"), check.NotNil)
	// Delete removes everything with the prefix.
	c.Assert(Delete(ctx, s.profile, "dump"), check.IsNil)
	c.Assert(s.s3.Keys("bucket"), check.HasLen, 0)
}

func (s *LocalLocationSuite) TestUnsupportedLocations(c *check.C) {
	ctx := context.Background()
	p := s.profile
	p.Location.Type = crv1alpha1.LocationTypeKopia
	_, _, err := Secret(ctx, p)
	c.Assert(err, check.NotNil)
	c.Assert(DeleteObject(ctx, p, &objectstore.Secret{}, "a"), check.NotNil)
	c.Assert(Write(ctx, strings.NewReader(""), p, "a"), check.NotNil)
	p = s.profile
	p.Credential.Type = "none"
	c.Assert(Write(ctx, strings.NewReader(""), p, "a"), check.NotNil)
	p.Location.Type = crv1alpha1.LocationTypeAzure
	p.Credential = param.Credential{Type: param.CredentialTypeKeyPair, KeyPair: &param.KeyPair{ID: "a", Secret: "not base64!"}}
	c.Assert(Write(ctx, strings.NewReader(""), p, "a"), check.NotNil)
}

// With a workload identity, the only credential is a token in a file.
func (s *LocalLocationSuite) TestAzureWorkloadIdentity(c *check.C) {
	profile := param.Profile{
		Location: crv1alpha1.Location{Type: crv1alpha1.LocationTypeAzure, Bucket: "container"},
		Credential: param.Credential{Type: param.CredentialTypeSecret, Secret: &corev1.Secret{
			Type: corev1.SecretType(secrets.AzureSecretType),
			Data: map[string][]byte{
				secrets.AzureStorageAccountID:  []byte("account"),
				secrets.AzureFederatedIdentity: []byte("true"),
			},
		}},
	}
	token := filepath.Join(c.MkDir(), "token")
	c.Assert(os.WriteFile(token, []byte("a-token\n"), 0o600), check.IsNil)
	empty := filepath.Join(c.MkDir(), "empty")
	c.Assert(os.WriteFile(empty, []byte("\n"), 0o600), check.IsNil)
	defer func() { c.Check(os.Unsetenv(AzureSASTokenFileEnv), check.IsNil) }()
	for file, want := range map[string]string{
		"":          ".*AZURE_SAS_TOKEN_FILE is not set.*",
		token + "x": ".*Failed to read Azure SAS token file.*",
		empty:       ".*is empty",
		token:       "",
	} {
		c.Assert(os.Setenv(AzureSASTokenFileEnv, file), check.IsNil)
		_, secret, err := providerConfigAndSecret(context.Background(), objectstore.ProviderTypeAzure, profile)
		if want != "" {
			c.Assert(err, check.ErrorMatches, want)
			continue
		}
		c.Assert(err, check.IsNil)
		c.Assert(secret.Azure.SASToken, check.Equals, "a-token")
	}
}

func (s *LocalLocationSuite) TestWrongCredentials(c *check.C) {
	s.profile.Credential = param.Credential{Type: "other"}
	_, _, err := providerConfigAndSecret(context.Background(), objectstore.ProviderTypeS3, s.profile)
	c.Assert(err, check.ErrorMatches, "Unsupported type 'other' for credential.*")
	_, _, err = providerConfigAndSecret(context.Background(), "other", s.profile)
	c.Assert(err, check.ErrorMatches, "unknown or unsupported provider type 'other'.*")
}
