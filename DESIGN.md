<!-- SPDX-License-Identifier: Apache-2.0 -->

# bartl-wordpress design

This document records why the Kubernetes operating package for WordPress looks the way it does. It follows the [application contract](https://github.com/bartlapp/bartl-app/blob/main/docs/application-contract.md) and [How to bartlize](https://github.com/bartlapp/bartl-app/blob/main/docs/how-to-bartlize.md). Every custom mechanism below names the administrator action it automates or the native gap it closes. The operator recipe lives in [README.md](README.md).

## Supported configuration

| Item | Choice |
| --- | --- |
| Application | WordPress 7.0.8 and 7.1.4, forward replacement upgrade 7.0.8 to 7.1.4 |
| Runtime | PHP 8.4 with Apache and MariaDB 11.8 (11.8.6 at image build) from Debian 13, inside the package image |
| Bundled extension | OpenID Connect Generic Client 3.11.3, shipped in the image, activated by the administrator |
| Persistence | One owned filesystem claim (MariaDB datadir and `wp-content/uploads`), one staging claim |
| Backup | Restic REST repository with separate reader and append-only writer credentials, for example [bartl-restic](https://github.com/bartlapp/bartl-restic) |
| Replicas | 0 or 1 |
| Kubernetes | 1.30 or later, Linux amd64 |

Out of scope for the first profile: multiple replicas, external database, object storage for media, multisite, plugin or theme installation at runtime, outgoing mail, automatic core updates.

The OpenID Connect plugin 3.11.3 declares compatibility up to WordPress 6.9.0. Its behavior with the supported 7.x releases is part of package qualification, not an assumption.

## State inventory

| Class | Content | Treatment |
| --- | --- | --- |
| Owned mutable state | MariaDB database `wordpress` (posts, users, roles, password hashes, options, plugin settings), `wp-content/uploads` | Captured, restored, migrated |
| Immutable release | WordPress core, bundled plugin and theme, PHP, MariaDB, wp-cli, restic | Image, selected by digest |
| Target configuration | Public URL, salts, OIDC client settings, accessible hosts | Configuration Secret, supplied per target |
| Initialization input | First administrator | Bootstrap Secret, read only when initializing empty state |
| Derived state | MariaDB redo logs and buffers, PHP sessions, caches | Discarded; rebuilt by native startup |

Plugins and themes are part of the release, not state. `DISALLOW_FILE_MODS` prevents runtime installation, so a recovery point never has to carry code. Absolute URLs inside post content stay as written; the stable service name keeps them valid after recovery. A candidate on another host name serves those links unchanged.

## Process model

WordPress and its MariaDB run in the same Pod, started by the package worker. MariaDB listens only on a Unix socket inside the Pod.

- **Automates:** the administrator's ordering of "database first, then web server, then check" and the reverse on shutdown.
- **Closes the gap:** a separate database workload would need its own lifecycle, network exposure and a second claim that must be captured together with uploads. One claim and one Pod make the complete state one unit, and no database port exists to protect.
- **Price:** no independent database scaling. The supported profile has one replica, so nothing is lost.

## Startup decision

A finite prepare Job owns every state-changing transition. The serving Pod never initializes, restores or migrates.

```text
state = observe(/data/.bartl)          # error -> stop, never initialize
if state.interrupted: stop             # durable mutation marker
if not state.exists:
    point = latest_verified_backup()   # lookup or integrity error -> stop
    if point: restore(point)           # mariadb import + uploads copy
    else:     initialize()             # wp core install with bootstrap
if state.version < release: wp core update-db   # native migration
if state.version > release: stop       # downgrade refused before mutation
commit(state)
```

| Mechanism | Administrator action automated or gap closed |
| --- | --- |
| `.bartl/state.json` with identity and version | Distinguishes owned state from absence and records the release that last committed it. WordPress has no reliable "version of the data" outside the database, and reading it requires a running database. |
| `.bartl/mutation.json` written before any change | Makes a failed initialization, restore or migration visible across restarts. WordPress itself would retry silently on the next page view. |
| Refuse non-empty unowned data | A stray datadir is never initialized over. |
| `wp core update-db` in prepare | WordPress normally migrates on the first admin page view. Running it before serving makes migration a checked step instead of a side effect of a user click. |
| `wp core install` with bootstrap Secret | Replaces the browser setup wizard so initialization completes without an unprotected window in which anyone can claim the site. |

## Capture and publication

| Step | Mechanism | Reason |
| --- | --- | --- |
| Drain | The controller scales the serving Pod to zero and waits for actual Pods to terminate | WordPress writers include page views and WP-Cron, which runs inside page views. Stopping the web server stops all writers. |
| Capture | The worker starts MariaDB on the owned datadir, runs `mariadb-dump --single-transaction --routines --triggers --events`, copies uploads, writes a manifest with member checksums, then stops MariaDB | A logical dump is the native portable format. With no writers, dump and files belong to the same moment. |
| Resume | Serving restarts as soon as the capture is complete | Publication need not keep the service stopped. |
| Publish | Restic backs up the staging capture, restores it, verifies the manifest, then backs up the same tree as the complete point | Only a verified point is tagged complete and eligible for restore. |

A failed or interrupted capture does not mark the target failed. Capture only reads owned state; a MariaDB start during capture is ordinary native crash-safe startup. The controller reports `BackupFailed` and resumes serving. A leftover partial or unpublished capture is not a recovery point and is replaced by the next capture: owned state is the authority and is at least as new. Retrying a failed publication still republishes the protected capture when the controller still holds its operation.

This differs from the Forgejo package, which keeps a stopped target after an interrupted capture. Forgejo copies an SQLite file and needs a confirmed graceful shutdown for consistency; this package dumps through the running database engine and does not.

## Failure policy

| Situation | Outcome |
| --- | --- |
| Observation of state, Secret or backup fails | The affected transition does not start. A running application keeps serving. |
| Prepare fails before writing the mutation marker (invalid configuration, missing bootstrap input, failed backup lookup, refused transition) | Reported as `PrepareFailed`; retried after the spec changes. |
| Prepare fails after writing the marker | Target stays stopped across restarts. Retry on a new empty claim. |
| Capture or publication fails | `BackupFailed`; service resumes; capture retried on the next request. |
| Spec is invalid | `Failed` with reason `InvalidSpec`; existing workloads are left unchanged; cleared when the spec is valid. |
| Stop during any finite operation | Stop wins. Interrupted prepare stays failed through its marker; interrupted capture or publication is reported as a failed backup. |

## Effects and network

- **Outgoing HTTP:** blocked natively with `WP_HTTP_BLOCK_EXTERNAL`. `WP_ACCESSIBLE_HOSTS` allows only configured hosts, for example the Keycloak issuer.
- **Automatic updates:** disabled with `AUTOMATIC_UPDATER_DISABLED`.
- **Mail:** no transport configured, so mail fails without leaving the Pod.
- **Database:** no TCP listener, `local-infile` off, server-side file access confined to an empty directory, dump import with `--sandbox`. The application account has full rights on the local server; both PHP and the worker run as the same OS user, so socket authentication cannot separate them.
- **Ingress:** the serving Pod accepts port 8080 only from the configured ingress controller namespaces (`ingress.sourceNamespaces`, default `kube-system`), so access-path rules and forwarded headers cannot be bypassed from inside the cluster; finite Jobs accept nothing. Prepare and publish may reach the backup repository; capture has no egress.
- **Access paths:** this package exposes one Service. Splitting editorial and API access, as a portal reading through the REST API needs, belongs to the installation's ingress configuration.

## Kubernetes objects and authority

| Object | Owner | Notes |
| --- | --- | --- |
| `WordPressApplication` | Helm | Intent: version, replicas, claims, Secrets, backup |
| Controller Deployment, Role | Helm | Namespace-scoped; no Secret reads; PVC read only |
| Serving Deployment, Service, NetworkPolicies, optional Ingress | Controller | Recreate strategy, one replica; always renders the prepared release and claim, never unprepared intent |
| Prepare, capture, publish Jobs | Controller | `backoffLimit: 0`, bounded by `activeDeadlineSeconds`, removed one day after completion |
| Backup CronJob | Controller | Runs as a requester ServiceAccount; a ValidatingAdmissionPolicy limits its patch right to the backup-request annotation |
| Claims and Secrets | Administrator | Never created or deleted by the package |

## Qualification cases

The contract's evidence table is exercised against the built image and chart:

1. Initialization with no backup configured and with an empty repository.
2. Restart without backup access keeps state and identity.
3. Capture, publication, restore on an independent empty claim, new work, next backup.
4. Upgrade 7.0.8 to 7.1.4 through restore; downgrade refused without mutation.
5. Interrupted prepare stays failed across restarts; retry on a new claim succeeds.
6. Damaged latest point, failed lookup and failed native step do not fall through to initialization.
7. Capture interrupted by stop and by a spec change resumes service and reports a failed backup.
8. After every transition: a private post with a known ID is readable through the REST API with an Application Password, and an editor can log in through Keycloak.
