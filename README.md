<!-- SPDX-License-Identifier: Apache-2.0 -->

# bartl-wordpress

A Helm operating package for WordPress with an in-Pod MariaDB and Restic backups. One namespace-scoped application controller coordinates native startup, capture and publication. The administrator chooses release, target and promotion. There is no custom schema engine and no automatic failover.

The design and the reason for every custom mechanism are in [DESIGN.md](DESIGN.md). The Bartl [application contract](https://github.com/bartlapp/bartl-app/blob/main/docs/application-contract.md) defines the behavior this package implements.

Documentation changes follow the shared [ownership rule](https://github.com/bartlapp/bartl-app/blob/main/AGENTS.md#documentation-ownership).

## Status

| Item | State |
| --- | --- |
| Source, unit tests, native and K3s development checks | Present on this branch; pass locally |
| Built and qualified release artifacts | **None yet.** Qualification on the authorized Hetzner lab is pending |
| OpenID Connect plugin 3.11.3 with WordPress 7.x | Not yet verified; the plugin declares compatibility up to 6.9.0 |

Until a qualified release with digest-pinned artifacts exists, do not use this package for production data.

The earlier Docker Compose example is kept in [examples/compose-historical](examples/compose-historical/) with its own README. It illustrates the startup idea only and does not conform to the current contract.

## Supported profile

Linux amd64, Kubernetes 1.30 or later, one application replica. WordPress 7.0.8 or 7.1.4 with MariaDB 11.8 and PHP 8.4 from Debian 13 inside the package image; forward replacement upgrade 7.0.8 to 7.1.4. Bundled extension: OpenID Connect Generic Client 3.11.3. Plugin and theme installation at runtime, outgoing mail, automatic updates and outgoing HTTP to unlisted hosts are disabled.

Owned state is the MariaDB database and `wp-content/uploads`. Core, plugins and themes belong to the release. A recovery point is one native SQL dump plus the uploads tree, with a manifest of identity, release and member checksums.

## Inputs

Install release `wordpress` once per namespace. Provide these before installation:

| Input | Content |
| --- | --- |
| State claim | Filesystem volume writable by UID/GID 1000; holds the MariaDB datadir and uploads |
| Staging claim | Separate volume with room for one complete capture plus read-back verification |
| Configuration Secret | Key `wordpress.conf`, format below |
| Bootstrap Secret | Keys `username`, `password`, `email`, optional `title`; read only when initializing empty state |
| Backup reader and writer Secrets | Keys `password` (Restic repository key), `username`, `restPassword`, optional `ca.crt`. Writer access must be append-only |

`wordpress.conf` accepts single-line `KEY = value` settings and rejects every other key:

```text
SITE_URL = https://inhalt.example.org
AUTH_KEY = ...            # and SECURE_AUTH_KEY, LOGGED_IN_KEY, NONCE_KEY,
AUTH_SALT = ...           # SECURE_AUTH_SALT, LOGGED_IN_SALT, NONCE_SALT (each >= 32 chars)
ACCESSIBLE_HOSTS = id.example.org
FORCE_SSL_ADMIN = true
OIDC_CLIENT_ID = wordpress
OIDC_CLIENT_SECRET = ...
OIDC_ENDPOINT_LOGIN_URL = https://id.example.org/realms/demo/protocol/openid-connect/auth
OIDC_ENDPOINT_TOKEN_URL = https://id.example.org/realms/demo/protocol/openid-connect/token
OIDC_ENDPOINT_USERINFO_URL = https://id.example.org/realms/demo/protocol/openid-connect/userinfo
OIDC_ENDPOINT_LOGOUT_URL = https://id.example.org/realms/demo/protocol/openid-connect/logout
```

Salts and the OIDC client secret are target configuration, not part of the recovery point. Keep them independently of the backup repository. Changing salts after recovery ends existing sessions; it does not lose data.

Installation values:

```yaml
identity:
  installation: customer-installation
  instance: inhalt
version: "7.1.4"
replicas: 1
claim: wordpress-state
stagingClaim: wordpress-staging
configurationSecret: wordpress-configuration
bootstrapSecret: wordpress-bootstrap
backup:
  repository: rest:https://backup.example/wordpress/
  readerSecret: wordpress-backup-reader
  writerSecret: wordpress-backup-writer
  schedule: "0 2 * * *"
  timeZone: Europe/Berlin
ingress:
  enabled: true
  host: inhalt.example.org
  className: traefik
  tlsSecret: wordpress-tls
```

Initialize the Restic repository before installing with a backup configured. An uninitialized repository is a failed lookup, not an empty one, and stops preparation.

## Install and observe

The chart creates a cluster-scoped ValidatingAdmissionPolicy that restricts the backup requester; installing it needs cluster-admin rights.

```sh
helm upgrade --install wordpress "$CHART" --namespace wordpress --values installation-values.yaml
kubectl -n wordpress get wordpressapplication wordpress -o yaml
```

Accept a condition only when `status.observedGeneration` and the condition's `observedGeneration` both equal `metadata.generation`. Then check useful behavior through the real access path, not Helm success alone.

Preparation uses existing state when present. Only confirmed absence consults the backup; a configured repository without points initializes natively with the bootstrap administrator. A normal restart never restores.

## Capture and recovery

```sh
kubectl -n wordpress annotate wordpressapplication wordpress \
  wordpress.bartl.sh/backup-request="$(date -u +%Y%m%dT%H%M%SZ)" --overwrite
```

Wait for the request value in `status.backup.request`, `status.backup.success: true` and a snapshot ID. The controller stops the serving Pod, captures database and uploads, resumes service, then publishes and reads back the point. A failed or interrupted capture or publication sets `BackupFailed` and leaves the service running. After a failed publication, a new request publishes the protected capture again.

For recovery, create empty state and staging claims in a usable target, supply the same identity, the selected release, configuration, reader access and keys, and run the ordinary installation. The latest complete point is restored; a damaged latest point fails visibly without falling back. A version newer than the point migrates natively with `wp core update-db`.

## Upgrade and promotion

Prepare a replacement in its own namespace or cluster from the latest point at the newer version, check it, then promote. Before promotion: take a final backup, stop the source with `replicas: 0`, confirm `Stopped`, revoke the source's ingress and backup writer credentials, restore the candidate from that final point, and only then switch the service name. DNS alone is not fencing. If a candidate has accepted writes, do not reactivate its predecessor automatically.

## Stop and removal

```sh
helm upgrade wordpress "$CHART" -n wordpress --values installation-values.yaml --set replicas=0
```

Stop always wins over running work. An interrupted preparation keeps its marker and the target stays failed; retry on new empty claims. For removal, finish any pending publication, stop, delete the `WordPressApplication` and wait for its finalizer, then uninstall the chart. Claims, Secrets and the CRD remain.

## Reference use: content service for a portal

A portal can use this package as its content service and read a single private post through the REST API. The package does not create these objects; an editor or the administrator creates them once, and they then travel with every recovery point:

```sh
wp role create speiseplan-leser "Speiseplan lesen"
wp cap add speiseplan-leser read read_private_posts
wp user create portal portal@example.org --role=speiseplan-leser
wp post create --post_status=private --post_title=Speiseplan --post_content="..."
wp user application-password create portal portal --porcelain
```

Expose the editorial host and the content API separately at the ingress. The portal's path must allow only `GET` on the single post route; WordPress application passwords have no read-only scope of their own.

## Development checks

```sh
docker build -t bartl-wordpress:dev .
bash tests/native-smoke.sh   # native procedures with Docker only
bash tests/k3s-e2e.sh        # chart and controller on a disposable K3s in Docker
```

These are developer checks. They do not replace qualification of the exact release artifacts on the authorized lab.

## License

Package code is Apache-2.0. WordPress and the bundled plugin are GPL-2.0-or-later; their licenses ship in the image. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
