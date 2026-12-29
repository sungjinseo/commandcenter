# Changelog

All notable changes to Command Center are documented in this file. Each entry says what changed
for the people who run it and what, if anything, they have to do.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.0.0] - 2026-12-29

The first stable release. From 1.0.0 on, Command Center follows semantic versioning for its configuration keys,
its REST APIs (`/-/api` and the Nexus-compatible `/service/rest/v1`), the repository formats' client protocols and
the database: a change that breaks any of them waits for the next major version, and a minor release only adds.

### Added

- Upload firewall for hosted repositories of the formats with OSV data (`firewall` key, off by default): refuses
  malicious or vulnerable uploads, limits an internal repository to its `namespaces`, and with `verify` (maven, npm,
  pypi) compares uploads with the official distribution through a `verifyAgainst` proxy or imported checksum bundles.
  Files it cannot verify are stored as pending and not served until verified or released. See "업로드 방화벽(hosted)"
  in `docs/guide.md`.
- `commandcenter checksum-bundle` and `POST /-/api/firewall/checksums/import` carry official checksums into a closed
  network.
- `GET /-/api/firewall/uploads` and `POST /-/api/firewall/uploads/release`, and an upload verdict tab in the UI.
- `firewall.mode: audit` records instead of refusing, on hosted and proxy repositories.
- Scheduled task `firewall.verify-pending`; on an existing installation it is created when a repository with
  `verify` is saved.

### Upgrading

- The database schema is now 11 (two new tables). The first hosted repository saved with its firewall enabled raises
  the minimum compatible schema to 11, after which older builds refuse to start on the database: enable it once every
  node runs this version.

## [0.8.0] - 2026-12-28

### Added

- Releases carry a CycloneDX SBOM of the binaries (`commandcenter-<tag>.cdx.json`, listed in `SHA256SUMS`), and the
  image has a cosign attestation of it (`cosign verify-attestation --type cyclonedx`).

### Changed

- `config.example.yaml` now has `anonymousRead: false`; existing config files are unchanged.
- SAML responses are read with etree, their XML Signatures verified by goxmldsig and encrypted assertions decrypted
  by gosaml2, instead of our own XML parser, canonicalization and decryption. The checks around them (one assertion,
  where signatures may be, exclusive canonicalization, RSA-SHA256/ECDSA-SHA256 and SHA-1 only with
  `allowSHA1Signatures`, RSA-OAEP key transport only, one decryption error) are as before.
  ECDSA signatures in ASN.1 DER form, which goxmldsig reads, are now accepted.
- When the SAML realm is loaded, a warning is logged for each certificate that makes logins fail or may make them
  fail: an SP certificate (`spCertificate`) or IdP signing certificate outside its validity period, and an ECDSA IdP
  signing certificate, whose signatures are accepted in ASN.1 DER form only (see below). The login error names the
  expired certificate too.
- OIDC ID tokens are parsed and verified with go-jose instead of our own JWS code, and the provider's JWKS is read
  by go-jose. The checks are as before: RS256 and ES256 (P-256) only, RSA keys of at least 2048 bits, the compact
  serialization only, the key chosen by kid (an unknown kid refetches the JWKS at most once a minute), and issuer,
  audience, azp, expiry, issued-at and nonce with one minute of clock skew.
- LDAP directories are reached with go-ldap instead of our own BER code. The bounds are as before: a message over
  1 MiB is refused (before it is read, or once 1 MiB of it is read when its length is indefinite), an entry with
  more than 64 attributes or 1024 values of one attribute is refused, a search stops past its size limit (2 users, 1024 static groups) also when the server ignores it and
  past 64 references, every operation has the timeout, and a caller that leaves stops it. The filters sent are
  checked as before: and, or, not, equality and presence only. What differs:
  - A search stops at 4 MiB read from the connection, TLS records included (about 0.2% more than the messages),
    instead of 4 MiB of messages; any other operation at 2 MiB.
  - A reply for another message id (also a notice of disconnection) or one that is not an LDAP message is skipped:
    the operation fails at its timeout, or when the server closes the connection, instead of at once.
  - go-ldap reads a whole message before the bounds of an entry apply, and takes more memory for it: about 13 times
    a large value and some 170 bytes a small one, and it reads several messages ahead. A hostile directory (or
    someone between it and plain `ldap://`) can make one connection allocate some 160 MB per message and up to
    about 650 MB (400 MB held at once) within the 4 MiB a search may read; before, about 15 MB. At most 4 LDAP
    connections are open at once (logins, re-checks and the LDAP test together), so all of them hold at most about
    1.6 GB; a fifth waits for one to close, or until its request ends.
  - Filter values escape every byte over 0x7f as well (`\c3\bc` for `ü`); the directory matches the same entries.
- When the LDAP configuration is loaded or changes, a warning is logged if its `userFilter` or static group settings
  make a filter the client refuses (see below).
- apt metadata is signed with ProtonMail/go-crypto instead of our own OpenPGP code. Keys and signatures are as
  before (v4, RSA of at least 2048 bits, ECDSA P-256/P-384/P-521 or Ed25519, SHA-256), except:
  - ECDSA P-384 keys sign with SHA-384 and P-521 keys with SHA-512 (apt and dnf accept both).
  - Of several signing subkeys, the one whose binding signature is newest signs, not the one created last.
  - `InRelease` no longer keeps spaces and tabs at line ends (they were never signed; our `Release` has none).
- A stored apt `signingKey` or Terraform `gpgPublicKey` that is no longer accepted (see below), or has expired, no
  longer stops the server: it starts and logs a warning naming the repository. Until a new key is saved, uploads and
  deletes in that apt repository fail and its public key is not served; Terraform downloads list no signing key.
  Saving any change to the repository asks for a new key.
- Zstandard data (`.deb` control archives, conda packages, yum member metadata) is decompressed with
  klauspost/compress instead of our own decoder. The limits are as before: a window above 8 MiB is refused, so are
  dictionaries, content sizes and checksums are verified, and cut input is an error. A reader takes memory for the
  whole declared window (at most the limit) at its first block, not as the output grows. A frame after the first
  that declares a content size of 2^64-1 is now read as one that declares none.

### Removed

SAML responses that the libraries refuse and that were accepted before (standard-conforming Keycloak and Entra ID
responses are unaffected):

- Signatures made with an identity provider certificate outside its validity period: renew the certificate in the
  IdP metadata before it expires.
- ECDSA signatures in the XML Signature form (r and s side by side): goxmldsig reads ASN.1 DER only. RSA signatures
  are unaffected.
- A signature without KeyInfo when the IdP metadata has more than one signing certificate, and a KeyInfo without an
  X509Certificate or whose first certificate is not in the metadata.
- A signature in a position the realm does not require (`validateResponseSignature` or `validateAssertionSignature`
  off) that does not verify or uses SHA-1 while `allowSHA1Signatures` is off: every signature present is now verified.
- Encrypted assertions whose RSA-OAEP key transport uses a SHA-256 (or other non-SHA-1) digest, or an XML Encryption
  1.1 MGF other than MGF1 with the digest's hash, and assertions encrypted with AES-192-CBC. RSA-OAEP with SHA-1
  (the usual default) and AES-128/256-CBC, AES-128/192/256-GCM still work.
- Encrypted assertions once the SP certificate (`spCertificate`) is outside its validity period.
- Base64 in SignatureValue, DigestValue and CipherValue wrapped with spaces or tabs rather than line breaks.
- Encrypted assertions with an element XML Encryption does not define there, or in another namespace, anywhere on
  the path to the keys and algorithms (gosaml2 reads those paths ignoring namespaces), with an empty CipherValue, or
  with both an inline and a detached EncryptedKey.

OIDC input that go-jose refuses and that was accepted before (Keycloak, Entra ID, Okta and Google are unaffected):

- JWKS keys that go-jose cannot read are skipped, so an ID token signed with one is refused: an RSA key over 4096
  bits, or one with an `x5c` certificate that does not match the key. Other keys in the set work as before.
- ID tokens whose header has a `crit` parameter naming anything other than `b64`, or a `jwk` or `x5c` parameter that
  go-jose cannot read.

LDAP input that go-ldap refuses and that was accepted before (OpenLDAP and Active Directory are unaffected):

- A `userFilter` or static group setting that is not valid UTF-8 or holds U+FFFD (the replacement character): every
  login fails on it. A user name that is not UTF-8 still works: it is sent escaped.

Signing keys that go-crypto refuses and that were accepted before (keys as gpg exports them now are unaffected
while they are valid):

- An expired key, or one whose self-signature has expired or that is dated after the server's clock: extend it and
  save the new export before it expires. A key that expires while the server runs stops signing.
- A key whose user ID is revoked, and a primary key that would have to sign but has no key flags.
- A key whose user ID, self-signature or subkey binding is missing or does not verify (a signing subkey needs its
  cross-certification), with an expired subkey binding signature (that subkey no longer signs), with a public key
  packet in the private key block, or with a subkey or revocation go-crypto cannot read.
- A passphrase-protected key whose string-to-key hash is MD5 (`signingKeyPassphrase`).
- A Terraform `gpgPublicKey` whose primary key go-crypto cannot read (an unknown algorithm or curve, an RSA
  exponent over 24 bits).

S3 API input that was accepted before (AWS SDKs and CLI are unaffected):

- Presigned URLs whose `X-Amz-Expires` is so large (more than about 9.2 billion seconds) that it overflowed the
  seven-day check: anything outside 1 to 604800 seconds is now refused.

### Fixed

- Replication: a node back from losing the database for longer than 30 seconds (cut off the network) could report
  ready and start an S3 multipart or Docker blob upload before its heartbeat was renewed; the other nodes still saw
  it as gone and answered `NoSuchUpload` or `BLOB_UPLOAD_UNKNOWN` to that upload's requests. The node now renews its
  heartbeat at once when a readiness check or a new upload finds it lapsed, and the other nodes read whether a
  session's node is alive from the database instead of their replica list, which could be up to 5 seconds old.

## [0.7.0] - 2026-12-24

### Added

- Blob replication (`cluster.replication: true`): several nodes on one PostgreSQL database without a shared `dataDir`.
  Every node keeps the file blob stores on a disk of its own and copies each blob to the other nodes over an internal
  port (`cluster.listen`, default `:8082`, signed with a key derived from the secret key; `cluster.tls` for TLS). An
  upload succeeds once a write quorum of active replicas stored it (the larger of a majority and 2), so with three
  nodes reads and writes go on when one stops, and reads go on when two stop. A node that comes back, or a new one on
  an empty disk, fills its disk itself. Docker chunked and S3 multipart uploads work behind a load balancer without
  session affinity: other nodes forward a session's requests to the node holding it. New: `GET /-/api/replicas`,
  `POST /-/api/replicas/{id}/decommission`, the replicas on the admin Nodes page and in `GET /-/api/nodes`, the
  `Blob replication` status check, the `commandcenter_replication_*` metrics, and `GET /-/api/status/ready`, the
  readiness of a node that may have no write quorum. The recommended layout is three VMs, each with its own block
  volume, PostgreSQL replicated separately (for example with Patroni) and a load balancer that checks
  `/-/api/status/ready`; see "공유 스토리지 없이(복제 모드)" in the guide. New installs only: an existing
  install cannot be switched to replication.
  - Replication needs the secret key, the same on every node. `COMMANDCENTER_CLUSTER_REPLICATION`,
    `COMMANDCENTER_CLUSTER_LISTEN` and `COMMANDCENTER_CLUSTER_ADVERTISE_URL` override `cluster.replication`,
    `cluster.listen` and `cluster.advertiseURL`; `COMMANDCENTER_CLUSTER_REPLICATION=false` turns replication off.
  - The first replica registered raises the database's schema to version 10: older versions then refuse to start
    on it. Installs that do not turn replication on are unchanged.
  - Helm chart: `replication.enabled` runs a StatefulSet of three pods, each with a ReadWriteOnce volume, for
    testing; VMs are the layout for production.
  - The internal port takes as many connections as the HTTP port: give a replicated node about twice the memory
    headroom above `GOMEMLIMIT` of a single node.
  - Each node checks its disk against the database at start, on joining, when recovery mode is turned off and
    every `cluster.repairEvery` (default 24h). Only the checks every `cluster.repairEvery` remove unreferenced
    local blobs; the others only fill. A node restarted more often than that never removes any; orphans wait.
- `recovery.atStart: true` (or `COMMANDCENTER_RECOVERY_AT_START=true`, which wins over the file) turns recovery
  mode on at start, before the task scheduler and the blob repair start; it never turns it off. Use it to start every
  node after restoring PostgreSQL from a backup. Without it the compact task, whose next run in the restored database
  has passed, runs at the first scheduler tick (about 30 seconds after start) and removes the blobs uploaded after the
  backup. Remove the switch once the restore is reconciled and recovery mode is turned off. The guide's restore
  steps ("DB 복원 뒤 blob store와 맞추기" and the replication section) now say so.

### Security

- S3 blob stores: the region may hold only letters, digits, dots, underscores and hyphens. An administrator could save
  one that changes the AWS host name built from it, so that a server with an AWS role (IRSA) and no `AWS_REGION` sent
  its web identity token to another host. A store saved with any other character in its region no longer opens.

## [0.6.1] - 2026-12-16

### Security

- Built with Go 1.27.5, which fixes six vulnerabilities in the standard library that Command Center's code reaches:
  `net/http` (GO-2026-7037, GO-2026-7049, GO-2026-7051, GO-2026-7052), `mime/multipart` (GO-2026-7039) and
  `encoding/json` (GO-2026-7038).
- golang.org/x/crypto 0.60.0. Scanners reported GO-2026-5932 (its `openpgp` package) for 0.6.0; Command Center does
  not use that package and was not affected.
- The image is based on Debian 13 (`gcr.io/distroless/static-debian13:nonroot`) instead of Debian 12, whose
  distroless image still had ca-certificates and tzdata packages with open Debian advisories (DLA-4845-1, DLA-4792-1,
  DLA-4854-1, DLA-4867-1). It still runs as UID 65532 and has no shell.

### Fixed

- Docker: `docker push` by a user who may push no longer fails with `403 ... requested access to the resource is
  denied` when the client starts the upload with a pull token, as docker does with the containerd image store. The
  server now answers 401 and names the scope to fetch a token for. Users who may not push still get 403.

## [0.6.0] - 2026-12-02

### Added
- Web UI: the administration sidebar's groups (Repository, Security, Repository Firewall, Support, System) fold
  and unfold from their titles. The browser remembers the folded groups; the group of the open screen is always
  unfolded.

### Changed
- Built with pgx 5.13.0.

### Upgrade notes

- 0.5.1 was tagged but never published either: its release stopped at the Helm chart check (kubeconform had no
  schema for the chart's HTTPRoute), so no image, chart or binary of 0.5.0 or 0.5.1 exists. Upgrade from 0.4.0
  straight to 0.6.0; everything listed under 0.5.0 and 0.5.1 applies, including the S3-compatible API.

## [0.5.1] - 2026-11-19

### Added

- Helm chart: `s3.enabled`, `s3.port` and `s3.region` turn on the S3-compatible API and publish its port on the
  pod and the Service; `s3.httpRoute` adds an HTTPRoute of its own on a host name of its own.

### Security

- Built with Go 1.27.4: Go 1.27.3's `net/http` had an HTTP/1 server crash (GO-2026-6859, a race on the headers of
  a `MaxBytesReader` body), reachable by any client of the server.

### Upgrade notes

- 0.5.0 was tagged but never published: its release stopped at the vulnerability check above, so no image,
  chart or binary of 0.5.0 exists. Upgrade from 0.4.0 straight to 0.5.1; everything listed under 0.5.0 applies.

## [0.5.0] - 2026-11-18

### Added
- `commandcenter import-nexus -config` makes a Nexus Repository 3 server's configuration on Command Center before it
  copies content (`-config-only`: the configuration alone): blob stores, cleanup policies, routing rules, content
  selectors, repositories (hosted, proxy, then groups in member order, with their format settings), privileges,
  roles, local users, anonymous access, the first LDAP server, the realm order, e-mail, the scheduled tasks that
  have an equivalent and the outbound HTTP proxy. It reads Nexus's REST API as an administrator (cleanup policies
  from the web UI's internal resource, task schedules and HTTP settings through ExtDirect) and writes through the
  Nexus-compatible API. What Nexus does not hand out (remote passwords and tokens, S3 secret keys, the LDAP bind,
  SMTP and proxy passwords, apt signing keys with a passphrase) is never made up: the object is made without it
  and a `needs manual action:` line says what to enter. New users get a random password, written to
  `-passwords-out FILE` (mode 0600) or kept nowhere. A target with no user but its administrator gets Nexus's
  rule that a privilege, not a sign-in, lets someone read (`authenticatedRead` off); a target in use keeps its
  setting. `-dry-run` prints the plan, a second run changes nothing, what exists and differs is reported and left
  alone unless `-update` is given, one failed object does not stop the rest, and the last line and the exit code
  summarize. Built from Nexus 3.91.1's public source and tested against a stand-in and against Command Center as
  the source, not against a running Nexus: plan with `-dry-run` first.
- Docker: a blob can be mounted from a group or a proxy (`POST .../blobs/uploads/?mount=&from=`): an image
  built on a base that was pulled through a group is pushed without uploading the base's layers again. A
  blob the proxy has not cached is uploaded as before.
- `GET /service/rest/wonderland/status`: the Nexus edition and version the API answers as (XML, or JSON for
  `Accept: application/json`), for signed-in callers. Sonatype's client library reads it first, so "Test
  connection" of a Nexus Repository Manager 3.x server in Jenkins (Nexus Platform plugin) now succeeds.
- Component upload API: `maven2.tag` associates the uploaded component with an existing tag (read and edit on the
  repository; a missing tag is a 400 before anything is stored). Jenkins `nexusPublisher` sends its `tagName`
  this way. `GET /formats/upload-specs` lists the field.
- Nexus API: `POST /staging/move/{destination}?tag=` and `POST /staging/delete?tag=` without `repository` act on
  every repository that holds the tag (a move: the hosted ones of the destination's format), as Jenkins
  `moveComponents` and `deleteComponents` call them. Lacking delete in one of them refuses the request first.
- `test/compat/`: end-to-end checks with the real tools in their official images: `jenkins.sh` (Jenkins LTS with
  nexus-artifact-uploader and the Nexus Platform plugin: `nexusArtifactUploader`, `nexusPublisher`, the tag and
  staging steps, "Test connection"), `gradle.sh` (maven-publish with module metadata, sha256/sha512), `sbt.sh` and
  `nexus3-cli.sh` (its blob store, task and realm commands work; its repository and file commands need Nexus's
  Groovy script API and are refused).
- Task `docker.gc` (Nexus `repository.docker.gc`): removes the manifests of Docker hosted repositories that no tag
  reaches, directly or through an index, and that went unstored and unpulled for `deployOffset` hours, then the
  layers nothing references. An image from a recent docker is an index, so deleting its tag freed almost nothing
  before; `blobstore.compact` then gives the disk space back.
- End-to-end tests with the real clients for six more formats, in `test/smoke/`: `yum-smoke.sh` (dnf,
  rpmbuild), `apt-smoke.sh` (apt-get, dpkg-deb), `raw-smoke.sh` (curl, wget), `terraform-smoke.sh`
  (terraform, tofu), `huggingface-smoke.sh` (huggingface_hub, transformers), `swift-smoke.sh` (SwiftPM).
- Yum: a repodata depth up to 5 as in Nexus (`depth`, `yum.repodataDepth`), for layouts like
  `7/os/x86_64/`.
- Real-client smoke tests for R, Conan and Conda: `test/smoke/r-smoke.sh` (R, remotes, renv, pak),
  `test/smoke/conan-smoke.sh` (Conan 2 and Conan 1) and `test/smoke/conda-smoke.sh` (micromamba, conda).
- R hosted repositories take a package in any directory at least two levels deep, as Nexus does, each with its own
  index files: `src/contrib/Archive/<pkg>/`, `prod/src/contrib/`, a binary layout of your own. The file must still be
  `<Package>_<Version>`; `.zip` goes under `bin/windows` and `.tgz` under `bin/macosx`.
- `repository.rebuild-metadata` rebuilds the index files of R hosted repositories.
- A conda proxy lets a channel's `index.html` pages through, as metadata.
- S3 blob stores: `PUT /service/rest/v1/blobstores/s3/{name}` and `PUT /-/api/blobstores/{name}` with `s3` change the
  credentials, endpoint, region, path style and connection pool: keys can be rotated. The bucket must list with the new
  settings first, an empty secret keeps the stored one (a new endpoint needs it again), and every live node uses them
  when the PUT answers. Bucket, prefix, encryption and failover buckets stay fixed.
- Health checks under Nexus's names beside Command Center's: `Blob Stores Ready`, with a per-store probe (temp file and
  free space, or the bucket lists; 2 s timeout, 30 s cache, on each node) that also feeds `unavailable` in the blob store
  lists, `Blob Stores Quota` and `Available CPUs`, and `Scheduler`.
- The leader checks soft quotas every minute without a client asking: a WARN line while a store is over, one event per flip.
- `PUT /-/api/tasks/scheduler {"paused": true}` holds scheduled and queued runs on every node; an administrator's run
  now still runs; `paused` is in `GET /-/api/tasks`.
- One JSON line per activity event on stdout (`"audit":true`), independent of the log level, for a log shipper; the
  events table keeps its windows.
- Support bundle: `task-logs/` with the latest run logs, `?sections=` with Nexus's flag names, and
  `POST /service/rest/v1/support/supportzip`. `GET /service/rest/v1/system/node`.
- `app:tags` delegates creating, editing and deleting tags, tokens included (`nx-tags-*`), so that CI making a tag per
  build needs no admin account. The web UI's role editor does not offer it yet.
- E-mail: `subjectPrefix` (setting and use), `nexusTrustStoreEnabled` kept and honoured; `import-nexus -config` carries them
  and `maxConnectionPoolSize`.
- `POST /v1/blobstores/file` takes a relative path (under `<dataDir>/blobstores`), `maxConnectionPoolSize` on S3 stores,
  a comma list in `repositoryName` of the Maven snapshot tasks, `nx-privileges-*` as the roles domain.
- Real-client end-to-end tests for NuGet, RubyGems and Composer: `test/smoke/nuget-smoke.sh` (.NET SDK 10:
  pack, push, restore, search, delete), `test/smoke/rubygems-smoke.sh` (RubyGems 4 and Bundler 4: push,
  install, bundle, search, yank) and `test/smoke/composer-smoke.sh` (Composer 2.11: upload, require, update,
  `auth.json`, audit), each against a hosted, a proxy and a group repository, with the client on a
  network that has no route to the internet and 16 clients at once on the largest document.
- PyPI: `twine upload --sign` keeps the signature. A `gpg_signature` part is stored at `<file>.asc`,
  served at both path forms and through groups, marked on the file's link (`data-gpg-sig`, `gpg-sig`)
  and in the JSON API (`has_sig`), and deleted with its file. A proxy fetches one its upstream marks.
- PyPI: `pip search` of hosted repositories and groups (XML-RPC, `POST <repository>/pypi`): name and
  summary, one hit per version. A proxy answers nothing.
- PyPI: `mergeMembers: true` on a group merges the project pages of its members, as Nexus does; the
  default stays the first member that has the project.
- PyPI: `DELETE /repository/<hosted>/packages/<project>/<file>` deletes one file, with its core
  metadata and signature; `<file>.asc` deletes the signature alone.
- Helm: provenance files. `PUT <chart>.tgz.prov`, the `prov` field of `POST api/charts` and the
  component upload store one beside its chart, so `helm pull --verify` works, also through a proxy,
  which fetches `<chart URL>.prov`. It goes with its chart. The chart must be there, with the sha256
  the file signs.
- Helm: `DELETE <chart>.tgz` removes a version from a hosted repository (200, 404 when gone).
- Nexus API: search parameters `pypi.classifiers`, `pypi.description`, `pypi.keywords`, `pypi.summary`;
  a PyPI asset's `pypi` object has `name` and `version`.
- npm: `npm search` (`GET /-/v1/search`) on hosted, proxy and group repositories. Hosted looks through name, description and
  keywords of each package's `latest`, with Nexus's qualifiers; a proxy passes the request on, uncached; a group lists its
  members' hits in order, each name once.
- npm: `mergeMembers` on a group now merges: every member's versions, dist-tags and time, the first member winning, `latest` the
  highest of the members', tarballs from the first member that has the file. The default stays the first member alone.
- npm proxy: remotes that keep tarballs elsewhere (GitHub Packages, GitLab). A tarball not found at `<name>/-/<file>` is fetched
  from the URL the package document names; the routing rule sees the request path. A URL ending in a hash is offered as
  `<base>-<version>.tgz`, and the hash is still answered for lockfiles written through Nexus.
- npm: documents have an `ETag` and answer `If-None-Match` and `If-Modified-Since` with 304, so a warm client cache does not
  download them again.
- npm: `DELETE <package>` and `DELETE <package>/-/<file>` without a revision, as Nexus takes them.
- `repository.rebuild-metadata` regenerates npm package documents; Nexus's `repository.npm.reindex` creates that task.
- Nexus API: tarball assets carry `npm: {name, version}` and `contentType: application/x-tgz`; search takes
  `assets.attributes.npm.author`, `.description`, `.keywords` and `.license` (hosted repositories).
- `test/smoke/npm-smoke.sh` runs yarn classic, yarn berry and pnpm through the group as well as npm, against the public registry
  and a fake remote.
- CocoaPods: a git source on github.com, bitbucket.org or gitlab.com is answered as a tarball through
  the repository, so `pod install` works where clients cannot reach the git host.
- p2: the REST search parameter `p2.pluginName` (a bundle's Bundle-Name or a feature's label).
- Real-client smoke tests for CocoaPods (`test/smoke/cocoapods-smoke.sh`, CocoaPods 1.17 on Linux) and p2
  (`test/smoke/p2-smoke.sh`, the Eclipse p2 director and Tycho on a closed network).
- `test/compat/terraform.sh` runs the Terraform provider for Nexus (`datadrivers/nexus` 3.0.1) against
  Command Center from the official OpenTofu image (or Terraform, `TF_IMAGE`): apply, an empty plan,
  update, import and destroy of one resource of every kind, with S3 (SeaweedFS), Azure (Azurite) and
  a real directory (OpenLDAP). 62 of the provider's 70 resources work; `nexus_script`,
  `nexus_privilege_script`, `nexus_capability`, `nexus_iqserver`, `nexus_security_oidc` and the
  `nexus_repository_bower_*` fail with the reason.
- Nexus API: `GET/PUT/DELETE /v1/security/saml`, `GET /v1/security/ssl/truststore` and the LDAP server
  list (`/v1/security/ldap`, `change-order`) over Command Center's one directory.
- LDAP: `userOneLevel` (Nexus `userSubtree: false`) and `groupsAsRoles` (Nexus `ldapGroupsAsRoles`; a
  group's name grants that role, never `admin`). Both off by default.
- `strictContentTypeValidation` on a proxy: a remote file whose first bytes contradict its name is not
  cached and answers 404.
- Built-in privilege `nx-usertoken-current`.
- Yum: `mergeMembers` on a group: `repodata/repomd.xml` describes the merged metadata of the members
  that have it at that path, so that one `baseurl` shows and installs the packages of all of them,
  a proxy's too, the first member keeping a package and a path. Without the setting nothing changes.
  The merge streams (100,000 packages in a 128 MiB server: about 10 s, 45 MiB RSS), is made once across
  the nodes and again when a member's `repomd.xml` changes. A member that fails or cannot be read
  fails it: the previous merge with a `Warning`, or a 502, never a partial index.
- Yum: package groups. `repodata/comps.xml` or `comps.xml.gz` is taken by PUT and listed in `repomd.xml`
  for `dnf group list` and `dnf group install`; `DELETE` of that path or the asset API removes it.
- Composer proxies and groups pass security advisories on: `packages.json` offers the repository's own
  `api/security-advisories/`, which asks the upstream's API. `composer audit` reports advisories and
  `audit.block-insecure` refuses those versions as against Packagist, from a client with no route out.
  A name any hosted repository holds is never sent to an upstream. Nothing is cached, and an upstream
  failure is an error for the client (502, 429), never an empty list.
- NuGet proxies and groups serve `VulnerabilityInfo/6.7.0` (`vulnerabilities/index.json` and its pages,
  cached for `metadataMaxAge`): `dotnet restore` warns NU1901 to NU1904 as against nuget.org, from a
  client with no route out, and NU1900 when the upstream fails with nothing cached. A group serves
  the first member that has the resource.
- `test/smoke/composer-smoke.sh` and `test/smoke/nuget-smoke.sh` test advisories with the real clients
  on real packages. The Composer script also checks, against an upstream that logs what it hears, that a
  hosted name never reaches it and that a failing API is a failure.
- LDAP static groups, as in Nexus: `groupType: static` reads a user's groups from the group entries that list
  them (`groupOfNames`/`member`, `groupOfUniqueNames`/`uniqueMember`, `posixGroup`/`memberUid`), set with
  `groupBaseDN`, `groupSubtree`, `groupObjectClass`, `groupIdAttr`, `groupMemberAttr` and `groupMemberFormat`
  (`${username}`, `${dn}`). The search runs as the service account after the password bind and at every
  re-check, and feeds `groupMappings` and `groupsAsRoles`. Dynamic groups stay the default and do not change.
  If the search fails, the user signs in without roles from groups, with a WARN line and a failing `groups`
  step in the LDAP test. `test/smoke/ldap-smoke.sh` proves it against OpenLDAP.
- Web UI: a `mergeMembers` switch on npm, PyPI, R, Conda and yum group forms, off by default, with the
  dependency-confusion warning; the group's page says whether it is on.
- Web UI: the role editor offers the `tags` domain, and the tag screens follow its add, edit and delete
  actions instead of asking for an administrator.
- Web UI: the e-mail form has the subject prefix and, with TLS, the trust store switch.
- Web UI: an S3 store's page has an "S3 connection" form for keys, endpoint, region, path style and
  maximum connections; it shows the server's answer when the secret has to be entered again.
- Web UI: "Pause scheduler" and "Resume scheduler" on the tasks screen, a banner while paused, and
  "Stop" on a queued run, which drops it.
- Web UI: the repository of the Maven snapshot tasks is a text field that takes several names with
  commas, or `*`.
- Web UI: check boxes on the support page choose the sections of the bundle.
- Web UI: a repository administrator gets "Invalidate cache" on the proxies and groups they can open.
- Web UI: a note beside a p2 proxy's remote says that changing it deletes the cache.
- `test/smoke/purge-smoke.sh`: the purge with real npm, pip and go against the public registries.
- Web UI: the LDAP form has the group type, the static group settings with a quick fill for `groupOfNames`,
  `groupOfUniqueNames` and `posixGroup`, and the `userOneLevel` and `groupsAsRoles` check boxes.
- Web UI: a proxy's form has the `strictContentTypeValidation` switch ("Do not cache remote files whose first
  bytes contradict their name").
- `import-nexus` copies hosted yum (with `repodata/comps.xml` and `comps.xml.gz`), NuGet, RubyGems,
  R, Git LFS, Go and Conda repositories. Hosted Conan, Cargo, Terraform and Swift repositories are
  listed and reported one component per line with what to do instead: no public source says how a
  current Nexus lays them out.
- `import-nexus` copies scoped npm packages and publishes the manifest Nexus has (`deprecated`,
  `gitHead`, ...), sends a PyPI `.asc` with its file as `gpg_signature`, and uploads a Helm `.prov`
  after its chart, whatever name Nexus stored the chart under.
- An administrator signed in with a password or session may state an upload's original publish time
  with the header `X-Command-Center-Publish-Time` (RFC 3339, not in the future). npm `time.<version>`,
  Helm `created`, PyPI `upload_time`, NuGet `published`, yum `<time file>`, Go `.info` and the file's
  dates carry it; generated documents keep their real time. Anyone else, API tokens included, gets
  403 and nothing is stored; a format that records no time (cargo, ...) gets 400, and docker's `/v2/`
  does not read it. The event says `publishTime=`. `import-nexus` uses it, so yarn 4's age gate does not refuse imported versions
  for a day, and says so plainly when it cannot. `GET /-/api/me` answers `statesPublishTime`.
- `import-nexus -dry-run` names what npm and PyPI would refuse, as far as that shows without a
  download.
- `import-nexus -config` carries `docker.forceBasicAuth`: a docker repository without anonymous pull
  in Nexus, by that flag or by a Docker Bearer Token realm that is off, has its anonymous read off
  after the move. The end of the run says how many.
- `import-nexus -config` prints a manual action for each npm, PyPI, R, Conda and yum group: Nexus
  merges them, and `mergeMembers` stays off until the operator turns it on.
- `import-nexus -config` carries Nexus's LDAP static groups along with `ldapGroupsAsRoles`.
- `test/smoke/import-content-smoke.sh`: every format copied between two servers, then installed from
  the target with its real client.
- An S3-compatible API on a listener of its own (`s3: {listen: ":9000", region: us-east-1}`; off by default),
  tested with aws cli, boto3, rclone, s3cmd, restic and Terraform's S3 backend (`use_lockfile`). A bucket is a
  hosted raw repository and an object is the raw file at the same path, so privileges, writePolicy, content
  selectors, blob stores, quotas and cleanup apply unchanged, and files move freely between S3 and
  `/repository/`. AWS Signature Version 4 (header and presigned URLs, aws-chunked bodies with chunk signatures
  and trailing checksums); Signature Version 2 is refused. Object reads and writes with conditions and ranges,
  copies, batch deletes, listings (V1 and V2), and multipart uploads whose parts may reach any node. Content
  type, `x-amz-meta-*` and the standard stored headers survive a round trip. CreateBucket and DeleteBucket are
  refused: buckets are made in the web UI. Written from AWS's documentation; no schema change.
- S3 access keys: `GET/POST /-/api/s3keys` and `DELETE /-/api/s3keys/{id}`. Users make their own keys and
  administrators can make keys for others; the secret is shown once and stored sealed (and resealed by key
  rotation); at most 10 per user; a disabled user's keys stop working at once and a deleted user's keys go
  with it.
- Web UI screens for S3 access keys. Under the user menu, users create and revoke keys; a new key's secret is
  shown once with ready-to-copy aws cli and rclone settings. Under Security, administrators see every user's
  keys grouped by user, revoke them and create keys for another user. With the S3 API off, both screens say so
  and link to the guide. A hosted raw repository's page notes that it is also an S3 bucket.
- `GET /-/api/me` reports the S3 API's `port` and `region` (`s3`) to signed-in callers while the API is on.

### Changed
- The request log's `user` and the monthly users now name the user of a Docker registry token; such
  requests were logged without one.
- The script API paths (`/service/rest/v1/script`, `/script/{name}`, `/script/{name}/run`) answer as a Nexus
  with script creation turned off and say why there is no script API (200 `[]`, 410, 404), instead of a bare
  404 `not found`; anonymous callers get 401. nexus3-cli's repository and file commands, which need that API,
  now fail with this message.
- An R group lists a package name once per directory, from the first member that has it, with all the versions that
  member lists. A newer public version no longer beats an internal package of the same name, in the source index or
  in a binary one. A failing member is left out only when no later member answers.
- Conan login tokens last a year instead of an hour, so CI that logged in once keeps working. A changed password ends
  a local user's tokens; a disabled or deleted user is refused at once.
- An R proxy treats only package archives as content; every other file is re-checked every `metadataMaxAge`.
- A conda group lists a package name from the first member that has it, in any subdir, with all the
  builds that member lists, so a newer public build no longer beats an internal package of the same
  name. The key `mergeMembers` lists every member's builds again; it also lists every member's
  versions in an R group. A failing member is left out only when no later member answers.
- A cached proxy file whose remote now answers 404 or 410 is served, with `Warning: 110` and a WARN line, as in Nexus; it
  was a 404. npm packuments and PyPI project pages too: a proxied internal registry's 404 no longer hands a
  package to the next group member. Delete what must go.
- `PUT /v1/security/realms/active`: a list that names no token realm leaves the `token` realm as it is, so Nexus's default
  list no longer stops every API token. Turn it off with `PUT /-/api/realms`.
- Task states in the Nexus API: `DISABLED` reads `WAITING`, a queued run `RUNNING`, a stopped run's result `CANCELED`; a
  run of a disabled task is 405 there. A stop drops a queued run.
- The metrics privilege opens `/service/rest/metrics/*` (threads too) and `/v1/status/check`.
- `invalidate-cache` and `rebuild-index` take repository-admin edit, not admin.
- A HEAD of a raw or Maven file a proxy does not hold asks the remote with a HEAD and stores nothing, when the remote
  answers 200; otherwise it is the GET it was. Pull replication still fills the cache.
- Timeouts, refused connections and unresolvable names are no longer retried (`http.retries`, `connection.retries`).
- The SMTP test send works while e-mail is switched off.
- RubyGems groups: the merged `versions` file is kept until a member's file changes instead of for a
  minute, so a pushed or yanked version shows to Bundler through the group at once, on every node. Its
  header is the first member's: Bundler gets a 304 while nothing changed and only the new lines when the
  last member (the proxy) grew. It used to download the whole file (24 MiB with a rubygems.org proxy) on
  every run.
- RubyGems documents built per request (specs indexes, gemspecs, dependency API, hosted `info/`, group
  `versions` and `names`) carry no `Last-Modified`.
- Composer proxies serve package metadata minified as the upstream wrote it (Composer expands it), and
  keep only inline packages and notices of the upstream's `packages.json`.
- NuGet search: the `versions` of a hosted hit are spelled in lower case (`1.0.0-beta`), as they are stored;
  the hit's own `version` keeps the spelling of the `.nuspec`.
- PyPI: `writePolicy: allow` is honoured. Uploading a file the repository has, in any spelling,
  replaces it, for a user with edit as well as add. `allow_once` (the default) still refuses it.
- PyPI: the `/simple/` list of a proxy is its remote's (pypi.org: 48 MB, 930 000 projects, fetched
  when the page is asked for, cached by `metadataMaxAge`, streamed) plus its cached projects, and a
  group's its members'. Without a usable remote page it lists the cached projects as before.
- Helm: hosted repositories take every chart version the helm client takes (`v1.2.3`, `1.2`,
  `0.46.00`), not only strict SemVer 2. Such files in a proxy are components now: in search, in the
  browser and in cleanup.
- Nexus API: a PyPI file's generated `.metadata` is no asset of its component. A release of one wheel
  is one asset, and `search/assets/download` finds it.
- Nexus API: `DELETE /assets/{id}` deletes a hosted PyPI file or Helm chart (or provenance file)
  through the format's handler instead of answering 400 for part of a larger component.
- Routing rules on PyPI and Helm proxies see the request path, not the path of the file's upstream
  URL, and refuse before the cache is read, through a group too.
- npm honours `writePolicy`: `deny` refuses publish, dist-tag changes and deprecation with 400 (they were accepted), `allow` lets a
  publish replace a version (it needs edit as well as add). `allow_once`, the default, is unchanged.
- npm proxy: versions the remote no longer lists stay in the document while their tarball is cached, and a remote 404 or 410 for
  a cached document or tarball answers the copy, as Nexus does. Delete the cached assets to forget them.
- npm: a user keeps the 100 tokens from `npm login` used last; older ones are revoked at the next login. Tokens made by hand do
  not count.
- npm proxy: a changed `remote` makes the cached content stale at once, as Nexus does.
- npm proxy: a scoped package's document is requested as `@scope%2fname`, as the npm client does.
- npm: `_npmUser.name` of a published version is the authenticated user, and a hosted document repeats the description, license
  and the like of `latest` at its top.
- Nexus API: an npm package document is listed as path `/<package>` with that download URL (it was `/<package>/package.json`).
- Cleanup: an npm version that is no SemVer and contains `-` is a prerelease, as Nexus reads it.
- CocoaPods: podspecs are metadata, re-checked every `metadataMaxAge`; archives are cached at their
  request path `pods/<Pod>/<version>/<file>`, and only a downloaded archive makes a component.
- p2: `p2.mirrorsURL` is removed from `artifacts.xml`, `.jar` and `.xml.xz`, so clients fetch bundles
  through the proxy; the rewritten document replaces the cached one.
- p2: changing a proxy's `remote` deletes its cached files.
- p2: a group's children are relative to the URL the client used (no `baseURL` needed), and its
  documents carry the time the group or a member last changed as `Last-Modified`.
- p2: the Nexus API reports `group: null` for components; `group=` searches keep working.
- Nexus API, repositories: a PUT replaces as Nexus's does. A body without `cleanup` clears the policies,
  and an `httpClient` without `authentication` clears the remote's credentials.
- Nexus API: `docker.forceBasicAuth` is the repository's anonymous-read override, set and answered (it
  was always answered `true` and did nothing).
- Nexus API: an S3 `bucket.expiration` reads back as written; it changes nothing, as there is no bucket
  lifecycle rule (it was dropped and answered -1).
- `import-nexus -config` carries `strictContentTypeValidation` of proxies, a blob store group's soft
  quota and `userSubtree: false`.
- Yum: a PUT or component upload under a name other than the package's, as Nexus documents with
  `.../yum-hosted/test.rpm`, is accepted (was 400). The package is stored in that directory under its
  own name, which the 201's `Location` gives; a GET of the name uploaded to is a 404.
- After an upgrade Composer and `dotnet restore` refuse or warn about versions they used to take
  through a proxy or a group, as they do against Packagist and nuget.org. With `TreatWarningsAsErrors` a
  build can fail. An allow-list routing rule must let `/api/security-advisories/` (Composer) and
  `/vulnerabilities/` (NuGet) through, or the proxy goes on without warnings.
- A Composer proxy's `packages.json` has no `Last-Modified`: clients would have kept a copy without the
  advisories offer for as long as the upstream's file did not change.
- npm audit: a request that is not JSON is a 400 here instead of going to the remote.
- `/v1/security/ldap`: `groupType: static` with `ldapGroupsAsRoles` is accepted and acts, and reads back as
  written; an incomplete set is a 400 with `ldapGroupsAsRoles` on and does nothing with it off. A complete set
  with it off now feeds `groupMappings`. Any other `groupType` is a 400.
- LDAP searches stop at 4 MiB of messages per search; the limit on messages now follows the size limit.
- Web UI: client setup hints now show the upload command of Go, Cargo, npm and Helm repositories and
  yum's `comps.xml`, Raw repositories have hints at all, and read credentials are shown for every host
  with a note saying when they are needed, not only for hosts other than localhost.
- `repository.purge-unused` also deletes a proxy's cached files without a component (package documents, indexes) that no
  one read and the proxy did not check in the last `lastUsed` days, as Nexus does; the disk space comes back at the next
  `blobstore.compact`. It keeps those of a blocked proxy, those of a proxy another group member follows where the format
  answers from the first member that has a package, an npm document or PyPI project page while files of it are cached,
  and a proxy's own records. A run deletes at most `maxComponents` such files.
- A read of a proxy's cached document moves its last download time, at most hourly, without counting a download.
- PyPI proxy: an answer that is no page of the project (a sign-in or error page with 200; also an empty HTML page) is a
  502 and is not cached, a cached page keeps answering, and a group's next member no longer stands in. It was a 404.
- `Fetcher.Request` honours a blocked remote and counts for auto-block: a blocked Terraform proxy no longer asks the
  remote's module download endpoint and uses the answer it kept.
- `import-nexus -config`: a repository Nexus has read-only (DENY) stands closed from the start and is
  opened for its own copy alone, when something is missing. A marker tag `import-nexus-open.<repo>`
  lets the next run close what a killed one left open, without `-update`; an interrupt closes it
  itself. A repository offline on Nexus gets one line instead of a failure per file.
- `import-nexus`: a file that fails no longer stops the other files of its component.
- `import-nexus`: a re-run counts what the target has as skipped whatever the format answers (409,
  PyPI's 400, Maven's and raw's 400, npm's 403); a 409 that is no duplicate, and a docker tag held by
  another manifest, are failures now, where they counted as skipped.
- Cleanup's `lastDownloadedDays` and snapshot purges count a never-downloaded file from when its row
  was written if that is later than its dates, so that an import with stated times is not selected
  on the first run.
- Composer, NuGet, RubyGems, Swift, Terraform, Conan, Cargo, R and conda proxies: only the remote's 404 and 410 count as
  "not here" for the document that decides who owns a package in a group (`p2/<name>.json`, a flat container
  `index.json`, `info/<name>`, a release list, `versions`, a recipe's `latest`, a Cargo index file, `PACKAGES`,
  `repodata.json`, `current_repodata.json`, `channeldata.json`). Any other 4xx, and a 200 that is no such document (a
  sign-in page, an error text, a JSON error), is a 502, is not cached, and leaves no negative record; a group no longer
  passes to the next member, so a refused internal registry cannot hand a name to a public member (dependency
  confusion), as npm and PyPI already did. A cached copy keeps answering with `Warning: 110`.
- A group without `mergeMembers` no longer lets an offline member's names go to a later member: taking a repository
  offline does not change who owns a name. Composer, NuGet, RubyGems, Swift, Terraform, Conan, Cargo, Helm and Docker
  answer 503 `group member "<name>" is offline` for what no member ahead of it has, as npm and PyPI do. R, conda, yum and
  a Helm group's `index.yaml` answer 503 when an online member follows the offline one; with none after it, or with
  `mergeMembers`, it is left out as before. APT answers 503 for an offline hosted member's distribution. Lists and
  searches still answer from the online members. Maven, Go, raw and p2 groups still skip an offline member.
- `repository.purge-unused` keeps the cached files of R, conda, yum and APT proxies another group member follows, as it
  does for the other formats whose first member answers: deleting them could hand the name or path to that member.
- Blob store usage in `GET /-/api/blobstores` and `/-/api/blobstores/{name}` (the Blob Store and status
  screens) is the count the Prometheus metrics use, made at most once every 30 s for all stores, so it may lag
  uploads by that much; creating or deleting a repository counts again. Counting the distinct blobs of 3
  million assets takes PostgreSQL about 4 s with default settings, and each view took 3.3 to 6.3 s.
- PyPI JSON API: keys come in document order (they were alphabetical), the answer is chunked (no
  Content-Length), and a proxied document found broken after its first 32 KiB cuts the connection instead of
  answering 502.
- `test/load/readers.sh` (concurrent readers per format) and `test/load/large.sh` (a 3 million asset
  database) added.

### Fixed
- Cleanup `releaseType: prerelease` (and the search parameter `prerelease`) took nearly every conda, R, yum, apt and
  docker component for a prerelease, because their versions join a build, a release number or a tag variant with
  `-` (`1.2.3-4.el9`, `1.2-alpine`): a policy for prereleases selected them all. Those formats have no
  prereleases now.
- Git LFS: `git push` could not upload. The batch answer marked every object `authenticated`, so git-lfs sent
  the upload without credentials and repeated it on the 401 without end. Objects are no longer marked, and
  git-lfs sends its credentials.
- Docker proxy: the tags list held only the upstream's first page (100 tags from quay.io and ghcr.io). The
  pages are now followed and cached as one list; a list cached before is replaced at its next refresh.
- Docker: `skopeo delete` was denied. The token endpoint now grants the scope action `*` as the pull, push
  and delete the user may use.
- A client repeating refused uploads on many connections could get a 128 MiB container OOM-killed in seconds, without
  credentials: what it sent stays in the kernel's socket buffers for the 500 ms a refused connection is kept, and
  those count against the container, outside GOMEMLIMIT. The connection limit now follows the container's memory
  (limit minus GOMEMLIMIT, 160 KiB a connection, at most 1024): 307 in the default 128 MiB. `test/load/flood.sh`
  proves it.
- Yum: primary.xml lists weak dependencies, so `dnf install` installs what a package recommends, and
  the directories and ghosts under `/etc` and `bin/`. other.xml lists the newest 10 changelog entries,
  oldest first, as createrepo_c does. `repository.rebuild-metadata` reads stored RPMs again to fill in
  packages uploaded earlier.
- APT: `apt-get update` of an empty repository works, and one right after the first upload sees it.
- APT: in a group, a hosted member with packages answers alone for its distribution, so a proxy with
  a suite of that name (Debian's `stable`) no longer hides its packages.
- Terraform: a proxy of registry.opentofu.org installs modules: the source can be in the response body.
- Hugging Face: `hf download` and `snapshot_download` of huggingface_hub 2.x work: tree listings hide
  Xet hashes. Listings past 1000 files are no longer cut short: the next page's `Link` is kept.
- Hugging Face: a missing file, revision or repository is a 404 with the Hub's `X-Error-Code`, so
  clients raise the right error. A regular file has one ETag before and after it is cached.
- Hugging Face: Xet tokens are no longer passed through and cached: any reader could get one made for
  the `remoteAuth` account.
- Swift: SwiftPM on Linux no longer hangs without or with wrong credentials: it gets a Bearer challenge.
- Conan 2 could not log in: `v2/users/authenticate`, `v2/users/check_credentials` and `v2/ping` answered 404.
- `conan search <ref> -q` of Conan 1 with revisions failed: `v2/conans/<ref>/search` answered 404.
- A conda group hid its hosted packages from micromamba and conda, which read sharded repodata first and got only a
  proxy member's. A group now answers only its merged `repodata.json`.
- Conda packages of a channel below a proxy's root (`<repo>/conda-forge/...`) were not components, so search, cleanup
  and purge-unused skipped them and the cache only grew.
- An R group left out a member whose remote has only `PACKAGES.gz`, such as a Nexus hosted repository.
- R packages a proxy caches outside CRAN's directories were not components.
- The repository PUT of the Nexus API told a caller without rights whether a repository exists.
- `GET /v1/tasks?type=` missed alias ids and listed apt rebuilds under the Maven rebuild id.
- `blobsOlderThan: ""` was refused. Sub-minute durations read as 0 in the Nexus API, which a read-then-write stored as
  "always revalidate"; they now round up.
- `GET /v1/repositories/{name}` ignored a grant on a group that contains the repository.
- NuGet: `dotnet nuget push` got 404. The client sends its PUT to the push URL with a `/` appended
  (`api/v2/package/`), which was not a known path.
- A few concurrent clients with read access could kill a server in the default 128 MiB container: 2 on a
  NuGet search with `take=1000`, 8 on a large Composer proxy metadata file (Packagist's
  `aws/aws-sdk-php`), 64 on NuGet registration pages. These documents are now written as they are read.
- A hosted NuGet, RubyGems or Composer package with many versions no longer takes every row into memory
  per request: at 1500 versions 8 to 32 clients could kill a 128 MiB server, and now 64 stay under 90 MiB.
- RubyGems: the first `gem install` or `bundle install` through a group with a rubygems.org proxy took
  about 200 MiB to merge the `versions` files and killed a server in the default 128 MiB container, whatever
  the member order. The members are read as streams and one merge is built at a time.
- RubyGems hosted: `gem list -r` and `gem search` within a second of a push or yank got a 304 and showed the
  index from before.
- Composer proxy: `composer audit` failed on a closed network, because Packagist's `filter.summary-url` was
  passed on to the client.
- PyPI: an upload with more than 256 form fields was refused with 413. twine sends one per
  `Requires-Dist`, `Provides-Extra` and classifier.
- PyPI: an ALLOW routing rule that names projects refused every file not cached yet.
- PyPI: a sign-in or error page answered with 200 by an upstream made the project exist in the proxy,
  and the proxy its owner in a group.
- PyPI: REST search found a project only by its normalized name; `my_pkg` and `my.pkg` find `my-pkg`.
  Old file types a proxy serves (`.tgz`, `.exe`, ...) are components, so cleanup reaches them.
- Helm: a cached chart was returned before any freshness check, so `contentMaxAge` and
  invalidate-cache did nothing and a version published again kept its old bytes.
- Helm: a chart newer than the proxy's cached index was 404 until `metadataMaxAge` passed. The remote
  is asked for its index again, at most once a minute per node.
- Helm: a second chart whose file name reads the same (`demo` `1.0.0-2.3.4`, `demo-1.0.0` `2.3.4`) took
  over the first one's file; it is 409 now.
- npm proxy: a sign-in or error page answered with 200 was cached as a package document or a tarball, and the tarball stayed until
  an admin deleted it. Nothing that is not a package document or a gzip file matching the document's checksums is cached now; the
  client gets 502 or the copy cached before.
- npm: the download URL of a package document in `/v1/assets` and the HTML browse answered 404.
- CocoaPods: the REST `downloadUrl` of a cached archive answered 404.
- CocoaPods, p2: a routing rule was applied to the upstream URL's path of an archive or of a mirrored
  child's file as well as to the request path.
- Go: a proxy's routing rule answered 403 for `sumdb/...`, which made the go command fail verification.
- Go: `DELETE /v1/assets/{id}` deletes a version's `.info`, `.mod` and `.zip` together (hosted: 400 before).
- Go: REST search finds components by the case-escaped spelling in `name=` and `version=`.
- p2: bundles below a composite child's directory were not components (search, cleanup, metadata tab).
- Nexus API answers that kept the Terraform provider's plan from ever being empty: `cleanup` is `null`
  without policies, `proxy.remoteUrl` as written, and read back as written `strictContentTypeValidation`
  on proxies and groups, a group's `blobStoreName`, `proprietaryComponents`, `pathEnabled`, `indexType`,
  `queryCacheItemMaxAge`, `deployPolicy` at depth 0, `preemptive`, `signerType`, and the e-mail identity
  switch without TLS.
- A blob store group's `softQuota` was silently dropped by the Nexus API.
- `nexus_security_ssl_truststore` left an orphan certificate behind: its create failed after the POST.
- Turning two realms off at the same time could undo one of them (`PUT /-/api/realms` `off`, under the lock).
- A zip without entries failed strict content type validation.
- `import-nexus -update` keeps a proxy's credentials on the target.
- npm audit sent every name in the client's lock file to the remote, through a proxy and through a group,
  including packages from hosted repositories. Names a hosted repository holds, and names the routing
  rule refuses, are now removed first, as are the project's name and `install` and `remove` lists.
- LDAP `groupsAsRoles` no longer makes an administrator through a role that contains `admin`, when a group
  has that role's name. A mapping to that role still does.
- Web UI: client setup hints that did not work: `dotnet` without `--allow-insecure-connections` on an
  http source, Composer without `secure-http false` on http and with `http-basic.<host>` lacking the
  port, `gem push --key <token>` (`--key` names a credentials entry; the hint now uses
  `GEM_HOST_API_KEY`), the RubyGems default source left in place, `helm cm-push` without
  `--context-path`, `swift package-registry login` without `--no-confirm` and offered over http where
  it cannot work, `git credential approve` without a credential helper, a `conan remote login` hidden
  on localhost although uploads need it, and pip `trusted-host` on https hosts.
- Web UI: forms other than the repository form said "Could not save the repository" on any error.
- Web UI: the notice of an unavailable blob store no longer says its repositories answer 503 when only
  the probe failed.
- npm proxy: what a remote answers is checked before it is stored. A crash could leave a sign-in page cached (a tarball
  until an admin deleted it), a refused page made a created and a deleted webhook, clocks over 30 s apart could serve the
  page, and a hanging remote made a node's requests wait behind the others' fetches.
- Composer proxy: an archive that does not match its `shasum` is no longer stored and deleted again.
- Helm proxy: an upstream answer that is no index no longer replaces a good index, which made every read a 502 until
  `metadataMaxAge`.
- Go and Cargo proxies, and PyPI files the index gives no hash for: a web page answered with 200 is no longer cached (a
  Go `.zip` stayed until an admin deleted it).
- apt proxy: a Release fetched with no copy before it expires the metadata beside it.
- npm audit passes the request's query string to the remote.
- The REST `downloadUrl` of NuGet and Git LFS files is where a client reads them; it was a 404.
- Helm proxy: an answer that parses but has no `apiVersion` (JSON, a YAML error document) was read as an empty index, so a
  group passed every chart to the next member; a page or a refused index left a negative record for `negativeCacheTTL`.
- What is no JSON, or not the JSON it should be, no longer replaces a good copy for `metadataMaxAge`, during which each
  read was a 502: Composer's root, metadata and search, NuGet's service index, registration, search and vulnerability
  files, Swift, Terraform's discovery, version lists and downloads, Conan's documents, CocoaPods podspecs, Hugging Face
  listings, Docker manifests and tag lists, the PyPI JSON API, Go `.info` and `@latest`, Cargo's `config.json`.
- `repository.purge-unused`: a tarball or file fetched after a run chose its package document, and before the delete,
  now keeps the document.
- yum merge: a relative `xml:base` is joined to `href` (it was stripped, so the location pointed at the
  wrong file) and checked like any href.
- yum merge: a member document with an entity reference other than XML's five and character references, or
  with mismatched or unclosed tags, fails the merge, naming the member, instead of producing an index dnf
  rejects.
- yum: a sign-in or error page, any answer without a `<repomd>` root, or a 4xx other than 404/410 for a
  proxy's `repodata/repomd.xml` is a failure, not a miss: a merged group no longer serves a partial index,
  and a direct read answers 502 (or the cached copy, marked stale).
- Cleanup: a download counted on the node running cleanup after it wrote the pending counts now keeps the
  component (`lastDownloadedDays`).
- The main port fixes each connection's kernel receive buffer at the size the connection limit assumes: the
  kernel's autotuning let 60 concurrent 16 MiB uploads hold 95 MB of socket memory and get a 128 MiB server
  killed. Downloads keep the kernel's send autotuning.
- A few concurrent readers could still kill a server in the default 128 MiB container (`test/load/readers.sh`):
  16 clients on a PyPI proxy's JSON API document of botocore's size (3.9 MB), 16 on the JSON API document of a
  hosted PyPI project or the release list or a release of a Swift package with 1500 versions, 16 on an R group's
  `PACKAGES.rds` or `PACKAGES.gz` after the CRAN proxy's index changed, 64 on a hosted crate of 1500 versions,
  64 on a conda group with `mergeMembers` after its proxy's repodata changed, and 64 on an 18 MB npm packument
  through a proxy on a busy host. These documents are now written as they are read, a batch of rows at a time,
  and a group's merged documents (Maven metadata and archetype catalog, conda repodata, R `PACKAGES` and the
  files derived from it) are built by one request at a time on every node while the others wait for its copy.
- The repository dashboard, and the leader's usage refresh every minute, held every component of a repository
  in memory to count them: a repository of a million components (3 million assets) took a 128 MiB server down.
  They now hold one package or one unit of paths at a time (17 MiB at 3 million assets, 2.4 s).

### Security

- Composer proxy: the security advisories API named in a remote's `packages.json` is now only called on the
  remote's host or its parent domain over https (or over http on an http remote's own host), redirects
  included. Other targets are not offered and are logged. Through an HTTP forward proxy, which resolves host
  names the egress policy cannot check, a public upstream could make the server POST to an internal host.
- Composer advisories and npm audit: remote requests take a fetch slot, stop after 60 seconds without data,
  and are size-bounded; the Composer answer is copied one token at a time. 64 concurrent advisory requests
  against a slow 15 MiB answer took a 128 MiB server down; they now peak at 42 MiB.
- npm audit: an answer without Content-Length that runs past 16 MiB now aborts the connection instead of
  ending as a truncated 200.
- Staging move: a moved version is published at the time of the move (npm `time`, Helm `created`, PyPI
  `upload_time`, NuGet `published`, yum `<time file>`, file times). Add on staging plus move rights could
  wait out a client's age gate (yarn 4 `npmMinimalAgeGate`) and promote a version that looked old.
- yum `mergeMembers`: packages left out as duplicates count toward the 500 000-package limit, and a member
  document is read to at most 8 GiB decompressed. A few MiB of compressed `primary.xml` repeating one
  package grew memory without bound.
- import-nexus: a download is held to the asset's `fileSize` and stops after 60 seconds without data, so a
  broken or malicious source cannot keep a read-only target repository open.

### Upgrade notes
- Yum: packages uploaded earlier have no weak dependencies in repodata until `repository.rebuild-metadata`
  runs on the repository. It now reads every RPM's header under the repository's lock, so uploads to that
  repository wait meanwhile (three ranged reads per package on S3).
- Yum depth: create repositories of depth 2 to 5 only once every node runs this version: an older node
  would write repodata one level down for them.
- Hugging Face: tree listings are cached under a new key, so each is fetched once more; the old copies stay
  until the repository is deleted. A proxy cut off from the Hub cannot serve a listing cached only before
  the upgrade. Listings of more than 1000 files need `baseURL` to be what clients open.
- **R groups list less.** An internal package now hides every public version of that name, including public binaries.
  A client that was getting the public version of a colliding name now gets the internal one: that is the point of the
  fix, but check for accidental collisions. The merge is redone once on the first read after the upgrade.
- **R proxies** re-check every file that is not an archive each `metadataMaxAge`. Conditional requests only.
- **Cleanup on proxies:** cached R packages outside CRAN's directories and conda packages below a channel were
  invisible and now count as components, so an existing policy can select them. They are fetched again on demand.
- **Conan tokens:** tokens issued before the upgrade keep working until their hour ends; new ones last a year. In a
  mixed cluster an old node accepts new tokens and ignores `pwd`.
- **HA:** nothing new is shared. Tokens stay signed and stateless, `PasswordStamp` reads the node's snapshot, which user
  changes already refresh; merges are stored by fingerprint as before.
- **Conda groups list less.** An internal package now hides every public build of that name. A client
  that was getting a public build of a colliding name now gets the internal one, or none on a platform
  the internal package does not have. Set `mergeMembers: true` on the group to keep the old merge.
- **Proxies keep serving what the remote lost.** An expired cached file whose remote answers 404 or 410 was a 404 and now is the cached copy with `Warning: 110`, a WARN log per request and a remote request per request, for as long as the remote says so. A package withdrawn upstream stays downloadable by its URL until it is deleted (`DELETE /v1/assets/{id}`, the component, or a cleanup policy); the firewall still applies. `invalidate-cache` does not remove it. npm packuments and PyPI project pages too, so a package stays with its group member until the copy is deleted there.
- **A realm list no longer turns API tokens off.** Use `PUT /-/api/realms`. Check any script that removes the token ids to disable tokens.
- **Monitoring**: `DISABLED` is gone from the task API; a run of a disabled task is 405 where it ran; a store's `unavailable` can now be true for a store that is open; `Blob Stores Ready` can fail when an S3 replica is down, even though the primary works.
- **Rolling upgrade**: older nodes do not apply new S3 settings in place. Finish the upgrade before rotating S3 keys; such a node uses the old keys until restarted.
- **`commandcenter config apply`** still refuses a changed `s3` ("cannot be changed"), so export again after changing a store through the API.
- **HEAD on a raw or Maven proxy** no longer fills the cache when the remote answers it. A script that warms a cache with `curl -I` must GET.
- **`http.retries` and `connection.retries`** no longer retry timeouts and refused connections. A setup that relied on riding out a refused connection needs another way.
- **Logs**: one more JSON line per activity event on stdout (each upload, delete, sign-in...). A shipper can select `audit=true`, or drop them.
- **A hosted PyPI repository with `writePolicy: allow`** was accepted before but refused every repeated file. It now replaces. The default `allow_once` is unchanged. Check repositories set to `allow` that relied on the refusal.
- **Routing rules on PyPI and Helm proxies** now see the request path, not the upstream URL's path. A rule written for the upstream path (`^/packages/aa/bb/.*`, `^/charts/.*`) no longer matches and must name the request path. ALLOW rules naming projects or charts start to work; a cached file a rule refuses is no longer served through a group.
- **A PyPI proxy's `/simple/`**: the first GET after an upgrade (and after each `metadataMaxAge`, default 24 h, when the page changed) downloads the remote's root page, 48 MB for pypi.org, into the blob store. An old copy is reclaimed by the compact task like any other. pip and uv never ask for it. A monitor polling `GET /simple/` should move to HEAD.
- **A Helm proxy** reads its upstream table on every chart request: after a restart the first request parses the cached index once. A republished version upstream is now fetched again; before it kept its old bytes.
- **REST**: scripts that expected `.metadata` assets in components no longer see them (they remain in `/v1/assets` and at their URLs). Scripts that relied on the 400 of `DELETE /v1/assets/{id}` for a PyPI file now delete the file.
- **Rolling upgrade (N-1)**: an old node answers 404 for `.prov` and for `.asc` until it is upgraded, and ignores `has_sig`. Nothing is stored that an old node misreads. No schema change.
- **An npm repository with `writePolicy: deny` becomes read-only for clients.** It was not before, whatever the UI said. Check such
  repositories before upgrading. One with `allow` now takes a re-publish.
- **A proxy no longer follows a removal at the remote.** A version or package unpublished upstream stays installable from the
  proxy if its tarball was cached. That is what Nexus does and what the owner asked for; to forget one, delete its tarball and the package document
  (`DELETE /service/rest/v1/assets/{id}`), and the firewall still blocks what it knows.
- A remote whose tarballs are not gzip can no longer be proxied (no real registry was found to do that; clients would need a plain tar).
- Hosted documents get the hoisted fields at their next write, or at once with `repository.rebuild-metadata` (`format: npm`).
- Scripts that read `/v1/assets` and match `/<name>/package.json` see `/<name>`. The old URL keeps answering.
- Nothing to migrate; `schemaVersion` is unchanged. An older node in a rolling upgrade serves as before; a `login-` token works on it.
- **CocoaPods**: the server now needs `github.com`, `codeload.github.com`, `bitbucket.org` and `gitlab.com`
  for pods with git sources; a site where only the clients reach them breaks. `SPEC CHECKSUMS` in
  `Podfile.lock` change, so pods reinstall once: commit the lock file. Component lists shrink, and cleanup
  policies now remove archives only; cached podspecs stay. More conditional requests go upstream.
- **p2**: the first read rewrites each cached artifacts document (the old blob is reclaimed by compact).
  Changing a remote deletes the cache. Bundles below child directories become components, so `format: p2`
  cleanup policies now apply to them (fetched again on demand).
- **Go**: no data change. Paths that are not GOPROXY routes answer 400 or 404 instead of the rule's 403.
- An older node ignores the new keys in a repository's definition and the new settings rows.
- Saving in the web UI of an older node a proxy that has strict on is 400 (its rule), and it drops the `nexus` values, which only read back: the next plan shows and restores them.
- Saving the LDAP form on an older node drops `userOneLevel` and `groupsAsRoles`, and an older node does not honour them. Set them when every node is upgraded.

- **A PUT now replaces.** A script that PUTs a repository without `cleanup` loses the cleanup policies, and one that sends `httpClient` without `authentication` loses the remote's credentials. Read, change, PUT back; the secrets are never in the answer, so send the password again or leave `httpClient` out.
- `GET` of a repository has `cleanup: null` in place of `{"policyNames": []}`; `proxy.remoteUrl` no longer gains a `/`.
- **`docker.forceBasicAuth: true` now acts**, and it is Nexus's default and the usual value. A script or configuration sending it turns anonymous pull off for that repository, as in Nexus. Stored repositories do not change until one sends it. Answers change: a repository without an override reads `false`.
- **`strictContentTypeValidation: true` on a proxy now acts** on the next PUT that sends it, and scripts and provider configurations usually send `true`. A remote that serves another type under a known extension (a `.jar` that is not a zip) then answers 404 and is not cached. Stored proxies have it off.
- A PUT on `/blobstores/group/{name}` without `softQuota` removes a quota set in the web UI.
- `import-nexus -config` run again against a Nexus with `userSubtree: false` says `differs: userOneLevel`; `-update` sets it. Until then the target searches the whole subtree, as it always did.
- A script that relied on the 400 for a wrong file name now gets a 201.
- Turn `mergeMembers` on a yum group only once every node runs this version: an older node refuses the definition or, if it
  loads it, answers from the first member.
- A merging group stores up to two generations of merged metadata per path in the default blob store. A path that stops merging
  keeps its copies until the group is deleted.
- A proxy member now downloads filelists and other too, which dnf alone rarely asks for (Rocky 9: 30 MiB more per metadata
  change). Old hash-named repodata files stay in a proxy's cache as before; nothing in cleanup removes them (not changed here).
- The proxied metadata age now decides how fresh the merge is: `metadataMaxAge` of the proxy, 24 h by default.
> **After this upgrade clients refuse or warn about versions they used to take.** This is what they do against Packagist and nuget.org.

- **Composer.** Through a proxy or a group with a proxy, `composer update` and `composer require` no longer pick a version with a security advisory; a project pinned to one fails to resolve ("... were not loaded, because they are affected by security advisories"). `composer audit` exits 1 when it finds any. `composer install` from a lock file is not affected. Ways out, all Composer's: update the package, `policy.advisories.ignore` or `ignore-id`, `policy.advisories.block: false`, `--no-blocking`.
- **Composer, the server's network.** The server must reach the API the upstream names, for Packagist `packagist.org`, not only `repo.packagist.org`. If it cannot: `composer audit` exits 100, `composer update` warns and goes on.
- **NuGet.** `dotnet restore` through a proxy or a group warns NU1901 to NU1904. With `TreatWarningsAsErrors` that fails a build that used to pass, and an unreachable upstream with nothing cached does the same through NU1900. Ways out: update the package, `NuGetAuditSuppress`, `NuGetAuditLevel`, `NuGetAuditMode`, `WarningsNotAsErrors`, `NuGetAudit=false`. A client sees the new resource once its cached copy of the service index expires.
- **Routing rules.** An allow-list rule on a proxy must let `/api/security-advisories/` (Composer) and `/vulnerabilities/` (NuGet) through, or that proxy goes on without warnings, as before. A rule refusing `p2/<name>.json` now also keeps the name out of the POST.
- **Content selectors.** A user with only a selector needs it to match those paths too: otherwise a 403, which `composer audit` reports as a failure, `composer update` warns about, and NuGet turns into NU1900.
- **npm.** A malformed audit body is a 400 from here. Results for private names are gone from the report, as they should be. A group is still answered by its first proxy alone.
- No stored data changes meaning, nothing to migrate.
- Set LDAP static groups when every node is upgraded. An older node does not honour them, and saving the LDAP form on one drops them.
- A body already stored through `/v1/security/ldap` with `groupType: static`, `ldapGroupsAsRoles: false` and a complete set is derived from the directory until it is written again. From then on the mappings read the group entries. Terraform shows this once as drift.
- Anyone relying on a directory group named as an admin-containing role, through `groupsAsRoles`, must map it.
- **A scheduled `repository.purge-unused` now removes more.** Check that the proxies it covers can fetch again. Nothing is lost that the remote still has; what the remote lost is lost if no one used it in `lastUsed` days.
- **Before the first purge, let the proxies serve for a while.** A document's reads are recorded from this version on. One read only from the cache since before the upgrade (a failing or never-expiring remote) looks unused until it is read once; an hour or a day of traffic is enough. Blocked proxies are not touched anyway.
- **PyPI**: a remote that answers 200 with an empty HTML page for projects it does not have now fails a group it stands ahead of with 502, instead of passing to the next member. No index I know of does that (pypi.org, Nexus, Artifactory, devpi, pypiserver answer 404, by memory; only pypi.org was run). The log says `not the page of project`. Reorder the group or fix the remote.
- Pages and documents cached wrongly by older builds stay until their `metadataMaxAge`; a tarball or `.zip` of a sign-in page cached by an older build stays until deleted, as before.
- Rolling upgrade: nothing to migrate. An older node still stores and undoes for npm, so while both run, a new node can read what an old node is about to undo; that ends with the rollout. `Used` writes through the existing counters.
- **`import-nexus -config` run again on a target from an earlier version:** every docker repository with `forceBasicAuth: true` in Nexus (Nexus's default) that the earlier run made now shows `differs: docker.forceBasicAuth` and a manual action. They allow anonymous pull if the global is on. `-update` closes them.
- **New lines on every `-config` run** for groups that merge in Nexus, until `mergeMembers` is on.
- **A tag `import-nexus-open.<repo>`** appears in Tags while a read-only repository is open for its copy. If one stays, a run was killed: the next run deals with it.
- **`lastDownloadedDays`:** a proxied file never downloaded counts from its last check by the same rule. That only keeps something longer.
- **`GET /-/api/me`** has one more field. **`downloadUrl`** of NuGet and Git LFS files changes to one that works.
- Mixed versions: an older node ignores the header, so a stated time is lost on it silently. Import after every node runs this version. An older target answers `/-/api/me` without the field, so the importer sends none and says so.
- A remote that answers 403 for a missing key (S3 read without `s3:ListBucket`, CloudFront in front of it) now gets a 502
  for each such document it lacks, on a proxy outside a group too, and a group stops there. Make it answer 404, or send it
  only its names with a routing rule. For conda that includes a `current_repodata.json` or `channeldata.json` it never
  built, for R a `bin/...` directory it does not have.
- A member kept offline in a group now stops public packages through that group too, unless it is the last member. Take
  it out of the group if it stays offline for long.
- Negative records from before the upgrade stay until `negativeCacheTTL` ends, so a refused name can still pass to the
  next member for that long (with `"-1"` until the proxy's settings are saved with another value). During a rolling
  upgrade older nodes keep writing such records and skipping offline members.
- Documents an older build cached wrongly stay until `metadataMaxAge`.
- A promoted (staged) version now reads as new: yarn 4 clients wait a day unless it is listed in
  `npmPreapprovedPackages`, and `componentAgeDays` counts from the move.
- A Composer proxy whose upstream names an advisories API on another domain stops offering it; look for
  `security advisories API not offered` in the log.
- yum: a direct proxy read of `repomd.xml` answered with 403 or HTML is now 502 instead of 404, and a group
  without `mergeMembers` no longer falls through to the next member on such an answer.
- A yum merge takes about 16% longer.
- Blob store usage and the quota health checks lag up to 30 s behind uploads.

## [0.4.0] - 2026-11-05

### Added
- Nexus component upload API: `POST /service/rest/v1/components?repository=` takes Nexus's multipart
  fields for maven2 (`groupId`, `artifactId`, `version`, `generate-pom`, `packaging`, `assetN`,
  `assetN.classifier`, `assetN.extension`), raw (`directory`, `assetN.filename`), apt, npm, pypi, nuget,
  rubygems, helm, yum (`directory`, `asset.filename`) and r (`asset.pathId`), plus conda, composer and
  terraform modules. Each file goes through the format's own upload (same privileges, write policy,
  validation, events and metadata); 204 on success, 400 validation lists as Nexus answers. Tested with
  `curl -F` and Jenkins `nexusPublisher`.
- `GET /service/rest/v1/formats/upload-specs` and `/formats/{format}/upload-specs`: the fields each
  format's component upload takes.
- Nexus API: S3 blob stores (`POST /v1/blobstores/s3` 201, `GET`/`PUT /v1/blobstores/s3/{name}`, secret
  masked with Nexus's placeholder), `GET /v1/blobstores/file/{name}` and `DELETE /v1/blobstores/{name}`.
- Nexus API: `GET`/`PUT`/`DELETE /v1/email` and `POST /v1/email/verify` over the SMTP settings.
- Nexus metrics paths: `/service/rest/metrics/{ping,prometheus,data,threads}` (`name[]` filter) and
  301 redirects from `/service/metrics/*` (`healthcheck` to `/v1/status/check`).
- `/service/rest/beta/*`: Nexus's deprecated Beta paths served by their v1 twins.
- Repository bodies: format sections `docker`, `dockerProxy`, `yum` (`repodataDepth` = depth),
  `nugetProxy`, `npm`, `pypi`, `cargo`/`terraform`/`swift` (`requireAuthentication`), and
  `httpClient.authentication` of type `bearerToken`.
- System information: `system-environment`, `system-network` and `system-properties` sections.
- Nexus API search: `md5`/`sha1`/`sha256`/`sha512`, `prerelease`, `last_updated`/`lastBlobUpdated`, the
  `g:a:v[:ext[:classifier]]` form of `q`, space-separated alternatives and quotes in every value, `?` as
  a wildcard, full attribute names (`attributes.maven2.*`, `assets.attributes.*`), and the format a
  `maven.*`, `npm.*` or `docker.*` parameter implies.
- Nexus API `repository=` takes several names, `*`/`?` wildcards and groups (searched through their
  members, downloads through the group); `GET /v1/components` and `/v1/assets` on a group list its
  members' content.
- `DELETE /service/rest/v1/assets/{id}` for every format: a proxy's cached copy, a Maven file (metadata
  rebuilt), or a hosted file that is a whole component; 400 for part of a larger component.
- `GET /service/rest/v1/tasks?type=` filters by Nexus or Command Center task type id.
- Nexus API assets carry `"maven2": {groupId, artifactId, version, extension, classifier}` (`{}` for other
  formats), `blobUpdated` and `lastVerified`.
- Webhooks: payload format `nexus` (`payloadFormat`) sends Nexus Repository 3 webhooks: event names
  `audit`, `repository`, `component`, `asset`, `X-Nexus-Webhook-ID` `rm:<scope>:<name>`, Nexus bodies
  (timestamp, nodeId, initiator, action, component/asset/repository/audit) and the HMAC-SHA1 signature.
- Webhooks: nexus component and asset events come from the stored content of every format: hosted
  uploads, proxy caching, overwrites (UPDATED) and deletes.
- Webhooks: the Nexus event names work as aliases in commandcenter webhooks; `GET
  /-/api/webhooks/events` lists them as `nexusEvents`.
- Activity: events record the client IP and the node (`ip`, `node`); UI sign-in, sign-out and failed
  sign-in are recorded as `auth.login`, `auth.logout`, `auth.failed` (also webhook kinds).
- Nexus `POST /service/rest/v1/repositories/{name}/invalidate-cache` and `POST /-/api/repositories/{name}/
  invalidate-cache`: a proxy's cache goes stale (even with `contentMaxAge: -1`) and its negative cache is
  cleared; groups cascade to every proxy member. `POST .../rebuild-index`: a no-op (204), 400 for groups.
- Per-proxy `connection` settings (Nexus `httpClient.connection`): timeout, retries, User-Agent suffix,
  cookies. Proxy `negativeCacheEnabled` (Nexus `negativeCache.enabled`).
- Cleanup: a repository can have several cleanup policies (`cleanupPolicies`, Nexus `policyNames`); each
  applies on its own. A policy may have `pathPattern` as its only criterion, as in Nexus.
- Tasks: `cron:<Quartz expression>` schedules; weekly on several days; monthly on days 1-31 and `last`.
- Tasks: `notifyOn: success_failure` also mails finished runs (Nexus `notificationCondition:
  SUCCESS_FAILURE`).
- Tasks: run now while another task runs is queued (202 `queued: true`); the leader starts it after that
  run.
- Tasks: new databases get a nightly `cleanup-service` task (01:00); upgraded databases do not.
- Tasks: `repository.cleanup` limits `maxComponents`/`scanAssets`; config `taskRunTimeoutHours`.
- Tasks: `repository.purge-unused` deletes proxy components not downloaded for `lastUsed` days.
- Tasks: `olderThanDays` for `blobstore.delete-temp-files`; `resetProxyMetadata` (apt proxies) for
  rebuilds.
- Nexus API: task ids `repository.apt.rebuild.metadata`, `blobstore.metrics.reconcile`,
  `repository.purge-unused`; `(All Blob Stores)` and `blobsOlderThan` 0; 400 with a reason for
  publish-dotindex and other ids Command Center has no use for.
- Maven: `layoutPolicy` (strict, default | permissive) on hosted and proxy repositories; permissive stores
  and fetches any path except `.index/` and `.meta/`. `contentDisposition` now applies to Maven too.
- Maven: hosted repositories keep `archetype-catalog.xml` for their maven-archetype POMs; groups merge
  their members' catalogs.
- Tasks: `maven.purge-unused-snapshots` (Nexus `repository.maven.purge-unused-snapshots`, `lastUsed`).
- Tasks: `repository.rebuild-metadata` takes Nexus's `groupId`, `artifactId`, `baseVersion`,
  `cascadeRebuild` and `rebuildChecksums`, and rebuilds plugin-group `<plugins>` from plugin jars.
- Nexus security REST API: users (create, update, delete, change-password, user-sources, `?source=`),
  roles (CRUD with nested roles), privileges (list, get, delete; create/update for application,
  wildcard, repository-view, repository-admin and repository-content-selector), realms and anonymous.
- Nested roles: a role may contain roles, granted transitively; cycles, unknown and self references are
  refused, and a contained role cannot be deleted. Roles have a display `name`.
- Repository administration privileges (`admin:*`, `admin:format:<f>`, `admin:repo:<name>`) and
  application privileges (`app:users|roles|selectors|settings|tasks|blobstores`) delegate parts of the
  admin API; granting or changing administrators stays with admins.
- Content selectors accept JEXL `&&`, `||`, `eq`, `ne` and value-first comparisons; selector privileges
  accept the `*-<format>` repository scope.
- `passwordPolicy` setting: an RE2 pattern new local passwords must match, with its own message.
- Task `security.purge-api-keys` deletes API and user tokens whose owner no longer resolves.
- Content selectors in the Nexus API carry `"type": "csel"`; `GET /-/api/me` has `permissions` and
  `repositoryAdmin`.
- APT: signing keys may be Ed25519 or ECDSA (P-256/384/521) as well as RSA; a signing subkey signs when
  the key has one, and keys exported with `--export-secret-subkeys` work. Passphrase-protected keys with
  `signingKeyPassphrase` (UI/API) or `aptSigning.passphrase` (Nexus API): the key is stored decrypted
  (sealed), the passphrase is not kept.
- APT: Nexus repository bodies carry `apt` and `aptSigning`; GET reports them, never the key.
- APT proxies: `distribution`, `flat` and `enforceDistribution` (404 for other `dists/<name>/`).
- APT: snapshots of hosted repositories (`MKCOL`/`PUT`/`DELETE .../snapshots/<id>`) for pinning.
- APT: `POST /repository/<repo>/rebuild-indexes`; hosted repositories also serve a package at its Nexus
  pool path; `import-nexus` copies apt.
- Raw: a directory answers its `index.html`/`index.htm` in hosted, proxy and group repositories; folder
  delete for hosted repositories (`DELETE /-/api/repositories/{name}/folder?path=`).
- `GET /service/rest/repository/browse/<repo>/<dir>/`: Nexus's HTML directory listing.
- Web UI for all of this: a schedule editor that reads and keeps cron, multi-day weekly and monthly
  (`last`) schedules (one it cannot read is kept verbatim), task notification condition and queued
  run-now, the new task types and their parameters, ordered cleanup policies on a repository, Maven
  layout policy, proxy connection settings, negative cache toggle and "Invalidate cache", apt signing
  key passphrase and apt proxy `distribution`/`flat`/`enforceDistribution`, Raw folder delete, SNAPSHOT
  builds as separate components in browse and search, the password policy, unavailable blob stores, role
  display name, contained roles and the `app:`/`admin:` targets, Nexus-format webhooks, and an Activity
  screen (Admin → Support → Activity). Delegated administrators see only the screens their privileges
  reach, read-only where they may not edit.
- Task run history: each task keeps its last 50 runs, up to 30 days, with the result, duration, node and
  log, shown on the task's page and served by `GET /-/api/tasks/{id}/runs` and `GET
  /-/api/tasks/{id}/runs/{run}`. Before, only the last run's log was kept.
- Helm: `postgresql.networkPolicy.enabled` (off by default) lets only the server pods and `allowFrom`
  peers reach the bundled PostgreSQL.
- The Logs screen and `GET /-/api/logs` name the node whose log they show; each node keeps its own.
- S3 blob stores without keys use an AWS role when no `AWS_ACCESS_KEY_ID` is set: EKS IRSA (web
  identity), EKS Pod Identity and ECS (container credentials), EC2 instance profiles (IMDSv2). Temporary
  keys are refreshed 5 minutes before they expire.
- E-mail: SMTP servers that offer `AUTH LOGIN` and no `PLAIN` work; as with PLAIN, the password goes
  only over TLS or to localhost.

### Changed
- APT hosted `POST /` takes the package as the raw request body, as Nexus does (its documented
  `curl --data-binary` with a bare `multipart/form-data` type); a multipart form without a `file`
  field now uses its first file part.
- Nexus API `softQuota.limit` is in bytes, as Nexus's REST API carries it (it was read as MB).
- Repository values Command Center cannot honour (docker connector ports, v1, foreign-layer caching,
  NuGet V2, quarantine removal, PERMISSIVE yum at depth 1, yum signing) are refused with 400.
- Routing rule create answers 204; deleting a rule in use answers 400; deleting a blob store in use
  answers 400; Nexus errors carry `"id":"*"`; dates have milliseconds; `?userId=` is a prefix.
- Nexus API asset `path` and raw component `name` start with `/`, as Nexus 3.91 renders them; `checksum`
  lists only stored sums. Pull replication accepts both forms.
- Nexus API listings and search follow browse or read on the repository or a group containing it; a
  content-selector-only user lists and searches only the paths the selector matches.
- Nexus API `sort=version` orders by each format's version rules (Maven `1.0-beta` before `1.0`); an
  unknown `sort` or `direction`, a bad `prerelease` or `last_updated` answers 400.
- Activity keeps 10 000 uploads, deletes and failed sign-ins and, separately, 10 000 other events.
- `repo.delete` events name the repository's format/type; `repository.deleted` payloads carry them.
- A remote 4xx other than 401/402/407/429 for an uncached asset is a negative-cached 404, so groups move
  on past S3/CloudFront 403s (npm packuments and PyPI pages keep failing closed).
- Durations `"0"`/`"0s"` mean zero: max age 0 revalidates every request, negativeCacheTTL 0 records no
  misses. negativeCacheTTL `-1` never expires; stored `-1` is migrated to `0s`. TTL, enabled
  switch or credential changes clear the negative cache.
- Routing rules written through the Nexus API match the whole path (stored as `^(?:m)$`).
- A blob store that fails to open no longer stops the node: its repositories answer 503 and status
  checks name it; it is retried every few seconds.
- Auto-block counts only the remote's own host and resets when remote access settings change.
- HTTP settings: timeouts up to 3600 s; nonProxyHosts takes Java-style `*` globs.
- Cleanup: age counts from when content was last written (ages, never-downloaded fallback, retain by
  date).
- Tasks: run now of another task no longer answers 409 while a task runs; it is queued instead.
- Nexus API: `blobstore.recalculate-size` tasks are listed as `blobstore.metrics.reconcile`.
- Maven: each timestamped SNAPSHOT build is a component (version `1.0-yyyyMMdd.HHmmss-N`, base version
  `1.0-SNAPSHOT`) in search, deletes, cleanup, tags and the Nexus API; tags are copied on upgrade.
- Tasks: `maven.purge-snapshots` gets `scope`; `build` (new default) keeps the newest builds per SNAPSHOT
  version, takes groups and `*`, allows minimumRetained -1 and finds releases in any Maven repository.
  Existing tasks are stamped `scope: version` and behave as before.
- Maven: version policy applies to GET/HEAD in hosted and proxy repositories (404, no remote request);
  groups skip members whose policy refuses the path.
- Maven: classifiers may contain dots and extensions may start with a digit (`linux.x86_64`, `7z`);
  non-unique SNAPSHOT directories get a version document; `.asc` may be redeployed under allow_once
  and is served as application/pgp-signature; downloads carry `Content-Disposition`.
- Nexus API: `sort=version` uses Maven order (builds by timestamp too); a component lists its main file
  first; `maven.layoutPolicy`/`contentDisposition` are reported as stored; groups have no `maven` object.
- The Nexus API shows the admin role as `nx-admin` and role privileges as Nexus privilege names
  (`nx-repository-view-maven2-maven-releases-read`), not `target:action` strings; users list `source`
  in Nexus spelling (`LDAP`, `OAuth2`, ...), `readOnly` for directory users and `userId` as a prefix.
- Nexus-API privileges translate `edit` to `add`+`edit`, so CI roles copied from Nexus keep deploying.
- A duplicate privilege or role name in the Nexus API answers 400 (was 409), as Nexus does.
- Deleting the user you are signed in as is refused (409).
- `PUT /-/api/roles/{id}` replaces `name` and `roles` too: send them, or they are cleared.
- APT: changing a hosted repository's distribution, component or signing key regenerates and re-signs
  `dists/` at once; a request for missing `dists/` files repairs them.
- APT proxies: everything but `.deb`/`.udeb` expires by `metadataMaxAge` (flat remotes refresh), and a
  changed `Release`/`InRelease` expires the metadata cached beside it. Packages become components by file
  name wherever they lie.
- Raw: the stored Content-Type is the extension's first, then the declared one (curl's default form
  encoding ignored), then `application/octet-stream`.
- Nexus API: a raw repository created without `raw` gets `contentDisposition: attachment`; an update
  without `raw` or `apt` keeps the stored values.

### Fixed
- A Nexus API repository PUT no longer resets the anonymous-read override, a yum repository's depth,
  a terraform repository's GPG key or the content disposition when its body has no field for them
  (the anonymous-read reset could make a private repository readable).
- `PUT /v1/repositories/…/{name}` with another name in the body is refused instead of ignored.
- Nexus API continuation tokens stay valid after their item is deleted (cleanup scripts got 400).
- `maven.classifier=` (empty) selects files without a classifier, so `search/assets/download` serves the
  main jar instead of `-javadoc.jar`/`-sources.jar`.
- Checksum searches no longer match every component; a search naming a group no longer comes back empty.
- Raw search by `group=/dir` finds the directory's files.
- Webhook deliveries waiting to be sent were deleted once a webhook had 200 newer ones; up to 5 000
  pending deliveries per webhook are now kept beside the 200 most recent sent or failed ones.
- Nexus API: `metadataMaxAge`/`contentMaxAge`/`timeToLive` 0 and `negativeCache.enabled: false` were
  replaced by defaults; NTLM credentials were sent as Basic (now 400).
- Nexus API: repository bodies with several `cleanup.policyNames` no longer drop all but the first.
- Maven: the "latest snapshot" search download returned the oldest build or a classified file.
- Maven: group metadata merges skip members naming another GA and keep plugins per artifactId and prefix;
  deleting a plugin's last version drops its prefix.
- Nexus API: updating an apt repository reset a custom component to `main`.
- APT: a `dists/` change in the same second as the previous one could answer 304 to apt.
- Nexus search and component listing no longer load every component of the searched repositories into
  memory: a search keeps only the page it answers and at most four scans run at once. Eight concurrent
  searches on 100 000 components used to OOM-kill a default 128 MiB pod; 16 on a million components now
  stay near 70 MiB. A search takes about 1 s per million files.

### Upgrade notes
- Database schema 9, compat 7, expand-only: a rolling upgrade from 0.3.0 works, and 0.3.0 still runs on
  the upgraded database, so going back only takes its image (the data written meanwhile that it does not
  understand, such as nested roles, is ignored there). New tables and columns: `task_runs` (an older
  node's runs are missing from the history), `webhooks.payload_format` (existing webhooks become
  `commandcenter`, their payloads unchanged), `events.ip`, `events.node`, `tasks.notify_on`,
  `queued_by`, `queued_at`, `roles.name`, `roles.roles`, `roles.nexus` and `users.last_name`.
- While 0.3.0 and this version run side by side: older nodes deliver nothing to `nexus` webhooks or to
  aliases they do not know; an older leader leaves queued runs waiting until a new node leads; older
  nodes mail failures only; an older node ignores nested roles and the new `app:`/`admin:` targets, so
  its users get less access, never more; and an older node that saves a repository with several cleanup
  policies keeps only the first. Create nested roles and delegated privileges, and edit such
  repositories, after the rollout.
- Terraform and scripts that send `softQuota.limit` in MB (the old reading) must multiply it by
  1048576; a GET now returns the stored bytes. Soft quotas never refuse writes. Bodies accepted
  silently before can now get 400 (docker connector ports, `v1Enabled:true`, `nugetVersion:V2`,
  `removeQuarantined:true`, ...): remove those values. Clients checking for 201 on routing-rule
  create, or 409 on deleting a rule or blob store in use, must change those checks.
- Scripts that compare the Nexus API asset `path` or raw component `name` must allow the leading `/`
  (ids are unchanged). Search/assets continuation tokens issued before the upgrade are rejected with 400:
  start the listing again. `DELETE /v1/assets/{id}` now deletes non-raw files it used to refuse.
  Browse-only users and users granted only a group now see those repositories' content in the Nexus API;
  selector-only users see less than before.
- Webhooks subscribed to `*` now also receive `auth.*` events.
- The upgrade rewrites stored proxy `negativeCacheTTL: "-1"` to `"0s"`, keeping what it did ("no
  negative caching"); set `-1` again after the upgrade for never-expiring misses. `"0s"` in the native API
  and config.yaml now means zero rather than the default. Remote 403/400/405 for uncached assets are now a
  cached 404 instead of an uncached 502, so 502 rates in monitoring drop. A Terraform re-apply of a
  routing rule through the Nexus API changes it to whole-path matching. Saving a nonProxyHosts entry
  with a middle `*` is now refused.
- No cleanup task is added on upgrade: create a `repository.cleanup` task if
  repositories with policies should be cleaned nightly. Cleanup ages now start at the last write, so age
  criteria delete the same or fewer components. Run now no longer refuses while another task runs:
  scripts that relied on the 409 now get 202 with `queued: true`.
- The upgrade copies each tag of a Maven `X-SNAPSHOT` component to the timestamped builds under it and
  stamps existing `maven.purge-snapshots` tasks with `scope: version` (their old behaviour). Cleanup
  policies now age SNAPSHOT builds individually: old builds inside an active SNAPSHOT can be deleted by
  `componentAgeDays`/`lastDownloadedDays` (as in Nexus); `exclude.versionPattern: .*-SNAPSHOT` still
  protects them, and `retain` counts base versions. Run a cleanup preview after upgrading. Component
  counts, delete events and webhooks are per build. Proxies and groups with a version policy no longer
  serve, or ask upstream for, the other kind.
- Scripts that read `GET /service/rest/v1/security/roles` for `admin` or `target:action` privilege
  strings must use `nx-admin` and privilege names.
- Existing apt proxies: cached files other than `.deb`/`.udeb` outside `dists/` (flat remotes) now
  revalidate after `metadataMaxAge`; before, they were cached forever. An existing signing key with a
  valid signing subkey now signs with that subkey, as gpg would (the subkey is already in `public.key`).
  Raw Content-Type changes only for new uploads.

## [0.3.0] - 2026-10-30

### Added
- High availability (active-active): any number of `serve` processes on one PostgreSQL
  database and one shared `dataDir` (ReadWriteMany: NFS, CephFS, EFS) serve every request together behind
  a load balancer, without session affinity. Blob store moves and blob store group member changes now
  reach every node: a node learns of a move from the database and a notification and routes the
  repository's writes to the target at once. `repository.change-blobstore` and
  `blobstore.group-remove-member` wait, before they copy, until every live node has applied the change
  and finished the writes it began before. Compaction first re-reads the stores, moves and repositories
  every node left.
- Helm chart `replicaCount`: `1` (default) renders the single-pod StatefulSet as before. Above 1 it
  renders a Deployment (rolling updates start a new pod first), one ReadWriteMany claim kept on uninstall
  (or `persistence.existingClaim`), a PodDisruptionBudget of one pod, and, while `affinity` is empty, a
  preferred anti-affinity on `kubernetes.io/hostname`. The chart refuses `replicaCount` above 1 without
  a ReadWriteMany volume (or `persistence.existingClaim`).
- `test/ha/ha-smoke.sh` (`test/e2e.sh --ha`): PostgreSQL and two nodes on one volume in Docker. It covers
  formats, sessions and Docker chunks across nodes, a task run once, webhooks delivered once, a `kill -9`
  under load and a rolling restart under load.
- Cluster-wide locks and cache invalidation (HA groundwork): every format's per-path,
  per-package and per-index locks (uploads, deletes, metadata rebuilds, repository import, Docker upload
  sessions) and repository, blob store, cleanup policy, routing rule, user, role, realm and settings
  changes are serialized across all nodes on the database (advisory locks). A node that changes
  repositories, routing rules, blob stores, webhooks or users/roles/settings notifies the others
  (LISTEN/NOTIFY), which re-read at once (the 5 s reload stays as the safety net), and a request naming a
  repository another node just created is served at once.
- UI sessions are stored in the database: they survive restarts, and every node accepts them. The
  per-name sign-in throttle is shared by all nodes, OIDC and SAML
  login state is single-use across nodes and SAML assertion replay is refused across nodes, OIDC, SAML,
  RUT and Crowd identities are shared for up to 7 days after the login, Docker and Conan tokens verify
  on every node, and the secret key is checked at start.
- Scheduling on several nodes (ahead of high availability):
  - Only the scheduler lease holder runs due tasks and prunes request statistics, the negative cache
    and events.
  - One task run at a time across all nodes (cluster lock `tasks.run`). The run shows as running on
    every node (`runningTask` in `GET /-/api/nodes`), can be stopped from any node, and is run again
    by the next leader when its node died.
  - Cleanups first ask the other nodes for their pending download counts.
  - Cleanup policy edits and `PUT /-/api/logging` reach every node.
  - Webhook deliveries are claimed by one node for 60 s and sent once (at least once after a crash).
- A node registry: `GET /-/api/nodes`, `commandcenter_node_info`, the `node` log attribute, a `Cluster`
  status check, and readiness on `/service/rest/v1/status/writable` that covers draining, schema
  compatibility and the lock and listener connections.
- The `rubygems` format: RubyGems repositories at `/repository/<repo>/` for Bundler and `gem` (the
  compact index `versions`, `names` and `info/<gem>` with the md5 `ETag`, `Repr-Digest` and byte
  ranges Bundler uses to fetch increments; the legacy `specs.4.8.gz`, `latest_specs.4.8.gz`,
  `prerelease_specs.4.8.gz`, `quick/Marshal.4.8/*.gemspec.rz` and `api/v1/dependencies`, written by
  a built-in Ruby Marshal 4.8 encoder; `gems/*.gem`). Hosted repositories take `gem push` (`POST
  api/v1/gems`, the API key being an API token sent bare in `Authorization`, or Basic auth), read
  the YAML `Gem::Specification` out of the `.gem`'s `metadata.gz`, derive every index from their
  rows and keep `versions` as an append-only asset updated in the push and delete transactions
  (`writePolicy` as for NuGet; `gem yank` = `DELETE api/v1/gems/yank` deletes the version). Proxies
  cache rubygems.org or another server as is (`metadataMaxAge` for the indexes, 256 MiB bound).
  Groups merge their members' `versions` and `names` (a gem an earlier member has hides later
  members' versions; cached 60 s) and answer `info`, gemspec and gem requests from the first member
  that has the gem; the Marshal specs indexes come from the first member. Cleanup policies (format
  `rubygems`), the web UI's component delete and metadata (summary, licenses, homepage,
  runtime/development dependencies) and `format:rubygems` role privileges cover rubygems
  repositories; a component is the gem at `<version>[-<platform>]`.
- The `composer` format: Composer v2 repositories at `/repository/<repo>/packages.json` for Composer
  2.x (per-package metadata under `p2/`, with `~dev.json` for branch versions, dist archives and
  `search.json`). Hosted repositories take `PUT packages/upload/<vendor>/<package>/<version>` with
  the package zip as the body, read `composer.json` out of it (root or first directory), normalize
  the version as Composer's VersionParser does and derive the metadata from the rows; `writePolicy`
  applies as for NuGet (409 on a re-upload under `allow_once`, overwriting under `allow` needs
  edit); `DELETE` on the same path removes the version. Proxies of repo.packagist.org, Satis or
  Private Packagist (`remote` = the repository root) cache `packages.json`, the package metadata
  (minified deltas expanded, `source` dropped, `dist.url` rewritten to the proxy) and search
  results, and fetch each archive from its upstream URL on first request, checking the `shasum`;
  groups answer from the first member that has the package, merge search results and upload to their
  `writeMember`. Cleanup policies (format `composer`), the web UI's component delete and metadata
  (`require` / `require-dev`), and `format:composer` role privileges cover composer repositories.
- The `conda` format: conda channels at `/repository/<repo>/` for conda, mamba and micromamba
  (`conda config --add channels <url>`, `conda install -c <url>`). Hosted channels take packages by
  `PUT <subdir>/<name>-<version>-<build>.tar.bz2` (or `.conda`), read `info/index.json` and
  `info/about.json` out of a `.tar.bz2` and regenerate `<subdir>/repodata.json`,
  `current_repodata.json` and `channeldata.json` in the transaction of every upload and delete;
  `writePolicy` applies as for Yum. A `.conda` package is listed with what its file name and hashes
  give only (no `depends`: its index is zstd-compressed, which the server does not read). No
  `repodata.json.bz2`/`.zst` are made; clients fall back to `repodata.json`. Proxies cache a remote
  channel (conda-forge, repo.anaconda.com) at its paths, streaming the large `repodata.json`, with
  the documents re-checked every `metadataMaxAge`; groups answer files from the first member that
  has them and merge the members' `repodata.json` and `channeldata.json` (hosted first, cached until
  a member's document changes). Components are `<subdir>/<name>@<version>-<build>`; cleanup
  policies, the component delete and `format:conda` privileges apply, and the metadata tab shows
  summary, license, home and depends/constrains.
- Webhooks (Nexus-style global and per-repository): admin API under `/-/api/webhooks`
  (create/update/delete, event-kind list, test ping, delivery history, redeliver). Every activity
  event is delivered as JSON with `X-Command-Center-Event`/`-Delivery` headers and, with a secret,
  HMAC-SHA256 (`X-Command-Center-Signature`) plus Nexus-compatible HMAC-SHA1
  (`X-Nexus-Webhook-Signature`); retries at 30 s/2 m/10 m/1 h persisted in the database and resumed
  after a restart. Secrets are sealed with the secret key. Database schema version 3 (tables
  `webhooks`, `webhook_deliveries`).
- Routing rules for proxy repositories (Nexus semantics): a named rule with mode `BLOCK` or `ALLOW`
  and RE2 matchers against the request path, connected with the repository's `routingRule`. A
  blocked path is refused before the cache (403 on the proxy, skipped as a group member, no remote
  request). Managed at `/-/api/routing-rules` (with `…/test`), imported once from `routingRules:` in
  config.yaml, and served at `/service/rest/v1/routing-rules` with the repository bodies'
  `routingRule`. Schema version 3.
- Content selectors (path-scoped privileges): a named CSEL expression (`format`, `path`,
  `coordinate.groupId`; `==`, `!=`, `=^`, `=~`; `and`/`or`/`not`) that a role privilege targets as
  `selector:<name>` with a `repos` scope; the action is granted only on matching paths (listings
  stay repository-level). Managed at `/-/api/content-selectors` (with `…/preview`), imported once
  from `contentSelectors:`, and served at `/service/rest/v1/security/content-selectors` plus
  `security/privileges/repository-content-selector`, which maps a Nexus privilege onto the role
  `priv:<name>`.
- The `conan` format: Conan remotes at `/repository/<repo>/` for Conan 2 (`conan remote add`, `conan remote login`,
  `install`, `upload`, `list`, `remove` through the v2 revisions API; `v1/ping` advertises
  `complex_search,checksum_deploy,revisions,matrix_params`) and the v1 API Conan 1.x uses without revisions
  (snapshots, `digest`, `download_urls`, `upload_urls`, package search; `remove_files` and `packages/delete` are
  not implemented). `conan remote login` sends the password or an API token as Basic to
  `v1/users/authenticate` and gets a one-hour signed token the server accepts as Bearer. Hosted repositories
  store files at their v2 paths (`v2/conans/<name>/<version>/<user>/<channel>/revisions/<rrev>/files/…` and the
  package paths under it), keep one row per recipe revision for search, and apply `writePolicy` per file of a
  revision (409 on different content under `allow_once`, overwriting under `allow` needs edit, `deny` is
  read-only); `checksum_deploy` answers 404 unless the file is already there. Proxies cache a Conan server
  (Conan Center, Artifactory): metadata revalidated after `metadataMaxAge`, files kept, `remoteAuth` exchanged
  for the remote's token; groups answer from the first member that has the recipe, merge search results and
  upload to their `writeMember`. Components are recipe revisions (`<version>#<rrev>`, group `user/channel`)
  with their binaries as assets; cleanup policies (format `conan`), the web UI's component delete and
  metadata (`conanfile.py` description, license, homepage, url and requires/tool_requires/build_requires/
  test_requires), and `format:conan` role privileges cover conan repositories.
- The `r` format: R (CRAN-style) repositories for `install.packages()`, remotes, pak and renv.
  A hosted repository takes packages with `PUT /repository/<repo>/<contrib dir>/<pkg>_<version>.tar.gz`
  (`.zip` under `bin/windows/contrib/<R.x>`, `.tgz` under `bin/macosx[/<build>]/contrib/<R.x>`), reads the
  package's `DESCRIPTION` (its `Package` and `Version` must be the file name's) and regenerates the
  directory's `PACKAGES`, `PACKAGES.gz` and `PACKAGES.rds` (an R serialization, format 2, that every R
  reads) in the same transaction as every upload and component delete; `writePolicy` applies as for Yum.
  A proxy passes a CRAN mirror or Posit Package Manager through unchanged (`PACKAGES*` and `Meta/`
  revalidated after `metadataMaxAge`, packages and `src/contrib/Archive/` kept); a group serves a file
  from the first member that has it and merges the members' `PACKAGES` of a contrib directory (hosted
  first, the first member's entry per package and version), deriving `PACKAGES.gz` and `PACKAGES.rds`
  from the merge. Components are one per contrib directory (the directory is the group), so cleanup
  policies (format `r`), the web UI's component delete and metadata (Title/Description, License, URL,
  BugReports, Depends/Imports/LinkingTo/Suggests) and `format:r` role privileges cover r repositories.
- The `gitlfs` format: a Git LFS server (Batch API with the basic transfer) as a hosted repository,
  for `lfs.url = <baseURL>/repository/<repo>/info/lfs` (or `…/repository/<repo>/`). `POST
  objects/batch` answers download hrefs for stored objects (per-object 404 otherwise) and upload +
  verify hrefs for missing ones; `PUT objects/<oid>` stores the object after checking its sha256
  (422 on mismatch) and is idempotent under every writePolicy but `deny`; `GET/HEAD objects/<oid>`
  serve it with ETag and Range; `POST objects/verify` checks the stored size. Download needs read,
  upload add; an unauthenticated batch is challenged with `LFS-Authenticate` (Basic password, API
  token as password, or Bearer token). Objects are components named by their oid (no version) for
  the web UI, component delete and cleanup policies (`gitlfs` or `all`). Object size is bounded by
  `maxUploadMiB`. The lock API answers 501 (git-lfs then skips locks); proxy and group gitlfs
  repositories are refused.
- Maintenance tasks in the style of Nexus Repository: `repository.verify-blobs` (checks that every
  asset's blob exists, with `checksum` re-reading it and comparing the SHA-256, bounded by `maxBytes`
  per run and resumed by the next; Failed when anything is missing or differs, nothing deleted),
  `maven.purge-snapshots` (removes old SNAPSHOT versions per GA by `minimumRetained`,
  `snapshotRetentionDays`, `lastDownloadedDays` and `removeIfReleased`/`gracePeriodDays`, with
  `preview`; metadata is regenerated and `delete` events recorded), `blobstore.recalculate-size`
  (reports blobs in each store against the asset rows) and `blobstore.delete-temp-files` (sweeps stale
  temp files and abandoned Docker upload sessions). `repository.rebuild-metadata` now rebuilds apt,
  yum, helm and conda hosted repositories too, and takes an empty `repo` (every repository) with an
  optional `format`. `GET /-/api/tasks` lists each type's parameters; the Nexus REST compat layer
  reports Nexus task type names.
- Prometheus metrics at `GET /-/metrics/prometheus` (text exposition): Go runtime and process gauges,
  per-repository request/error/bytes/latency/upstream/cache counters (process lifetime), repository and
  blob store sizes, task results and health checks. Admins only unless the new `metricsAnonymous`
  general setting is on.
- Thread dump at `GET /-/api/support/threads` (admin): every goroutine's stack as text, for a bug report.
- Support bundle at `GET /-/api/support/zip` (admin): a zip of version/runtime info, the effective
  settings (secrets redacted), repositories, blob stores, status checks, system information, tasks,
  webhooks, the last 500 activity events, the in-memory log, a thread dump, the Prometheus text and the
  24-hour request statistics; activity event `support.zip`.
- Runtime log level: `GET/PUT /-/api/logging` (admin) changes the root logger's level (debug, info,
  warn, error) at once, until the next start; activity event `logging.level`.
- Outbound HTTP settings in the general settings (`http`): a forward proxy with credentials and a
  non-proxy host list for all remote fetches, webhooks and OIDC, connect and response-header timeouts,
  retries of idempotent requests after network errors and a User-Agent suffix; applied without a
  restart, the `HTTP_PROXY`/`NO_PROXY` environment remains the fallback.
- SSL trust store: admin-added CA certificates (`/-/api/ssl/certificates`, retrieve a server's chain
  with `/-/api/ssl/retrieve`) trusted by remote fetches, webhooks, OIDC, LDAP and SMTP in addition to
  the system roots, with the Nexus REST compat endpoints `/service/rest/v1/security/ssl` and
  `/security/ssl/truststore`.
- The `p2` format: Eclipse update sites at `/repository/<repo>/` for Eclipse's Install New Software and
  Tycho (`<layout>p2</layout>`). Proxy and group only, as in Nexus (a hosted p2 repository is refused by
  validation). A proxy passes the site through and caches it (`p2.index`, `content.*`, `artifacts.*`,
  `site.xml` and the composite documents re-checked every `metadataMaxAge`; `features/`, `plugins/`,
  `binary/` for `contentMaxAge`) and rewrites the children of a composite repository
  (`compositeContent.*`, `compositeArtifacts.*`, `.jar` included) so they resolve through the proxy:
  children under the remote become relative paths, children elsewhere are mirrored under
  `.remote/<sha1 of the child URL>/` (table in `.remote/index.json`). A group is a composite of its
  online members (generated `p2.index`, `compositeContent.xml`, `compositeArtifacts.xml` under
  `baseURL`); other paths come from the first member that has them. Features, plugins and binaries are
  components (`plugins/<id>@<version>`) for cleanup policies (format `p2`); roles take `format:p2`; the
  metadata tab reads a cached plugin's MANIFEST.MF (Bundle-Name, Bundle-Vendor, Bundle-License,
  Require-Bundle).
- The `swift` format: Swift package registries (SE-0292) at `/repository/<repo>/` for SwiftPM 5.7+
  (`swift package-registry set/login/publish`): release lists, release metadata with the source-archive
  checksum and latest/successor/predecessor `Link`s, `Package.swift` with its `Package@swift-X.Y.swift`
  variants as alternate links, source archives with `Digest`, the `identifiers?url=` lookup and
  `POST login`, all with `Content-Version: 1` and problem+json errors. Hosted repositories take the
  multipart publish (archive, metadata, signature), validate scope, name and SemVer and the
  `archive-source` layout, and record metadata and the manifest's `.package(...)` dependencies; proxies
  rewrite release URLs and verify archives against the upstream checksum; groups answer from the first
  member that has the package. Components are `scope.name@version`; `format:swift` privileges and cleanup
  policies apply.
- The `cocoapods` format (proxy only, as in Nexus): a proxy of the CocoaPods trunk CDN
  (`https://cdn.cocoapods.org/`) for a Podfile `source '<url>/repository/<repo>/'`. The index files
  (`CocoaPods-version.yml`, `all_pods.txt`, `all_pods_versions_<a>_<b>_<c>.txt`,
  `deprecated_podspecs.txt`) are cached as metadata and
  `Specs/<a>/<b>/<c>/<Pod>/<version>/<Pod>.podspec.json` as content. A podspec's `source.http` is
  rewritten to `/repository/<repo>/pods/<Pod>/<version>/<sha1 of the URL>.<ext>`, which fetches the
  original archive on first request, checks it against the podspec's `sha256` and caches it beside the
  podspec; `source.git` passes through untouched (git is not proxied). Hosted and group repositories are
  refused. Components are `Pod@version`; cleanup policies take `format: cocoapods`, roles
  `format:cocoapods`, and the metadata tab shows summary/description, license, homepage, the source URL
  and dependencies.
- The `huggingface` format (proxy only, as in Nexus): a Hugging Face Hub proxy
  (`https://huggingface.co/`) for `HF_ENDPOINT=<url>/repository/<repo>` (huggingface_hub, transformers,
  datasets, `hf download`). `api/models|datasets|spaces/<repo id>/...` documents pass through, cached per
  query for `metadataMaxAge`; the rest of the API, such as `whoami-v2`, is 404.
  `[datasets/|spaces/]<repo id>/resolve/<revision>/<path>` follows the hub's redirect to its CDN and
  caches the file under its commit sha as immutable content; a branch or tag resolves to its commit
  through the revision document. Answers replay `X-Repo-Commit`, `ETag`/`X-Linked-Etag` (the content
  sha256, the hub's LFS etag), `X-Linked-Size` and `Content-Length`, with byte ranges, and a HEAD of an
  uncached LFS file is answered from the hub's headers without downloading. `remoteAuth.bearerToken`
  (gated and private models) is sent to the configured remote host only, never to the CDN, and a client's
  Authorization is not forwarded. Hosted and group are refused. Components are `<repo id>@<commit sha>`
  (group `datasets`/`spaces`); cleanup takes `format: huggingface`, roles `format:huggingface`, and the
  metadata tab shows pipeline_tag, library_name and license.
- The `terraform` format: Terraform/OpenTofu registries (modules.v1 and providers.v1) at
  `/repository/<repo>/`, with service discovery at the host root `/.well-known/terraform.json` (the
  general setting `terraformDefaultRepository`, else the first terraform repository by name) and per
  repository. Hosted repositories take module archives (tar.gz or zip with `*.tf` at the root or in one
  top-level directory, `PUT v1/modules/<ns>/<name>/<provider>/<version>` or
  `PUT modules/…/<version>.tgz`) and provider releases (platform zips, `SHA256SUMS`, its signature and an
  optional `terraform-registry-manifest.json`, under `PUT v1/providers/<ns>/<type>/<version>/…`), and
  list the repository's new `gpgPublicKey` (key id read from the OpenPGP key packet) in the download
  documents. `writePolicy` applies as elsewhere: allow_once accepts the same file again and refuses other
  content. Clients authenticate with `~/.terraformrc` API tokens (Bearer). Proxies cache
  registry.terraform.io: version lists as metadata, module http(s) archives and provider files fetched on
  demand under the proxy's own URLs (zips checked against `shasum`, `git::` sources passed through), and
  the last module source is kept for when the remote is down. Groups answer from the first member that
  has the module or provider. Components are `ns/name/provider@version` (modules) and `ns/type@version`
  (providers), with cleanup policies (format `terraform`), `format:terraform` privileges, the web UI's
  delete, and metadata (module README paragraph; provider protocols and platforms). Terraform fetches
  archives and zips with `~/.netrc` only and `SHA256SUMS` without credentials, so private providers need
  `anonymousRead` on their repository.
- npm audit: proxy repositories forward `npm audit` (`-/npm/v1/security/audits`, `audits/quick`,
  `advisories/bulk`) to their remote and pass the answer through uncached, with request and response
  bodies bounded at 16 MiB. Groups use their first proxy member. Hosted repositories answer an empty
  report (`{}` for bulk) instead of 501, so `npm install` no longer fails its audit step.
- Blob store soft quotas: `quota {type: spaceUsedBytes|spaceRemainingBytes, limitBytes}` on create or
  through the new `PUT /-/api/blobstores/{name}` (which also takes a group's `members` and `fillPolicy`
  in the same call; a group keeps its quota when its members change). A health check
  `Blob store quota: <name>` per store, plus `quota`/`quotaViolated` in the blob store API and a
  `blobstore.quota` event on each flip; uploads are never refused. Nexus compat: `softQuota` on
  `GET /service/rest/v1/blobstores`, `POST /blobstores/file` and `PUT /blobstores/file/{name}`, and
  `GET /service/rest/v1/blobstores/{name}/quota-status`.
- An OpenAPI 3.0 document of every `/-/api` route and the Nexus compat API at `GET /-/api/openapi.json`,
  also served at `GET /service/rest/swagger.json`, public. A test fails the build when a registered route
  has no description.
- General setting `defaultRoles`: roles granted to every signed-in user (local, LDAP, OIDC, Crowd, RUT, SAML, and
  their API tokens), validated against existing roles (`admin` refused). A role it names cannot be
  deleted, and changes record `settings.defaultRoles`.
- The `rutauth` realm (Nexus Rut Auth) authenticates the user named in a header (default `REMOTE_USER`)
  on requests that come directly from `trustedProxies` CIDRs (RemoteAddr only, never forwarded addresses)
  and carry no `Authorization`. Roles come from an optional group header with mappings, realm default
  roles and `source: "rutauth"` override rows, and API tokens are supported. Configured at
  `GET/PUT /-/api/realms/rutauth`.
- Per-repository `strictContentTypeValidation` (hosted): raw and Maven uploads whose content contradicts
  their extension or declared Content-Type are refused with 400 (npm, PyPI, NuGet and Helm already check
  every package). `contentDisposition` (`inline`/`attachment`) for raw and gitlfs downloads. Both are
  also in the Nexus compat API (`storage.strictContentTypeValidation`, `raw.contentDisposition`); hosted
  raw and Maven repositories created through it with `strictContentTypeValidation: true`, as the Nexus
  examples and the Terraform provider send, now validate.
- Proxy auto-block: after three consecutive remote failures (connection errors, timeouts or 5xx; not 404,
  401, 403 or 429), a proxy stops asking its remote for 30 s, doubling up to 5 min. It serves stale cache
  or fails fast with 502, and resets on the first answer. A manual `blocked` setting never asks the
  remote. `autoBlock`/`blocked` and the live `remoteStatus {blocked, auto, until, lastError}` (signed-in
  users only) are in the repository API, and the Nexus compat API maps them to
  `httpClient.blocked/autoBlock`.
- User tokens (Sonatype Nexus Pro's "user token", free): each user (local, LDAP, OIDC, Crowd) may hold
  one name code (8 characters, does not reveal the user name) and pass code (44 characters, shown once,
  only its SHA-256 hash stored) that replace the user name and password as Basic credentials wherever
  Basic is accepted (Maven, npm `_auth` and `npm login`, pip, `docker login`, the Nexus API). The general
  setting `userTokens` turns them on (`enabled`), sets an expiry counted from creation (`expirationDays`,
  0 = never, up to 3650; changes apply to existing tokens) and can make `/repository/*` and `/v2/*`
  refuse user name and password for everyone (`required`; tokens and API tokens only, the web UI login is
  unaffected). Self service at `GET/POST/DELETE /-/api/me/usertoken`; admins list and reset at
  `/-/api/usertokens` (reset all needs `?confirm=true`); Nexus
  `GET/PUT /service/rest/v1/security/user-tokens` (`protectContent`), `DELETE` (invalidate all),
  `.../user-tokens/tokens` and `.../security/users/{userId}/{realm}/user-token`. A failed pass code
  counts in the sign-in throttle, a disabled or deleted user's token stops at once, and the maintenance
  task `security.purge-expired-user-tokens` deletes expired ones. Events `usertoken.create`,
  `usertoken.reset`, `usertoken.delete` and `settings.userTokens`.
- An Atlassian Crowd realm (`crowd`): password sign-in (web UI, Basic, `npm login`) checked with Crowd's
  REST API as a configured application, roles from the user's nested Crowd groups through group mappings
  and default roles plus `source: crowd` override rows, successes cached for `cacheMinutes` (keyed by a
  password hash, never the password), sessions and tokens of `crowd:<id>` re-checked after that, and
  every Crowd user denied while Crowd is unreachable. Configure it at `GET/PUT /-/api/realms/crowd` (the
  application password is sealed with the secret key and never returned), check it with
  `POST /-/api/realms/crowd/test`, and watch the new "Crowd reachable" status check. Calls go through the
  outbound proxy settings and the SSL trust store.
- A SAML 2.0 realm (`saml`): SP-initiated web single sign-on (AuthnRequest over HTTP-Redirect, Response
  posted to `<baseURL>/-/sso/saml/acs`) against an identity provider described by pasted or fetched
  metadata (`idpMetadataXML` or `idpMetadataURL`, https only, re-fetched daily through the outbound proxy
  settings and the SSL trust store). Responses are verified with built-in exclusive canonicalization and
  XML Signature code against the certificates in the IdP metadata only (RSA-SHA256 and ECDSA-SHA256;
  RSA-SHA1 only with `allowSHA1Signatures`), reading only the bytes a signature covers: exactly one
  assertion, no DTD, destination, recipient, InResponseTo, issuer, audience and validity windows
  (`clockSkewSeconds`) checked, and assertion IDs remembered against replay. Encrypted assertions
  (RSA-OAEP with AES-CBC or AES-GCM) are decrypted with a service provider key generated on the first
  save (sealed with the secret key, never returned), which can also sign AuthnRequests
  (`signAuthnRequests`). The user id comes from the NameID or an attribute, roles from a groups attribute
  through group mappings and default roles plus `source: saml` override rows; sessions and API tokens of
  `saml:<id>` last until a restart or a SAML configuration change, as for OIDC. SP metadata at
  `GET /-/sso/saml/metadata` (and `GET /-/api/realms/saml/sp-metadata` for admins), configuration at
  `GET/PUT /-/api/realms/saml`. IdP-initiated logins are refused unless `allowIdpInitiated` is set;
  single logout is not implemented.
- Blob store groups (`type: "group"` in `POST /-/api/blobstores`): a store whose blobs live in member
  file or S3 stores, written round robin or to the first writable member (`fillPolicy`), with read-only
  members being drained, reads from the member that last served a blob and then every member, compaction
  and verify-blobs over every member, and per-member sizes in recalculate-size.
  `PUT /-/api/blobstores/{name}` edits members and fill policy (and the quota, in the same call),
  `POST .../convert-to-group` turns a store (the default one too) into a group keeping its repositories
  and files, the `blobstore.group-remove-member` task copies a member's blobs to the others (SHA-256
  checked) before dropping it, and the Nexus API serves `/service/rest/v1/blobstores/group`.
- S3 failover buckets (`s3.failover`): reads fall back to replica buckets in other regions while the
  primary endpoint does not answer or answers 5xx; writes stay on the primary.
  `GET /-/api/blobstores/{name}/health` shows which directory, bucket or member answers.
- S3 server-side encryption in Nexus's shape (`s3.encryption`: `s3ManagedEncryption`, or
  `kmsManagedEncryption` with an optional `kmsKeyId` sent as
  `x-amz-server-side-encryption-aws-kms-key-id`).
- Cleanup policies keep the newest N versions of every component (`retain`, sorted by `version` with each
  format's own ordering — Maven, PEP 440, RPM, Debian, Gem, Composer, conda, SemVer — or by `date`),
  never select components matching `exclude.namePattern`/`exclude.versionPattern`, and can match asset
  paths with `pathPattern`; policies take `notes`.
- `POST /-/api/cleanup/preview` previews an unsaved policy on a repository with the cleanup task's own
  evaluation over the whole repository: up to 1000 components with the reason each is selected, or every
  candidate as CSV with `?format=csv`.
- Nexus-compatible cleanup policy API: `GET/POST /service/rest/v1/cleanup-policies` and
  `GET/PUT/DELETE /service/rest/v1/cleanup-policies/{name}` with Nexus's field names.
- Nexus-compatible task API: `POST /service/rest/v1/tasks`, `GET/PUT/DELETE /service/rest/v1/tasks/{id}`
  and `POST .../{id}/run|stop`, mapping Nexus task types, properties and frequencies (cron included) to
  Command Center tasks and schedules.
- `GET /service/rest/atlas/system-information` reports status, configuration, runtime, time and blob
  store free space in Nexus's sections, without secrets.
- Component tags: named tags with free-form attributes, associated with components selected by the search
  API's parameters (`/-/api/tags`, Nexus `/service/rest/v1/tags` and `tags/associate`); searches filter
  by `tag=` and components list their tags.
- Staging: move components between hosted repositories of one format by tag or search, with metadata
  rebuilt in both, tags carried over and per-component results, and staging delete
  (`/service/rest/v1/staging/move/{destination}`, `/service/rest/v1/staging/delete`); maven, npm, raw,
  pypi, nuget, helm and yum.
- Change a repository's blob store in the background (`POST /-/api/repositories/{name}/blobstore`, the
  `repository.change-blobstore` task): reads keep working and uploads go to the new store during the
  move; blobs are sha256-checked and the switch is atomic.
- Repository export and import tasks (`repository.export`, `repository.import`; `POST /-/api/export`,
  `/-/api/import`): portable, verifiable exports under `exportRoot` (or `COMMANDCENTER_EXPORT_ROOT`;
  manifest, per-repository asset list with package rows and tags, hard-linked or copied blobs, secrets
  stripped), delta exports with `since`, and imports that keep timestamps, verify every blob, lock like
  uploads and regenerate index documents when needed.
- Vulnerability data from OSV (osv.dev): component lookups for npm, PyPI, Maven, Go, Cargo, NuGet,
  RubyGems, Composer, Conan and R, online through the OSV API (cached) or offline from the OSV dumps
  (`vulnerability.sync` task, or an all.zip upload for air-gapped sites); affected ranges evaluated with
  each ecosystem's version order, CVSS 3.x base scores computed. Settings at
  `/-/api/vulnerability/settings`.
- Proxy firewall: a proxy's `firewall` policy quarantines components with a malicious-package advisory or
  one rated at least a chosen severity, cached ones included (403 naming the advisories), with an allow
  list, a quarantine list and release, and `firewall.blocked` events.
- `vulnerability.scan` task and repository vulnerability summaries: counts by severity in the repository
  list, top components per repository, advisories on the component view.
- Pull replication (Nexus Pro "pre-emptive pull", free): a proxy whose remote is a hosted repository
  of another Command Center or Nexus instance (`<base>/repository/<name>/`) gets `replication`
  (`preemptivePullEnabled`, `assetPathRegex`, `verifyChecksums`) on the UI and Nexus repository APIs.
  The new `repository.pull-replication` task pages the source's `GET /service/rest/v1/assets` and
  fetches each component file the proxy lacks through the proxy's own endpoint (routing rule,
  firewall, content checks, blob store and quota apply), incrementally by `lastModified`, with a
  `full` option; progress is kept in the database. `POST /-/api/repositories/{name}/replication/test`
  checks the source. 17 formats are supported; docker, p2, cocoapods and huggingface are refused (400).
  `GET /service/rest/v1/assets` now pages by key and lists `blobStoreName`, `uploader` and `uploaderIp`.
- Azure Blob Storage blob stores (`type: "azure"`): blobs live in a container at `<prefix>/<sha256>`.
  Writes use Put Blob up to 64 MiB and Put Block/Put Block List above, MD5-checked; reads use ranged
  Get Blob; GC lists with prefix and marker paging. Authentication is by account key (Shared Key), SAS
  token, Microsoft Entra ID client secret, managed identity (IMDS) or Kubernetes workload identity
  (`AZURE_FEDERATED_TOKEN_FILE`), with tokens refreshed before they expire. An endpoint override serves
  Azurite, sovereign clouds and private endpoints. Secrets are sealed and never returned. Credentials
  can be replaced in place on every node (`PUT /-/api/blobstores/{name}` with `azure`), and requests are
  retried on 429/5xx. Nexus-compatible `POST /service/rest/v1/blobstores/azure` and
  `GET`/`PUT /service/rest/v1/blobstores/azure/{name}`. Azure stores take soft quotas and can be blob
  store group members.
- Google Cloud Storage blob stores (`type: "google"`): blobs in a GCS bucket under an optional prefix
  through the JSON API, authenticated with a service account key (sealed, never returned), the node's
  application default credentials (`GOOGLE_APPLICATION_CREDENTIALS` or the metadata server: GKE Workload
  Identity, GCE) or none for emulators. Multipart uploads up to 16 MiB and resumable chunked uploads
  above, MD5-checked; Range reads; retries with exponential backoff on 408/429/5xx; an endpoint override
  for emulators and private endpoints; health checks, soft quotas and group membership like S3 stores. A
  store on the same bucket and prefix as another google or S3 store (GCS S3 interoperability) is refused.
- Reconcile the database with the blob stores after a restore (Nexus "Repair - Reconcile component
  database from blob store", plan and execute). Every commit of an asset, package version or dist
  tag writes a small journal record into its repository's blob store (asynchronous; a failed write
  never fails the upload and is counted in `commandcenter_reconcile_journal_writes_total`). The
  `blobstore.reconcile-plan` task compares a window of the journal (default 24 h, `since`, or `all`)
  with the database and stores ADD, DELETE, SKIP and CONFLICT items (`GET /-/api/reconcile/plans`,
  `.../{id}/items`); `blobstore.reconcile-execute` applies a plan through the upload code paths and
  regenerates the index documents. Recovery mode (`PUT /-/api/recovery`) makes every node refuse
  uploads and deletes with 503 and stops compaction, cleanup and the other content-moving tasks.
  Compaction keeps the blobs a pending plan adds or the last day's journal puts, and prunes the
  journal after `journalRetentionDays` (default 30).
- Configuration as code: `GET /-/api/configuration` exports every admin setting and object (trust store,
  blob stores and groups with quotas, routing rules, content selectors, cleanup policies, repositories,
  roles, users, general and outbound HTTP settings, SMTP, LDAP, OIDC, SAML, Crowd, RUT, realms, tasks,
  webhooks, vulnerability settings, log level) as one YAML or JSON document, and
  `POST /-/api/configuration` applies one. An apply checks the whole document first (fields, each
  object's rules, references, the admin lockout), then goes through the admin API's own handlers in
  dependency order, so events, sealing and the other nodes' updates are those of the UI; a step that
  fails undoes the steps before it. `dryRun=true` returns the plan with field-level changes, and
  `prune=true` deletes what a listed section leaves out. Secrets are left out (an apply keeps the
  stored ones) or exported encrypted with a passphrase (AES-256-GCM, scrypt), so another instance
  restores them; `passwords=true` adds the local users' password hashes.
- `commandcenter config export` and `commandcenter config apply -f FILE [-dry-run] [-prune]`: the same
  on the metadata database directly, beside running servers or without one.
- Nexus's configuration API: `GET /service/rest/v1/configuration` (with
  `X-Nexus-Migration-Protocol-Version: 1`) exports the document; `PUT` uploads one without overwriting
  what exists.
- Repository evaluation: the `repository.evaluate` task monitors hosted repositories (`evaluateHosted`)
  and group members (`evaluateGroupMembers`) of the vulnerability settings, with a per-repository
  `evaluation` override (`enabled`, `disabled`, `inherit`). A run looks up only new components, those
  evaluated against older advisory data, stale online answers and failed lookups, stores the findings
  per component, and announces new advisories as the activity event and webhook `component.vulnerable`.
- Repository dashboard (`GET /-/api/dashboard/repositories`, `.../{name}/vulnerabilities`): components,
  assets, size (summed and per distinct blob), last upload and download, requests and evaluation status
  per repository, sorted, filtered and paged, with the vulnerable components' advisories, severities,
  fixed versions and links. Database triggers keep the counters exact without scanning; the Nexus API's
  `GET /service/rest/v1/repositories` now reports `size`.
- Monthly usage metrics (`GET /-/api/metrics/monthly`): per UTC month requests, errors, egress and
  ingress bytes, downloads, uploads, storage and component counts (latest and peak) and distinct users
  and client addresses, kept for 24 months.
- Privilege target `metrics` (action `read`): the dashboard, the evaluation results and the monthly
  metrics without the admin role.
- Web UI for the above, in Nexus's places: a Replication card and an Evaluation select in the repository
  form (with a source connection test), Azure and Google Cloud Storage in the blob store forms (Azure
  credentials replaceable in place), Administration → System → Recovery (recovery mode, reconcile plans,
  their items and execution; a banner on every admin page while recovery mode is on) and → Configuration
  as Code (export, dry run with field-level plan, apply with step results), Repository → Repository
  Dashboard with each repository's vulnerable components, Support → Usage with a monthly chart, the
  evaluation toggles in the firewall settings and the `metrics` target in the role editor. Users with only
  the `metrics` privilege see the dashboard and usage in the menu (`/-/api/me` reports `metrics`).

### Changed

- Built with Go 1.27.3, which distrusts compromised intermediate certificates in crypto/x509
  (GO-2026-6809; the LDAP StartTLS connection verifies certificates through it).
- The metadata database is PostgreSQL; `database.url` (or `COMMANDCENTER_DATABASE_URL`) is required.
  docker-compose.yml and the Helm chart run a PostgreSQL 17 alongside (`postgresql.*` values) unless an
  external one is configured (`database.existingSecret`).
- `serve` no longer refuses to start beside another live node: the single-writer guard is gone. The
  `Cluster` status check no longer reports more than one live node as unhealthy.
- The reference manifest `deploy/kubernetes/commandcenter.yaml` uses
  `GET /service/rest/v1/status/writable` for readiness, as the chart does.
- On a node other than the one running a repository's blob store move, the repository list shows the move
  as `copying` while its task runs on any node, and `interrupted` otherwise. The copy counts are only on
  the node running the task.
- `commandcenter user reset-password` and `token create` take effect at once on the running servers.
- Webhook deliveries are sent only by `serve`. CLI commands store the deliveries their events make and
  leave them to the running server, or to the next one started. Before, a CLI command beside a server
  sent them too, sometimes twice.
- `commandcenter gc` takes the task run lock. It fails with `task "<id>" is running`
  while a task runs on any node, and task runs wait while it collects (run now answers 409).

### Fixed
- A write racing a delete and re-create of its repository could land in the new repository. Repositories
  now carry a stored generation (`repositories.gen`) checked inside the write transaction, so such a
  write fails with 503 (retry).
- APT hosted: `.deb` packages whose control archive is `control.tar.xz` (Debian's `dpkg-deb` default),
  `control.tar.zst` (Ubuntu 21.10 and later), `control.tar.bz2` or `control.tar.lzma` are accepted.
  Before, only `control.tar.gz` and an uncompressed `control.tar` were read, so nearly every
  distribution package was refused with 400. Built-in xz and Zstandard decoders (standard library only)
  do the work; the decompressed archive is still bounded at 64 MiB and `control` at 1 MiB, and an
  archive that declares an xz dictionary or zstd window above 8 MiB, uses an xz BCJ filter or needs a
  zstd dictionary is refused with 400.
- Conda hosted: a `.conda` upload's `info-<name>-<version>-<build>.tar.zst` is read, so its
  `packages.conda` entry carries the package's `info/index.json` (`depends`, `constrains`, `license`,
  `timestamp`, `build_number`, ...) and conda resolves the dependencies of `.conda` packages. As for a
  `.tar.bz2`, the file name must match the index (400 otherwise); `.conda` files uploaded before keep
  their old entries until uploaded again, and a `.conda` zip with more than 64 entries is refused.
- Yum hosted repositories accept RPM files built by rpmbuild: 0.2.0 looked for the wrong header magic
  (`8d ad e8 01` instead of `8e ad e8 01`) and refused every real RPM.
- Webhooks no longer send a delivery twice when a poll read it while a worker was sending it.
- A password change that a node picks up from the database (another node, or `user reset-password`
  next to a running server) also ends the sign-in refusal of that name. Before, attempts with the new
  password made before the node loaded it counted as failures and could lock the name out for up to
  15 minutes. When ending the user's sessions fails, the next reload tries again; before, the
  sessions stayed valid.

### Upgrade notes
From 0.2.0:
- **A full stop.** The first start of 0.3.0 takes the database from schema 3 to schema 7 (compat 6), and
  0.2.0 refuses the upgraded database. Back up the database (`pg_dump`) and the blob stores, stop every
  0.2.0 instance, then start 0.3.0. The only way back is that backup.
- The database role must be able to create functions and triggers (PL/pgSQL), as the owner of the
  tables: schema 7 keeps the repository usage counters with triggers on `assets` and fills them from the
  existing assets on that first start (about 2 s per million assets). An asset write costs about 0.1 ms
  more.
- New tables arrive on that start (webhooks, routing rules, content selectors, user tokens, tags, blob
  store moves, vulnerability data and quarantine, nodes and leases, sessions and other shared auth state,
  reconcile plans, usage counters), and existing rows gain meanings 0.2.0 would misread (blob store
  groups, the cleanup criteria `retain`, `exclude` and `pathPattern`).
- Blob stores gain a `meta/` directory (file stores) or `<prefix>/meta/` keys (S3, Azure, Google Cloud
  Storage) holding the reconcile journal: back it up with the blobs. Each upload commit writes one extra
  small object there (one more PUT on object storage), proxy cache fills included. The journal starts with
  the upgrade; uploads made before it cannot be reconciled.
- UI sessions and SSO identities now live in the database and survive restarts for up to 7 days after the
  login. A start with a different secret key, or with none after one was used, is refused, and
  `secret-key rotate` needs every node stopped. Without a secret key the token signing key is stored in
  plain text.
- The Helm chart's readinessProbe asks `GET /service/rest/v1/status/writable`, and a stopping server stays
  unready for 5 s before it stops taking connections. `persistence.accessModes` accepts `ReadWriteMany`.
- From one instance to several (active-active): back up, stop, copy the whole data directory (`blobs/`,
  `blobstores/` and the journal's `meta/`) to a ReadWriteMany volume, then start every node with the same
  config, database and secret key. For the chart: `replicaCount` and `persistence.existingClaim`.

From 0.3.0 on:
- Upgrades follow the N/N-1 rule: an expand-only schema change keeps compat one version below, so the
  previous release can run beside the new one (a rolling upgrade) or be rolled back to. The release notes
  say when an upgrade needs a full stop. A node of a build older than compat is refused, and an upgrade is
  refused while such a node is live.
- Creating the first Azure or Google Cloud Storage blob store raises compat to 7, so builds before 0.3.0
  can no longer start on that database (they would open the store as an empty directory).

## [0.2.0] - 2026-10-27

NuGet, APT and Yum repositories, a Nexus Repository 3 migration tool (`import-nexus`), a Nexus REST
API v1 compatibility layer, the per-repository traffic dashboard, OIDC login and the redesigned web UI.
The release assets now include the Kubernetes manifest pinned to the release and the chart as a file.

### Added
- The `nuget` format: NuGet V3 feeds at `/repository/<repo>/index.json` for `dotnet restore`,
  `nuget.exe` and Visual Studio (service index, flat container, registration with inline pages,
  search, `PackagePublish/2.0.0`). Hosted repositories take `dotnet nuget push` (`PUT api/v2/package`,
  the API key being an API token in `X-NuGet-ApiKey`, or Basic auth), read the `.nuspec` out of the
  `.nupkg`, normalize the version as NuGet does and derive the registration and flat container from
  the rows; `writePolicy` applies as for Helm (409 on a re-push under `allow_once`, overwriting under
  `allow` needs edit); `DELETE api/v2/package/<id>/<version>` (`dotnet nuget delete`) removes the
  version; `.snupkg` symbol packages are refused with 400. Proxies of api.nuget.org or another V3
  feed (`remote` = the service index URL) cache the flat container, registration pages (split pages
  fetched when followed), search results and packages, with the documents' URLs rewritten to the
  proxy; groups answer from the first member that has the package id, merge search results and push
  to their `writeMember`. Cleanup policies (format `nuget`), the web UI's component delete and
  metadata (dependencies per target framework), and `format:nuget` role privileges cover nuget
  repositories.
- The `yum` format: Yum/DNF (RPM) repositories. A hosted repository takes RPMs with
  `PUT /repository/<repo>/<dir>/<name>-<version>-<release>.<arch>.rpm` (the file name must be the
  package's own), parses the RPM header and regenerates `repodata/` (`repomd.xml` and the sha256-named
  `primary`, `filelists` and `other` files, as createrepo_c writes them) in the same transaction as
  every upload and component delete. `depth` (0, the default, or 1) says whether one `repodata/` at the
  root lists every package or each top-level directory has its own, as in Nexus. A proxy caches a
  mirror's files at their paths (`repodata/` revalidated after `metadataMaxAge`, packages kept); a
  group answers from the first member that has the path, without merging. `writePolicy`, cleanup
  policies (`format: yum`), the component delete, `format:yum` privileges and the component metadata
  tab (summary, license, url, requires and provides) work as for Helm. `repomd.xml` is not signed:
  use `repo_gpgcheck=0` (`gpgcheck=1` still verifies signed packages) ("Yum 설정" in the
  operations guide).
- `commandcenter import-nexus`: copies the hosted repositories of a Sonatype Nexus Repository 3
  into Command Center repositories you created first (`-repo <nexus>=<cc>` or `-all`). It reads the
  Nexus REST API v1 and writes each format through its own upload protocol (Maven PUT, npm publish,
  PyPI upload, raw PUT, helm PUT, docker blob upload and manifest PUT via `-docker-from`, the
  connector URL), so every server-side check applies; maven2, npm, pypi, raw, helm and docker are
  supported, proxies, groups and other formats are listed and skipped. It is resumable: what the
  target already has is skipped (`-skip-existing`, default), `-dry-run` lists what would be copied,
  and the credentials come from files or `NEXUS_PASSWORD`/`COMMANDCENTER_TOKEN`, never from the
  command line or the output ("Nexus에서 이전하기" in the operations guide).
- apt (Debian/Ubuntu) repositories: hosted, proxy and group, under `/repository/<repo>/`. A
  hosted repository takes `.deb` uploads (`PUT pool/<any>/<file>.deb` or a multipart `POST /`
  with the file in `file`), reads the control file and keeps `dists/<distribution>/Release`,
  `<component>/binary-<arch>/Packages` and `Packages.gz` itself, regenerated in the transaction of
  every upload and delete; with an RSA signing key (repository setting `signingKey`, sealed at rest
  like the remote credentials) it also writes `Release.gpg` and `InRelease` and serves the public
  key at `public.key`. The control archive must be a `control.tar.gz` (or an uncompressed tar):
  xz- and zstd-compressed ones are refused with 400. A proxy caches whatever its remote serves
  (`dists/` as metadata, `pool/` as content, signatures untouched); a group answers from the
  first member that has the path. Cleanup policies, component delete and the metadata tab
  (description, maintainer, homepage, depends) cover apt; `format:apt` is a privilege target.
- A Sonatype Nexus Repository 3 REST API compatibility layer under `/service/rest/v1`
  (`internal/nexusapi`), so scripts, CI jobs, the Terraform provider and `nexus-cli` written
  against Nexus keep working: repositories (list, settings, create, update, delete with Nexus
  bodies and `maven2` format spelling), components and assets with continuation tokens and
  Nexus-style ids, `search`, `search/assets` and `search/assets/download` (302 to the single
  match, 400 when ambiguous), `status/check` in Nexus's shape, and read-only
  `security/users`, `security/roles`, `blobstores` and `tasks`. Writes go through the web UI's
  own API handlers, so validation, events and privileges are the same; asset delete works for
  raw files only (Command Center deletes whole components). "Nexus REST API 호환" in the guide.

## [0.1.1] - 2026-10-27

The first published release. The `v0.1.0` tag's release build failed in CI on a test that measured
allocations under the race detector; 0.1.1 is the same software with that test fixed.

## [0.1.0] - 2026-10-27

The first release: Maven, npm, PyPI, Go, Cargo, Docker, raw and Helm repositories (hosted, proxy,
group), users, roles, LDAP and OIDC, API tokens, cleanup policies and scheduled tasks, file and S3
blob stores, SQLite or PostgreSQL, a Helm chart for Kubernetes, and the web UI.

### Upgrade notes

- Back up before you upgrade. Downgrades are not supported: an older version can misbehave
  silently on data a newer one has written, so the way back is the backup taken before the upgrade,
  restored together with the old image ("업그레이드" in the operations guide).
- After upgrading, run `repository.rebuild-metadata` once for each Maven hosted repository and each
  Maven proxy (a task with the schedule `manual`, then "Run now"). In a hosted repository it removes
  the versions, `latest`/`release` values and foreign `groupId`/`artifactId` that older builds took
  from uploaded `maven-metadata.xml` files, also from documents of GAs that have no artifacts;
  without it they stay until the next upload to the same `groupId:artifactId` (QA L-11). In a proxy
  it deletes the directory listings and IDE indexes (`.index/`) that older builds cached at paths
  that are not Maven files, which are no longer served but still show in Browse; files at
  Maven-file paths are kept even when they are `text/html`, and the next `blobstore.compact`
  reclaims the space (QA L-12).
- Review npm and PyPI groups that relied on mixing hosted and proxy versions of the same name. Such
  a group now answers only from the first member that has the name, so versions, dist-tags and
  files that only a later member has disappear from it, and an offline member makes it answer 503
  for names that no member ahead of it has (see Changed).
- Look for the new startup warnings `local user cannot sign in with a password` and `the stored
  baseURL is no longer accepted`, and fix what they name (see Changed).
- Health checks that call `npm ping` on a repository without anonymous read now get 401, because
  ping needs read access. Point them at `GET /service/rest/v1/status`, which answers 200 without
  credentials.
- If browsers reach the web UI over plain HTTP through a reverse proxy that rewrites `Host`
  (nginx's default), make `baseURL` exactly the address they open (scheme, host and port, without a
  default port such as `:80`), or the web UI's writes are refused with 403 (see Changed).
- To encrypt the stored SMTP password, LDAP bind password and proxy `remoteAuth` credentials, give
  the server a key: 32 random bytes in base64 (`head -c 32 /dev/urandom | base64`) in
  `COMMANDCENTER_SECRET_KEY`, or in a file named by the new `secretKeyFile` key. Back the key up
  apart from `meta.db`: once the secrets are encrypted the server does not start without it, and
  versions before this one cannot use them ("저장된 비밀값 암호화" in the operations guide).
- Uploads are now checked against what is inside them: npm tarballs, PyPI wheels and sdists, Maven
  POMs, Go `go.mod` files, and the `Cargo.toml` and dependencies of crates (see Changed and Fixed).
  Automation that uploads placeholder or hand-made files can now get 400; files already stored are
  not re-checked.
- Build tools and scripts that sign in with a password get `429 Too Many Requests` after five
  failures of that name in a row; give CI an API token. Scripts that create a role with a `repo:`
  privilege before its repository, a blob store with a relative path, or a user or role whose id
  differs from an existing one only in case now get 400 or 409 (see Changed and Security).
- Deleting a repository now also removes the role privileges on it. Scripts that delete and
  re-create a repository under the same name, for example to empty it, must grant those privileges
  again (see Changed).
- LDAP: a login name that is not printable ASCII, or that has leading, trailing or repeated spaces,
  is now refused like a wrong password (see Security). If your `userFilter` finds users by a
  non-ASCII value such as a Korean `cn`, they can no longer sign in with it; make the filter match
  an ASCII attribute such as `uid`, `sAMAccountName` or `mail`. Local users are not affected. The
  LDAP connection test reports such a name as a failing `name` step.
- A proxy's `remoteAuth` credentials no longer follow a redirect to another scheme, port or
  subdomain (a same-host move from `http` on port 80 to `https` on port 443 keeps them), where such
  a remote typically answers 401 (`remote status 401` in the log): make the
  remote redirect within its own `https` origin, or point `remote` at the final `https` address. A
  proxy whose `remote` host is not ASCII must be changed to its punycode form (`xn--…`), or all its
  fetches are refused (see Changed and Security).
- docker compose: `docker-compose.yml` now runs the release image and no longer builds the
  checkout, and it does not start until `.env` next to it names the version, such as
  `COMMANDCENTER_VERSION=1.2.3` (no `v`). To keep running your own build, build it with
  `docker build` and set `COMMANDCENTER_IMAGE` and `COMMANDCENTER_VERSION` to it ("빠른 시작" in the
  operations guide).
- The database schema is now version 2 (`blob_stores.type`, `blob_stores.config`). Builds before
  this one refuse nothing but would open an S3 store's path as an empty directory, so do not
  downgrade once an S3 store exists; the backup from before the upgrade is the way back.

### Added
- The `oidc` realm: browser login through an OpenID Connect provider (Gitea, Keycloak, ...)
  with the authorization code flow and PKCE, configured under Realms (`GET/PUT /-/api/realms/oidc`,
  `POST /-/api/realms/oidc/test` reads the provider's discovery document) and offered on the login
  page as an SSO button (`GET /-/api/auth/sso`). Groups from the ID token (or userinfo) map to roles
  like LDAP groups, a `source: oidc` user row overrides or blocks a provider user, and the client
  secret is stored encrypted with the secret key. OIDC users get API tokens owned by `oidc:<id>`
  for CLI clients; their sessions and tokens need a fresh browser login after a restart. The login
  state lives in memory, so the realm needs a single replica ("OIDC 설정" in the operations guide).
- Per-repository traffic on the admin dashboard: `GET /-/api/stats/repositories?range=1h|24h|7d`
  reports, for every repository, requests, errors (5xx and 429) and the error rate, bytes in and
  out, average and longest response time, and for proxies the remote fetches, their failures,
  average and longest remote time, and cache hits and misses. The hourly `request_stats` rows gain
  these counters (new columns, zero for hours before the upgrade); the request-count chart is
  unchanged.
 The `docker` format: hosted Docker/OCI registries served at `/v2/<repository>/<image>` on the
  same host and port (`docker push host/<repo>/<image>:<tag>`), with the Distribution token flow
  (`/v2/token`; Basic is accepted too), schema2 and OCI manifests and indexes stored verbatim,
  chunked, monolithic and cross-repository-mount blob uploads that survive a restart, tag and
  catalog listing, delete by digest, and `writePolicy` as for Maven. `GET /v2/` challenges
  requests without credentials so clients find the token endpoint; anonymous pull then uses an
  anonymous token. Role privileges may target `format:docker`. Cleanup policies for docker
  repositories are not supported yet.
- PostgreSQL as the metadata database: `database.url` / `COMMANDCENTER_DATABASE_URL` and
  `database.maxConns`; SQLite stays the default. Every command that opens the database honours
  it, the schema version guard exists on both, and `COMMANDCENTER_TEST_POSTGRES_URL` runs the
  whole test suite on PostgreSQL. The Helm chart takes the URL from a Secret
  (`database.existingSecret`). Names PostgreSQL cannot store (NUL, invalid UTF-8) are refused
  with 400 there, and system information reports the driver and database size.
- `GET /-/api/repositories/{name}/components/metadata`: a component's description, license,
  links and declared dependencies, read from the stored POM, npm manifest, Cargo index line or
  go.mod; the web UI shows them in a metadata tab on the component view.

- A production deployment section in the operations guide (`docs/guide.md`): TLS through a reverse
  proxy, storage for `meta.db` (local or block storage, never NFS or SMB), a single instance,
  resource sizing, graceful shutdown, consistent and online backups, and why downgrades are unsafe.
- Reference Kubernetes manifests in `deploy/kubernetes/`. Liveness is a TCP connect, so a full
  connection table does not restart the pod; startup and readiness ask
  `GET /service/rest/v1/status`.
- A Helm chart, `deploy/helm/commandcenter`, published with each release as
  `oci://ghcr.io/sungjinseo/charts/commandcenter` (chart version and appVersion are the release
  version) and signed with cosign like the image. CI lints and renders it and checks it and the
  reference manifest with kubeconform. It runs one pod: a StatefulSet with no replicas setting, a ReadWriteOnce volume for
  `/data`, `config.yaml` in a Secret, the secret key from an existing Secret
  (`secretKey.existingSecret`), a non-root user with a read-only root filesystem, and a `helm test`
  that asks the status API through the Service with the image's own
  `commandcenter healthcheck -url`. It is published through an Ingress (`ingress.*`) or a Gateway
  API HTTPRoute (`httpRoute.*`). `config.baseURL` and `config.adminPasswordHash` are required,
  and `persistence.storageClass` must name block storage, never NFS or SMB. "Kubernetes" in the
  operations guide covers installing, ingress settings for large uploads, upgrades, backups with
  the pod stopped, and uninstalling, which keeps the volume. The README quick start now uses the
  release image on Kubernetes and with docker compose; building from source is still described.
- `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, this changelog, and issue and pull request templates.
- Continuous integration (`.github/workflows/ci.yml`) on every push to `main` and every pull
  request: gofmt, `go vet`, `go test` (also with the race detector), govulncheck, a syntax check of
  the web UI scripts, and an image build for linux/amd64 and linux/arm64. It also fails when
  `go-version` differs from the Dockerfile's `golang` tag, or when `THIRD_PARTY_LICENSES.txt` does
  not match the linked modules and Go version (`scripts/third-party-licenses.sh --check`), so a
  Dependabot update cannot skip either.
- A release pipeline (`.github/workflows/release.yml`). A `v*` tag runs CI again, then publishes
  `ghcr.io/sungjinseo/commandcenter` for linux/amd64 and linux/arm64 with an SBOM and provenance,
  and a GitHub Release with linux tarballs (binary and license files) and `SHA256SUMS`. The
  floating image tags `<major>.<minor>`, `<major>` and `latest`, and the GitHub "Latest" release,
  move only to the highest stable release in their range: v1.2.5 after v1.3.0 gets `1.2.5` and
  `1.2` and leaves `1` and `latest` on 1.3.0. Prereleases get only their own tag and do not count.
- Release images are signed with cosign, without a key. The signing certificate names the release
  workflow at the tag,
  `https://github.com/sungjinseo/commandcenter/.github/workflows/release.yml@refs/tags/v<version>`
  (issuer `https://token.actions.githubusercontent.com`). The signature covers the multi-platform
  index that the release's tags point to and is recorded in Sigstore's public transparency log.
  Check it with `cosign verify` and cosign 3 or later (command in the operations guide).
- Dependabot: weekly updates for Go modules, the Docker base images and GitHub Actions.
- `COMMANDCENTER_VERSION` and `COMMANDCENTER_IMAGE` choose the image docker compose runs: by
  default `ghcr.io/sungjinseo/commandcenter` at the version in `COMMANDCENTER_VERSION`, or a mirror
  or local build named by `COMMANDCENTER_IMAGE`. The compose file has no `build:` section, so a
  mistyped version or an unreachable registry fails instead of quietly building the checkout. A
  local build reports the version given as `docker build --build-arg VERSION=…`, `dev` without
  it.
- `npm unpublish pkg@version` and `npm unpublish pkg --force` delete from a hosted repository, or
  through a group's `writeMember`, with the delete privilege (QA H-2, N-10). Dist-tags of removed
  versions go, `latest` moves to the newest remaining release, and an unpublish that would delete a
  version published, or published again, after npm read the package is refused with 409 instead:
  the PUT checks the document npm sends back, and every unpublish request checks the versions it
  would delete against the `_rev` that hosted package documents now carry (the publish time of
  their newest version, in milliseconds). Versions removed meanwhile and dist-tag or deprecate
  edits do not refuse it, so concurrent unpublishes of different versions all succeed. A document
  written by an older build has no `_rev`; npm then sends `undefined`, which, like any rev that is
  not a number, is not checked, until the package next changes. A new version is stamped at least
  1 ms after the package's newest stored one, so the rule holds within one millisecond.
- Go hosted repositories accept `DELETE` of a version's `.mod`, `.info` or `.zip`. It removes the
  whole version, also one that has only a `.mod`, and needs the delete privilege (QA M-11).
- `DELETE /-/api/repositories/{name}/components?group=&name=&version=` deletes one component
  version of a hosted repository in any format with the delete privilege, so PyPI and Cargo
  versions, which their clients cannot delete, can be removed. Cleanup policies still skip Cargo
  hosted repositories.
- The web UI offers "Delete component" in npm, PyPI, Go and Cargo hosted repositories, and the
  server deletes the whole version; Maven still deletes file by file. The repository API reports
  `canDelete`.
- "Revoke all tokens" on a user's page (`DELETE /-/api/users/<id>/tokens`) revokes every API token
  of that user, including those of the LDAP user with the same id, and reports how many (QA N-16).
  Password changes and resets still leave tokens valid; the reset message now says so.
- Paging for the component search (QA L-23): `GET /-/api/search/components` returns a
  `continuationToken` when more than 100 components match; send it back with the same criteria for
  the next 100, in repository, group, name and version order. The Search screen has a "Show the
  next 100" button, and `truncated` still means the response does not hold every match.
- Optional encryption at rest for stored secrets (QA N-29): with a key in
  `COMMANDCENTER_SECRET_KEY` or in the file the new `secretKeyFile` key names, the SMTP password,
  the LDAP bind password and proxy `remoteAuth` passwords and bearer tokens are stored with
  AES-256-GCM, and plain-text ones are encrypted on the next start. Without a key they stay plain
  text and every start logs the warning `no secret key is configured`. A user name, password or
  query in a proxy's `remote` URL is not encrypted: with a key, every start logs a warning that
  names those proxies (`the remote URL of these proxies holds a user name, password or
  query`); move user names and passwords to `remoteAuth`.
- `commandcenter secret-key rotate -new-key-file FILE` changes the secret key. In one transaction
  it re-encrypts the stored SMTP password, LDAP bind password and proxy `remoteAuth` secrets from
  the current key (`COMMANDCENTER_SECRET_KEY` or `secretKeyFile`, as for the server) to the key in
  FILE, and encrypts the ones still in plain text; if any stored secret does not decrypt with the
  current key, it changes nothing. It prints only counts. Stop the server before running it and
  start it with the new key afterwards, since a running server keeps the key it started with.
  Backups taken before the change still need the old key.
- `repository.rebuild-metadata` also takes a Maven proxy, which it refused with 400 before
  (QA L-12). It deletes the proxy's cached files at paths a proxy no longer fetches, such as the
  upstream directory listings and IDE indexes older builds cached, keeps every Maven file whatever
  its content type, and leaves the blobs to `blobstore.compact`. The run log names the first 20
  removed paths. The web UI's task editor lists Maven proxies next to hosted repositories, with
  each repository's type.
- The `raw` format, like Nexus's raw: a hosted repository stores any file at any path
  (`PUT /repository/<repo>/<path>` with the add privilege; `writePolicy` as for Maven, overwriting an
  existing file under `allow` needs edit; the same path rules as Maven), serves it with the
  `Content-Type` the upload sent or one from the extension, and deletes it with the delete
  privilege. A path ending in `/` (or the repository root) on a hosted repository lists its children
  as an HTML index, or as JSON with `Accept: application/json`. A proxy fetches and caches any path
  of its remote, web pages included, honouring `contentMaxAge` and `negativeCacheTTL`; a group
  answers from the first member that has the path and writes to its `writeMember`. The web UI
  browses raw repositories by path; components are the files themselves (name = path, no version),
  which the component search, the UI/API component delete and cleanup policies
  (`componentAgeDays`, `lastDownloadedDays`, policy format `all` or `raw`) handle per file. Role
  privileges may target `format:raw`.
- The `helm` format: Helm chart repositories served at `/repository/<repo>/` with a server-owned
  `index.yaml`. Hosted repositories take `PUT /repository/<repo>/<chart>-<version>.tgz` (curl
  `--upload-file`) and helm cm-push's `POST api/charts` (multipart `chart` field, answered with
  `201 {"saved":true}`), read `Chart.yaml` out of the tarball and rebuild `index.yaml` in the same
  transaction as every upload or delete (digest, created, urls relative to the repository);
  `writePolicy` applies as for Maven (overwriting under `allow` needs edit). Proxies cache the
  upstream `index.yaml` for `metadataMaxAge` with its urls rewritten to the proxy and fetch charts
  from the upstream URLs verified against the index digest; groups serve a merged `index.yaml`
  where the first member that has a chart name owns it, for downloads too. Cleanup policies,
  the web UI's component delete and metadata, and `format:helm` role privileges cover helm
  repositories. Charts pushed with `helm push oci://` go to a docker repository, which already
  accepts them.
- Docker proxy and group repositories: a proxy caches pulls from an upstream registry (`remote`
  without `/v2`, Docker Hub's `library/` prefix added for unqualified names), speaking the upstream
  Distribution token flow with `remoteAuth` or anonymously; tags and tag lists are revalidated after
  `metadataMaxAge`, manifests and layers fetched by digest are verified and cached for good. A
  group answers from its members in order, a hosted member that has the image owning it, and lists
  the union of their images. Both refuse pushes with 405.
- PyPI JSON API: `GET /repository/<repo>/pypi/<project>/json` and `/pypi/<project>/<version>/json`
  answer in pypi.org's shape (`info` from the stored wheel `METADATA` / sdist `PKG-INFO`,
  `releases`, `urls` with `digests`, `size`, `upload_time`, `packagetype`). Hosted repositories
  build it from stored rows, proxies cache the upstream document as metadata and rewrite file URLs,
  groups answer from the first member that has the project.
- PEP 658 core metadata: every distribution file has a `<file>.metadata` sidecar, advertised in the
  simple index (HTML `data-core-metadata` / `data-dist-info-metadata`, JSON `core-metadata` /
  `dist-info-metadata`) with its sha256, so pip resolves dependencies without downloading wheels.
  Uploads store it with the file (a `METADATA`/`PKG-INFO` over 16 MiB is refused); files stored by
  older builds get it extracted on first request. Proxies serve the cached sidecar, extract it from
  a cached file, or fetch the upstream's advertised `.metadata` (hash-verified). The sidecar is
  deleted with its version by component delete and cleanup.
- S3-compatible blob stores. `POST /-/api/blobstores` takes `type: "s3"` with `s3.bucket`,
  `s3.prefix`, `s3.region`, `s3.endpoint`, `s3.pathStyle`, `s3.accessKeyId`/`s3.secretAccessKey`
  (or the `AWS_*` environment) and `s3.sse`; blobs are stored as `<prefix>/<sha256>`, uploads over
  64 MiB go as multipart uploads, downloads use Range GETs, and `blobstore.compact` lists the prefix
  to collect unreferenced objects. The bucket is checked when the store is created; the secret
  access key is sealed with the secret key like other stored secrets and never returned.
  `GET /-/api/blobstores` now reports `type` (`file` or `s3`) and, for S3 stores, `s3` with
  `secretSet: true/false` in place of the secret; `fsTotal`/`fsFree` are null for them.
- `commandcenter migrate-db -config PATH -to TARGET` copies an existing SQLite `meta.db` into an
  empty PostgreSQL database (or a PostgreSQL database into a new SQLite file). It runs offline with
  the server stopped, copies every table in one transaction on the target, keeps ids, timestamps,
  JSON and sealed secrets byte for byte (start the server with the same secret key), refuses a
  non-empty target or a schema-version mismatch, verifies the row count of every table before
  committing, prints per-table counts, and never prints the URL. Blobs stay where they are.

### Changed

- An up-to-date database is opened without any CREATE/ALTER, so on PostgreSQL a role with only
  SELECT/INSERT/UPDATE/DELETE on the tables (and USAGE on the schema) can run the server and the CLI.
  Creating or upgrading the schema still needs the owner of the database and its tables, and a
  refused upgrade now says so (SQLSTATE 42501).
- **npm and PyPI groups answer from one member and fail closed** (QA N-1, N-11). The first member
  in order that has the package answers alone: npm packuments, version documents, dist-tags and
  tarballs, PyPI project pages and files. Later members' versions, tags and files are not mixed in,
  and their direct URLs return 404 through the group. A member ahead of the owner that is offline
  makes the group answer 503 `group member "<name>" is offline`, and one that fails with anything
  but "not found" makes it answer 502 or that member's 5xx, also when no member has the name. Names
  that only a later member has are still served from it. Maven, Go and Cargo groups still skip
  offline members. Merged npm packuments stored by older builds are no longer read. A tarball or
  file request asks the members for the file first: the first member that has it answers (a proxy
  from its cache, also while its upstream is down or after the upstream removed the package), and
  a member that has the name but not the file ends the search with 404, so lockfile installs
  (`npm ci`) need no packuments.
- **A group whose members are all offline answers reads with 503** `repository is offline` in
  every format, instead of 404 (QA N-27).
- **The server owns GA-level `maven-metadata.xml`** (QA L-11). Versions, `latest`, `release`,
  `lastUpdated`, `groupId` and `artifactId` are rebuilt from the stored artifacts on every artifact
  upload or delete. An uploaded document still gets 201, but only its `<plugins>` are kept; a GA
  document whose `groupId`/`artifactId` name the GA of its path has that GA's document rebuilt
  from the stored artifacts, so the last step of `mvn deploy` repairs a rebuild that failed after
  an artifact upload. Uploaded metadata is capped at 1 MiB (413), and at most two uploads are
  processed at once (503 after a 30 s wait); an upload holding a slot must send its body within
  10 s, also when it keeps sending (408 `maven-metadata.xml not received within 10s`).
- **Request bodies have deadlines before authentication, and connections are capped** (QA N-5,
  N-8). Every request body, also on requests answered 401, 403, 404 or 503 and on `/-/api/`, is cut
  when no data arrives for 60 s, with 408 instead of 500. When the server answers without reading a
  body to its end, it waits at most 5 s for the rest, then closes the connection. At most 1024
  connections are served at once; when all are taken, the one that has been idle between requests
  or has not finished its first request's headers the longest (at least 1 s) is closed for the new
  one, and only while none qualifies does a new connection wait in the listen backlog. On shutdown a
  connection waiting for a slot is closed, so the 30 s drain ends on time also while every slot is
  busy.
- **Bodies from callers who are not signed in must arrive within 5 s** (QA N-5): the web UI login
  and `npm login` bodies are cut 5 s after the request headers however steadily they trickle in,
  and the connection is closed. Uploads always need a sign-in and keep the 60 s idle rule.
- **Request headers are limited to 16 KiB**; larger ones get 431 Request Header Fields Too Large.
- **Proxy egress policy.** A proxy repository connects only to public addresses and to the address
  classes its own `remote` resolves to (an internal remote may also reach other private hosts). The
  check runs on every resolved address at connect time, which covers redirects, index-supplied URLs
  and DNS rebinding, and at most 5 redirects are followed. A refused fetch answers 502 (or serves
  the stale copy) and logs `address refused by the remote egress policy`. Through `HTTP(S)_PROXY`
  only IP-literal destinations are checked. A host that spells an IPv4 address other than in
  dotted-decimal form (`10.1`, `167772161`, `0x0a000001`, `012.0.0.1`, `10.0.0.1.`) is always
  refused, also through `HTTP(S)_PROXY` and for internal remotes, because resolvers and forward
  proxies read it as an address the check did not see. A host name that is not ASCII is refused the
  same way, because Go maps it to ASCII only when it connects, which can turn fullwidth digits and
  dots into such an address; write internationalized names in punycode (`xn--…`). Creating or
  updating a proxy whose `remote` host is not ASCII is refused (400), and so is a first-start import
  of one; a stored one still loads, but its fetches are refused until its `remote` is changed. NAT64
  addresses (`64:ff9b::/96`, `64:ff9b:1::/48`) are classified by the IPv4 address in their last 32
  bits. When the DNS lookup of the remote's host fails, what its last successful lookup in the past
  10 minutes found is used, so an internal remote keeps working through a DNS blip instead of
  counting as public. A read of a remote body that waits 60 s for data aborts the fetch; time spent
  writing to the blob store does not count.
- **`baseURL` must be an `http(s)` URL without user info, query or fragment** (QA N-24), in
  `config.yaml` and in the settings API (400). A value stored by an older build keeps working and
  logs a warning at every start; error messages no longer repeat the value.
- **Cross-origin browser writes are refused with 403** on every route, `/repository/` and the web
  UI's `/-/api/` included, using Go's `CrossOriginProtection`: a request other than GET, HEAD or
  OPTIONS from a page of another origin (by `Sec-Fetch-Site`, or else by `Origin` against `Host`),
  unless its `Origin` is the origin of `baseURL`. Command-line clients send neither header and are
  unaffected.
- **A missing repository answers like an unreadable one** to callers who could not read a
  repository of that name: 401 with a challenge, or 403, with the same body. Callers who could read
  it still get 404. npm `ping` and `audit` need read access, so an anonymous `ping` without anonymous
  read answers 401. A denial to a caller who cannot read the repository has a plain-text body in
  every format; npm and Cargo used their own JSON.
- **The session cookie is `__Host-cc_session` under an `https` `baseURL`** (Secure, `Path=/`, no
  `Domain`); `http` keeps `cc_session`. Only the current scheme's name signs in, so switching
  `baseURL` between `http` and `https` signs web UI users out. Among several cookies of that name,
  unknown ids are skipped and live sessions of two different users are refused; signing in again
  ends the sessions of all of them.
- **Session eviction starts with the signing-in user's own sessions.** At the 1000-session cap,
  expired sessions go first, then the signing-in user's own least recently used session; another
  user's least recently used session is ended only when the signing-in user holds none. The
  per-user cap of 20 ends the least recently used session instead of the oldest.
- **A `passwordHash` that is not a bcrypt hash counts as no password** (QA L-2), such as the
  placeholder in `config.example.yaml`. That user cannot sign in with a password, the user API shows
  `hasPassword: false`, lockout protection does not count such an administrator (deleting,
  disabling or demoting the last real one is 409), and every start logs a warning for each such
  active user.
- **`commandcenter user reset-password` works next to a running server** (QA N-2): the server
  reloads users, roles and settings every 5 s and ends the sessions of users whose password changed
  or who were disabled or removed. Use `docker compose exec -T commandcenter commandcenter user
  reset-password …`; stopping the server is no longer needed.
- **New npm package names follow npm's rules for new packages** (QA L-15): the first publish of a
  name with upper case, or of `node_modules` or `favicon.ico`, is refused with 400. Packages
  already stored, including legacy upper-case names, still accept new versions, and such names stay
  readable through proxies and groups.
- **PyPI checks what is inside an upload** (QA M-9): a wheel must be a zip with one `*.dist-info`
  directory whose `METADATA` names the upload's project and version, and an sdist (`.tar.gz` or
  `.zip`) must keep a matching `PKG-INFO` in the release's `<name>-<version>/` directory. Anything
  else, such as a text file or another project's metadata, is a 400, as are zips with over 10,000
  entries or a central directory over 2 MiB, and `.tar.gz` sdists without `PKG-INFO` in their first
  512 MiB uncompressed.
- **PyPI accepts every PEP 440 version spelling and stores it normalized** (QA N-7): `1.0-1`,
  `01.2`, `2.0a`, `1.0post2`, `1.0.dev` and `1.0RC2` upload as `1.0.post1`, `1.2`, `2.0a0`,
  `1.0.post2`, `1.0.dev0` and `1.0rc2`. A leading `v` is still refused, now as an invalid version
  instead of "does not belong to project".
- **PyPI project pages link files with host-relative URLs** (QA L-5):
  `/repository/<repo>/packages/…` behind the path of `baseURL`, in the HTML and PEP 691 JSON pages,
  so pip downloads from the host it used for the index and keeps sending its credentials. For PyPI
  only the path of `baseURL` matters now.
- **Go `.mod` files and the `go.mod` in module zips must parse** (QA L-22): balanced blocks, `//`
  comments only, quoted strings that end on their line, exactly one `module` directive, at most one
  well-formed `go` directive, and only directives Go 1.26 knows unless the `go` directive names a
  newer Go. Anything else is 400; the arguments of other directives are not checked.
- **A Go module zip uploaded after its `.mod` must carry the same `go.mod`** (QA L-22), byte for
  byte; a zip without `go.mod` matches only the one-line `module <path>` stub. Otherwise the zip
  gets 409. Under `writePolicy: allow` the zip's `go.mod` replaces the `.mod` instead, which needs
  the edit privilege (403 without it).
- **Maven hosted repositories check uploaded POMs** (QA N-6): a `.pom` without a classifier must be
  well-formed XML of at most 1 MiB (413 beyond) with one `<project>` root. Its `groupId` (or the
  parent's) and `artifactId`, with `${...}` references replaced from its own `<properties>`, and
  its `version` (or the parent's) must match its path; anything else gets 400 and stores nothing. A
  reference left in `groupId` or `artifactId`, such as a `${scala.binary.version}` the parent sets,
  stands for one or more characters other than `/` and `:`, and the rest must match. A version that
  holds a `${...}` reference is not compared, so a CI-friendly `${revision}` set with
  `mvn -Drevision=… deploy` is accepted without flatten-maven-plugin. As in Maven, bytes that are
  not UTF-8 in a POM that declares no other encoding are read as U+FFFD instead of refusing the POM.
- **Maven proxies fetch and cache only Maven files** (QA L-12): artifacts, signatures,
  `maven-metadata.xml`, `.meta/prefixes.txt`, `archetype-catalog.xml`, sbt plugin files in sbt's
  legacy layout (`…/sbt-assembly_2.12_1.0/2.1.1/sbt-assembly-2.1.1.jar`) and their checksums. Other
  paths, such as directories, answer 404 through proxies and groups without asking the remote; a
  `text/html` answer for a file not named `.html` is taken as not found and negative-cached, or, for
  a file already cached, as a failed check that serves the cached copy; and directory listings
  cached by older builds are no longer served; `repository.rebuild-metadata` run on the proxy
  removes them (see Added).
- **Cargo proxy and group index responses carry an `ETag`** (QA L-21) and answer a matching
  `If-None-Match` with 304, like hosted ones, so cargo stops downloading them again on every
  resolve. No Cargo index response sends `Last-Modified`.
- **A version refuses to start on a `meta.db` written by a newer version** (QA N-30): the database
  now records its schema version (SQLite `user_version`), and the error names both versions and
  points to restoring the pre-upgrade backup. Versions before this one do not check. The first
  start brings `meta.db` up to date and records the version in one transaction, so an interrupted
  start leaves it as it was and the next start upgrades it again.
- **Garbage collection of the default blob store keeps every blob any repository references** (QA
  N-30), including blobs that only a repository on a named store references, which a version
  without named stores may have written there.
- User and role ids that differ from an existing one only in case are refused with 409 `already
  exists as "<id>"`, and `admin` is a reserved role id in any case (QA N-18). Ids already stored
  are kept; a first-start import of a `config.yaml` with such ids fails.
- User names, e-mail addresses and role descriptions refuse control characters such as CR and LF, a
  user's e-mail must be one plain address, and the SMTP host refuses spaces and control characters
  even while e-mail is off (QA N-17). Values stored by older versions are only checked when they
  change.
- A password made only of spaces is refused everywhere (web UI, `hash-password`, `user
  reset-password`), and the self-service change refuses the current password as the new one (QA
  N-21).
- A role privilege on `repo:<name>` needs an existing repository (400 `unknown repository`);
  targets the stored role already has may stay. A role cannot name the same target twice (QA N-25,
  L-9).
- Deleting a repository also removes, in the same transaction, every role privilege whose target is
  exactly `repo:<name>`, so a repository created later under that name starts without them (QA
  N-25). `*`, `format:` and other repositories' targets stay, and a role left without privileges is
  kept. The server logs one warning naming the repository and the changed roles (`removed the
  privileges on a deleted repository from roles`), records a `role.update` event per role with the
  detail `removed repo:<name>`, and the web UI's delete confirmation lists those roles. Privileges
  that deletes in older versions left behind stay; the startup warning `role grants privileges on a
  repository that does not exist` names them.
- Blob store paths must be absolute: a relative path is refused instead of silently becoming
  `<dataDir>/blobstores/<name>`, and a store outside the data directory carries a `warning` in the
  API and on its page (QA N-22, N-23).
- `remote` and `remoteAuth` are refused on hosted and group repositories, and `versionPolicy` on
  groups (QA L-9). Stored definitions that have them load with those unused values dropped and a
  startup warning. The Maven group form has no version policy field, and web UI input limits match
  the server (repository, cleanup policy and blob store names 64, task names 100, LDAP timeout
  1-60 s).
- The web UI's delete buttons follow the delete privilege (`canDelete`) instead of the add
  privilege, also for Maven.
- Deletes (`npm unpublish`, Go `DELETE`, the components API) are refused with 400 in repositories
  with `writePolicy: deny`, as Maven `DELETE` is.
- Hosted npm package documents are sent with `Cache-Control: no-cache`, so npm does not offer an
  unpublished version from its cache.
- Notification e-mail carries its own `Message-ID` (random, at the From address's domain) next to
  `Date` (QA N-28).
- `docker-compose.yml` waits 60 s before it kills the container (`stop_grace_period`), so the 30 s
  request drain and the final writes finish. Give `docker run` (`--stop-timeout 60`) and Kubernetes
  (`terminationGracePeriodSeconds: 60`) the same.
- The Docker image pins its base images by digest and is cross-compiled for linux/amd64 and
  linux/arm64.
- The README's "Honest status" section no longer claims that every High and Medium QA finding is
  fixed. Known limitations are listed in the operations guide, and changes in this file.

### Fixed

- Docker proxy: a failure of the upstream token service (realm down, timeout, non-https realm) now
  answers 502 and is no longer negative-cached as `MANIFEST_UNKNOWN`/`BLOB_UNKNOWN` for
  `negativeCacheTTL`; a realm that refuses the credentials (401/403) still answers 404 as before.
- Docker: `GET /v2/<name>/tags/list?n=0` and `GET /v2/_catalog?n=0` return an empty page instead of
  dropping the connection (handler panic).
- Docker hosted: deleting a manifest no longer unlinks a layer that was uploaded or checked with
  `HEAD` within the last 24 hours, so a `docker push` that skipped layers already present cannot fail
  with `MANIFEST_BLOB_UNKNOWN` because another manifest of the image was deleted meanwhile; such
  layers are reclaimed by a later manifest delete.
- Docker groups: the owner rule now holds through nested groups: when a hosted member of a nested
  group has the image, the outer group answers that member's 404 instead of falling through to a
  proxy member that has the same name.
- Docker and Cargo groups: a remote's rate limit (429) reaches the client as 429 (`TOOMANYREQUESTS`)
  through a group instead of 502.
- The component metadata API no longer rebuilds the POM property map for every dependency: a POM with
  1000 properties and 2000 dependencies now costs ~3 MiB and ~10 ms per request instead of ~520 MiB
  and ~0.5 s. It expands `${project.groupId}`, `${project.artifactId}` and `${project.version}` (and
  the `${pom.*}` and bare `${version}` forms) in dependency coordinates, falling back to the parent's
  coordinates, no longer loses what follows an element nested deeper than 1000 levels, and parses
  PyPI core metadata with the pypi format's own RFC 822 parser, so the long description and folded
  continuation lines are not read as `Requires-Dist`, `License`, `Summary` or `Home-page`.
- S3 blob stores no longer follow HTTP redirects: a 301/302 from the endpoint (for example AWS's
  PermanentRedirect for a bucket in another region) is reported with S3's own message instead of
  being followed to another host. An object served without `Content-Length` is an error instead of
  an empty download, and the client no longer offers `Accept-Encoding: gzip`.
- Creating an S3 blob store on the same bucket and prefix as an existing store is refused however
  the endpoint is spelled (trailing slash, upper case, default port, or the AWS default left empty),
  so two stores' GCs cannot delete each other's blobs.
- Concurrent creates of users, roles or blob stores with the same (or look-alike) id end in a
  conflict for one of them instead of two rows or a raw constraint error.
- A Helm proxy of a large upstream (bitnami's `index.yaml` is ~30 MB) was OOM-killed in the default
  128 MiB container on its first `index.yaml` request and again on every upstream change: the index
  was decoded whole (~580 MiB). It is now read and rewritten one chart version at a time
  (~40 MiB for the same index); a single version larger than 2 MiB, or an index not laid out as
  `helm repo index` writes it and larger than 2 MiB, is a 502.
- A Helm proxy whose upstream has no `index.yaml` (a wrong `remote`) answered a fabricated empty
  index with 200, so `helm repo add` succeeded and `helm search repo` found nothing; it now answers
  the upstream's 404 (502 for a failure), and a group with such a member fails as for any failing
  member. A hosted repository nothing was published to still answers an empty index.
- PyPI hosted advertised PEP 658 core metadata (`data-core-metadata`) for every file, including
  files the initial release stored without reading them, whose `.metadata` then answered 404 and
  made pip abort the install. The simple index now extracts the metadata of such files when it
  first lists them and advertises only what it has; a file none can be read from is remembered and
  not advertised, and `/pypi/<project>/json` still lists its files (`info` with name and version
  only) instead of 404.
- A PyPI proxy's `/pypi/<project>/json` of a very large upstream document needed ~9x its size in
  memory (64 MiB were accepted: ~600 MiB); the cap is now 8 MiB (pypi.org's largest documents are
  single-digit MiB), 502 above it.
- npm and PyPI groups served a later member's same-named public package while an earlier hosted
  member was offline (QA N-1), PyPI groups also while it failed.
- npm groups mixed dist-tags that only a later member had, such as `beta`, into an internal package
  (QA N-11).
- npm publish accepted `3.0.0+a` next to `3.0.0`, which npm treats as the same version, so installs
  failed. New versions with build metadata are rejected with 400 (QA N-12).
- `npm unpublish` answered 405 for every caller, with a message pointing to a web UI and an admin
  route that did not exist for npm. It now deletes (see Added) (QA H-2, N-10).
- npm publish stored any attachment as the tarball: an empty file, one that was not gzip or not
  tar, one without `package.json`, or one packed for another name or version (QA L-15). The server
  now reads the stored tarball and answers 400 unless exactly one regular `package.json` of at most
  1 MiB sits in its top directory (`package/` from `npm pack`; any name is accepted) with the
  published name and version, and it reads at most 1 GiB uncompressed for all new tarballs of one
  publish document together, only after the version, name and checksum checks pass, and stops when
  the client goes away.
- npm publish accepted a new version whose manifest `name` differed from the package name; it now
  answers 400 (QA L-15).
- Scoped npm names whose scope or package part starts with `_`, such as `@acme/_internal`, were
  refused with 400 on every route, so they could not be published, nor installed from npmjs through
  a proxy or group. npm accepts them, and now so does Command Center; a scope or package part that
  starts with `.` is still refused.
- PyPI duplicate detection missed wheels that only respelled their compressed tag set (`py3.py3`)
  or build number (`01`), and a `.zip` sdist next to the `.tar.gz` of a release. They now get 400
  `File already exists` naming the existing file, a release has one sdist, and malformed wheel file
  names are a 400 (QA M-8).
- PyPI uploads ignored `blake2_256_digest`; a mismatch is now a 400 like `sha256_digest` and
  `md5_digest` (QA L-18).
- An invalid `Requires-Python` in a wheel's `METADATA` or an sdist's `PKG-INFO` was silently
  dropped; it is now a 400 like an invalid form value (QA N-9).
- Go module zips with a corrupt entry (wrong CRC-32) or forged sizes were accepted, and the 500 MiB
  uncompressed limit trusted the sizes in the headers. Every entry is now read back, and the limit
  counts the bytes really read (QA N-3).
- Go module zips with directory entries, as `zip -r` writes them (`module@version/`, `sub/`), were
  rejected with a contradictory message (QA N-13).
- A Go module zip could hold a root `LICENSE` over 16 MiB, and a `go.mod` over 16 MiB when the
  `.mod` had been uploaded first; the go command refuses both (QA N-14).
- Go module paths ending in `/v0`, `/v1`, `/v01` or `/v1.2`, which the go command rejects, were
  accepted (QA L-22).
- The `.info` of a Go version without its `.zip` answered 200 while `list` and `@latest` hid the
  version. It is now 404, and a group asks its next member (QA N-15).
- Cargo publish accepted a `.crate` whose `Cargo.toml` declares another `[package]` name or version
  than the publish metadata, or leaves either to workspace inheritance (`cargo publish` always
  resolves it). It is now a 400; the manifest is read up to 1 MiB (QA N-4).
- Cargo publish copied dependency fields into the index unchecked, and new crates could take the
  names of Windows devices (`con`, `nul`, `com1`, …) or standard library crates (`std`, `core`,
  `alloc`, `proc_macro`, `test`). Each dependency's name, `version_req`, `kind`, `target` and
  `registry` are now checked, and such new crates get 400; crates that already exist under such a
  name keep publishing (QA L-19).
- Mixed-case crate names showed in lower case in the web UI (search results and `cargo add`
  snippets), the packages API and upload events. They keep their published spelling now, while
  lookups stay case-insensitive. Crates cached by a proxy, which records no package rows, take the
  spelling from the first line of their cached index file in the web UI: at most 4 KiB is read per
  crate shown, the upstream is never asked, and a crate whose index file is not cached keeps the
  lowercase name (QA L-20).
- A Maven hosted repository accepted any content as a `.pom`, such as plain text or a POM naming
  other coordinates, while it rejected a broken `maven-metadata.xml` (QA N-6).
- Maven proxies cached upstream HTML directory listings under the directory's name, served them as
  files forever and listed them in Browse as both a file and a folder (QA L-12).
- Rebuilding `maven-metadata.xml`, which every Maven artifact upload and delete does, loaded the
  database record of every file of the `groupId:artifactId` (and of the SNAPSHOT version) at once:
  over 90 MiB for 100,000 files, which a SNAPSHOT that CI has deployed for years without a cleanup
  policy can reach, so two such uploads at once could exceed the 128 MiB container. The rebuild now
  reads one file path at a time.
- Maven uploads accepted paths that are not valid UTF-8 (only a hand-made request such as `caf%E9`
  sends one), names that JSON responses such as the web UI's listings cannot carry unchanged. They
  now get 400 `invalid path`; files stored earlier stay readable.
- `sbt publish` of an sbt plugin to a Maven hosted repository failed with 400. By default
  (`sbtPluginPublishLegacyMavenStyle`), sbt 1.9 and later also upload the plugin in sbt's legacy
  layout, named without the `_<scala>_<sbt>` suffix of the artifact directory
  (`…/sbt-foo_2.12_1.0/1.0.0/sbt-foo-1.0.0.jar`); sbt before 1.9 uploads only that layout. Hosted
  repositories now store such a file, and serve it also through groups, when its name is the
  directory name without the suffix, `-`, the version, an optional classifier and an extension. A
  legacy `.pom` must name that shorter `artifactId`. These files are not versions of the
  `groupId:artifactId`, so `maven-metadata.xml` lists only the versions that have Maven-layout
  files. The component search, cleanup and the components API count them, including the ones
  proxies have cached, as files of the plugin version's component, so deleting the component,
  in the web UI or through the API, deletes them too (sbt falls back to them when the
  Maven-layout files are gone).
- Clients that sent headers and then stalled their bodies, even without credentials, could fill the
  128 MiB container with idle connections (QA N-5).
- A body that stalled past the idle timeout answered 500 and logged an ERROR (QA N-8).
- A group whose members were all offline answered 404, which clients such as Maven cache (QA N-27).
- Uploading a GA `maven-metadata.xml` could add versions without artifacts, a `<release>` or
  another artifact's IDs, and so steer version ranges such as `[1.0,)` (QA L-11).
- Deleting a Maven artifact or component (also by a cleanup policy) and
  `repository.rebuild-metadata` dropped the `<plugins>` of a `maven-metadata.xml` that a GA shares
  with a plugin group (the plugins of groupId `org.example` and GA `org:example` both live in
  `org/example/`), so `mvn <prefix>:<goal>` no longer found those plugins. The plugins now stay,
  also when the GA's last version is deleted.
- `repository.rebuild-metadata` kept the versions of a GA document whose GA has no artifacts when
  the document named no `groupId`/`artifactId` or another GA, also held `<plugins>`, or sat inside
  another GA's directory (`org/example/app/` under GA `org:example`). Those versions now go too, so
  after the upgrade run no document an older build accepted adds versions to version-range,
  `LATEST` or `RELEASE` resolution, also through groups.
- `baseURL` accepted user info, a query or a fragment, so a credential in it reached every client in
  download URLs, and the config error repeated the value (QA N-24).
- A placeholder `passwordHash` counted as a password: the last administrator who could really sign
  in could be deleted, disabled or demoted, and nothing said that the placeholder user could never
  sign in (QA L-2).
- The Maven `settings.xml` the web UI shows for proxy and group repositories had no profile that
  enables snapshots for `central`, so SNAPSHOT dependencies failed to resolve. The snippet and the
  guide now include it (QA M-17).
- `user reset-password` next to a running server had no effect until a restart, and the user's
  sessions survived (QA N-2).
- A proxy download whose remote stalled mid-body held one of the 32 fetch slots for up to 30
  minutes.
- Expired negative-cache rows were never deleted. They are now pruned at start and then daily.
- Temp files of writes cut off by SIGKILL, OOM or a stop timeout stayed in each blob store's `tmp/`.
  Files untouched for an hour are now removed at start and by every compact run.
- The `blobstore.compact` task reported 0 bytes however many blobs it removed (`bytes` of
  `POST /-/api/gc`, the task's `lastBytes`). It now reports the bytes the removed blobs held, and
  its run message and log say so: `removed 3 blobs (1234 bytes)`.
- Concurrent `maven-metadata.xml` uploads of up to 10 MiB each could exhaust memory.
- LDAP: the 10 s back-off after a failed re-check did not hold when the directory hung, because it
  ran from the start of the attempt; it now runs from its end. A client that disconnects no longer
  starts it, and a request waiting behind another's re-check of the same user ends when its client
  disconnects.
- LDAP: when a sign-in's client went away, or the connection test reached its 30 s limit, between
  two directory operations, the next operation still ran for up to `timeoutSeconds` (at most 60 s)
  and held one of the directory slots. It now stops at once.
- `commandcenter hash-password` accepted passwords that the web UI and `user reset-password`
  refuse. It now applies the same rules (at least 8 characters, at most 72 bytes).
- LDAP users saw none of their own API tokens on the token page. `/-/api/me` now returns `owner`
  (`ldap:<id>` for them), which the page matches.
- The user list merged an LDAP user into the local user with the same id, so the local user showed
  the directory user's roles. They are now separate rows, an LDAP user is merged only into its
  role-override record, and an LDAP user's account page shows the owner key `ldap:<id>` (QA N-19).
- Deleting the disabled role-override record of an LDAP user let that user sign in again. The delete
  is now refused with 409 until the record is set active (QA N-20).
- `scripts/third-party-licenses.sh` wrote a `THIRD_PARTY_LICENSES.txt` without any module licenses,
  and reported success, wherever root in its container does not own the checkout (GitHub runners,
  Linux with rootful Docker). It now works there, fails when `go list` fails, and runs in the
  Dockerfile's pinned golang image instead of the floating `golang:1.26`.

### Security

- Server-side request forgery: an upstream redirect or a file URL in an upstream index could lead a
  proxy repository to internal addresses, such as cloud metadata at `169.254.169.254`. See the
  egress policy under Changed.
- Proxy `remoteAuth` credentials followed a redirect from the remote to the same host name on
  another port or scheme, or to a subdomain, so a remote redirecting from `https` to `http` sent
  them in clear text. Redirects now keep them only on the remote's own scheme, host and port (an
  omitted port counts as the default), or on a same-host move from `http` on port 80 to `https` on
  port 443; other redirects are still followed, without credentials.
- Dependency confusion: npm and PyPI groups could serve a same-named public package in place of an
  internal one (QA N-1, N-11).
- Denial of service: stalled or slowly trickled request bodies, even without credentials (QA N-5),
  and unbounded growth of the proxy negative cache in `meta.db` through requests for missing paths.
- Denial of service: with Go's default 1 MiB header limit, a connection still sending its headers
  could use about 1.5 MiB, so a few dozen such connections could exhaust the 128 MiB container.
  Headers are now limited to 16 KiB.
- Cross-site request forgery: a page on another site could make a browser send writes, such as
  uploads, with Basic credentials the browser had cached for this server (see Changed).
- Repository names could be probed: a hidden repository answered 401 or 403 where a missing one
  answered 404, npm `ping` and `audit` answered without read access, and npm and Cargo denials used
  their own JSON body (see Changed). Two exceptions remain, listed under "읽기 권한" in the
  operations guide.
- Session cookies: the server read the first cookie of its name, which another host under the same
  parent domain can plant ahead of the real one, so with an account of its own that host could
  sign a victim's browser in as itself. At the 1000-session cap, each account could also end up to
  20 other users' sessions just by signing in repeatedly (see Changed).
- A user allowed to deploy to a Maven hosted repository could steer version-range resolution with
  an uploaded `maven-metadata.xml` (QA L-11).
- A credential in `baseURL` was sent to every client (QA N-24).
- The privileges a role had on a deleted repository applied again to a repository created later
  under the same name (QA N-25, see Changed).
- A password reset with `user reset-password` did not reach a running server, so the old password
  and the user's sessions kept working until a restart (QA N-2). Response times no longer reveal
  accounts whose stored hash is not a bcrypt hash.
- Password guessing: failed sign-ins were not limited (QA L-1). After 5 failed password checks of
  one login name with no success in between (Basic auth, web UI login, `npm login`, the current
  password of a password change; local and LDAP), the name is now refused with 429 and
  `Retry-After` for 1 minute after its last failure, doubling per further failure up to 15 minutes;
  a success or an hour without failures forgets them. Names are counted case-insensitively, and a
  name that is not printable ASCII, or has leading, trailing or repeated spaces, fails like a wrong
  password, unchecked and uncounted, since a directory would match such spellings to the same
  account. An address with 20 failures in 15 minutes gets one failed attempt per name. Checks of one
  name run one at a time, tokens and existing sessions are not affected, and a revoked token sent as
  a Basic password is not counted.
- A PyPI deployer could publish a text file or another project's wheel as a release, which broke
  `pip install` for that name, or shadow a release file by respelling its wheel tags or adding a
  second sdist (QA M-8, M-9).
- Denial of service: a crafted zip uploaded as a PyPI wheel or `.zip` sdist could make the server
  allocate far more memory than the zip's size. Go's `archive/zip` reader keeps reading central
  directory headers past the entry count and directory size the archive declares, and compares the
  count only modulo 65536, so a 28 MiB zip64 file that declared one entry made it build 655,361
  entries, and one such upload grew the heap by about 137 MiB, more than the default 128 MiB
  container. Every header is now counted before the zip is opened: a wheel or zip sdist with over
  10,000 entries or 2 MiB of central directory is refused with 400 whatever it declares, and Go
  module zips get the same count against their 50,000-entry and 4 MiB limits.
- Denial of service: Go module uploads were checked with no limit on how many run at once, and
  checking a zip at the 50,000-entry limit takes about 20 MiB of memory, so six parallel uploads of
  8 MB zips grew the heap by about 126 MiB. At most two uploads (`.mod`, `.zip` or `.info`) are now
  checked at once; the others wait with their body already stored.

[Unreleased]: https://github.com/sungjinseo/commandcenter/compare/v1.0.0...HEAD
[1.0.0]: https://github.com/sungjinseo/commandcenter/compare/v0.8.0...v1.0.0
[0.8.0]: https://github.com/sungjinseo/commandcenter/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/sungjinseo/commandcenter/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/sungjinseo/commandcenter/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/sungjinseo/commandcenter/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/sungjinseo/commandcenter/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/sungjinseo/commandcenter/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/sungjinseo/commandcenter/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/sungjinseo/commandcenter/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/sungjinseo/commandcenter/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/sungjinseo/commandcenter/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/sungjinseo/commandcenter/compare/cc41abc35f8ba99d6911d0a8e947767dc79d67b9...v0.1.0
