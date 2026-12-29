#!/bin/bash

# Copyright 2019 The Kanister Authors.
#
# Copyright 2016 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" &> /dev/null && pwd )"

export CGO_ENABLED=0
export GO111MODULE=on

TEST_FILTER="${TEST_FILTER:-}"
GOCHECK_FILTER=""
if [ -n "${TEST_FILTER}" ]; then
    echo "Using test filter ${TEST_FILTER}"
    GOCHECK_FILTER="-check.f ${TEST_FILTER}"
fi

TARGETS=$(for d in "$@"; do echo ./$d/...; done)

check_dependencies() {
    # Check if s3mock is already deployed. We suppress only `stdout` and not `stderr` to make sure we catch errors if `kubectl get` fails
    if kubectl get deployment s3mock -n s3mock 1> /dev/null ; then
        # Setting env vars to access S3Mock
        export AWS_ACCESS_KEY_ID="AKIAIOSFODNN7EXAMPLE"
        export AWS_SECRET_ACCESS_KEY="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
        export AWS_REGION="us-west-2"
        export LOCATION_ENDPOINT="http://localhost:9000"
        export LOCATION_CLUSTER_ENDPOINT="http://s3mock.s3mock.svc.cluster.local:9000"
        export TEST_REPOSITORY_ENCRYPTION_KEY="testKopiaRepoPassword"
        unset AWS_SESSION_TOKEN
        export USE_S3MOCK="true"
        export LOCAL_S3MOCK="${LOCAL_S3MOCK:-false}"
    else
        echo "Please install S3Mock using 'make install-s3mock' and try again."
        exit 1
    fi

    # A test (CRDSuite) that runs as part of `make test` requires at least one CRD to
    # be present on the cluster. That's why we are checking that `csi-hostpath-driver`
    # installed before running tests.
    if ! ${SCRIPT_DIR}/local_kubernetes.sh check_csi_hostpath_driver_installed ; then
        echo "CRDs are not installed on the cluster but a test (CRDSuite) requires at least one CRD to be available on the cluster."\
        " One can be installed by running 'make install-csi-hostpath-driver' command."
        exit 1
    fi
}

check_dependencies

## make pod ready timeout shorter for tests
export TIMEOUT_WORKER_POD_READY="5"

## Split function and controller tests
base_packages=$(go list ${TARGETS} | grep -v pkg/function | grep -v pkg/controller | grep -v pkg/testing/helm | xargs echo);
controller_packages=$(go list ${TARGETS}  | grep pkg/controller | xargs echo);
functions_packages=$(go list ${TARGETS}  | grep pkg/function | xargs echo);
helm_packages=$(go list ${TARGETS}  | grep pkg/testing/helm | xargs echo);

TEST_CONTROLLER="${TEST_CONTROLLER:-true}"
TEST_FUNCTIONS="${TEST_FUNCTIONS:-true}"
TEST_BASE="${TEST_BASE:-true}"

test_packages=""
if [ ${TEST_CONTROLLER} == "true" ]; then
    test_packages="${test_packages} ${controller_packages}"
fi
if [ ${TEST_FUNCTIONS} == "true" ]; then
    test_packages="${test_packages} ${functions_packages}"
fi
if [ ${TEST_BASE} == "true" ]; then
    test_packages="${test_packages} ${base_packages}"
fi

echo "Running tests:"
echo "Test packages: '${test_packages}'"

run_tests() {
    go test -v -timeout 30m -installsuffix "static" "$@" -check.v ${GOCHECK_FILTER}
}

failed=false
if [ -n "${test_packages// /}" ]; then
    run_tests ${test_packages} || failed=true
fi
# The Helm tests install the last release of Kanister. Its controller replaces the
# CRDs of the cluster with its own, older ones. So these tests can't run at the
# same time as tests that need the current CRDs.
if [ ${TEST_BASE} == "true" ] && [ -n "${helm_packages}" ]; then
    echo "Running the Helm tests: '${helm_packages}'"
    run_tests ${helm_packages} || failed=true
fi
if [ ${failed} == "true" ]; then
    echo "FAIL"
    exit 1
fi
echo

echo "PASS"
echo
