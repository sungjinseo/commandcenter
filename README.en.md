<h1 align="center">Command Center</h1>

<p align="center"><a href="README.md">한국어</a> · <b>English</b></p>

<p align="center">
  A small, solid open-source artifact registry.<br>
  Maven · npm · PyPI · Go · Cargo · Docker · raw · Helm · Yum · NuGet · APT · RubyGems · Composer · Conda · Conan · R · Git LFS · p2 · Swift · CocoaPods · HuggingFace · Terraform in one binary, running as a single Kubernetes pod.
</p>

<p align="center">
  <a href="https://github.com/sungjinseo/commandcenter/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/sungjinseo/commandcenter/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/sungjinseo/commandcenter/releases"><img alt="Release" src="https://img.shields.io/github/v/release/sungjinseo/commandcenter?style=flat-square"></a>
  <img alt="Go 1.27" src="https://img.shields.io/badge/Go-1.27-00add8?style=flat-square&logo=go&logoColor=white">
  <img alt="License: MIT OR Apache-2.0" src="https://img.shields.io/badge/license-MIT%20%2F%20Apache--2.0-3a3a3a?style=flat-square">
</p>

<p align="center">
  <a href="#why-command-center">Why</a> ·
  <a href="#formats">Formats</a> ·
  <a href="#features">Features</a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#moving-off-nexus">Moving off Nexus</a> ·
  <a href="docs/user-manual.md">User manual (Korean)</a> ·
  <a href="docs/guide.md">Operations guide (Korean)</a> ·
  <a href="#status-and-limits">Status</a>
</p>

---

## Why Command Center

Everything an in-house package repository needs, in one binary, with no editions. Teams coming from Nexus Repository can move over with the same URL scheme and REST API.

- **The same URL layout.** `/repository/<name>/...` and Docker's `/v2/` are unchanged, so clients only need a new host name.
- **The same operating model.** hosted, proxy and group repositories, users, roles and privileges, cleanup policies, scheduled tasks, blob stores: nothing to relearn.
- **Nexus REST API compatibility and a migration tool.** `/service/rest/v1` offers the same paths and JSON field names for what scripts and tools use. Jenkins's `nexusArtifactUploader` and Nexus Platform plugin (`nexusPublisher`, the tag and staging steps), Gradle, Maven, sbt and the Terraform provider `datadrivers/nexus` are run against it in `test/compat/`. There is no Groovy script API, so tools built on it (nexus3-cli's repository and file commands) do not work. `import-nexus -config` moves the configuration and the content of hosted repositories.
- **Small.** One Go binary without CGO. It runs in a 128 MiB container; the load test peaks at 46 MiB RSS.
- **No editions.** LDAP, OIDC (SSO), SAML, Crowd, user tokens, S3, Azure and Google Cloud Storage blob stores, staging and tags, group blob stores, retain-N cleanup, pull replication, export and import, database reconcile, configuration as code, an S3-compatible API and active-active high availability are all included, under MIT or Apache-2.0 at your option.

## Formats

| Format | hosted | proxy | group | Clients |
|---|:-:|:-:|:-:|---|
| Maven | ✅ | ✅ | ✅ | mvn, Gradle |
| npm | ✅ | ✅ | ✅ | npm, pnpm, yarn |
| PyPI | ✅ | ✅ | ✅ | pip, twine, uv (PEP 503/658, JSON API) |
| Go | ✅ | ✅ | ✅ | go (GOPROXY) |
| Cargo | ✅ | ✅ | ✅ | cargo (sparse index) |
| Docker / OCI | ✅ | ✅ | ✅ | docker, skopeo, crane, helm push oci:// |
| raw | ✅ | ✅ | ✅ | curl, browsers (directory listings) |
| Helm | ✅ | ✅ | ✅ | helm repo add, helm cm-push |
| Yum / DNF | ✅ | ✅ | ✅ | dnf, yum (repodata generated) |
| NuGet | ✅ | ✅ | ✅ | dotnet CLI (V3) |
| APT | ✅ | ✅ | ✅ | apt (signed Release) |
| RubyGems | ✅ | ✅ | ✅ | gem, bundler (compact index) |
| Composer | ✅ | ✅ | ✅ | composer 2 (Packagist proxy) |
| Conda | ✅ | ✅ | ✅ | conda, micromamba |
| Conan | ✅ | ✅ | ✅ | conan 2, conan 1 |
| R | ✅ | ✅ | ✅ | install.packages, remotes, renv, pak |
| Git LFS | ✅ | ❌ | ❌ | git lfs |
| p2 | ❌ | ✅ | ✅ | Eclipse p2 director, Tycho |
| Swift | ✅ | ✅ | ✅ | swift package-registry |
| CocoaPods | ❌ | ✅ | ❌ | pod install (CDN, Linux without Xcode integration) |
| HuggingFace | ❌ | ✅ | ❌ | huggingface_hub, transformers |
| Terraform | ✅ | ✅ | ✅ | terraform, tofu |

Every format is tested end to end with the real clients in this table (`test/e2e.sh`). Windows and macOS clients, Visual Studio and Xcode integration were not run.

Known limits per format are listed under [limitations](docs/guide.md#제한-사항).

## Features

- **Web UI**: browse, search, upload, component metadata (dependencies, licenses), and administration of repositories, users, roles, realms, blob stores and tasks. Korean and English, light and dark, embedded in the binary so it works offline.
- **Authentication and authorization**: local users, roles with per-repository privileges (browse, read, add, edit, delete), API tokens, **LDAP**, **OIDC** (Keycloak, Gitea, GitHub and others, with group-to-role mapping), Docker token auth.
- **SSO and external directories**: OIDC, SAML 2.0 (signed and encrypted assertions verified), Atlassian Crowd and reverse-proxy header (RUT) realms, with group-to-role mapping and default roles for every signed-in user.
- **User tokens**: a name code and pass code pair that replaces the user name and password (expiry, and an option to accept only tokens on repository endpoints).
- **Operational visibility**: per-repository requests, error rate, latency, upstream failures and cache hit rate; request trends, activity log, health checks, log viewer, failure e-mails.
- **Storage**: file or **S3-compatible** blob stores (several at once), content-addressed deduplication, blob GC. Metadata in **PostgreSQL**.
- **S3-compatible API**: raw hosted repositories serve as S3 buckets (separate port, AWS Signature V4, multipart, presigned URLs). Tested with the AWS CLI, boto3, rclone, restic, Velero and CloudNativePG (barman-cloud) backups. Users create their own S3 access keys in the web UI.
- **Blob store groups and S3 failover**: several file or S3 stores as one store (round robin, read-only members, draining a member), soft quotas, read failover to replica buckets, SSE-S3 and SSE-KMS.
- **Housekeeping**: cleanup policies (age, last download, name pattern), scheduled and maintenance tasks (blob verification, Maven snapshot purge, metadata rebuild, temp file sweep), per-repository online/offline.
- **Cleanup retain-N**: keep the newest N versions of each component by each format's own version order, exclusion patterns, and a preview (CSV) before saving.
- **Tags and staging**: tag components and move them between hosted repositories by tag or search (metadata rebuilt on both sides); move a repository to another blob store while it serves.
- **Export and import**: export repositories to a verifiable directory (hard links, deltas) and import them into another instance.
- **Vulnerability data and firewall (OSV)**: known vulnerabilities and malicious packages for components of ten ecosystems, proxy firewall quarantine with an allow list, offline dumps for air-gapped sites.
- **Operations tooling**: Prometheus metrics endpoint, support bundle (support zip), thread dump, runtime log level, outbound HTTP proxy settings, SSL trust store for internal CAs.
- **Webhooks**: global or per-repository HTTP POST of every activity event (HMAC signatures, retries, delivery history).
- **Routing rules**: BLOCK/ALLOW regex rules on the paths a proxy may ask its remote for (keeps internal artifacts from leaking).
- **Content selectors**: CSEL expressions (`format`, `path`, `coordinate.groupId`) that scope role privileges to paths.
- **Kubernetes first**: a Helm chart (StatefulSet, or a multi-pod Deployment with `replicaCount`, values schema, PostgreSQL, NFS and HTTPRoute support, `helm test`), a reference manifest, and amd64/arm64 images with SBOM and provenance on every release.
- **Nexus compatibility**: the repositories, components, assets, search, status, blob store, cleanup policy, task, tag, staging and user token endpoints of `/service/rest/v1`, and `commandcenter import-nexus`.
- **OpenAPI document**: an OpenAPI 3.0 description of every management API and the Nexus compatibility API (`/-/api/openapi.json`, `/service/rest/swagger.json`).

## Quick start

Release images live at `ghcr.io/sungjinseo/commandcenter`. Replace `0.8.0` below with the [latest release](https://github.com/sungjinseo/commandcenter/releases).

Create the admin password hash first (8 characters or more).

```bash
docker run --rm -i ghcr.io/sungjinseo/commandcenter:0.8.0 hash-password
```

### Kubernetes (Helm)

```yaml
# my-values.yaml
config:
  baseURL: https://packages.example.com       # the address clients use
  adminPasswordHash: '<hash from above>'
persistence:
  storageClass: <StorageClass>                 # blob storage; NFS works
postgresql:
  persistence:
    storageClass: <block storage StorageClass>   # the bundled PostgreSQL; an external one: database.existingSecret
```

```bash
helm install commandcenter oci://ghcr.io/sungjinseo/charts/commandcenter --version 0.8.0 \
  --namespace commandcenter --create-namespace -f my-values.yaml --wait
helm test commandcenter -n commandcenter
```

Ingress/HTTPRoute, TLS, PostgreSQL, the secret key, backups and upgrades are in the guide's [Kubernetes](docs/guide.md#kubernetes) section.

### Kubernetes without Helm (one YAML file)

Clusters that do not use Helm take the manifest attached to every release (`commandcenter-v0.8.0.yaml`, with the image pinned to that release). It is the same file as [deploy/kubernetes/commandcenter.yaml](deploy/kubernetes/commandcenter.yaml) in the repository.

```bash
curl -LO https://github.com/sungjinseo/commandcenter/releases/download/v0.8.0/commandcenter-v0.8.0.yaml
# fill in baseURL, passwordHash, the PostgreSQL password and storageClassName in the file, then
kubectl create namespace commandcenter
kubectl apply -n commandcenter -f commandcenter-v0.8.0.yaml
```

It holds a PostgreSQL StatefulSet and its password Secret, a one-pod Command Center StatefulSet, the `config.yaml` ConfigMap, a PVC and a Service; add an Ingress or Gateway the way your cluster does it. The chart is also attached as a file (`commandcenter-helm-chart-0.8.0.tgz`) for places that cannot pull OCI charts: `helm install commandcenter ./commandcenter-helm-chart-0.8.0.tgz -f my-values.yaml`.

### Docker compose

```bash
git clone --depth 1 --branch v0.8.0 https://github.com/sungjinseo/commandcenter.git
cd commandcenter
echo COMMANDCENTER_VERSION=0.8.0 >> .env
echo POSTGRES_PASSWORD=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n') >> .env
cp config.example.yaml config.yaml     # put the hash in passwordHash
docker compose up -d                   # PostgreSQL and Command Center
```

Open `http://localhost:8081/` and sign in as `admin`.

### Client setup

Each repository's "client setup" panel shows copy-ready client configuration (Maven `settings.xml`, `.npmrc`, `pip.conf`, `GOPROXY`, Cargo `config.toml`, `docker login`, `helm repo add`, `.repo` files). First-time users can start with the [user manual](docs/user-manual.md) (Korean). The full list is in the guide under [포맷별 클라이언트 설정](docs/guide.md#포맷별-클라이언트-설정).

## Moving off Nexus

1. Create repositories of the same formats in Command Center (web UI, config file, or the Nexus-compatible `POST /service/rest/v1/repositories/<format>/<type>`).
2. Copy the hosted repositories.

   ```bash
   commandcenter import-nexus -from https://nexus.example.com -from-user admin -from-password-file nexus.pw \
     -to https://packages.example.com -to-user ci -to-token-file cc.token -all -dry-run   # check first
   commandcenter import-nexus ... -all                                                  # copy (safe to rerun)
   ```

   Maven, npm, PyPI, raw, Helm and Docker are written through each format's own upload protocol, so every server-side check applies. Proxies refill themselves on first use.
3. Change the host name in client configuration. Scripts that use the Nexus REST API stay as they are.

Details: [Nexus에서 이전하기](docs/guide.md#nexus에서-이전하기) and [Nexus REST API 호환](docs/guide.md#nexus-rest-api-호환).

## Production checklist

- Terminate TLS at the Ingress or reverse proxy and set `baseURL` to the `https://` address.
- Turn off anonymous read (`anonymousRead`) for internal use; give CI API tokens, not passwords.
- Set a key for stored secrets (SMTP, LDAP, OIDC, Crowd, SAML, remote credentials, S3) with `COMMANDCENTER_SECRET_KEY` or `secretKeyFile`, and keep it apart from backups.
- Metadata lives in PostgreSQL (13 or newer). Keep the PostgreSQL that the chart or compose file runs on block storage, and at production scale use a replicated PostgreSQL or a managed service. To run several nodes (active-active), give them all the same PostgreSQL database, and keep blobs on shared storage (ReadWriteMany) or, in replication mode, on each node's own disk.
- A 60-second stop grace period (already in the chart and compose file), regular backups (`pg_dump` and the blobs), and a backup before every upgrade. Downgrades are not supported.

The full list is under [프로덕션 배포](docs/guide.md#프로덕션-배포).

## How light is it

| Measurement (`test/e2e.sh`) | Result |
|---|---|
| Smoke tests per format, including UI, LDAP and mail | 6 to 37 MiB |
| Load test: concurrent 100 MiB downloads and uploads, hostile uploads | 46 MiB peak RSS |
| Helm proxy of a bitnami-sized (30 MB) index.yaml | about 40 MiB (streamed) |

The default container limit is 128 MiB (`GOMEMLIMIT=80MiB`).

## Project status

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/sungjinseo/commandcenter/badge)](https://scorecard.dev/viewer/?uri=github.com/sungjinseo/commandcenter)

- **Not yet 1.0.** Configuration, APIs and behaviour can change in a minor release; read the [CHANGELOG](CHANGELOG.md) before upgrading.
- **Maintained by one person.** It has had no external security audit and there is no guaranteed response time.
- **Only the latest release is supported**, security fixes included ([security policy](SECURITY.md)).
- **Recommended for evaluation and internal use.** Do not keep backups you cannot lose only here: keep them in another store as well.
- What is trusted and what is defended is in the [threat model](docs/security/threat-model.md) (Korean).

## Status and limits

- Active-active: several nodes share the same PostgreSQL database and keep blobs in one of two ways. More nodes add availability and read capacity, not write throughput (writes are serialized in the database).
  - **Shared storage**: every node mounts one `dataDir` on ReadWriteMany storage (NFS, CephFS).
  - **Replication mode** (since 0.7.0): three or more nodes each keep every blob on their own block disk and replicate to each other. No shared filesystem is needed, which suits three VMs replacing MinIO as an S3 store. New installations only; on Kubernetes it is for testing ([replication mode](docs/guide.md#공유-스토리지-없이복제-모드), Korean).
- The Nexus REST API covers repositories, components, assets, search, status, blob stores, cleanup policies, tasks, tags, staging and user tokens. User and role writes and the script API are not available.
- Known limitations are listed in the guide ([제한 사항](docs/guide.md#제한-사항)); every release's fixes and changes are in the [CHANGELOG](CHANGELOG.md).
- Report bugs as issues and security problems privately per the [security policy](SECURITY.md).

## Documentation

- [User manual](docs/user-manual.md) (Korean): for first-time users. Signing in, choosing a repository, tokens, connecting Maven, Gradle, npm, PyPI, Docker, Helm, Go and raw, web upload, search and delete, S3 tools, common errors
- [Operations guide](docs/guide.md) (Korean): installation, Kubernetes, production deployment, high availability and replication mode, configuration reference, authentication, LDAP, OIDC, SAML and Crowd, blob stores, the S3-compatible API, per-format client setup, backup and upgrade, Nexus migration and the compatibility API
- [Helm chart](deploy/helm/commandcenter) · [Kubernetes reference manifest](deploy/kubernetes/commandcenter.yaml)
- [CHANGELOG](CHANGELOG.md) · [Contributing](CONTRIBUTING.md) · [Code of conduct](CODE_OF_CONDUCT.md) · [Security policy](SECURITY.md) · [Attribution](ATTRIBUTION.md)

## Contributing

Issues, documentation fixes, bug fixes and new formats are all welcome. The development setup and test commands are in [CONTRIBUTING.md](CONTRIBUTING.md) and the guide's [개발](docs/guide.md#개발) section.

## License

MIT or Apache-2.0, at your option ([LICENSE-MIT](LICENSE-MIT), [LICENSE-APACHE](LICENSE-APACHE)). The IBM Plex fonts in the web UI are under the SIL Open Font License.

Nexus Repository is a trademark of Sonatype, Inc. Command Center is not affiliated with Sonatype and uses the name only to describe compatibility and migration.
