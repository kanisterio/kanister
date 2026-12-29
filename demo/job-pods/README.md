# Demo: backups with job pods

This demo backs up PostgreSQL, MySQL, MongoDB and a volume with
[job pods](../../docs/job-pods.md), on a new [kind](https://kind.sigs.k8s.io) cluster on
your computer. It builds the controller, `kando` and `kanctl` from the code that you have
checked out, so it needs no release and no registry of yours.

`demo.sh` prints each command before it runs it, and then checks the result. It stops at
the first wrong one. CI runs the same script on Kubernetes 1.33 and 1.37 for every pull
request, in the `job-pods` jobs of [main.yaml](../../.github/workflows/main.yaml).

## Before you start

- Docker with about 4 CPUs, 8 GB of memory and 15 GB of disk space
- `kind` 0.33 or later, `kubectl`, `helm` 3 or later, `bash`, `curl` and `git`
- Access to Docker Hub, `ghcr.io`, `registry.k8s.io`, `proxy.golang.org` and GitHub

Linux and macOS work. On Windows, use WSL 2.

## Run it

```bash
cd demo/job-pods
./demo.sh up     # Creates the cluster, builds the images, installs a storage driver and an S3 server
./demo.sh all    # Runs all scenes
./demo.sh down   # Deletes the cluster
```

In CI, `up` takes about 4 minutes, `all` about 3 and `tests` about 5. The first run on
your computer takes longer if it has to download the images.

To present it, run one scene at a time and let it wait for the Enter key before each
command:

```bash
PAUSE=1 ./demo.sh setup blueprint
PAUSE=1 ./demo.sh backup restore
```

Run `setup` first. `isolation` looks at the pod that `failure` leaves behind. You can
repeat all scenes as often as you like.

`./demo.sh large` isn't part of `all`. It backs up 3 GiB, or the number of bytes in
`LARGE_SIZE`, prints how much memory `kando` needed for that, restores the stream and
compares its checksum. It takes a few minutes and 10 GB more disk space.

## The scenes

| Scene | What it proves | Look for | Code | Tests |
| --- | --- | --- | --- | --- |
| `setup` | The controller works without access to the whole cluster. | It can read `orders-db-backup`, but no other Secret of the app, and can't run commands in its pods. | [job-pods.yaml], [rbac.yaml] | [job_pods_test.go] |
| `blueprint` | A Blueprint is the official image and a plain `pg_dump`. | There is no `kando` and no storage profile in the command. | [postgres.yaml], [stream.go] | [examples_test.go] |
| `backup` | The size and path of the backup end up in the ActionSet. | The size in the ActionSet is the one in the storage. No pod or Secret is left. | [run.go], [job.go] | [stream_test.go] `TestBackupAndRestore` |
| `restore` | The data comes back. | The same million rows with the same checksum, after the table was dropped. | [run.go], [job.go] | [stream_test.go] `TestBackupAndRestore` |
| `failure` | A dump that fails halfway is a failed backup. | `CommandFailed`, and nothing was added to the storage. | [evaluate.go], [streamer_s3.go] | [stream_test.go] `TestCommandFailures`, `TestStorageFailures` |
| `isolation` | The image of the user can't get the storage credentials. | The search finds the login of the database, but not the key of the storage. `kubectl exec` is refused. | [build.go], [job-pods.yaml] | [build_test.go] |
| `before` | Blueprints of today still work. | A warning about the credentials in the command, and the Blueprint is accepted. | [credentials.go] | [credentials_test.go] |
| `kopia` | Encrypted backups, which share what they have in common. | The second backup stores less than the first. | [direct], [kopia.go] | [stream_test.go] `TestKopia`, [kopia_test.go] |
| `files` | The files on a volume, from a snapshot. | All files are back with the same checksums, and no temporary volume or snapshot is left. | [volume.go] | [volume_test.go] |
| `databases` | The same approach for MySQL and MongoDB. | The same data after the restore. | [mysql.yaml], [mongo.yaml] | This scene |

## The tests that need a cluster

```bash
./demo.sh tests
```

This runs the Go tests of job pods in a container on the network of the node, and the
tests that compare with the `kopia` program. Each has to pass, and none may be skipped. It
uninstalls Kanister, because the tests start their own controller. Run `./demo.sh setup`
afterwards to go on with the scenes.

The other tests need no cluster:

```bash
go test ./pkg/jobpod/... ./pkg/kandojob/... ./pkg/kandopipe/... ./pkg/datasocket/... \
  ./pkg/objectstore/... ./pkg/kopia/direct/... ./pkg/blueprint/... ./pkg/kanctl/...
```

## Settings

| Variable | Default | |
| --- | --- | --- |
| `PAUSE` | | `1` waits for the Enter key before each command |
| `KUBE_VERSION` | `v1.37.0` | The tag of the `kindest/node` image |
| `CLUSTER` | `kanister-demo` | The name of the kind cluster. `none` uses the current cluster of `kubectl`, whose nodes need the two images below. Run `./demo.sh drivers` there instead of `up` |
| `CONTROLLER_IMAGE`, `KANDO_IMAGE` | `ghcr.io/kanisterio/…:demo` | The names of the images |

## If something goes wrong

- **`up` can't pull an image.** Docker Hub limits downloads. Run `docker login` and try again.
- **A scene stops with ✗.** It shows the ActionSet and the log of the controller. Look at
  `kubectl -n kanister-backups get pods` too: failed pods stay for an hour. Point `kubectl`
  at the cluster with `export KUBECONFIG=$PWD/build/kubeconfig`.
- **Start over:** `./demo.sh down` and `./demo.sh up`.

The credentials in `manifests/` are only for this demo. The storage is
[S3Mock](https://github.com/adobe/S3Mock), which keeps nothing and checks no credentials.

[job-pods.yaml]: ../../helm/kanister-operator/templates/job-pods.yaml
[rbac.yaml]: ../../helm/kanister-operator/templates/rbac.yaml
[job_pods_test.go]: ../../pkg/testing/helm/job_pods_test.go
[postgres.yaml]: blueprints/postgres.yaml
[mysql.yaml]: blueprints/mysql.yaml
[mongo.yaml]: blueprints/mongo.yaml
[stream.go]: ../../pkg/function/stream.go
[examples_test.go]: ../../pkg/blueprint/validate/examples_test.go
[run.go]: ../../pkg/jobpod/run.go
[job.go]: ../../pkg/kandojob/job.go
[evaluate.go]: ../../pkg/jobpod/evaluate.go
[build.go]: ../../pkg/jobpod/build.go
[build_test.go]: ../../pkg/jobpod/build_test.go
[streamer_s3.go]: ../../pkg/objectstore/streamer_s3.go
[stream_test.go]: ../../pkg/controller/stream_test.go
[credentials.go]: ../../pkg/blueprint/validate/credentials.go
[credentials_test.go]: ../../pkg/blueprint/validate/credentials_test.go
[direct]: ../../pkg/kopia/direct
[kopia.go]: ../../pkg/kandojob/kopia.go
[kopia_test.go]: ../../pkg/kandojob/kopia_test.go
[volume.go]: ../../pkg/jobpod/volume.go
[volume_test.go]: ../../pkg/controller/volume_test.go
