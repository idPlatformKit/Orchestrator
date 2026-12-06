# `App`

An application of a tenant, in one of its environments: its processes (components) and the services they use. The `spec` is what the app's repository describes in its `app.yaml`, plus the images its CI built. The developer never writes a Kubernetes manifest or a claim. ([#24](https://github.com/idPlatformKit/Orchestrator/issues/24))

```yaml
apiVersion: platform.idplatformkit.io/v1alpha1
kind: App
metadata:
  name: hello
  namespace: demo-team-staging          # <tenant>-<environment>
spec:
  images:                               # written by the app's CI, by digest
    hello: ghcr.io/idplatformkit/hello@sha256:15abb83b...
  services:
    db: { type: postgres }
  components:
    web:                                # a Deployment, published over HTTPS
      image: hello
      port: 8080
      env:
        DATABASE_URL: ${services.db.url}
      expose: { path: / }
    cleanup:                            # a CronJob
      image: hello
      command: [/hello, cleanup]
      schedule: "0 3 * * *"
      env:
        DATABASE_URL: ${services.db.url}
  migrate:                              # a Job, before a new version rolls out
    image: hello
    command: [/hello, migrate]
    env:
      DATABASE_URL: ${services.db.url}
```

This is a **prototype**: three shapes of components (a process exposed over HTTP, a process without a port, such as a worker, and a scheduled task), a migration, and one kind of service (`postgres`). `components` and `services` are maps, so the other shapes of #24 (gRPC, more services) can be added without breaking the format.

## What it composes

| From | Composed | Name | Notes |
|---|---|---|---|
| each service | `PostgresDatabase` | `<app>-<service>` | Its connection details in the Secret `<app>-<service>-conn`. The platform API, not its managed resources: the `PostgresDatabase` composition still decides how a database is provided. `deletionPolicy: Retain` unless the service's deletion is confirmed (see [Protecting the data](#protecting-the-data)) |
| each component | `Deployment` | `<app>-<component>` | Created once the services it uses are `Ready` (see below) |
| each component with a `schedule` | `CronJob`, instead of the `Deployment` | `<app>-<component>` | See [Workers, scheduled tasks and migrations](#workers-scheduled-tasks-and-migrations) |
| `migrate` | `Job` | `<app>-migrate-<hash>` | Must succeed before the components get new images |
| each component with a `port` | `Service` | `<app>-<component>` | Probes on `/healthz` (liveness) and `/readyz` (readiness) |
| each component with `expose` | `NetworkPolicy` | `<app>-<component>-from-gateway` | The tenant's namespaces only accept traffic from their own pods: this lets the Gateway's proxy in, on that port only |
| the exposed components | `HTTPRoute` | `<app>` | On the platform Gateway, `https://<app>-<namespace>.127.0.0.1.nip.io`, one rule per component's `path` |
| each component, in prod | `PodDisruptionBudget` | `<app>-<component>` | `maxUnavailable: 1` |

Every object is labelled `platform.idplatformkit.io/app` (and `/component`), and `app.kubernetes.io/name` and `/component`.

### Environments

The function reads the environment from the namespace's `platform.idplatformkit.io/environment` label, set by the `Tenant` composition ([environments.md](../environments.md)). It asks Crossplane for the `Namespace` as a required resource. An `App` in a namespace without that label is refused: `namespace "default" isn't a tenant's environment`.

| | staging | prod |
|---|---|---|
| Replicas of each component | 1 | 2 |
| `PodDisruptionBudget` | no | yes |
| Images | any | by digest, refused otherwise by Kyverno's `prod-images-by-digest` |

The containers run with the `restricted` Pod Security settings in **every** environment (non-root, no privilege escalation, all capabilities dropped, `RuntimeDefault` seccomp), so that what runs in staging runs in prod. Each one requests `cpu: 50m` and `memory: 64Mi` and is limited to `256Mi` unless the component's `resources` say otherwise, as Kyverno's `tenant-require-resources` requires.

### Service outputs in env

A value can reference a service's outputs, `${services.<name>.<output>}`. For `postgres`:

| Output | Example | Read from |
|---|---|---|
| `host`, `port`, `database`, `username`, `password` | `postgres-server-postgresql.postgres-system.svc.cluster.local` | the connection Secret's `host`, `port`, `dbname`, `username`, `password` |
| `url` | `postgres://user:pass@host:5432/db` (Go, Node, Python) | built from the others |
| `jdbcUrl` | `jdbc:postgresql://host:5432/db` (Spring Boot, with `username` and `password` separately) | built from the others |

The function never reads a Secret: it writes references, and the kubelet resolves them when it starts the container.

- A value that is exactly one plain output becomes a `secretKeyRef`.
- A built output, or a value mixing text and outputs, reads each output into a helper variable, `IDPK_<SERVICE>_<KEY>` (before the others: Kubernetes only expands variables defined earlier), and refers to it with Kubernetes' `$(VAR)` expansion:

  ```yaml
  - name: DATABASE_URL
    value: postgres://$(IDPK_DB_USERNAME):$(IDPK_DB_PASSWORD)@$(IDPK_DB_HOST):$(IDPK_DB_PORT)/$(IDPK_DB_DBNAME)
  ```

  This is safe in a URL because provider-sql generates alphanumeric passwords, and user and database names are `<namespace>_<name>`.
- A `$(` written by the app is escaped (`$$(`), so Kubernetes doesn't expand it.
- A reference to an unknown service or output is an error on the `App`, listing the outputs that exist.

### Ordering and readiness

A component is created only once every service it uses is `Ready`, so that its pods don't start before their connection Secret exists. Once created, it stays, even if a service is briefly not ready. The `App` is `Ready` when everything it composed is:

- a `PostgresDatabase` when its `Ready` condition is `True`;
- a `Deployment` when all its replicas are updated and available, for its current generation;
- a `CronJob` once it exists; the migration's `Job` when it succeeded;
- an `HTTPRoute` when the Gateway accepted it;
- the other objects once they exist.

The `App`'s status reports the environment, the URL, and each service and component:

```yaml
status:
  environment: staging
  url: https://hello-demo-team-staging.127.0.0.1.nip.io
  services:
    db: { ready: true, secret: hello-db-conn }
  components:
    web: { ready: true, replicas: 1 }
    cleanup: { ready: true, schedule: "0 3 * * *", lastSuccessfulTime: "2026-12-06T09:57:59Z" }
  migration: { job: hello-migrate-7b977d75ae, state: Succeeded }   # Waiting, Running, Succeeded or Failed
```

### Workers, scheduled tasks and migrations

**`command`** replaces the image's entrypoint: one image can hold the API, the worker and the tasks, as `hello` does (`/hello`, `/hello cleanup`, `/hello migrate`).

**A worker** is a component without a `port`: a `Deployment` with no `Service`, route or probes, with the same replicas and disruption budget in prod as any component. Scaling it on the length of a queue (KEDA) comes with the queue services ([#58](https://github.com/idPlatformKit/Orchestrator/issues/58)).

**A scheduled task** is a component with a `schedule`, in cron syntax: a `CronJob` instead of a `Deployment`.
- Schedules are in UTC (`timeZone: Etc/UTC`), whatever the node's time zone.
- A run doesn't start while the previous one is running (`concurrencyPolicy: Forbid`), and a failed run is retried twice. The last 3 successful and 3 failed runs are kept, for their logs.
- It has no `port` or `expose` (the `App` is refused otherwise), and its name, `<app>-<component>`, is at most 52 characters: the CronJob controller appends a timestamp to name its Jobs.
- To run it now: `kubectl create job <name> --from=cronjob/<app>-<component>`.

**The migration**, `spec.migrate`, runs before a new version of the components rolls out, for example a schema change the new code needs.
- It's a `Job` named `<app>-migrate-<hash>`, the hash of its pod template: a new image, command or env makes a new `Job`, and the previous one is deleted. The same spec doesn't run it again.
- Until it succeeds, deployed components keep the image they run, and components that aren't deployed yet wait. The function reads the image from the observed `Deployment` or `CronJob`. Everything else in their spec applies right away: only the image waits.
- If it fails (3 attempts, at most 15 minutes), the `App` isn't `Ready`, its status says `Failed`, and a warning event says what to do: push a fixed version, or delete the `Job` to run it again. The current version keeps serving.
- It waits for the services it uses, like a component.
- **It must work with the version still running**, which serves during and after it, until the rollout ends: add a column, then stop using the old one in a later version (expand, then contract), rather than renaming it in one step.
- Crossplane doesn't call the function again when a `Job` finishes. While a migration runs, the function asks to be called every 10 seconds (its response's TTL), instead of the default minute.

## Protecting the data

An `App`'s `app.yaml` lives in the app's repository, and the `App` itself in the instances repository, synced by Argo CD with pruning. A line removed from `services`, a renamed service, or a removed file must not be enough to drop a database. Deleting data is a separate, explicit step, reviewed like any other change: the annotation `platform.idplatformkit.io/delete-services` on the `App`, listing the services whose data may be deleted (comma separated), or `"*"` for all of them.

```yaml
metadata:
  annotations:
    platform.idplatformkit.io/delete-services: old   # first pull request
# then remove `old` from spec.services, or the App: second pull request
```

Three layers, from the closest to the data:

| What happens | Without the annotation | Listed in the annotation |
|---|---|---|
| The `PostgresDatabase` is deleted, whatever deletes it | the database stays in Postgres (`deletionPolicy: Retain`, see [postgres-database.md](postgres-database.md#deleting-keeps-the-database-deletionpolicy)) | the function sets `deletionPolicy: Delete`: deleting it drops the database |
| A service is removed from `spec.services` (or its type changes) | the function keeps composing it, as is; it's listed in `status.retainedServices`, with a warning event | the function sets `Delete`, waits until it reached the database's object (`status.databaseManagementPolicies: ["*"]`), then stops composing it: the database is dropped |
| The `App` is deleted (`kubectl delete`, Argo CD pruning) | refused by the Kyverno policy `app-data-protection`, which names the services to confirm | allowed once every service, current or retained, is listed |

The refusal reads:

```
Policy app-data-protection failed: Deleting App hello would delete the data of its services (db, old):
confirm it first with the annotation platform.idplatformkit.io/delete-services: "db,old" (or "*")
```

**Deleting the tenant, or one of its environments, is allowed**: the policy lets an `App` go when its namespace is being deleted, since that's already an explicit decision, and the data survives it anyway (`Retain`). The databases are left on the server, unmanaged: re-creating the tenant and the `App` adopts them again, data included, or a person drops them.

**First attempt: the policy alone didn't protect anything.** The first version only had the function's retention and the policy on the `App`. Deleting the tenant while `hello` ran in staging (the policy then refused the `App`'s deletion even in a terminating namespace) left the namespace waiting with the policy's message, as intended, but the database was already dropped: the namespace controller deletes every kind of object in the namespace directly, the `PostgresDatabase` and provider-sql's `Database` too, not through the `App`. Protection has to live where the data is: hence `deletionPolicy: Retain` on `PostgresDatabase`.

`make try-app-protection` (after `make try-app`) checks each case in Postgres itself.

## The contract every app follows

The platform doesn't know languages or frameworks, only images. An image works with `App` if it:

- reads its configuration from environment variables and logs to stdout;
- answers `/healthz` and `/readyz` on its `port`, and stops gracefully on `SIGTERM`;
- runs as a **numeric** non-root user (`USER 65532`, not `USER nonroot`, see below), without privileges;
- in prod, is referenced by digest.

[`examples/app/hello`](../../examples/app/hello) is a minimal Go app that follows it, and answers `/` with the name of the database it reaches.

## From an app's repository to prod

An `App` isn't written by hand: each app's repository has an `app.yaml` and a CI that writes the `App` on the instances repository. [idPlatformKit/app-template-go](https://github.com/idPlatformKit/app-template-go) is the starting point of a Go REST API that does, and its README says how to set it up. The portal's **New app** template ([portal#17](https://github.com/idPlatformKit/portal/pull/17)) creates an app's repository from it: in the installation's org, with the app's name in `app.yaml`, its tenant in `.idpk/config.yaml` and its catalog entity, all in the first commit.

```mermaid
flowchart LR
    P[Push to main] --> CI[ci: test, build the image once, by digest]
    CI --> PR1["PR: apps/&lt;tenant&gt;-staging/&lt;name&gt;.yaml"]
    PR1 -->|merge| S[Argo CD: staging]
    S --> PRO["promote (by hand): same spec, same digest"]
    PRO --> PR2["PR: apps/&lt;tenant&gt;-prod/&lt;name&gt;.yaml"]
    PR2 -->|merge| PROD[Argo CD: prod]
```

- The CI builds the image once, for amd64 and arm64, and publishes it to `ghcr.io/<owner>/<repo>`. It turns `app.yaml` into an `App` (everything but `name` is the spec; it adds `images.app`, by digest) and opens `Deploy <name> to <tenant>-staging` on the instances repository. An older open deployment pull request of the same app is closed as superseded.
- `promote` copies to prod what runs in staging: the spec and the digest of the staging `App` on the instances repository's `main`, not the repository's current `app.yaml`. Prod's own annotations are kept, and staging's aren't copied: a deletion confirmed in staging can't reach prod.
- Both write to the instances repository as the installation's **deployer GitHub App**, with short-lived tokens limited to that repository: a workflow's own token can't write to another repository. The pull requests are reviewed and merged like any other change.

What was observed with [idpk-test/hello-go](https://github.com/idpk-test/hello-go), created from the template in the `demo` tenant of the test installation:

- A push to `main` ran the tests, built the image, and opened [idpk-test/instances#8](https://github.com/idpk-test/instances/pull/8), authored by `idplatformkit-deployer-idpk-test[bot]`, validated by the instances repository's CI.
- Merged at 21:45:39, the `App` was `Ready` at 21:45:55, and the API answered over HTTPS through the Gateway: `POST /items` wrote to its database, `GET /items` read it back.
- `promote` opened [idpk-test/instances#9](https://github.com/idpk-test/instances/pull/9) with the same spec and digest. Merged at 20:55:48 (a day later), Argo CD created the `App` 30 seconds later, `Ready` 9 seconds after that: 2 replicas, a `PodDisruptionBudget`, the image staging ran, and its own database (empty: staging's data isn't in it).

Then with [idpk-test/notes](https://github.com/idpk-test/notes), created from the portal's New app template in the same tenant: its first CI run opened [idpk-test/instances#10](https://github.com/idpk-test/instances/pull/10), `Deploy notes to demo-staging`, with no setting changed by hand. 25 seconds after the merge, the `App` was `Ready` and the API answered over HTTPS. Its image was public right away (see below).

Found on the way:

- **The template's own CI would deploy.** The first version built and deployed on every push to `main`, in the template repository too. Both jobs now skip a repository that is itself a template (`github.event.repository.is_template`).
- **The first push of a new repository deploys with the template's name.** Creating `hello-go` from the template pushed an initial commit; `IDPK_TENANT` was set right after, while that run was still building, so it deployed the app under the template's name, `app`, and opened `Deploy app to demo-staging` (closed by hand). The tenant then moved from that repository variable to `.idpk/config.yaml` ([app-template-go#2](https://github.com/idPlatformKit/app-template-go/pull/2)), so the name and the tenant can be set in the same commit, the first one when the New app template creates the repository. Setting the variable from the portal would also have needed the user's `repo` scope, which opens their private repositories.
- **GHCR packages start private, even for a public repository**, and the platform pulls images anonymously: anonymous pull answered `403`. Making the package public was refused at first: the `idpk-test` org didn't allow public packages (Settings → Packages → Package creation). Once it did, `notes`'s package was public as soon as its CI published it (anonymous pull: `200`), without any change by hand: a package published by a repository's workflow takes the repository's visibility, provided the org allows it. `hello-go`'s, published before, had stayed private. Allowing public packages is a step of the org's setup in the template's README.

## The function

The `App` composition is one step, `function-app`, a composition function written in Go with [function-sdk-go](https://github.com/crossplane/function-sdk-go), in [`functions/app`](../../functions/app). Patch-and-transform and go-templating were set aside: resolving references, deciding the order and computing readiness per kind are code, and Go makes them testable.

- **Shared with the CLI**: the spec's types and the resolution of `${services.<name>.<output>}` are in [`functions/app/appspec`](../../functions/app/appspec), which depends on the standard library only. [`idpk dev`](https://github.com/idPlatformKit/idpk) imports it to run an app locally: its services in containers, and the app with the same environment variables as in the cluster, given values the way the kubelet does (`appspec.Values`).
- **Tests**: unit tests on the composition, the references and readiness (`make function-app-test`), and a render of the example without a cluster (`make render-app`, `ENV=prod`, `DB_READY=false`), with `crossplane render` against the function running locally.
- **Package**: the `function-app` workflow tests it, builds a Crossplane package for amd64 and arm64, and publishes `ghcr.io/idplatformkit/function-app:sha-<commit>` on every push, from any branch, so a branch can be installed on kind before it's merged. Pushes to `main` also publish `:main`.
- **Installed** by `providers/function-app.yaml`, pinned by commit like the portal's image. Changing the function means: push, wait for the workflow, then bump the tag there.

## Try it

```sh
make try-tenant        # the demo-team tenant, staging and prod
make try-app           # hello in staging, then the same image in prod
make try-app-migrate   # the scheduled task, a failed migration, then a fixed one
make try-app-protection   # removing a service, deleting the App, deleting the tenant
```

`make try-app` deploys `examples/app/app.yaml` in `demo-team-staging`, waits for `Ready`, and calls the app over HTTPS through the Gateway: it must answer with its own database. It then promotes it to `demo-team-prod` with the same image digest and checks prod's rules.

`make try-app-migrate` runs the `cleanup` CronJob once, then changes the image while making the migration fail (`MIGRATE_FAIL=true`, which `hello migrate` reads): `web` must keep its image and keep answering. It then fixes the migration, and `web` must roll the new image out. The new image is another reference to the same code: the image's manifest for the node's architecture, instead of its multi-arch index. Its `GET /` counts visits in a table that only the migration creates.

`kubectl get app` lists Argo CD's Applications (their short name is `app`): use the full name, `kubectl get apps.platform.idplatformkit.io -A`.

## What was actually observed

On kind, with the GitOps flow tracking the branch and the function installed from GHCR:

- `make try-app`, from a clean state: `Ready` in 2 to 4 seconds in staging, 13 seconds in prod (two pods), and each environment answered with its own database:

  ```
  GET https://hello-demo-team-staging.127.0.0.1.nip.io/ -> {"app":"hello","database":"demo-team-staging_hello-db"}
  GET https://hello-demo-team-prod.127.0.0.1.nip.io/ -> {"app":"hello","database":"demo-team-prod_hello-db"}
  ```

  The pod became ready 2 seconds after the `App` was created: the database was `Ready` within the same second.
- In prod: 2 available replicas, the `PodDisruptionBudget`, and the image staging ran, the same digest.
- Network isolation still holds: a pod in `demo-team-staging` reached `hello-web.demo-team-staging:8080` (`200`), but `hello-web.demo-team-prod:8080` timed out.
- Deleting the `App` with `--cascade=foreground` removed everything in 17 seconds, including the Postgres database and role.
- Errors are shown on the `App`'s `Synced` condition and as events:

  ```
  cannot compose resources: pipeline step "compose" returned a fatal result: component "web": env DSN:
  ${services.db.dsn}: a postgres service has no output "dsn" (outputs: database, host, jdbcUrl, password, port, url, username)
  ```

  ```
  cannot compose resources: cannot apply composed resource "deployment-web": admission webhook ... denied the request:
  Policy prod-images-by-digest failed: In prod, images are pinned by digest (image@sha256:...), the one promoted from staging (not pinned: web)
  ```

Migrations and scheduled tasks (`make try-app` then `make try-app-migrate`, function `sha-bde3f85`):

- First deployment: the migration's `Job` completed at 22:43:40, and the `web` `Deployment` was created in the same second, not before. Its first `GET /` counted a visit: the table was there.
- A new image whose migration fails: the `Job` failed after its 3 attempts (35 seconds, Kubernetes' backoff between pods), the `App` said `Failed` within the same second, and `web` kept the previous image and kept answering. Once fixed, the new `Job` succeeded in 3 seconds and `web` rolled the new image out.
- The `cleanup` CronJob ran on its own, at 03:00 UTC. While Docker was stuck, a night was missed: the controller ran it as soon as the cluster was back (the run named after 03:00 was created at 09:57).

**First attempt: the end of a migration was seen a minute late.** In one run, the failed `Job` reached its backoff limit at one point and the `App` reported it 60 seconds later: Crossplane only called the function again at its next periodic reconcile. Hence the 10-second TTL while a migration runs; with it, the `App` reported the failure in the same second.

**First attempt: the test read the previous status.** Right after a change to the `App`, its status still showed the previous `Job`, `Succeeded`, until Crossplane reconciled it: the first version of `try-app-migrate` went on too early. It now waits for the status to name a new `Job`.

**First attempt: a Deployment never became ready.** The pods were `Running` and the `Deployment` `1/1`, but the `App` stayed at `Unready resources: deployment-web`, with `replicas: 0`. Observed resources reach a function as protobuf `Struct`s, whose numbers are `float64`: `unstructured.NestedInt64` found no `int64` and returned 0. The unit tests passed because they built the observed objects with `int64`. Rendering the real observed `Deployment` with `crossplane render` showed it. The function now reads both types, and the test uses `float64`, as Crossplane sends them.

**The image's user must be numeric.** The first `hello` image ended with distroless's `USER nonroot:nonroot`. With `runAsNonRoot: true`, the kubelet refused to start it: `container has runAsNonRoot and image has non-numeric user (nonroot), cannot verify user is non-root`. It's `USER 65532:65532` now.

**An image loaded into kind can't be referenced by digest.** `kind load docker-image` imports it under a generated name (`import-<date>@sha256:...`). `idpk-hello@sha256:<that digest>` was accepted by Kyverno, then failed to pull: `pull access denied, repository does not exist`. Prod needs a registry, so the `hello-image` workflow publishes `ghcr.io/idplatformkit/hello`, and `make try-app` uses it in both environments.

**A misleading RBAC message on errors.** When a `Deployment` can't be applied (refused by Kyverno, for example), Crossplane v2.4 adds a second message: `system:serviceaccount:crossplane-system:crossplane is not allowed to [get, list, watch, create, update, patch, delete] resource deployments/status.apps/v1`. Crossplane has the rights it needs on `deployments`. After a failed apply, it checks its own rights to explain the failure, and looks the resource up by kind in the API discovery: `deployments/status` has the kind `Deployment` too, and is the last match. The first message is the real one.

**Kyverno can't read `App`s on its own.** The first apply of `app-data-protection` configured its webhook, but the policy stayed not ready: `Policy is not ready for reporting, missing permissions: get platform.idplatformkit.io/v1alpha1, Resource=apps`. Kyverno ships with rights on built-in kinds only. The ClusterRole `kyverno:read-platform-apps` (`platform/policies/kyverno-read-apps.yaml`) aggregates read access into its admission and reports controllers. Granted after the policy, it wasn't enough: the policy's status is only evaluated again when the policy changes (touching it with an annotation made it ready). Applied together with kustomize, the ClusterRole comes first.

**Deleting then re-creating right away overlaps.** `kubectl delete` returns as soon as the `App` is gone, and its objects are deleted in the background. Applying it again within seconds raced with the deletion of the previous database: the old role couldn't be dropped while its database still existed, then the new one was created. It converged, but wait for the objects to be gone (or delete with `--cascade=foreground`) before re-creating.

## Limits

- **Retained databases aren't cleaned up**: after a tenant is removed on purpose, its databases stay on the server until a person drops them. Nothing lists them yet.
- Confirming a service in the annotation while its namespace is being deleted falls back into [#14](https://github.com/idPlatformKit/Orchestrator/issues/14): `Delete` makes the database's object connect to Postgres, which it can't do from a terminating namespace. Confirm and delete `App`s before their tenant.
- The annotation is on the `App` in the instances repository: whoever can merge there can confirm. There's no separate approval for deleting data yet ([#31](https://github.com/idPlatformKit/Orchestrator/issues/31) is about governance of that repository).
- One kind of service (`postgres`). Not yet: workers scaled on queues (KEDA, with #58), gRPC routes, `calls`, OpenBao secrets in `env`, sidecars.
- A worker has no probes: a worker that hangs without exiting isn't restarted. An exec or HTTP health check for workers is to come.
- Only the components' images wait for the migration: a change to their env or command in the same version applies right away.
- Hostnames are `<app>-<namespace>`, one DNS label under the Gateway's wildcard certificate, at most 63 characters: the `App` is refused when it's longer.
- The Gateway accepts routes from every namespace ([gateway.md](../gateway.md#limits)): a tenant could publish a route for another app's hostname.
- One skeleton (Go), one image per app. The deployer GitHub App and public packages are set up once per org, by hand.
- Images are pulled anonymously: an app's image must be public.
- Replicas and resources aren't configurable per environment beyond the rules above.
