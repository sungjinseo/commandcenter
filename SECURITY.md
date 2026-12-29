# Security Policy

Command Center stores and serves software packages for other machines to install. Treat every
uploaded file, package name, version string, archive, metadata document, proxied response and
LDAP or SMTP reply as potentially malicious.

The [threat model](docs/security/threat-model.md) (Korean) describes the trust boundaries, what
defends each of them, and what is out of scope.

## Reporting a vulnerability

Please give the maintainers a reasonable chance to investigate and ship a fix before you publish
exploitable details, proof-of-concept code or weaponized files.

Report it through GitHub's private vulnerability reporting: the repository's **Security** tab,
[Report a vulnerability](https://github.com/sungjinseo/commandcenter/security/advisories/new). It is
the only channel for security reports. Do not put a working exploit, a secret, a sensitive log or a
malicious attachment in a public issue.

We answer reports and ship fixes as soon as we can, without a guaranteed response time.

## How vulnerabilities are published

Vulnerabilities in Command Center are published as
[GitHub Security Advisories](https://github.com/sungjinseo/commandcenter/security/advisories) of this
repository, with the affected versions, the fixed version and any workaround. The fix is also listed
in the [CHANGELOG](CHANGELOG.md).

## What to include

- the Command Center version: the output of `commandcenter version`, for example
  `docker compose exec commandcenter commandcenter version`, `docker run --rm <image> version` or
  `kubectl exec <pod> -- commandcenter version` (signed-in users also see it in the web UI's
  sidebar). A local build prints `dev`; then give the commit you built from
  (`git rev-parse --short HEAD`);
- how you run it (Docker image, compose file, flags);
- the affected format or component (Maven, npm, PyPI, Go, Cargo, web UI, auth, LDAP, SMTP, blob
  store, tasks);
- the security impact and the access an attacker needs (anonymous, signed-in user, token, admin);
- exact reproduction steps, expected and actual behaviour;
- logs or resource measurements when relevant, with credentials, tokens, hostnames and private
  package contents removed.

## Malicious test files

Do not attach a potentially harmful package or archive to a public issue. First describe its
format, size, hash, observed effect and the command that reproduces it, and arrange a private
transfer with a maintainer. A fixed defect gets a permanent regression test with a minimal,
redistributable sample whenever that is safe.

## Scope

- package uploads and parsing for every format: archives (zip, zip64, tar, gzip), metadata
  documents, version strings and file names; decompression bombs, oversized declarations,
  path traversal and resource exhaustion in the 128 MiB container;
- proxy and group behaviour: upstream responses, caching, loops, and dependency confusion between
  hosted and proxied packages;
- authentication and authorization: passwords, sessions, API tokens, roles and privileges, realm
  order, LDAP login and group mapping, lockout protection;
- the web UI and its JSON API: CSRF, XSS, access to other users' data;
- secrets: stored passwords, LDAP bind and SMTP passwords, tokens; anything that leaks them into
  responses, logs or events;
- the container image, dependencies and build scripts.

General bugs without a security impact belong in the normal issue tracker.

## Supported versions

| Version | Security fixes | End of support |
| --- | --- | --- |
| 1.0.x | Yes, in the latest release | The day the next minor version (1.1.0) is released |
| 0.8.x and older | No: upgrade to the latest release | 0.8.x ended 2026-12-29, when 1.0.0 was released; 0.7.x ended 2026-12-28; 0.6.x ended 2026-12-24; 0.4.x and older ended earlier |

0.5.0 and 0.5.1 were tagged but never published.

Security fixes go to the latest release only: support for a minor version ends the day the next one
is released. There are no other editions to
patch: Command Center has only the Human Edition. No Pro tier gets its fixes first.
