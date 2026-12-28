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

package direct

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/kanisterio/errkit"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"

	"github.com/kanisterio/kanister/pkg/kopia"
	"github.com/kanisterio/kanister/pkg/kopia/repository"
)

const (
	// clientName is the user and the host in snapshots. They have to stay the
	// same, because Kopia compares files only with snapshots of the same source.
	clientName = "kanister"

	configFile = "repository.config"
	cacheDir   = "cache"
	// contentCacheSize is small, because every stream is read only once. Kopia
	// has no cache at all without it.
	contentCacheSize  = 64 << 20
	metadataCacheSize = 512 << 20

	createPollInterval = time.Second
)

// createWait is how long another run may take to create the repository.
var createWait = 30 * time.Second

var (
	// ErrNoRepository is returned if there is no repository.
	ErrNoRepository = errors.New("there is no repository")
	// ErrStorage is returned if the storage failed, and not the repository.
	ErrStorage = errors.New("the storage failed")
)

// Options say how to open a repository.
type Options struct {
	// Password opens the repository, or is the password of the user of a server.
	Password string
	// Dir is an empty folder for the configuration and the cache.
	Dir string
	// ReadOnly says that nothing is written.
	ReadOnly bool
	// Create creates a repository that doesn't exist.
	Create bool
}

// Repository is an open repository.
type Repository struct {
	repo.Repository
	storage *storage
}

// Close closes the repository. Snapshots that a write session has saved are
// already stored.
func (r *Repository) Close(ctx context.Context) error {
	err := r.Repository.Close(ctx)
	if r.storage != nil {
		r.storage.forget()
	}
	return err
}

func (o *Options) connectOptions(user, host string) *repo.ConnectOptions {
	return &repo.ConnectOptions{
		ClientOptions: repo.ClientOptions{Username: user, Hostname: host, ReadOnly: o.ReadOnly},
		CachingOptions: content.CachingOptions{
			CacheDirectory:         filepath.Join(o.Dir, cacheDir),
			ContentCacheSizeBytes:  contentCacheSize,
			MetadataCacheSizeBytes: metadataCacheSize,
		},
	}
}

func (o *Options) openConfig(ctx context.Context) (repo.Repository, error) {
	// Kopia would store its own log in the repository, where only maintenance
	// removes it.
	return repo.Open(ctx, filepath.Join(o.Dir, configFile), o.Password, &repo.Options{DisableInternalLog: true})
}

// Open opens a repository in object storage. If it fails, the error is ErrStorage,
// ErrNoRepository, or something that is wrong with the repository or the password.
func Open(ctx context.Context, location *Location, options Options) (*Repository, error) {
	s, err := newStorage(ctx, location)
	if err != nil {
		return nil, errors.Join(ErrStorage, err)
	}
	rep, err := options.openDirect(ctx, s)
	if err != nil {
		s.forget()
		if errors.Is(err, repo.ErrRepositoryNotInitialized) {
			return nil, ErrNoRepository
		}
		if failure := s.lastFailure(); failure != nil {
			return nil, errors.Join(ErrStorage, failure)
		}
		return nil, err
	}
	return &Repository{Repository: rep, storage: s}, nil
}

func (o *Options) openDirect(ctx context.Context, s *storage) (repo.Repository, error) {
	connect := func() error {
		return repo.Connect(ctx, filepath.Join(o.Dir, configFile), s, o.Password, o.connectOptions(clientName, clientName))
	}
	err := connect()
	if errors.Is(err, repo.ErrRepositoryNotInitialized) && o.Create {
		if err = create(ctx, s, o.Password); err == nil {
			err = connect()
		}
	}
	if err != nil {
		return nil, err
	}
	return o.openConfig(ctx)
}

// create creates the repository, or waits until another run has done it.
func create(ctx context.Context, s *storage, password string) error {
	err := repo.Initialize(ctx, s, &repo.NewRepositoryOptions{}, password)
	if err == nil || s.lastFailure() != nil {
		return err
	}
	for limit := time.Now().Add(createWait); time.Now().Before(limit); {
		if _, metaErr := s.GetMetadata(ctx, format.KopiaRepositoryBlobID); metaErr == nil {
			return nil
		} else if !errors.Is(metaErr, blob.ErrBlobNotFound) {
			return metaErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(createPollInterval):
		}
	}
	return errkit.Wrap(err, "The repository couldn't be created")
}

// Server is a Kopia server.
type Server struct {
	URL      string
	Username string
	Hostname string
	// Cert is the certificate of the server.
	Cert string
}

// OpenServer opens the repository of a Kopia server.
func OpenServer(ctx context.Context, server Server, options Options) (*Repository, error) {
	fingerprint, err := kopia.ExtractFingerprintFromCertificate(server.Cert)
	if err != nil {
		return nil, err
	}
	err = repo.ConnectAPIServer(ctx, filepath.Join(options.Dir, configFile), &repo.APIServerInfo{
		BaseURL:                             server.URL,
		TrustedServerCertificateFingerprint: fingerprint,
		LocalCacheKeyDerivationAlgorithm:    repository.Pbkdf2Algorithm,
	}, options.Password, options.connectOptions(server.Username, server.Hostname))
	if err != nil {
		return nil, err
	}
	rep, err := options.openConfig(ctx)
	if err != nil {
		return nil, err
	}
	return &Repository{Repository: rep}, nil
}
