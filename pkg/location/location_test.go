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

package location

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/secrets"
	"github.com/kanisterio/kanister/pkg/testutil"
	"github.com/kanisterio/kanister/pkg/utils/volumesnapshot"
)

// Hook up gocheck into the "go test" runner.
func Test(t *testing.T) { check.TestingT(t) }

type LocationSuite struct {
	osType            objectstore.ProviderType
	provider          objectstore.Provider
	rand              *rand.Rand
	root              objectstore.Bucket // root of the default test bucket
	suiteDirPrefix    string             // directory name prefix for all tests in this suite
	testpath          string
	testMultipartPath string
	region            string // bucket region
	profile           param.Profile
}

const (
	testBucketName = "kio-store-tests"
	testRegionS3   = "us-west-2"
)

var _ = check.Suite(&LocationSuite{osType: objectstore.ProviderTypeS3, region: testRegionS3})
var _ = check.Suite(&LocationSuite{osType: objectstore.ProviderTypeGCS, region: ""})
var _ = check.Suite(&LocationSuite{osType: objectstore.ProviderTypeAzure, region: ""})

func (s *LocationSuite) SetUpSuite(c *check.C) {
	var location crv1alpha1.Location
	switch s.osType {
	case objectstore.ProviderTypeS3:
		testutil.GetEnvOrSkip(c, AWSAccessKeyID)
		testutil.GetEnvOrSkip(c, AWSSecretAccessKey)
		location = crv1alpha1.Location{
			Type:   crv1alpha1.LocationTypeS3Compliant,
			Region: s.region,
		}
	case objectstore.ProviderTypeGCS:
		testutil.GetEnvOrSkip(c, GoogleCloudCreds)
		location = crv1alpha1.Location{
			Type: crv1alpha1.LocationTypeGCS,
		}
	case objectstore.ProviderTypeAzure:
		testutil.GetEnvOrSkip(c, volumesnapshot.AzureStorageAccount)
		testutil.GetEnvOrSkip(c, volumesnapshot.AzureStorageKey)
		location = crv1alpha1.Location{
			Type: crv1alpha1.LocationTypeAzure,
		}
	default:
		c.Fatalf("Unrecognized objectstore '%s'", s.osType)
	}
	location.Bucket = testBucketName
	s.profile = *testutil.ObjectStoreProfileOrSkip(c, s.osType, location)
	var err error
	ctx := context.Background()

	s.rand = rand.New(rand.NewSource(time.Now().UnixNano()))
	pc := objectstore.ProviderConfig{
		Type:     s.osType,
		Region:   s.region,
		Endpoint: os.Getenv("LOCATION_ENDPOINT"),
	}
	secret, err := getOSSecret(ctx, s.osType, s.profile.Credential, s.region)
	c.Check(err, check.IsNil)
	s.provider, err = objectstore.NewProvider(ctx, pc, secret)
	c.Check(err, check.IsNil)
	c.Assert(s.provider, check.NotNil)

	s.root, err = objectstore.GetOrCreateBucket(ctx, s.provider, testBucketName)
	c.Check(err, check.IsNil)
	c.Assert(s.root, check.NotNil)
	s.suiteDirPrefix = time.Now().UTC().Format(time.RFC3339Nano)
	s.testpath = s.suiteDirPrefix + "/testlocation.txt"
	s.testMultipartPath = s.suiteDirPrefix + "/testchunk.txt"
}

func (s *LocationSuite) TearDownTest(c *check.C) {
	if s.testpath != "" {
		c.Assert(s.root, check.NotNil)
		ctx := context.Background()
		err := s.root.Delete(ctx, s.testpath)
		if err != nil {
			c.Log("Cannot cleanup test directory: ", s.testpath)
		}
	}
	if s.testMultipartPath != "" {
		c.Assert(s.root, check.NotNil)
		ctx := context.Background()
		err := s.root.Delete(ctx, s.testMultipartPath)
		if err != nil {
			c.Log("Cannot cleanup test directory: ", s.testMultipartPath)
		}
	}
}

func (s *LocationSuite) TestWriteAndReadData(c *check.C) {
	ctx := context.Background()
	teststring := "test-content-check"
	err := writeData(ctx, s.osType, s.profile, bytes.NewBufferString(teststring), s.testpath)
	c.Check(err, check.IsNil)
	buf := bytes.NewBuffer(nil)
	err = readData(ctx, s.osType, s.profile, buf, s.testpath)
	c.Check(err, check.IsNil)
	c.Check(buf.String(), check.Equals, teststring)
}

func (s *LocationSuite) TestAzMultipartUpload(c *check.C) {
	if s.osType != objectstore.ProviderTypeAzure {
		c.Skip(fmt.Sprintf("Not applicable for location type %s", s.osType))
	}

	// Create dir if not exists
	_, err := os.Stat(s.suiteDirPrefix)
	if os.IsNotExist(err) {
		err := os.MkdirAll(s.suiteDirPrefix, 0755)
		c.Check(err, check.IsNil)
	}
	// Create test file
	f, err := os.Create(s.testMultipartPath)
	c.Check(err, check.IsNil)
	defer func() {
		err = f.Close()
		c.Assert(err, check.IsNil)
	}()
	ctx := context.Background()
	for _, fileSize := range []int64{
		0,                 // empty file
		100 * 1024 * 1024, // 100M ie < buffSize
		buffSize - 1,
		buffSize,
		buffSize + 1,
		300 * 1024 * 1024, // 300M ie > buffSize
	} {
		_, err := f.Seek(0, io.SeekStart)
		c.Assert(err, check.IsNil)

		// Create dump file
		err = os.Truncate(s.testMultipartPath, fileSize)
		c.Assert(err, check.IsNil)
		err = writeData(ctx, s.osType, s.profile, f, s.testMultipartPath)
		c.Check(err, check.IsNil)
		buf := bytes.NewBuffer(nil)
		err = readData(ctx, s.osType, s.profile, buf, s.testMultipartPath)
		c.Check(err, check.IsNil)
		c.Check(int64(buf.Len()), check.Equals, fileSize)
	}
}

func (s *LocationSuite) TestReaderSize(c *check.C) {
	for _, tc := range []struct {
		input        string
		buffSize     int64
		expectedSize int64
	}{
		{
			input:        "dummy-string-1",
			buffSize:     4,
			expectedSize: 1073741824, // buffSizeLimit       = 1 * 1024 * 1024 * 1024
		},
		{
			input:        "dummy-string-1",
			buffSize:     14,
			expectedSize: 1073741824,
		},
		{
			input:        "dummy-string-1",
			buffSize:     44,
			expectedSize: 0,
		},
		{
			input:        "",
			buffSize:     4,
			expectedSize: 0,
		},
	} {
		_, size, err := readerSize(bytes.NewBufferString(tc.input), tc.buffSize)
		c.Assert(err, check.IsNil)
		c.Assert(size, check.Equals, tc.expectedSize)
	}
}

func (s *LocationSuite) TestGetAzureSecret(c *check.C) {
	for _, tc := range []struct {
		cred        param.Credential
		retAzSecret *objectstore.SecretAzure
		errChecker  check.Checker
	}{
		{
			cred: param.Credential{
				Type: param.CredentialTypeKeyPair,
				KeyPair: &param.KeyPair{
					ID:     "id",
					Secret: "secret",
				},
				Secret: &corev1.Secret{
					Type: corev1.SecretType(secrets.AzureSecretType),
					Data: map[string][]byte{
						secrets.AzureStorageAccountID:   []byte("said"),
						secrets.AzureStorageAccountKey:  []byte("sakey"),
						secrets.AzureStorageEnvironment: []byte("env"),
					},
				},
			},
			retAzSecret: &objectstore.SecretAzure{
				StorageAccount: "id",
				StorageKey:     "secret",
			},
			errChecker: check.IsNil,
		},
		{
			cred: param.Credential{
				Type: param.CredentialTypeSecret,
				KeyPair: &param.KeyPair{
					ID:     "id",
					Secret: "secret",
				},
				Secret: &corev1.Secret{
					Type: corev1.SecretType(secrets.AzureSecretType),
					Data: map[string][]byte{
						secrets.AzureStorageAccountID:   []byte("said"),
						secrets.AzureStorageAccountKey:  []byte("sakey"),
						secrets.AzureStorageEnvironment: []byte("env"),
					},
				},
			},
			retAzSecret: &objectstore.SecretAzure{
				StorageAccount:  "said",
				StorageKey:      "sakey",
				EnvironmentName: "env",
			},
			errChecker: check.IsNil,
		},
		{ // missing required field
			cred: param.Credential{
				Type: param.CredentialTypeSecret,
				KeyPair: &param.KeyPair{
					ID:     "id",
					Secret: "secret",
				},
				Secret: &corev1.Secret{
					Type: corev1.SecretType(secrets.AzureSecretType),
					Data: map[string][]byte{
						secrets.AzureStorageAccountID:   []byte("said"),
						secrets.AzureStorageEnvironment: []byte("env"),
					},
				},
			},
			retAzSecret: &objectstore.SecretAzure{
				StorageAccount:  "said",
				StorageKey:      "sakey",
				EnvironmentName: "env",
			},
			errChecker: check.NotNil,
		},
		{ // additional incorrect field
			cred: param.Credential{
				Type: param.CredentialTypeSecret,
				KeyPair: &param.KeyPair{
					ID:     "id",
					Secret: "secret",
				},
				Secret: &corev1.Secret{
					Type: corev1.SecretType(secrets.AzureSecretType),
					Data: map[string][]byte{
						secrets.AzureStorageAccountID:   []byte("said"),
						secrets.AzureStorageAccountKey:  []byte("sakey"),
						"extrafield":                    []byte("extra"),
						secrets.AzureStorageEnvironment: []byte("env"),
					},
				},
			},
			retAzSecret: &objectstore.SecretAzure{
				StorageAccount:  "said",
				StorageKey:      "sakey",
				EnvironmentName: "env",
			},
			errChecker: check.NotNil,
		},
	} {
		secret, err := getAzureSecret(tc.cred)
		c.Assert(err, tc.errChecker)
		if tc.errChecker == check.IsNil {
			c.Assert(secret.Azure.StorageKey, check.Equals, tc.retAzSecret.StorageKey)
			c.Assert(secret.Azure.StorageAccount, check.Equals, tc.retAzSecret.StorageAccount)
			c.Assert(secret.Azure.EnvironmentName, check.Equals, tc.retAzSecret.EnvironmentName)
		}
	}
}

// ReaderSuite holds the tests which don't need access to an object store.
type ReaderSuite struct{}

var _ = check.Suite(&ReaderSuite{})

func (s *ReaderSuite) TestReaderSizeShortReads(c *check.C) {
	const (
		testBuffSize = 1024
		blockSize    = 256
	)
	for _, tc := range []struct {
		inputSize    int
		expectedSize int64
	}{
		{inputSize: 0, expectedSize: 0},
		{inputSize: 1, expectedSize: 0},
		{inputSize: testBuffSize - 1, expectedSize: 0},
		{inputSize: testBuffSize, expectedSize: buffSizeLimit},
		{inputSize: testBuffSize + 1, expectedSize: buffSizeLimit},
		{inputSize: 3*testBuffSize + 10, expectedSize: buffSizeLimit},
	} {
		input := make([]byte, tc.inputSize)
		_, err := rand.New(rand.NewSource(1)).Read(input)
		c.Assert(err, check.IsNil)

		for name, in := range map[string]io.Reader{
			"full reads":     bytes.NewReader(input),
			"one byte reads": iotest.OneByteReader(bytes.NewReader(input)),
			"half reads":     iotest.HalfReader(bytes.NewReader(input)),
			"data with EOF":  iotest.DataErrReader(bytes.NewReader(input)),
		} {
			comment := check.Commentf("%s, input size %d", name, tc.inputSize)
			r, size, err := readerSize(in, testBuffSize)
			c.Assert(err, check.IsNil, comment)
			c.Check(size, check.Equals, tc.expectedSize, comment)

			// Read the way stow uploads blocks to Azure: one Read call per block,
			// discarding any data returned together with io.EOF.
			var got []byte
			blocks := 0
			buf := make([]byte, blockSize)
			for {
				n, err := r.Read(buf)
				if err == io.EOF {
					break
				}
				c.Assert(err, check.IsNil, comment)
				got = append(got, buf[:n]...)
				blocks++
			}
			c.Check(bytes.Equal(got, input), check.Equals, true, comment)
			c.Check(blocks, check.Equals, (tc.inputSize+blockSize-1)/blockSize, comment)
		}
	}
}

func (s *ReaderSuite) TestReaderSizeReadError(c *check.C) {
	const testBuffSize = 1024
	// io.ErrUnexpectedEOF from the source means that the data is incomplete,
	// so it must not be mistaken for the end of the stream.
	for _, readErr := range []error{io.ErrClosedPipe, io.ErrUnexpectedEOF} {
		// Error before the first buffer is full
		in := io.MultiReader(bytes.NewReader(make([]byte, 10)), iotest.ErrReader(readErr))
		_, _, err := readerSize(in, testBuffSize)
		c.Check(err, check.Equals, readErr)

		// Error after the first buffer is full
		in = io.MultiReader(bytes.NewReader(make([]byte, testBuffSize+10)), iotest.ErrReader(readErr))
		r, _, err := readerSize(in, testBuffSize)
		c.Assert(err, check.IsNil)
		_, err = io.ReadAll(r)
		c.Check(err, check.Equals, readErr)
	}
}
