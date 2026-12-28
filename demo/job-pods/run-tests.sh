#!/usr/bin/env bash

# Copyright 2026 The Kanister Authors.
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

# Runs the tests of job pods that need a cluster, and those with the kopia program.
# "demo.sh tests" starts it in a container. The tests run in a few groups at the
# same time. Each group has its own namespaces and its own prefix in the storage.

set -o errexit
set -o nounset
set -o pipefail

GROUPS_OF_TESTS="${GROUPS_OF_TESTS:-3}"
logs=$(mktemp -d)

mapfile -t tests < <(/tests/controller.test -check.f StreamSuite -check.list | grep '^StreamSuite\.')
[ "${#tests[@]}" -gt 0 ] || { echo "There are no tests"; exit 1; }

filters=()
for i in "${!tests[@]}"; do
  group=$((i % GROUPS_OF_TESTS))
  filters[group]="${filters[group]:+${filters[group]}|}${tests[i]//./\\.}\$"
done

pids=()
for group in "${!filters[@]}"; do
  /tests/controller.test -check.v -check.f "${filters[group]}" >"$logs/controller-$group" 2>&1 &
  pids+=($!)
done
/tests/kandojob.test -check.v >"$logs/kandojob" 2>&1 &
pids+=($!)

failed=0
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
if [ "$failed" = 1 ]; then
  grep -hv '^{' "$logs"/*
fi
grep -hE '^(PASS|FAIL|SKIP|PANIC|MISS): ' "$logs"/* | sed 's/^\([A-Z]*\): [^ ]* /\1 /' | sort
# Everything has to run here. A skipped test would prove nothing.
if grep -qhE '^SKIP: ' "$logs"/*; then echo "Some tests were skipped"; failed=1; fi
exit "$failed"
