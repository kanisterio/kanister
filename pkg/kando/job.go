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

package kando

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/kandojob"
)

const (
	jobSocketFlagName      = "socket"
	jobConfigFlagName      = "config-dir"
	jobCredentialsFlagName = "credentials-dir"
	jobStateFlagName       = "state-dir"
	jobCacheFlagName       = "cache-dir"

	// jobMarkerFile records in the state directory that a stream has started.
	jobMarkerFile = "stream-started"
)

func newJobCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "job",
		Short: "Store or read a backup in a job pod that Kanister created",
	}
	cmd.PersistentFlags().String(jobSocketFlagName, os.Getenv(datasocket.EnvSocket), "Path of the socket for the backup data")
	cmd.AddCommand(newJobRunCommand())
	cmd.AddCommand(newJobHealthCommand())
	return cmd
}

func newJobRunCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the job and print its result",
		Args:  cobra.NoArgs,
		// The error is in the result. Usage help would only hide it.
		SilenceUsage: true,
		RunE: func(c *cobra.Command, _ []string) error {
			flags := c.Flags()
			configDir, _ := flags.GetString(jobConfigFlagName)
			credentialsDir, _ := flags.GetString(jobCredentialsFlagName)
			stateDir, _ := flags.GetString(jobStateFlagName)
			cacheDir, _ := flags.GetString(jobCacheFlagName)
			socket, _ := flags.GetString(jobSocketFlagName)
			config, err := kandojob.ReadConfig(filepath.Join(configDir, kandojob.ConfigFile))
			if err != nil {
				return err
			}
			job := &kandojob.Job{
				Config:          config,
				CredentialsPath: filepath.Join(credentialsDir, kandojob.CredentialsFile),
				Socket:          socket,
				Marker:          filepath.Join(stateDir, jobMarkerFile),
				CacheDir:        cacheDir,
				Log:             c.OutOrStdout(),
			}
			ctx, stop := signal.NotifyContext(c.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			return job.Run(ctx)
		},
	}
	cmd.Flags().String(jobConfigFlagName, "", "Directory with the settings of the job")
	cmd.Flags().String(jobCredentialsFlagName, "", "Directory with the credentials of the job")
	cmd.Flags().String(jobStateFlagName, "", "Directory that is kept if the container restarts")
	cmd.Flags().String(jobCacheFlagName, "", "Directory for the files of Kopia")
	for _, name := range []string{jobConfigFlagName, jobCredentialsFlagName, jobStateFlagName} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newJobHealthCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "health",
		Short:        "Check that the job is ready for the backup data",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(c *cobra.Command, _ []string) error {
			socket, _ := c.Flags().GetString(jobSocketFlagName)
			return datasocket.NewClient(socket).Health(c.Context())
		},
	}
}
