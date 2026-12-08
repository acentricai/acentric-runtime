# Kubernetes

The server as a StatefulSet of one, on a volume of its own, with
[Kustomize](https://kustomize.io), which `kubectl` has.

| Folder     | What                                                                            |
| ---------- | ------------------------------------------------------------------------------- |
| `base`     | The server alone: its namespace, StatefulSet, Service and settings.             |
| `gateway`  | The base, behind a Gateway of the cluster's (Gateway API): an HTTPRoute.        |
| `ingress`  | The base, behind an Ingress controller's Ingress.                               |
| `postgres` | The server on a Postgres database of yours, as a Deployment of one, and its blobs' volume. |

## Why it is as it is

- **One replica, always.** What the server keeps is one SQLite database on one volume. A
  StatefulSet of one stops its pod before it starts the next, so an upgrade never has two
  servers on that volume. Never scale it up, and give it no autoscaler. On Postgres, a second
  server waits for the database and is refused: the Deployment is `Recreate`.
- **A block volume.** `ReadWriteOnce`, of the cluster's default storage class, or one you name.
  Not a network file system. Backups are on a volume of their own.
- **No Service variables.** Kubernetes gives a pod a variable for each Service of its
  namespace, which would set `ACENTRIC_*` settings of the server's. `enableServiceLinks: false`
  keeps them out.
- **Non-root,** with no privileges and no capabilities. Its metrics are on a port of the pod's
  own, `9090`, which no Service has.

## Running it

```sh
kubectl create namespace acentric
kubectl -n acentric create secret generic acentric-keys \
  --from-literal=secret-key="$(openssl rand -hex 32)" \
  --from-literal=admin-key="$(openssl rand -hex 24)"
```

The server reads them as files of that Secret, mounted for its group alone, not as variables
of its environment. Keep a copy of the secrets key somewhere other than the cluster. In a folder
of your own, a `kustomization.yaml` that takes one of these and sets the version and the
address:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - https://github.com/acentricai/acentric-runtime//deploy/kubernetes/gateway?ref=v0.0.1
images:
  - name: ghcr.io/acentricai/acentric-runtime
    newTag: 0.0.1
configMapGenerator:
  - name: acentric-settings
    behavior: merge
    literals:
      - ACENTRIC_PUBLIC_URL=https://engine.example.com
```

With the Gateway's name and namespace, and the name people use, set in a patch of the
HTTPRoute (or the Ingress's host, class and certificate): `kubectl apply -k .`. The setup token
is in `kubectl -n acentric logs acentric-server-0`; the API takes the admin key as a bearer.

On Postgres, take `postgres` instead, with a Secret `acentric-postgres` whose `database-url` is
the database's URL. Its own backups are off there: back the database up with Postgres' tools,
and the volume `acentric-blobs` with the cluster's.

## Backups

The server backs itself up every day, and before an upgrade, onto its volume `backups`
([backups.md](../../docs/self-hosting/backups.md)). A backup to keep outside the cluster:

```sh
kubectl -n acentric exec acentric-server-0 -- acentric-server backup - > "acentric-$(date -u +%F).tar"
```

To have each copied to a bucket as well, off the cluster, add `ACENTRIC_BACKUP_URL` (such as
`s3://my-bucket/acentric`) and `AWS_REGION` to the settings in the `configMapGenerator`. The
server reaches the bucket with the pod's identity on EKS (IRSA or Pod Identity, with a
ServiceAccount of your own), or with `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` from a
Secret of your own, given to the container by `envFrom` in a patch; at another store,
`AWS_ENDPOINT_URL_S3` too. One there is put back as below, with its `s3://` URL after `restore`
in place of `-`, and no stdin.

To put one back: stop the server, and run the restore in a pod of its own on the server's
volume, with the backup on its stdin.

```sh
kubectl -n acentric scale statefulset/acentric-server --replicas=0
kubectl -n acentric wait --for=delete pod/acentric-server-0
kubectl -n acentric run acentric-restore --rm -i --restart=Never \
  --image=ghcr.io/acentricai/acentric-runtime:0.0.1 --overrides='{
    "spec": {
      "enableServiceLinks": false,
      "securityContext": { "runAsNonRoot": true, "runAsUser": 10001, "runAsGroup": 10001, "fsGroup": 10001 },
      "volumes": [
        { "name": "data", "persistentVolumeClaim": { "claimName": "data-acentric-server-0" } },
        { "name": "keys", "secret": { "secretName": "acentric-keys", "defaultMode": 288 } }
      ],
      "containers": [{
        "name": "acentric-restore", "image": "ghcr.io/acentricai/acentric-runtime:0.0.1",
        "stdin": true, "stdinOnce": true, "args": ["restore", "-"],
        "env": [{ "name": "ACENTRIC_SECRET_KEY_FILE", "value": "/run/secrets/acentric/secret-key" }],
        "volumeMounts": [
          { "name": "data", "mountPath": "/var/lib/acentric" },
          { "name": "keys", "mountPath": "/run/secrets/acentric", "readOnly": true }
        ]
      }]
    }
  }' < acentric-2026-12-08.tar
kubectl -n acentric scale statefulset/acentric-server --replicas=1
```

## Upgrading

Read the new version's notes in [CHANGELOG.md](../../CHANGELOG.md). Then set the new version in
your `kustomization.yaml`, in the resource's `?ref=` and in `newTag` alike, so that the recipe and
the image are of one version, and:

```sh
kubectl apply -k .
kubectl -n acentric rollout status statefulset/acentric-server --timeout=30m
kubectl -n acentric logs -f acentric-server-0
```

The StatefulSet stops the server, and starts the new version on its volume. A version that
changes the database backs it up first, then changes it: its log says each. Meanwhile the pod
is live and not ready, so the Service sends it nothing and the probes leave it be, however long
it takes. It is done when the pod is ready, and its log says
`acentric-server <version> listening`.

To go back, put back the backup it took before it changed the database, with the version you
had. Its name ends `-before-upgrade-<new version>.tar`, on the volume `backups-acentric-server-0`
(`kubectl -n acentric exec acentric-server-0 -- ls /backups`), or in the bucket. Set the version
back in `kustomization.yaml` and apply it; the pod of that version does not start on the changed
database, and says so. Then put the backup back as above, with the image of the version you
had: by its URL in the bucket, or with the claim `backups-acentric-server-0` mounted at
`/backups` in the restore's pod and the backup's path after `restore` in place of `-`.

## What is in front

Whatever ends HTTPS must:

- pass WebSockets, for machines' daemons;
- not buffer responses, for actors' event streams;
- leave a connection open with nothing sent for an hour, not a minute;
- take a request of 40 MB, for a deployment's code.

The HTTPRoute sets its timeouts to none. The Ingress has the NGINX controllers' annotations
for all four: another controller has its own for each.

## Tested

`test.sh` puts the base on a cluster and checks, through a port-forward, its version, that its
keys are no variables, that its backups are on their own volume and its metrics on no Service,
that an agent deploys, an actor's events, and that a machine's daemon enrols and stays
connected. Then it deletes the pod, and checks that what the server kept is there and the daemon
connects again; and takes a backup, and puts it back as above. CI runs it on kind.
