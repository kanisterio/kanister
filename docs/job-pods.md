# Job pods {#job-pods}

`StreamBackup` and `StreamRestore` run a backup tool in an image that you
choose, and move the data to or from object storage without giving that image
the storage credentials. `StreamDelete` deletes backups that were stored with
[Kopia](#store-backups-with-kopia). `BackupVolume` and `RestoreVolume` do the
same for the [files on a volume](#back-up-the-files-on-a-volume), and need no image.

Each run has its own pod with two containers:

- `backup` runs your command in your image. It gets the database login, but not
  the storage credentials. The image needs nothing from Kanister.
- `kando` holds the storage credentials. It accepts the data over a local
  socket, and stores it at the location of the Profile.

The pod has no access to the Kubernetes API.

These functions need Kubernetes 1.33 or later.

## Set up the backup namespace

By default, job pods run in a namespace that is only for them. Name it when you
install Kanister:

```bash
helm upgrade --install kanister kanister/kanister-operator \
  --namespace kanister --create-namespace \
  --set jobPods.namespace=kanister-backups \
  --set jobPods.createNamespace=true
```

The chart creates that namespace with the `restricted` Pod Security level, and
gives the controller the access that it needs there. It also adds an admission
policy, so that nobody else can create pods in the namespace or run commands in
them. If you create the namespace yourself, leave out `jobPods.createNamespace`.

Give only admins access to this namespace. It holds copies of credentials while
jobs run.

The namespace can't be the one that Kanister runs in. Without a backup
namespace, jobs can run only in the namespace of the app.

### Settings

These Helm values are below `jobPods`:

| Value | What it does |
| ----- | ------------ |
| `namespace` | The backup namespace |
| `createNamespace` | Creates that namespace |
| `onlyController` | Adds the admission policy |
| `defaultTimeout` | The longest time a pod runs if the Blueprint sets no `timeout` |
| `kando` | Image, pull policy and resources of the `kando` container |
| `maxResources` | The most that a container can request or use. A container without a limit gets this one. |
| `allowedImages` | The images that Blueprints can use, such as `registry.example.com/backup/*`. An empty list allows all images. |
| `allowedPriorityClasses` | The priority classes that Blueprints can use |
| `defaults` | Values for the `container` and `pod` arguments that apply if the Blueprint sets nothing else |
| `pod` | `dnsPolicy`, `dnsConfig`, `hostAliases`, `schedulerName` and `hostUsers`. Blueprints can't set these. |
| `pipeDelivery` | `initContainer` copies the `kando-pipe` program into the pod. `auto` mounts it from the `kando` image on Kubernetes 1.36 or later, which every node has to support. |
| `failedPods` | How long failed pods are kept. `policy: ttl` keeps each one for `ttl`. `policy: keepLast` keeps the last `keep` pods of each app and action. |
| `fileBackups` | Turns on [`BackupVolume` and `RestoreVolume`](#back-up-the-files-on-a-volume) |
| `appEvents` | Creates an event in the namespace of the app when a job fails |

Changes apply to new runs, without a restart of the controller.

The memory that `kando` needs grows with the size of the backup: about 200 MiB
for a backup of up to 100 GB, and 1200 MiB for 1 TB. Set
`jobPods.kando.resources`, or `kandoResources` in a Blueprint.

## Give access to an app

The admin of an app decides which Secrets and ConfigMaps Kanister can read. This
`Role` allows the backup of a StatefulSet called `orders`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kanister-backup-inputs
  namespace: orders
rules:
- apiGroups: [""]
  resources: ["secrets", "configmaps"]
  resourceNames: ["orders-db-backup"]
  verbs: ["get"]
# To report failures in this namespace
- apiGroups: [""]
  resources: ["events"]
  verbs: ["create"]
# Kanister reads the target of the ActionSet and its pods
- apiGroups: ["apps"]
  resources: ["statefulsets"]
  resourceNames: ["orders"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["list"]
```

Bind it to the ServiceAccount of Kanister:

```bash
kubectl create rolebinding kanister-backup-inputs --role=kanister-backup-inputs \
  --serviceaccount=<release-namespace>:<release-name>-kanister-operator \
  --namespace=orders
```

All Secrets and ConfigMaps of the action have to be in the namespace of the app.
Use a database user for backups that can only read, and another one for restores.

The database has to accept connections from the backup namespace. Kanister sets
the label `kanister.io/app-namespace` on each job pod, so that a network policy
can allow only the jobs of this app:

```yaml
ingress:
- from:
  - namespaceSelector:
      matchLabels:
        kubernetes.io/metadata.name: kanister-backups
    podSelector:
      matchLabels:
        kanister.io/app-namespace: orders
```

### Run a job in the namespace of the app

Set `jobNamespace` in the ActionSet. It can be only the namespace of the app or
the backup namespace.

```yaml
spec:
  actions:
  - name: backup
    blueprint: postgres-stream
    jobNamespace: orders
    object:
      kind: StatefulSet
      name: orders
      namespace: orders
```

Everybody who can read Secrets or create pods in that namespace can then get the
storage credentials of the job. Use credentials that work only for this app.

`kanctl create actionset` has the flag `--job-namespace` for this. An ActionSet that it
creates `--from` another one runs in the same namespace as that one.

The controller needs more access for this:

```bash
kubectl create rolebinding kanister-job-pods \
  --clusterrole=<release-name>-kanister-operator-job-pods \
  --serviceaccount=<release-namespace>:<release-name>-kanister-operator \
  --namespace=orders
```

## Limit the access of the controller

The chart gives the controller access to all Kanister resources, volume
snapshots and persistent volumes in the cluster. If your Blueprints use only
functions with job pods, turn that off:

```bash
--set rbac.clusterWide.resources=false \
--set rbac.clusterWide.volumes=false \
--set 'rbac.storageSecrets={orders-storage}'
```

The controller then manages the Kanister resources of its own namespace, and
reads only the listed Secrets there.

## Write a Blueprint

The `container` and `pod` arguments use the field names of Kubernetes. This is a
backup of PostgreSQL:

```yaml
actions:
  backup:
    outputArtifacts:
      dump:
        keyValue:
          path: "{{ .Phases.dump.Output.path }}"
    phases:
    - func: StreamBackup
      name: dump
      args:
        path: "postgres/{{ .StatefulSet.Name }}/{{ .Time }}"
        timeout: 2h
        container:
          image: postgres:17-alpine
          command: ["pg_dump", "--format=custom"]
          securityContext: {runAsUser: 70}
          env:
          - name: PGPASSWORD
            valueFrom:
              secretKeyRef: {name: orders-db-backup, key: password}
          - name: PGHOST
            valueFrom:
              configMapKeyRef: {name: orders-db-backup, key: host}
```

[Blueprints with job pods](job-pods-examples) has complete examples for PostgreSQL,
MySQL and MongoDB, and shows how to change an existing Blueprint.

### How a command sends its data

- With `stream: stdout`, which is the default, the command writes the backup to
  its standard output. If it fails, nothing is saved.
- With `stream: socket`, the command sends the data itself, to the socket in
  `KANISTER_DATA_SOCKET`:

  ```yaml
  command:
  - bash
  - -c
  - |
    set -euo pipefail
    mysqldump --all-databases | gzip |
      curl -sS --fail --unix-socket "$KANISTER_DATA_SOCKET" -T - http://kando/v1/data
  ```

A restore uses `stream: stdin` or `stream: socket` in the same way.

::: warning
Kanister sees only the exit code of the command. Without `pipefail`, a shell
script hides the failure of the first program in a pipe, and a partial backup
looks complete.
:::

### Store backups with Kopia

`StreamBackup` stores a backup as one object by default. With `format: kopia`, it
adds a snapshot to a [Kopia](https://kopia.io) repository instead. The repository
is encrypted, and stores the parts that several backups have in common only once.

First create a password for the repository of each app, in the namespace of
Kanister:

```bash
kubectl create secret generic orders-kopia --namespace kanister \
  --from-literal=password="$(openssl rand -base64 32)"
```

::: danger
Without this password, all backups in the repository are lost. Keep a copy of it
in a safe place outside the cluster.
:::

If you [limited the access of the controller](#limit-the-access-of-the-controller),
add the Secret to `rbac.storageSecrets`.

`kopia` then replaces the `path` argument. The first backup creates the
repository:

```yaml
actions:
  backup:
    outputArtifacts:
      dump:
        keyValue:
          repositoryPath: "{{ .Phases.dump.Output.repositoryPath }}"
        kopiaSnapshot: "{{ .Phases.dump.Output.kopiaSnapshot }}"
    phases:
    - func: StreamBackup
      name: dump
      args:
        format: kopia
        kopia:
          repositoryPath: "kopia/{{ .StatefulSet.Namespace }}/{{ .StatefulSet.Name }}"
          passwordSecret: {name: orders-kopia, key: password}
        container:
          image: postgres:17-alpine
          command: ["pg_dump", "--format=custom", "--compress=0"]
  delete:
    inputArtifactNames: ["dump"]
    phases:
    - func: StreamDelete
      name: remove
      args:
        format: kopia
        kopia:
          repositoryPath: "{{ .ArtifactsIn.dump.KeyValue.repositoryPath }}"
          snapshot: "{{ .ArtifactsIn.dump.KopiaSnapshot }}"
          passwordSecret: {name: orders-kopia, key: password}
```

`StreamRestore` has the same `kopia` arguments as `StreamDelete`.

- Turn off the compression of your backup tool, as in this example. Kopia can't
  find common parts in compressed data.
- Use one repository for each app. Then the password of one app can't open the
  backups of another.
- Kanister doesn't run the maintenance of Kopia. Until an admin runs it, a deleted
  snapshot still uses space. Connect with the Kopia CLI, claim the maintenance once
  with `kopia maintenance set --owner=me`, and then run
  `kopia maintenance run --full` regularly.
- The endpoint of an S3 Profile can't have a path.

If the Profile is for a Kopia server, set `format: kopia` and `path`. The server has
the storage credentials and the password, so `repositoryPath` and `passwordSecret`
aren't allowed. Restore and delete need only `kopia.snapshot`.

### Rules for commands and fields

- `command` and `args` can't have templates in double braces. Pass values with `env`
  instead. Then they can't change the command.
- `$(NAME)` isn't filled in. A script can read `"$NAME"`.
- References to Secrets and ConfigMaps always mean the namespace of the app.
- Containers can't run as root. Set `securityContext.runAsUser` if the image does.
- Unknown fields, and fields that weaken the isolation of the pod, are refused.

These fields are allowed:

| Argument | Fields |
| -------- | ------ |
| `container` | `image`, `command`, `args`, `env`, `envFrom`, `volumeMounts`, `workingDir`, `imagePullPolicy`, `resources`, `securityContext` |
| `pod` | `nodeSelector`, `affinity`, `tolerations`, `topologySpreadConstraints`, `priorityClassName`, `runtimeClassName`, `imagePullSecrets`, `volumes` |

`volumes` can be of the type `secret`, `configMap` or `emptyDir`. An `emptyDir`
needs a `sizeLimit`. The Secrets in `imagePullSecrets` have to exist in the
namespace of the job.

An ActionSet can change resources and scheduling for one run with `podOverride`:

```yaml
podOverride:
  nodeSelector: {disk: fast}
  containers:
  - name: backup
    resources: {limits: {memory: 2Gi}}
  - name: kando
    resources: {limits: {memory: 1Gi}}
```

## Back up the files on a volume

`BackupVolume` copies the files on a volume of the app to a Kopia repository. It
takes a CSI snapshot of the volume first, opens it as a temporary volume in the
backup namespace, and reads that. `RestoreVolume` writes the files to a new volume
and gives it to a new `PersistentVolumeClaim` in the namespace of the app. Existing
files are never overwritten.

Use it for plain files, such as uploads. A snapshot has the state of the volume as
if the power had failed, so a dump is better for a database.

### Turn file backups on

You need a storage driver that supports snapshots, and a `VolumeSnapshotClass` with
`deletionPolicy: Delete`. File backups are off by default:

```bash
--set jobPods.fileBackups=true
```

::: warning

Snapshot contents and persistent volumes don't belong to a namespace. With a
backup namespace, this setting gives the controller access to them in the whole
cluster, and the admins of the apps can't limit that. Whoever controls the
controller could open the snapshots of every app.

:::

If you leave `jobPods.namespace` empty and always run jobs in the
[namespace of the app](#run-a-job-in-the-namespace-of-the-app), the controller gets
only read access to snapshot classes.

The admin of the app then adds these rules to the
[`Role`](#give-access-to-an-app). They cover every volume in the namespace, because
Kubernetes can't limit the creation of snapshots to one volume:

```yaml
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["get"]
- apiGroups: ["snapshot.storage.k8s.io"]
  resources: ["volumesnapshots"]
  verbs: ["get", "create", "delete"]
# Only for a restore
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["list", "create", "patch", "delete"]
```

### Back up and restore files

```yaml
actions:
  backup:
    outputArtifacts:
      files:
        keyValue:
          repositoryPath: "{{ .Phases.save.Output.repositoryPath }}"
        kopiaSnapshot: "{{ .Phases.save.Output.kopiaSnapshot }}"
    phases:
    - func: BackupVolume
      name: save
      args:
        volumeClaim: orders-uploads
        snapshotClass: csi-snapshots
        runAs: {user: 1000, group: 1000}
        timeout: 2h
        kopia:
          repositoryPath: "kopia/{{ .StatefulSet.Namespace }}"
          passwordSecret: {name: orders-kopia, key: password}
  restore:
    inputArtifactNames: [files]
    phases:
    - func: RestoreVolume
      name: load
      args:
        volumeClaim: orders-uploads-restored
        storageClass: fast
        size: 50Gi
        runAs: {user: 1000, group: 1000}
        timeout: 2h
        kopia:
          repositoryPath: "{{ .ArtifactsIn.files.KeyValue.repositoryPath }}"
          snapshot: "{{ .ArtifactsIn.files.KopiaSnapshot }}"
          passwordSecret: {name: orders-kopia, key: password}
```

After a restore, change the workload to use the new claim. Delete a backup with
[`StreamDelete`](functions#streamdelete). Volumes and database backups can share a
repository.

### Limits of file backups

- All files need the same owner, given in `runAs`. It can't be root. A run fails if
  a file can't be read, or can't get its owner back.
- Permissions, times and symbolic links are kept. Access control lists and other
  extended attributes aren't, and hard links become separate files.
- The owner and permissions of the top folder of the volume aren't restored.
- Sockets, pipes, devices, and a `lost+found` folder of root are left out.
- Some storage, such as certain NFS drivers, ignores `fsGroup`. A restore to a new
  volume that belongs to root then fails.
- One phase backs up one volume. Raw block volumes aren't supported.
- Some storage copies the whole volume for each run. It then needs space and quota
  for a second volume. The time for that doesn't count as a pod that can't start,
  but it is limited by `timeout`, too.
- A failed pod isn't kept, because Kubernetes would then keep the temporary volume.
  The end of its log is in the log of the controller.

Temporary snapshots and volumes have the label `kanister.io/job`. The controller
deletes them after each run, and after a restart those of an interrupted run. If it
can't, the ActionSet says so, and you find them like this:

```bash
kubectl get pvc,volumesnapshot --all-namespaces --selector=kanister.io/job
kubectl get pv,volumesnapshotcontent --selector=kanister.io/job
```

## Find out about failures

`kubectl describe actionset` shows the `run` of each phase: the pod, its
namespace, the path of the backup, and a reason code if it failed.

| Reason | Typical cause |
| ------ | ------------- |
| `InputNotReadable` | A Secret or ConfigMap is missing, or Kanister has no access to it |
| `PodRejected` | A field, image or namespace isn't allowed, or the cluster refused the pod |
| `PodNotStarted` | The image can't be pulled, or no node fits |
| `CommandFailed` | The command failed |
| `CommandOutOfMemory` | The command used more memory than its limit. If Kubernetes doesn't notice why the command was killed, the reason is `CommandFailed`, with exit code 137 |
| `NoDataSaved` | The command succeeded, but sent no data |
| `UploadFailed` | The storage refused the backup or wasn't reachable |
| `RepositoryUnavailable` | The Kopia repository doesn't exist, isn't reachable or has another password |
| `DownloadFailed` | The backup couldn't be read |
| `SnapshotFailed` | The volume or snapshot class doesn't exist, or the storage couldn't take the snapshot |
| `VolumeNotReady` | The temporary or restored volume couldn't be created, or the claim for a restore exists already |
| `FilesUnreadable` | `runAs` isn't the owner of all files |
| `FilesNotRestored` | A file couldn't be written, or couldn't get its owner |
| `DeleteFailed` | The snapshot couldn't be deleted |
| `KandoFailed` | The `kando` container failed or ran out of memory |
| `TimedOut` | The run took longer than its timeout |
| `PodLost` | The pod was deleted or evicted, or its node failed |
| `ControllerRestarted` | The controller stopped during the run |
| `Canceled` | The ActionSet was deleted during the run |
| `InternalError` | Something else went wrong. The log of the controller has the details. |

The output of the command isn't copied to the ActionSet or to the log of the
controller, because it can have data or credentials in it. Read it in the pod,
which is kept for an hour by default:

```bash
kubectl --namespace kanister-backups logs <pod> --container backup
```

If `leftBehind` is `true`, a partial backup is still at `path` and couldn't be
deleted.

A restore that failed can leave a database partly restored. Restore into a new
database, or let the tool use a single transaction.

### Metrics

With `controller.metrics.enabled=true`, the controller has these metrics:

- `kanister_job_runs_total` counts runs by `operation`, `result` and `reason`.
- `kanister_last_good_backup_timestamp_seconds` is the time of the last good
  backup, by `app_namespace`.

Alert if the last good backup is too old, and also if the metric is missing.
