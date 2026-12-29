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

// Package aws provides utilities for interacting with AWS services, including
// credential management, role switching, and configuration setup.
package aws

import (
	"context"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/kanisterio/errkit"

	awsrole "github.com/kanisterio/kanister/pkg/aws/role"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/log"
)

const (
	// ConfigRegion represents region key required in the map "config"
	ConfigRegion = "region"
	// ConfigRole represents the key for the ARN of the role which can be assumed.
	// It is optional.
	ConfigRole = "role"

	// ConfigEFSVaultName represents the key for the EFS vault name in the map
	// "config". It is optional.
	ConfigEFSVaultName = "efsVaultName"

	// ConfigWebIdentityToken represents the key for AWS Web Identity token
	ConfigWebIdentityToken = "webIdentityToken"

	// AccessKeyID represents AWS Access key ID
	AccessKeyID = "AWS_ACCESS_KEY_ID"
	// SecretAccessKey represents AWS Secret Access Key
	SecretAccessKey = "AWS_SECRET_ACCESS_KEY"
	// SessionToken represents AWS Session Key
	SessionToken = "AWS_SESSION_TOKEN"
	// Region represents AWS region
	Region = "AWS_REGION"

	// From AWS SDK "aws/session/env_config.go"
	WebIdentityTokenFilePathEnvKey = "AWS_WEB_IDENTITY_TOKEN_FILE"
	RoleARNEnvKey                  = "AWS_ROLE_ARN"

	// TODO: Make this configurable via `config`
	AssumeRoleDurationDefault = 60 * time.Minute
	AssumeRoleDuration        = "assumeRoleDuration"
)

var _ stscreds.IdentityTokenRetriever = (*staticToken)(nil)

// staticToken implements stscreds.IdentityTokenRetriever interface for retrieval of plaintext web
// identity token
type staticToken string

// GetIdentityToken returns a plaintext web identity token as is.
func (f staticToken) GetIdentityToken() ([]byte, error) {
	return []byte(f), nil
}

func durationFromString(config map[string]string) (time.Duration, error) {
	d, ok := config[AssumeRoleDuration]
	if !ok || d == "" {
		return AssumeRoleDurationDefault, nil
	}
	return time.ParseDuration(d)
}

func authenticateAWSCredentials(
	config map[string]string,
	assumeRoleDuration time.Duration,
	region string,
) (aws.CredentialsProvider, string, error) {
	// If AccessKeys were provided - use those
	creds := fetchStaticAWSCredentials(config)
	if creds != nil {
		return creds, "", nil
	}

	// If Web Identity token and role were provided - use them
	if credsProvider := fetchWebIdentityTokenFromConfig(config, assumeRoleDuration, region); credsProvider != nil {
		return credsProvider, config[ConfigRole], nil
	}

	// Otherwise use Web Identity token file and role provided via ENV
	if credsProvider := fetchWebIdentityTokenFromFile(assumeRoleDuration, region); credsProvider != nil {
		return credsProvider, os.Getenv(RoleARNEnvKey), nil
	}

	return nil, "", errkit.New("Missing AWS credentials, please check that either AWS access keys or web identity token are provided")
}

func fetchStaticAWSCredentials(config map[string]string) aws.CredentialsProvider {
	if config[AccessKeyID] == "" || config[SecretAccessKey] == "" {
		return nil
	}

	return credentials.NewStaticCredentialsProvider(config[AccessKeyID], config[SecretAccessKey], config[SessionToken])
}

func fetchWebIdentityTokenFromConfig(config map[string]string, assumeRoleDuration time.Duration, region string) aws.CredentialsProvider {
	if config[ConfigWebIdentityToken] == "" || config[ConfigRole] == "" {
		return nil
	}

	return getCredentialsWithDuration(
		config[ConfigRole],
		staticToken(config[ConfigWebIdentityToken]),
		assumeRoleDuration,
		region,
	)
}

func fetchWebIdentityTokenFromFile(assumeRoleDuration time.Duration, region string) aws.CredentialsProvider {
	if os.Getenv(WebIdentityTokenFilePathEnvKey) == "" || os.Getenv(RoleARNEnvKey) == "" {
		return nil
	}

	return getCredentialsWithDuration(
		os.Getenv(RoleARNEnvKey),
		stscreds.IdentityTokenFile(os.Getenv(WebIdentityTokenFilePathEnvKey)),
		assumeRoleDuration,
		region,
	)
}

// switchAWSRole checks if the caller wants to assume a different role
// return as is if ConfigRole is empty, or already same as assumedRole
// otherwise proceed to switch role
func switchAWSRole(ctx context.Context, creds aws.CredentialsProvider, targetRole string, currentRole string, assumeRoleDuration time.Duration, region string) (aws.CredentialsProvider, error) {
	if targetRole == "" || targetRole == currentRole {
		return creds, nil
	}
	// When you use role chaining, your new credentials are limited to a maximum duration of one hour
	// https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use.html
	if currentRole != "" {
		assumeRoleDuration = 60 * time.Minute
	}
	// If the caller wants to use a specific role, use the credentials initialized above to assume that
	// role and return those credentials instead
	switched, err := awsrole.Switch(ctx, creds, targetRole, region, assumeRoleDuration)
	return switched, errkit.Wrap(err, "Failed to switch roles")
}

// GetCredentials returns credentials to use for AWS operations
func GetCredentials(ctx context.Context, config map[string]string) (aws.CredentialsProvider, error) {
	assumeRoleDuration, err := durationFromString(config)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to get assume role duration")
	}
	log.Debug().Print("Assume Role Duration setup", field.M{"assumeRoleDuration": assumeRoleDuration})

	region := resolveRegion(config)

	// authenticate AWS creds
	creds, assumedRole, err := authenticateAWSCredentials(config, assumeRoleDuration, region)
	if err != nil {
		return nil, err
	}
	// check if role switching is needed, then return creds
	return switchAWSRole(ctx, creds, config[ConfigRole], assumedRole, assumeRoleDuration, region)
}

// resolveRegion returns the AWS region for STS endpoint resolution, preferring
// the ConfigRegion entry in config, then AWS_REGION, then AWS_DEFAULT_REGION.
// AWS SDK v2 requires a region on aws.Config for endpoint resolution; the v1
// session.New* used to resolve this implicitly from the same env vars.
func resolveRegion(config map[string]string) string {
	if r := config[ConfigRegion]; r != "" {
		return r
	}
	if r := os.Getenv(Region); r != "" {
		return r
	}
	return os.Getenv("AWS_DEFAULT_REGION")
}

// getCredentialsWithDuration returns credentials with the given duration.
func getCredentialsWithDuration(
	roleARN string,
	tokenProvider stscreds.IdentityTokenRetriever,
	duration time.Duration,
	region string,
) aws.CredentialsProvider {
	stsCli := sts.NewFromConfig(aws.Config{Region: region})
	return stscreds.NewWebIdentityRoleProvider(stsCli, roleARN, tokenProvider, func(o *stscreds.WebIdentityRoleOptions) {
		o.Duration = duration
	})
}

// GetConfig returns a configuration to establish AWS connection and connected region name.
// Region is taken from config[ConfigRegion] first, then AWS_REGION / AWS_DEFAULT_REGION
// env vars — matching the v1 session resolution chain.
func GetConfig(ctx context.Context, config map[string]string) (awsConfig aws.Config, region string, err error) {
	region = resolveRegion(config)
	if region == "" {
		return aws.Config{}, "", errkit.New("region required for storage type EBS/EFS")
	}
	creds, err := GetCredentials(ctx, config)
	if err != nil {
		return aws.Config{}, "", errkit.Wrap(err, "could not initialize AWS credentials for operation")
	}
	return aws.Config{Credentials: creds, Region: region}, region, nil
}

// STSGetCallerIdentityClient is the interface used for testing credential validation.
type STSGetCallerIdentityClient interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

func IsAwsCredsValid(ctx context.Context, config map[string]string) (bool, error) {
	maxRetries := 10
	awsCfg, region, err := GetConfig(ctx, config)
	if err != nil {
		return false, errkit.Wrap(err, "Failed to get config for AWS creds")
	}
	awsCfg.Region = region
	stsCli := sts.NewFromConfig(awsCfg, func(o *sts.Options) {
		o.RetryMaxAttempts = maxRetries
	})
	_, err = stsCli.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return false, errkit.Wrap(err, "Failed to get user with provided creds")
	}
	return true, nil
}

// IsAwsCredsValidWithSTS uses the provided STS client to validate AWS credentials.
// Method solely for testing purposes, as it allows passing a mock STS client.
func IsAwsCredsValidWithSTS(ctx context.Context, config map[string]string, stsCli STSGetCallerIdentityClient) (bool, error) {
	_, err := stsCli.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return false, err
	}
	return true, nil
}
