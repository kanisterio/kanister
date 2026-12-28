# Blueprints with job pods {#job-pods-examples}

These Blueprints back up a database with the official image of that database. The
image never gets the storage credentials, and no credentials are part of a command.
Read [Job pods](job-pods) first for the setup.

All of them expect a StatefulSet called `orders`, a Service `orders` in the same
namespace, and a [Profile](architecture#profiles) for the storage. Kanister needs
access to the Secret with the login, see
[Give access to an app](job-pods#give-access-to-an-app).

Restores here overwrite the data in the database. Try them with a copy first.

## Change an existing Blueprint

::: v-pre

Many Blueprints put the storage credentials and the database password into a shell
command, for example with `{{ toJson .Profile }}`. Everybody who can read pods in
that namespace can then read them. The webhook and `kanctl validate blueprint` warn
about such phases. To change one:

| Before | After |
| ------ | ----- |
| `KubeTask` with a `mysql-sidecar` or `postgres-kanister-tools` image | `StreamBackup` with the image of the database |
| `mysqldump ... \| kando location push --profile '{{ toJson .Profile }}' --path "$path" -` | `mysqldump ...`, with `path` as an argument of the function |
| `kando location pull ... - \| mysql ...` | `StreamRestore` with `mysql ...` |
| `kando location delete ...` | `LocationDelete` |
| `objects` and `{{ .Phases.dump.Secrets.login.Data.password }}` | `env` with `secretKeyRef`, or a file from a `secret` volume |
| `{{ .StatefulSet.Name }}` in a script | `env` with that value, and `"$NAME"` in the script |
| `kando output path "$path"` | `{{ .Phases.dump.Output.path }}`. The function sets it. |

:::

Remove `gzip` only if you want to. If you keep it, the script needs `pipefail`, and
backups from the old Blueprint can be restored with the new one if it runs the same
steps in reverse.

## PostgreSQL

The Secret `orders-db-backup` has the keys `username` and `password`.

```yaml
apiVersion: cr.kanister.io/v1alpha1
kind: Blueprint
metadata:
  name: postgres-stream
  namespace: kanister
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
        path: "postgres/{{ .StatefulSet.Namespace }}/{{ .StatefulSet.Name }}/{{ .Time }}"
        timeout: 2h
        container:
          image: postgres:17-alpine
          command: ["pg_dump", "--format=custom"]
          securityContext: {runAsUser: 70}
          env:
          - {name: PGHOST, value: "{{ .StatefulSet.Name }}.{{ .StatefulSet.Namespace }}.svc"}
          - {name: PGDATABASE, value: postgres}
          - name: PGUSER
            valueFrom: {secretKeyRef: {name: orders-db-backup, key: username}}
          - name: PGPASSWORD
            valueFrom: {secretKeyRef: {name: orders-db-backup, key: password}}
  restore:
    inputArtifactNames: ["dump"]
    phases:
    - func: StreamRestore
      name: load
      args:
        path: "{{ .ArtifactsIn.dump.KeyValue.path }}"
        timeout: 4h
        container:
          image: postgres:17-alpine
          # One transaction means that a failed restore changes nothing.
          command:
          - pg_restore
          - --clean
          - --if-exists
          - --single-transaction
          - --exit-on-error
          - --dbname=postgres
          securityContext: {runAsUser: 70}
          env:
          - {name: PGHOST, value: "{{ .StatefulSet.Name }}.{{ .StatefulSet.Namespace }}.svc"}
          - name: PGUSER
            valueFrom: {secretKeyRef: {name: orders-db-backup, key: username}}
          - name: PGPASSWORD
            valueFrom: {secretKeyRef: {name: orders-db-backup, key: password}}
  delete:
    inputArtifactNames: ["dump"]
    phases:
    - func: LocationDelete
      name: remove
      args:
        artifact: "{{ .ArtifactsIn.dump.KeyValue.path }}"
```

## MySQL

The Secret `orders-mysql-backup` has a file `my.cnf` with the login:

```ini
[client]
host=orders.orders.svc
user=backup
password="..."
```

```yaml
apiVersion: cr.kanister.io/v1alpha1
kind: Blueprint
metadata:
  name: mysql-stream
  namespace: kanister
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
        path: "mysql/{{ .StatefulSet.Namespace }}/{{ .StatefulSet.Name }}/{{ .Time }}.sql.gz"
        timeout: 2h
        container:
          image: mysql:8.4
          command:
          - bash
          - -c
          - |
            set -euo pipefail
            mysqldump --defaults-extra-file=/etc/mysql-login/my.cnf \
              --single-transaction --no-tablespaces --databases "$DATABASE" | gzip
          securityContext: {runAsUser: 999}
          env:
          - {name: DATABASE, value: shop}
          volumeMounts:
          - {name: login, mountPath: /etc/mysql-login, readOnly: true}
        pod:
          volumes:
          - name: login
            secret: {secretName: orders-mysql-backup}
  restore:
    inputArtifactNames: ["dump"]
    phases:
    - func: StreamRestore
      name: load
      args:
        path: "{{ .ArtifactsIn.dump.KeyValue.path }}"
        timeout: 4h
        container:
          image: mysql:8.4
          command:
          - bash
          - -c
          - |
            set -euo pipefail
            gunzip | mysql --defaults-extra-file=/etc/mysql-login/my.cnf
          securityContext: {runAsUser: 999}
          volumeMounts:
          - {name: login, mountPath: /etc/mysql-login, readOnly: true}
        pod:
          volumes:
          - name: login
            secret: {secretName: orders-mysql-backup}
  delete:
    inputArtifactNames: ["dump"]
    phases:
    - func: LocationDelete
      name: remove
      args:
        artifact: "{{ .ArtifactsIn.dump.KeyValue.path }}"
```

## MongoDB

The Secret `orders-mongo-backup` has a file `login.yaml` with one line, such as
`uri: mongodb://backup:password@orders.orders.svc/?authSource=admin`.

```yaml
apiVersion: cr.kanister.io/v1alpha1
kind: Blueprint
metadata:
  name: mongo-stream
  namespace: kanister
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
        path: "mongo/{{ .StatefulSet.Namespace }}/{{ .StatefulSet.Name }}/{{ .Time }}.archive.gz"
        timeout: 2h
        container:
          image: mongo:8
          command: ["mongodump", "--config=/etc/mongo-login/login.yaml", "--archive", "--gzip"]
          securityContext: {runAsUser: 999}
          volumeMounts:
          - {name: login, mountPath: /etc/mongo-login, readOnly: true}
        pod:
          volumes:
          - name: login
            secret: {secretName: orders-mongo-backup}
  restore:
    inputArtifactNames: ["dump"]
    phases:
    - func: StreamRestore
      name: load
      args:
        path: "{{ .ArtifactsIn.dump.KeyValue.path }}"
        timeout: 4h
        container:
          image: mongo:8
          command: ["mongorestore", "--config=/etc/mongo-login/login.yaml", "--archive", "--gzip", "--drop"]
          securityContext: {runAsUser: 999}
          volumeMounts:
          - {name: login, mountPath: /etc/mongo-login, readOnly: true}
        pod:
          volumes:
          - name: login
            secret: {secretName: orders-mongo-backup}
  delete:
    inputArtifactNames: ["dump"]
    phases:
    - func: LocationDelete
      name: remove
      args:
        artifact: "{{ .ArtifactsIn.dump.KeyValue.path }}"
```
