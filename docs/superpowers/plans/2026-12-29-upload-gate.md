# 업로드 방화벽 구현 계획

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** hosted 저장소 업로드에 이름 공간 규칙, OSV 검사, 공식 배포본 체크섬 대조를 걸고, 폐쇄망에서는 CLI로 만든 체크섬 묶음을 들여와 대조합니다.

**Architecture:** 판정은 `internal/vuln`의 새 파일 `gate.go`가 합니다(`Service.Admit`). 공식 체크섬을 얻는 코드는 새 패키지 `internal/upstream`에 두고, 서버(proxy 원격 대조)와 CLI(`checksum-bundle`)가 함께 씁니다. 판정과 들여온 체크섬은 DB의 새 표 두 개에 저장하고, 포맷의 hosted 업로드 처리기는 blob을 쓴 직후·메타데이터 트랜잭션 전에 `repo.Store.Admit`을 부릅니다. 다운로드는 지금의 `Store.Firewall` 훅을 hosted까지 넓힙니다.

**Tech Stack:** Go(`go.mod` 버전), PostgreSQL(meta), 표준 라이브러리만(새 의존성 없음).

**Spec:** `docs/superpowers/specs/2026-12-29-upload-gate-design.md`

## Global Constraints

- 새 외부 의존성을 넣지 않습니다.
- hosted `firewall`과 `namespaces`는 `config.FirewallFormats`(npm, pypi, maven, go, cargo, nuget, rubygems, composer, conan, r)에만 허용합니다. 그 밖은 400.
- `verify`는 maven, npm, pypi만. `verify`와 `namespaces`는 함께 쓸 수 없습니다(400).
- `verifyAgainst`는 같은 포맷의 proxy 저장소 이름이어야 합니다(400).
- `mode`: `enforce`(기본) | `audit`. proxy에도 적용됩니다.
- 판정 상태 문자열: `passed`, `pending`, `rejected`, `released`, `audit`. 이유 문자열: `vulnerability`, `namespace`, `checksum-mismatch`, `not-upstream`, `no-evidence`.
- 원격 대조 시간 제한 15초.
- 거부는 403이고 본문(일반 텍스트)에 이유를 담습니다. 거부된 업로드는 메타데이터를 저장하지 않습니다(쓴 blob은 `gc`가 회수).
- `pending` 업로드는 포맷의 원래 성공 응답을 주고, 응답 헤더 `X-Commandcenter-Firewall: pending`을 붙입니다.
- hosted 다운로드에서 `pending`·`rejected`는 403. 판정 조회가 실패하면 막습니다(fail closed). OSV 판정의 fail open은 지금 그대로.
- 관리자 해제는 그 파일의 sha256만 승인합니다(`released`). allowList를 바꾸지 않습니다. 취약점 이유는 기존 allowList 해제를 씁니다.
- 체크섬 묶음: JSON Lines(gzip 허용, 첫 줄 헤더). 들여오기는 admin만, 크기 제한은 `maxImportMiB`와 `maxUploadMiB` 중 작은 값.
- 같은 `(format, path)`가 다른 체크섬으로 다시 들어오면 덮어쓰지 않고 그 줄을 거부해 결과에 셉니다.
- 스키마 버전 10 → 11. 새 표 `upload_verdicts`, `upstream_checksums`. hosted 저장소에 `firewall.enabled: true`가 처음 저장될 때 compat를 11로 올립니다(`raiseCompat`, 이전 빌드는 검증 대기 파일을 내주기 때문).
- 문서와 사용자 대면 문구는 한국어(운영 가이드, 사용자 매뉴얼, i18n의 ko). 영어 i18n 키도 함께 넣습니다.
- 각 태스크 끝에 `go vet ./...`와 그 태스크 패키지의 `go test`가 통과해야 합니다.

## Review Focus

1. Maven 한 버전을 `mvn deploy`처럼 pom → jar → sources 순서로 따로 올릴 때, 파일마다 판정이 따로 저장되고 하나가 거부돼도 나머지 판정이 바뀌지 않아야 합니다. (Task 5 테스트)
2. 같은 경로에 내용이 다른 파일을 다시 올리면(`writePolicy: ALLOW`) 이전 `released`·`passed` 판정이 새 sha256에 이어지지 않고 다시 판정돼야 합니다. (Task 4 테스트)
3. group을 거쳐 내려받을 때도 hosted 멤버의 `pending` 파일은 403이어야 하고, 다른 멤버로 넘어가 같은 경로를 내주지 않아야 합니다. (Task 7 테스트)
4. 묶음의 좌표·경로에 `..`, 절대 경로, 빈 체크섬, 대문자 hex가 섞여도 들여오기가 안전하게 거부·정규화해야 합니다(hex는 소문자로). (Task 8 테스트)
5. `verifyAgainst` proxy가 `blocked`·offline이거나 원격이 5xx·시간 초과면 `not-upstream`이 아니라 `pending`(`no-evidence`)이어야 합니다. 404·410만 `not-upstream`입니다. (Task 3·4 테스트)

---

### Task 1: 설정 — hosted 방화벽 필드와 검증

**Files:**
- Modify: `internal/config/config.go` (`Firewall` 구조체, `validateFirewall`)
- Modify: `internal/repo/registry.go` (`cloneDef`의 Firewall 복사: 새 슬라이스 필드 포함)
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `config.Firewall`에 필드 추가: `Mode string \`yaml:"mode,omitempty" json:"mode,omitempty"\``, `Verify bool \`yaml:"verify,omitempty" json:"verify,omitempty"\``, `VerifyAgainst string \`yaml:"verifyAgainst,omitempty" json:"verifyAgainst,omitempty"\``, `Namespaces []string \`yaml:"namespaces,omitempty" json:"namespaces,omitempty"\``.
  - `func (f *Firewall) Audit() bool` — `Mode == "audit"`.
  - `var VerifyFormats = map[string]bool{"maven": true, "npm": true, "pypi": true}`.
  - `validateFirewall(r Repository)`는 hosted를 허용하고, `verifyAgainst`가 가리키는 proxy의 존재·포맷 확인은 전체 설정 검증(저장소 목록을 아는 곳)에서 합니다.

- [ ] **Step 1: 실패하는 테스트** `TestValidateHostedFirewall`(표 테스트):
  - hosted maven `{enabled, verify, verifyAgainst: "central"}` + proxy maven `central` → 오류 없음
  - hosted maven `{verify, namespaces: ["^a"]}` → 오류에 `"verify"`와 `"namespaces"`
  - hosted raw `{enabled}` → 오류에 `"no vulnerability data"`
  - hosted go `{verify}` → 오류에 `"verify"` (`VerifyFormats` 밖)
  - hosted maven `{verifyAgainst: "npm-proxy"}`(npm proxy) → 오류에 `"verifyAgainst"`
  - hosted maven `{verifyAgainst: "maven-hosted2"}`(hosted) → 오류
  - `{mode: "block"}` → 오류에 `"mode"`
  - `{namespaces: ["("]}` → 정규식 오류
  - group `{enabled}` → 오류(지금처럼)
  - `namespaces` 1000개 초과, 항목 512자 초과 → 오류(`MaxFirewallAllowList`, `MaxFirewallEntryLen` 재사용)
- [ ] **Step 2:** `go test ./internal/config/ -run TestValidateHostedFirewall` → FAIL
- [ ] **Step 3:** 필드·검증 구현. proxy 전용이던 오류 문구는 `"firewall is only valid for proxy and hosted repositories"`로 바꿉니다. `registry.go`의 Firewall 복사에서 `Namespaces`도 새 슬라이스로 복사합니다.
- [ ] **Step 4:** `go test ./internal/config/ ./internal/repo/` → PASS
- [ ] **Step 5:** 커밋 `config: hosted repositories take a firewall (verify, verifyAgainst, namespaces, mode)`

### Task 2: meta — 판정·체크섬 표

**Files:**
- Modify: `internal/meta/dialect.go` (schema에 두 표), `internal/meta/meta.go` (`schemaVersion = 11`과 이력 주석 한 줄), `internal/meta/repositories.go:366` (저장소 삭제·이름 변경 때 `upload_verdicts`도 정리)
- Create: `internal/meta/uploadgate.go`
- Test: `internal/meta/uploadgate_test.go`

**Interfaces:**
- Produces:
```go
type UploadVerdict struct {
	Repo, Path, SHA256, Coordinate, Version string
	State, Reason, Detail, UploadedBy      string
	Created, Updated                       time.Time
}
func (d *DB) PutVerdict(ctx context.Context, v UploadVerdict) error            // (repo,path) upsert
func (d *DB) Verdict(ctx context.Context, repo, path string) (UploadVerdict, error) // 없으면 ErrNotFound
func (d *DB) DeleteVerdict(ctx context.Context, repo, path string) error
func (d *DB) ListVerdicts(ctx context.Context, repo, state string, limit int) ([]UploadVerdict, error) // 빈 값은 전체, created 내림차순
func (d *DB) PendingVerdicts(ctx context.Context, format string, limit int) ([]UploadVerdict, error)  // state=pending, 저장소 포맷으로 거름

type UpstreamChecksum struct {
	Format, Path, SHA1, SHA256, SHA512, Coordinate, Version, Bundle string
	Imported time.Time
}
// PutUpstreamChecksums inserts rows; a row whose (format,path) exists with
// another non-empty checksum is not written and is returned in conflicts.
func (d *DB) PutUpstreamChecksums(ctx context.Context, rows []UpstreamChecksum) (added, same int, conflicts []string, err error)
func (d *DB) UpstreamChecksum(ctx context.Context, format, path string) (UpstreamChecksum, error) // 없으면 ErrNotFound
func (d *DB) RaiseCompatForUploadGate(ctx context.Context) error // raiseCompat(11)
```
- 표: `upload_verdicts(... PRIMARY KEY(repo, path))`, `upstream_checksums(... PRIMARY KEY(format, path))`. 컬럼은 위 필드, 시각은 기존 표처럼 BIGINT ms, 텍스트는 `COLLATE "C"`.

- [ ] **Step 1: 실패하는 테스트**(기존 meta 테스트처럼 실제 DB 사용):
  - `TestVerdictUpsert`: Put → Verdict 같은 값, 다시 Put(state 변경) → 한 행, `Updated` 갱신, `Created` 유지
  - `TestVerdictsDroppedWithRepository`: 저장소 삭제 뒤 `Verdict` → `ErrNotFound`
  - `TestUpstreamChecksumConflicts`: 같은 행 두 번 → `same=1`; 같은 path 다른 sha256 → `conflicts=["<path>"]`, 저장 값은 처음 것
  - `TestPendingVerdictsByFormat`: maven·npm 저장소에 pending 하나씩 → `PendingVerdicts("npm")`은 npm 것만
- [ ] **Step 2:** `go test ./internal/meta/ -run 'Verdict|UpstreamChecksum'` → FAIL
- [ ] **Step 3:** 구현
- [ ] **Step 4:** `go test ./internal/meta/` → PASS
- [ ] **Step 5:** 커밋 `meta: upload_verdicts and upstream_checksums (schema 11)`

### Task 3: upstream — 공식 체크섬 얻기

**Files:**
- Create: `internal/upstream/upstream.go`, `internal/upstream/maven.go`, `internal/upstream/npm.go`, `internal/upstream/pypi.go`
- Test: `internal/upstream/upstream_test.go` (httptest 서버)

**Interfaces:**
- Produces:
```go
package upstream
type Checksums struct{ SHA1, SHA256, SHA512 string } // 소문자 hex, 없는 것은 빈 값
var (
	ErrNotUpstream = errors.New("not in the official repository") // 원격 404·410, 또는 문서에 그 버전·파일 없음
	ErrUnavailable = errors.New("official repository unavailable") // 연결 실패, 시간 초과, 5xx, 해석 실패
)
// Getter does one GET; the server passes proxy.Fetcher.Request bound to the
// verifyAgainst proxy, the CLI passes an http.Client.
type Getter func(ctx context.Context, url string) (*http.Response, error)
// Lookup returns the official checksums of the file at path (the hosted
// layout of format) from the repository at base.
func Lookup(ctx context.Context, get Getter, format, base, path string) (Checksums, error)
// Matches reports whether sums agrees with every checksum c has (at least one).
func (c Checksums) Matches(sha1, sha256, sha512 string) bool
```
- maven: `GET base/path.sha1`, 본문 첫 토큰(40 hex). pom·jar 등 모든 파일 같은 방식.
- npm: path `<name>/-/<file>.tgz`(TarballKey 레이아웃) → `GET base/<name>`(스코프는 `@scope%2fname`), `versions[*].dist.tarball`의 파일 이름이 같은 버전의 `dist.integrity`(`sha512-<base64>` → hex) 또는 `dist.shasum`.
- pypi: path의 파일 이름에서 프로젝트 이름을 정규화(PEP 503) → `GET base/simple/<project>/`, 같은 파일 이름 링크의 `#sha256=`.
- 응답 본문 읽기는 16 MiB로 제한합니다. 넘으면 `ErrUnavailable`.

- [ ] **Step 1: 실패하는 테스트**
  - `TestMavenSha1`: `.sha1` 본문 `"abc…40hex  x.jar\n"` → `SHA1` 그 값; 404 → `ErrNotUpstream`; 503 → `ErrUnavailable`; 410 → `ErrNotUpstream`
  - `TestNpmIntegrity`: packument에 `1.0.0`의 integrity → SHA512 hex; 문서에 없는 버전 → `ErrNotUpstream`; 스코프 패키지 요청 경로가 `@s%2fp`
  - `TestPypiSimpleHash`: 링크 `demo-1.0-py3-none-any.whl#sha256=<hex>` → SHA256; 파일 없음 → `ErrNotUpstream`; 프로젝트 `Demo_Pkg` → 요청 경로 `simple/demo-pkg/`
  - `TestLookupTimeout`: 응답이 멈춘 서버, ctx 100ms → `ErrUnavailable`
  - `TestMatches`: 대문자 입력도 맞춤, 공통 체크섬이 하나도 없으면 false
- [ ] **Step 2:** `go test ./internal/upstream/` → FAIL
- [ ] **Step 3:** 구현
- [ ] **Step 4:** `go test ./internal/upstream/` → PASS
- [ ] **Step 5:** 커밋 `upstream: official checksums of Maven, npm and PyPI files`

### Task 4: 판정 — `vuln.Service.Admit`

**Files:**
- Create: `internal/vuln/gate.go`
- Modify: `internal/vuln/service.go` (Service에 `Upstream func(ctx, rp *repo.Repository) upstream.Getter` 필드, proxy 캐시 조회용 `Store *repo.Store`가 없으면 추가)
- Test: `internal/vuln/gate_test.go`

**Interfaces:**
- Consumes: Task 1 필드, Task 2 DB 메서드, Task 3 `upstream.Lookup`/`Matches`, 기존 `component.DeriveAsset`, `FromComponent`, `Blocking`, `allowListed`, `s.Lookup`.
- Produces:
```go
type Verdict struct{ State, Reason, Detail string }
// Admit judges a file a client publishes to hosted repository rp, whose
// blob has sums, records the verdict and returns it. err is a *repo.Error
// 403 for a refusal in enforce mode; pending and audit return nil err.
func (s *Service) Admit(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (Verdict, error)
// Reverify re-judges pending verdicts of format (all formats if empty) and returns how many passed and were rejected.
func (s *Service) Reverify(ctx context.Context, format string) (passed, rejected int, err error)
```
- 순서는 spec "올릴 때": namespace → OSV → verify(묶음 → proxy 캐시 → 원격). `firewall` 꺼짐·hosted 아님 → `Verdict{}`·nil, 기록 없음. 좌표를 못 얻는 파일(Maven 체크섬·metadata 파일 등) → 판정 없음.
- 같은 (repo,path)의 기존 판정이 `released`이고 sha256이 같으면 그대로 `released`. sha256이 다르면 새로 판정.
- proxy 캐시: `verifyAgainst` 저장소에 같은 path의 asset이 있으면 그 SHA1/SHA256/SHA512로 비교.
- 이벤트: 처음 `rejected`나 거부 → `firewall.blocked`(detail에 이유), `pending`→`passed`는 `firewall.verified`.

- [ ] **Step 1: 실패하는 테스트**(가짜 Getter, 실제 DB):
  - `TestAdmitNamespace`: namespaces `^com\.example\.` + `com.other:x@1` → 403, 판정 `rejected/namespace`; `com.example:x@1` → `passed`
  - `TestAdmitMalicious`: 로컬 OSV에 MAL 권고 → 403 `vulnerability`
  - `TestAdmitVerifyBundle`: 묶음에 같은 sha1 → `passed`; 다른 sha1 → 403 `checksum-mismatch`
  - `TestAdmitVerifyProxyCache`: 묶음 없음, proxy에 같은 path asset 같은 sha1 → `passed`(Getter 호출 0회)
  - `TestAdmitVerifyRemote`: Getter 404 → 403 `not-upstream`; Getter `ErrUnavailable` → nil err, `pending/no-evidence`
  - `TestAdmitVerifyNoProxy`: `verifyAgainst` 없음·묶음 없음 → `pending`
  - `TestAdmitAudit`: mode audit + 다른 sha1 → nil err, 판정 `audit/checksum-mismatch`
  - `TestAdmitReleasedSameHash`: `released` 행 + 같은 sha256 → `released`; 다른 sha256 → 새 판정
  - `TestReverify`: pending 두 개, 묶음에 하나는 같고 하나는 다름 → `(1, 1)`, 상태 `passed`·`rejected`
  - `TestAdmitBlockedProxy`(Review Focus 5): Getter가 `proxy.ErrRemote` → `pending`
- [ ] **Step 2:** `go test ./internal/vuln/ -run 'Admit|Reverify'` → FAIL
- [ ] **Step 3:** 구현. Getter가 돌려준 `proxy.ErrRemote`는 `ErrUnavailable`로 다룹니다.
- [ ] **Step 4:** `go test ./internal/vuln/` → PASS
- [ ] **Step 5:** 커밋 `vuln: Admit judges hosted uploads (namespaces, OSV, official checksums)`

### Task 5: Maven·npm·PyPI 업로드에 연결

**Files:**
- Modify: `internal/repo/store.go` (`Store.Admit` 훅 필드), `internal/app/app.go:752` 근처(연결과 `Upstream` 설정: `verifyAgainst` proxy의 `Fetcher.Request`를 15초 제한으로 감싼 Getter)
- Modify: `internal/format/maven/handler.go:318` 근처, `internal/format/npm/hosted.go:55,196` 근처, `internal/format/pypi/upload.go:94` 근처
- Modify: `internal/nexusapi/upload.go:525` (verify 저장소에서 `generate-pom` → 400 `"this repository verifies uploads against the official repository: upload the official POM"`)
- Test: 각 포맷 패키지의 `*_test.go`, `internal/nexusapi/upload_test.go`

**Interfaces:**
- Produces: `repo.Store`에 `Admit func(ctx context.Context, rp *Repository, path string, sums blob.Sums) (state string, err error)`. nil이면 아무것도 하지 않습니다. 처리기는 blob을 쓴 직후, 메타데이터 저장 전에 부르고, err면 그대로 돌려주고(403), `state == "pending"`이면 응답 헤더 `X-Commandcenter-Firewall: pending`을 붙입니다.

- [ ] **Step 1: 실패하는 테스트**
  - maven `TestDeployVerifiedRepo`: 가짜 원격(.sha1) + `mvn deploy` 순서(pom, jar, sources; sources는 원격에 없음) → pom·jar 201, sources 403 `not-upstream`, `Verdict(pom)`은 `passed` 그대로(Review Focus 1)
  - maven `TestDeployPendingHeader`: 원격 503 → 201 + 헤더 `pending`, 판정 `pending`
  - npm `TestPublishChecksumMismatch`: integrity 다름 → 403, 패키지 문서에 버전 없음
  - pypi `TestUploadNamespace`: 사내 저장소 `namespaces: ["^acme-"]` + `requests` 업로드 → 403 `namespace`
  - nexusapi `TestGeneratePomRefusedOnVerify` → 400과 위 문구
- [ ] **Step 2:** 해당 테스트 실행 → FAIL
- [ ] **Step 3:** 구현
- [ ] **Step 4:** `go test ./internal/format/maven/ ./internal/format/npm/ ./internal/format/pypi/ ./internal/nexusapi/ ./internal/app/` → PASS
- [ ] **Step 5:** 커밋 `formats: Maven, npm and PyPI hosted uploads pass the upload firewall`

### Task 6: 나머지 OSV 포맷 업로드에 연결

**Files:**
- Modify: go, cargo, nuget, rubygems, composer, conan, r의 hosted 업로드 처리기(blob을 쓴 직후 지점; `grep -n "WriteBlob\|PublishedAsset" internal/format/<f>/*.go`로 찾음)
- Test: 각 포맷 패키지의 `*_test.go`

**Interfaces:**
- Consumes: Task 5의 `Store.Admit`.

- [ ] **Step 1: 실패하는 테스트** 포맷마다 `TestUploadFirewallNamespace`: hosted `namespaces`에 맞지 않는 이름 업로드 → 403, 그 패키지가 색인·목록에 없음; 맞는 이름 → 성공
- [ ] **Step 2:** 실행 → FAIL
- [ ] **Step 3:** 구현(각 처리기에 Task 5와 같은 호출 한 줄과 오류 처리)
- [ ] **Step 4:** `go test ./internal/format/...` → PASS
- [ ] **Step 5:** 커밋 `formats: the other OSV formats' hosted uploads pass the upload firewall`

### Task 7: 다운로드 — hosted 판정 적용과 proxy audit 모드

**Files:**
- Modify: `internal/vuln/service.go:759` (`Firewall`)
- Test: `internal/vuln/gate_test.go`, `internal/format/maven/*_test.go`(group 경유)

**Interfaces:**
- `Firewall(ctx, repoName, path)`:
  - hosted + firewall 켜짐: `DB.Verdict` → `pending`이면 403 `"pending verification against the official repository"`, `rejected`이면 403 + 이유. `ErrNotFound`는 통과, 그 밖의 DB 오류는 503(fail closed). 이어서 OSV 판정은 proxy와 같게(나중에 알려진 취약점).
  - proxy + `mode: audit`: 지금 막는 경우에 격리 목록 기록과 이벤트만 하고 nil.

- [ ] **Step 1: 실패하는 테스트**
  - `TestFirewallHostedPending` → 403 본문에 `pending verification`
  - `TestFirewallHostedDBError`(닫힌 DB) → 503
  - `TestFirewallProxyAudit` → nil, 격리 목록에 행 하나
  - maven `TestGroupDoesNotServePendingMember`(Review Focus 3): group[hosted(pending 파일), proxy(같은 경로 있음)] → 403, proxy로 넘어가지 않음
- [ ] **Step 2:** 실행 → FAIL
- [ ] **Step 3:** 구현. group이 403 멤버 응답을 다음 멤버로 넘기지 않는지 확인하고, 넘긴다면 방화벽 오류를 구분해 멈추게 합니다.
- [ ] **Step 4:** `go test ./internal/vuln/ ./internal/format/maven/ ./internal/repo/` → PASS
- [ ] **Step 5:** 커밋 `vuln: hosted downloads honour upload verdicts; proxy audit mode`

### Task 8: 체크섬 묶음 들여오기와 다시 대조

**Files:**
- Create: `internal/upstream/bundle.go` (묶음 읽기·쓰기, CLI와 공유)
- Modify: `internal/ui/vulnerability.go` (라우트), `internal/ui/openapi.go`, `internal/tasks/vulnerability.go`(`TypeFirewallVerifyPending = "firewall.verify-pending"`, 기본 일정 매시간), `internal/tasks/types.go`
- Test: `internal/upstream/bundle_test.go`, `internal/ui/vulnerability_test.go`, `internal/tasks/*_test.go`

**Interfaces:**
- Produces:
```go
type BundleHeader struct{ Version int; Created time.Time; Remote, Tool string } // Version = 1
type BundleEntry struct{ Format, Path, Coordinate, Version, SHA1, SHA256, SHA512 string }
func WriteBundle(w io.Writer, h BundleHeader, entries []BundleEntry) error
// ReadBundle reads JSON Lines (gzip detected by magic bytes); it lowercases
// hex and rejects entries with an unknown format, a path with "..", a
// leading "/", a backslash or NUL, or no checksum (counted in bad).
func ReadBundle(r io.Reader, fn func(BundleEntry) error) (h BundleHeader, bad int, err error)
```
- API: `POST /-/api/firewall/checksums/import`(admin) → `{"added","same","conflicts":[...],"bad","reverified":{"passed","rejected"}}`. 활동 이벤트 `firewall.checksums.import`.

- [ ] **Step 1: 실패하는 테스트**
  - `TestBundleRoundTrip`(gzip·평문 둘 다)
  - `TestReadBundleRejects`(Review Focus 4): `../x`, `/abs`, `a\\b`, 체크섬 없음, 모르는 format → `bad=5`; `ABCDEF…` → 소문자로
  - `TestImportChecksumsAdminOnly`: 일반 사용자 403, admin 200과 위 JSON
  - `TestImportReverifies`: pending maven 파일 + 같은 sha1 묶음 → 응답 `reverified.passed=1`, 다운로드 200
  - `TestImportSizeLimit`: 제한 초과 → 413
  - `TestVerifyPendingTask`: 예약 작업 실행 → `Reverify` 결과가 작업 로그에
- [ ] **Step 2:** 실행 → FAIL
- [ ] **Step 3:** 구현
- [ ] **Step 4:** `go test ./internal/upstream/ ./internal/ui/ ./internal/tasks/` → PASS
- [ ] **Step 5:** 커밋 `firewall: import checksum bundles; firewall.verify-pending task`

### Task 9: 판정 목록·해제 API, 저장소 편집, 웹 UI

**Files:**
- Modify: `internal/ui/vulnerability.go`, `internal/ui/openapi.go`, `internal/ui/repoadmin.go`(hosted 편집에 방화벽 필드), `internal/nexusapi/repoapi.go`(Command Center 확장 필드로 `firewall` 읽기·쓰기, hosted 포함), `internal/ui/confcode_sections.go`(필요하면)
- Modify: `internal/ui/static/admin.js`, `internal/ui/static/app.js`, `internal/ui/static/i18n.js`
- Test: `internal/ui/*_test.go`, `internal/nexusapi/*_test.go`

**Interfaces:**
- `GET /-/api/firewall/uploads?repository=&state=` → `[{repository, path, coordinate, version, state, reason, detail, uploadedBy, created, updated}]`, 저장소 browse 권한으로 거름.
- `POST /-/api/firewall/uploads/release` (admin) 본문 `{repository, path}` → 그 행을 `released`(sha256 유지). 이유가 `vulnerability`이면 400 `"use /-/api/firewall/quarantine/release for vulnerabilities"`.
- 저장소 첫 hosted `firewall.enabled: true` 저장 시 `DB.RaiseCompatForUploadGate`.
- UI: 격리 목록 화면에 "업로드 판정" 탭(상태·이유 필터, 좌표·버전으로 묶음, 해제 버튼), hosted 저장소 편집에 방화벽 칸(모드, 대조, 대조 proxy, 이름 공간), 방화벽 화면에 "체크섬 묶음 들여오기" 버튼.

- [ ] **Step 1: 실패하는 테스트**
  - `TestListUploadVerdictsFiltersByBrowse`
  - `TestReleaseUploadVerdict`(released 뒤 다운로드 200), `TestReleaseVulnerabilityRefused` → 400
  - nexusapi `TestHostedFirewallRoundTrip`: PUT 후 GET이 같은 `firewall`, 생략하면 유지(KeepFirewall과 같은 규칙)
  - `TestHostedFirewallRaisesCompat`
- [ ] **Step 2:** 실행 → FAIL
- [ ] **Step 3:** 구현(UI는 기존 격리 목록·proxy 방화벽 칸의 코드와 문구 패턴을 따름)
- [ ] **Step 4:** `go test ./internal/ui/ ./internal/nexusapi/` → PASS. 로컬 서버를 띄워 화면에서 판정 목록과 해제를 한 번 눌러 봅니다.
- [ ] **Step 5:** 커밋 `ui: upload verdicts, release, hosted firewall settings, bundle import`

### Task 10: CLI `checksum-bundle`

**Files:**
- Create: `cmd/commandcenter/checksumbundle.go`
- Modify: `cmd/commandcenter/main.go` (`case "checksum-bundle"`와 사용법)
- Test: `cmd/commandcenter/checksumbundle_test.go`

**Interfaces:**
- `commandcenter checksum-bundle -format maven|npm|pypi -dir <폴더> -out <파일> [-remote <URL>] [-gzip]`
- 기본 원격: maven `https://repo1.maven.org/maven2`, npm `https://registry.npmjs.org`, pypi `https://pypi.org`. HTTP 프록시는 환경 변수.
- 좌표 찾기: maven은 레이아웃 경로 우선, 아니면 jar 옆 pom 또는 jar 안 `META-INF/maven/**/pom.properties`로 레이아웃 경로를 만듭니다. npm은 tarball의 `package/package.json`, pypi는 파일 이름.
- 각 파일: `upstream.Lookup` → 일치하면 묶음에 넣고, 다르면 `mismatch <파일>`, 공식에 없으면 `not-upstream <파일>`, 원격 오류면 `unavailable <파일>` 줄. 하나라도 있으면 종료 코드 1(묶음은 맞은 것만으로 씀).
- 끝에 `bundle <파일> sha256 <hex>, <n> files` 한 줄.

- [ ] **Step 1: 실패하는 테스트**(httptest 원격, 임시 폴더)
  - `TestChecksumBundleMavenLayout`: 레이아웃 폴더 jar·pom → 묶음 2항목, sha256 줄
  - `TestChecksumBundleMavenFlat`: 평평한 폴더 jar(pom.properties 포함) → 레이아웃 경로로 기록
  - `TestChecksumBundleMismatch`: 하나 다름 → 종료 코드 1, `mismatch` 줄, 묶음에 그 파일 없음
  - `TestChecksumBundleNpm`, `TestChecksumBundlePypi`
  - `TestChecksumBundleImportable`: 만든 묶음을 `upstream.ReadBundle`이 `bad=0`으로 읽음
- [ ] **Step 2:** 실행 → FAIL
- [ ] **Step 3:** 구현
- [ ] **Step 4:** `go test ./cmd/commandcenter/ -run ChecksumBundle` → PASS
- [ ] **Step 5:** 커밋 `cli: checksum-bundle builds the official checksums of files to bring into a closed network`

### Task 11: 문서

**Files:**
- Modify: `docs/guide.md` ("취약점 데이터와 방화벽(OSV)"에 "업로드 방화벽(hosted)"과 "폐쇄망: 체크섬 묶음" 절, "저장소 키"의 `firewall` 행), `docs/user-manual.md` ("문제가 생겼을 때"에 403 이유별 안내와 검증 대기), `CHANGELOG.md` (`[Unreleased]`의 Added), `config.example.yaml`은 **건드리지 않습니다**(작업 트리에 다른 사람의 미커밋 수정이 있음)
- 주의: `docs/guide.md`에도 다른 사람의 미커밋 수정이 있습니다. 이 태스크는 그 수정을 stage하지 않도록 `git add -p`로 자기 변경만 넣거나, 실행 시점에 사용자에게 확인합니다.

- [ ] **Step 1:** 문서 작성. 예시는 spec의 YAML과 CLI 예시를 씁니다.
- [ ] **Step 2:** 문서 안의 앵커 링크가 실제 제목과 맞는지 확인(`grep -n "^## \|^### " docs/guide.md`)
- [ ] **Step 3:** 커밋 `docs: upload firewall and checksum bundles`
