# Code review requiements

This document describes responsibilities of code reviewers when reviewing PRs.

Pull request process is described in [contributing guide](./CONTRIBUTING.md#submitting-pull-requests)

## Base checklist

- All automated test steps pass (e.g. tests, lints, build)
- PR title follows [commit conventions](CONTRIBUTING.md#commit-conventions)
    - If PR format is different, reviewer should change it to follow the conventions
- PR has a description with reasoning and change overview
    - If description is missing but clear for reviewer, reviewer may request the author to add the description or edit description by themselves
- New feature or fix has tests proving it works
    - Reviewer should request changes from contributor to add tests
- If change in the PR needs documentation
    - Reviewer should request new docs or update to existing docs
- PR title and labels are ready for the [release notes](#release-notes)
    - Reviewer should add the label that matches the change
    - Reviewer may edit the title to make it clear to users
- The copyright year and author header is up to date with the [boilerplace header](/build/boilerplate.go.txt)

## Requesting changes

It's recommended to request changes by submitting `comment` type reviews.
`Request changes` type review would block merging until requester approves the
changes, this can slow down the process if there are multiple reviewers.

## Approving and merging

We use `kueue` bot to merge approved PRs.

If PR is approved, all checks are passing and it has the `kueue` label, it will
be automatically squashed and merged.

For PRs from Kanister developers, the author should add the `kueue` label after
PR was approved.

For PRs from community members, the reviewer should add the `kueue` label.

## Release notes

GitHub generates the release notes from the titles and labels of merged PRs.
A PR is listed under the first matching section, as configured in [release.yml](.github/release.yml):

| Label | Section |
| --- | --- |
| `security` | Security Fixes |
| `breaking-change` | Breaking Changes and Deprecations |
| `enhancement` | New Features |
| `bug` | Bug Fixes |
| no label from this list | Other Changes |

PRs labelled `dependencies` are left out, unless they also have one of the labels above.

If a PR fixes a publicly known vulnerability in Kanister, its title must include the CVE or GHSA ID.
If the vulnerability is not public yet, leave the ID out and add it to the title once the advisory is published.
