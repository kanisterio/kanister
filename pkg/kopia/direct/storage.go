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

// Package direct opens Kopia repositories that are in object storage, without a
// Kopia server.
package direct

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kanisterio/errkit"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/azure"
	"github.com/kopia/kopia/repo/blob/gcs"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/format"

	"github.com/kanisterio/kanister/pkg/objectstore"
)

const (
	storageType = "kanister"
	// defaultSecretCheckInterval is how often the credentials are read again.
	// They are renewed long before they stop working.
	defaultSecretCheckInterval = 30 * time.Second
	defaultS3Endpoint          = "s3.amazonaws.com"
)

// Location says where a repository is.
type Location struct {
	Provider objectstore.ProviderConfig
	Bucket   string
	// Path is the name of the folder with the repository.
	Path string
	// Secret returns the credentials that work now.
	Secret objectstore.SecretFunc
}

func (l *Location) prefix() string {
	return strings.TrimPrefix(path.Clean("/"+l.Path), "/") + "/"
}

// reference is what the configuration file of Kopia has about a storage. It
// must not hold credentials, so it only names a storage of this process.
type reference struct {
	ID string `json:"id"`
}

var (
	opened sync.Map
	lastID atomic.Int64
)

func init() {
	blob.AddSupportedStorage(storageType, reference{}, func(_ context.Context, r *reference, _ bool) (blob.Storage, error) {
		s, ok := opened.Load(r.ID)
		if !ok {
			return nil, errkit.New("The storage of the repository isn't open")
		}
		return s.(*storage), nil
	})
}

// storage is a blob.Storage for one of the providers of Kopia. Those take fixed
// credentials, so storage makes a new one when the credentials change.
type storage struct {
	blob.DefaultProviderImplementation
	id string
	// ctx is for clients that outlive a single request.
	ctx           context.Context
	location      *Location
	checkInterval time.Duration

	mu      sync.Mutex
	current blob.Storage
	secret  *objectstore.Secret
	checked time.Time
	// failure is the last error of the object storage itself.
	failure error
}

func newStorage(ctx context.Context, location *Location) (*storage, error) {
	s := &storage{
		id:            strconv.FormatInt(lastID.Add(1), 10),
		ctx:           context.WithoutCancel(ctx),
		location:      location,
		checkInterval: defaultSecretCheckInterval,
	}
	if _, err := s.provider(ctx); err != nil {
		return nil, err
	}
	opened.Store(s.id, s)
	return s, nil
}

// forget is called when no repository uses the storage any more.
func (s *storage) forget() {
	opened.Delete(s.id)
}

func (s *storage) provider(ctx context.Context) (blob.Storage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil && time.Since(s.checked) < s.checkInterval {
		return s.current, nil
	}
	secret, err := s.location.Secret(ctx)
	if err != nil {
		return nil, err
	}
	s.checked = time.Now()
	if s.current != nil && reflect.DeepEqual(secret, s.secret) {
		return s.current, nil
	}
	// Requests with the old credentials can still run, so the old client isn't
	// closed.
	next, err := s.location.open(s.ctx, secret)
	if err != nil {
		return nil, err
	}
	s.current, s.secret = next, secret
	return next, nil
}

func (l *Location) open(ctx context.Context, secret *objectstore.Secret) (blob.Storage, error) {
	switch {
	case secret == nil:
		return nil, errkit.New("There are no storage credentials")
	case l.Provider.Type == objectstore.ProviderTypeS3 && secret.Aws != nil:
		options, err := l.s3Options(secret.Aws)
		if err != nil {
			return nil, err
		}
		return s3.New(ctx, options, false)
	case l.Provider.Type == objectstore.ProviderTypeAzure && secret.Azure != nil:
		domain, err := objectstore.AzureStorageDomain(secret.Azure)
		if err != nil {
			return nil, err
		}
		return azure.New(ctx, &azure.Options{
			Container:      l.Bucket,
			Prefix:         l.prefix(),
			StorageAccount: secret.Azure.StorageAccount,
			StorageKey:     secret.Azure.StorageKey,
			SASToken:       secret.Azure.SASToken,
			StorageDomain:  domain,
		}, false)
	case l.Provider.Type == objectstore.ProviderTypeGCS && secret.Gcp != nil:
		return gcs.New(ctx, &gcs.Options{
			BucketName:                   l.Bucket,
			Prefix:                       l.prefix(),
			ServiceAccountCredentialJSON: json.RawMessage(secret.Gcp.ServiceKey),
		}, false)
	default:
		return nil, errkit.New("The storage credentials don't fit the location")
	}
}

func (l *Location) s3Options(secret *objectstore.SecretAws) (*s3.Options, error) {
	options := &s3.Options{
		BucketName:      l.Bucket,
		Prefix:          l.prefix(),
		Endpoint:        defaultS3Endpoint,
		Region:          l.Provider.Region,
		DoNotVerifyTLS:  l.Provider.SkipSSLVerify,
		AccessKeyID:     secret.AccessKeyID,
		SecretAccessKey: secret.SecretAccessKey,
		SessionToken:    secret.SessionToken,
	}
	if l.Provider.Endpoint != "" {
		// Kopia wants the scheme as a separate option.
		u, err := url.Parse(l.Provider.Endpoint)
		if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
			return nil, errkit.New("Kopia can't use the endpoint of the location", "endpoint", l.Provider.Endpoint)
		}
		options.Endpoint = u.Host
		options.DoNotUseTLS = u.Scheme == "http"
	}
	return options, nil
}

// do calls f with the storage that fits the current credentials.
func (s *storage) do(ctx context.Context, f func(blob.Storage) error) error {
	current, err := s.provider(ctx)
	if err == nil {
		err = f(current)
	}
	if err != nil && !errors.Is(err, blob.ErrBlobNotFound) && !errors.Is(err, blob.ErrBlobAlreadyExists) {
		s.mu.Lock()
		s.failure = err
		s.mu.Unlock()
	}
	return err
}

func (s *storage) lastFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

func (s *storage) GetBlob(ctx context.Context, id blob.ID, offset, length int64, output blob.OutputBuffer) error {
	return s.do(ctx, func(b blob.Storage) error { return b.GetBlob(ctx, id, offset, length, output) })
}

func (s *storage) GetMetadata(ctx context.Context, id blob.ID) (metadata blob.Metadata, err error) {
	err = s.do(ctx, func(b blob.Storage) error {
		metadata, err = b.GetMetadata(ctx, id)
		return err
	})
	return metadata, err
}

func (s *storage) ListBlobs(ctx context.Context, prefix blob.ID, callback func(blob.Metadata) error) error {
	return s.do(ctx, func(b blob.Storage) error { return b.ListBlobs(ctx, prefix, callback) })
}

func (s *storage) PutBlob(ctx context.Context, id blob.ID, data blob.Bytes, options blob.PutOptions) error {
	return s.do(ctx, func(b blob.Storage) error {
		// These two blobs hold the key of the repository. If two runs create it at
		// the same time, the second one must not replace the key of the first.
		if id != format.KopiaRepositoryBlobID && id != format.KopiaBlobCfgBlobID {
			return b.PutBlob(ctx, id, data, options)
		}
		if s.location.Provider.Type != objectstore.ProviderTypeS3 {
			options.DoNotRecreate = true
			return b.PutBlob(ctx, id, data, options)
		}
		// The S3 storage of Kopia doesn't have this option.
		var content strings.Builder
		if _, err := data.WriteTo(&content); err != nil {
			return err
		}
		err := objectstore.CreateS3Object(ctx, s.location.Provider, s.location.Bucket, s.location.Secret,
			s.location.prefix()+string(id), []byte(content.String()))
		if errors.Is(err, objectstore.ErrObjectExists) {
			return blob.ErrBlobAlreadyExists
		}
		return err
	})
}

func (s *storage) DeleteBlob(ctx context.Context, id blob.ID) error {
	return s.do(ctx, func(b blob.Storage) error { return b.DeleteBlob(ctx, id) })
}

func (s *storage) ExtendBlobRetention(ctx context.Context, id blob.ID, options blob.ExtendOptions) error {
	return s.do(ctx, func(b blob.Storage) error { return b.ExtendBlobRetention(ctx, id, options) })
}

func (s *storage) ConnectionInfo() blob.ConnectionInfo {
	return blob.ConnectionInfo{Type: storageType, Config: &reference{ID: s.id}}
}

func (s *storage) DisplayName() string {
	return "Kanister: " + s.location.Bucket + "/" + s.location.prefix()
}
