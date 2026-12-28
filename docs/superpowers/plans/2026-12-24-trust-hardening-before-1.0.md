# 1.0.0 전 신뢰성·보안 강화 구현 계획

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 외부 입력을 해석하는 직접 구현 보안 코드를 검증된 라이브러리로 바꾸고, 남는 경계 코드에 퍼징을 붙이고, 밖에서 확인할
수 있는 신뢰 신호와 복제 모드 장애 시험을 갖춥니다.

**Architecture:** 교체하는 패키지(`internal/saml`, `oidc`, `ldap`, `pgp`, `xz`, `zstd`)는 **공개 API를 그대로 두고 내부만
라이브러리로 바꿉니다**. 그래서 호출하는 쪽(`internal/auth`, `internal/ui`, `internal/format/*`)은 바뀌지 않습니다. 교체 전에
지금 거부하는 입력을 테스트로 고정하고, 교체 뒤에도 그 테스트가 통과해야 합니다. 퍼징은 Go 기본 퍼징을 쓰고 `scripts/fuzz.sh`
하나로 CI와 주간 workflow가 같은 대상을 돌립니다.

**Tech Stack:** Go(`go.mod` 버전), `github.com/russellhaering/gosaml2`(+`goxmldsig`, `etree`),
`github.com/go-jose/go-jose/v4`, `github.com/go-ldap/ldap/v3`, `github.com/ProtonMail/go-crypto`,
`github.com/ulikunitz/xz`, `github.com/klauspost/compress`, OpenSSF Scorecard action, `cyclonedx-gomod`, cosign.

**Spec:** `docs/superpowers/specs/2026-12-24-trust-hardening-before-1.0-design.md`

## Global Constraints

- **CGO 금지:** 순수 Go 라이브러리만 씁니다. 정적 단일 바이너리와 distroless 이미지가 그대로 빌드되어야 합니다.
- **라이브러리 기준:**
  - 최근 12개월 안에 릴리스가 있어야 합니다.
  - 널리 쓰여야 합니다.
  - `govulncheck`를 통과해야 합니다.
  - 라이선스는 Apache-2.0, BSD, MIT 계열이어야 합니다.
  - 정확한 버전을 `go.mod`에 고정합니다.
- **의존성 상한:** 교체 하나에 직접 의존성 1~2개까지입니다. SAML만 예외로 `gosaml2`와 그 간접 의존성(`goxmldsig`, `etree`)을
  허용합니다.
- **라이선스 파일:** 새 의존성을 넣으면 `bash scripts/third-party-licenses.sh`로 `THIRD_PARTY_LICENSES.txt`를 갱신합니다.
  CI가 `--check`로 확인합니다.
- **느슨해지면 안 됩니다:** 라이브러리가 지금보다 느슨하게 받아들이면 안 됩니다. 지금 거부하는 입력은 교체 뒤에도 거부합니다.
  이를 위해 라이브러리 호출 앞에서 검사를 더하는 것은 허용합니다.
- **엄격해지는 것은 따릅니다(사용자 결정 A):**
  - 라이브러리가 지금 받는 입력을 거부하면 라이브러리 기준을 따르고, 라이브러리 옵션으로 살릴 수 있는 것만 살립니다.
  - 살리려고 앞뒤에 코드를 덧대지 않습니다.
  - 받지 않게 된 입력과 설정은 CHANGELOG `[Unreleased]`에 "더 이상 받지 않음"으로 적습니다. 영향받는 설정 키가 있으면 시작할
    때 경고 로그를 남깁니다.
- **공개 API 유지:** 교체하는 패키지의 공개 API(이 계획의 각 Interfaces 블록)는 바꾸지 않습니다. 내부 전용 공개 함수
  (`saml.Canonicalize`, `ldap/ber` 등)는 쓰는 곳이 없어지면 지웁니다.
- **CI는 계속 통과해야 합니다:**
  - `go vet`, `go test ./...`, `go test -race ./...`
  - `govulncheck`, `gofmt`
  - helm, docker, smoke
- **커밋 트레일러:** `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`
- **브랜치와 PR:** 각 Task는 따로 PR로 병합할 수 있어야 합니다. Task마다 `main`에서 브랜치를 땁니다. 푸시와 PR은 사용자가
  지시할 때만 합니다.

## Review Focus

1. **서명 위치 조합:** IdP가 Response에만 서명하는 경우와 Assertion에만 서명하는 경우, `ValidateResponseSignature`와
   `ValidateAssertionSignature` 조합이 각각 지금처럼 통과하거나 거부되어야 합니다. → Task 2 Step 1
2. **압축 폭탄:** 선언한 창 크기가 `MaxWindow`(xz 기본 8MiB)나 zstd 한도를 넘는 스트림은 메모리를 잡기 전에 거부해야 합니다.
   → Task 7 Step 1
3. **OIDC 키 교체:** 모르는 `kid`가 오면 JWKS를 다시 받습니다. 다만 1분(`jwksMinFetch`)에 한 번까지입니다. → Task 3 Step 1
4. **LDAP 대량 응답:** 그룹이 아주 많은 항목, search reference, 연결 끊김 통지를 받아도 기존처럼 한도 안에서 처리하거나 거부해야
   합니다. → Task 5 Step 1
5. **PGP 키 종류:** gpg가 만든 RSA, ECDSA(P-256), Ed25519 키와 비밀번호가 걸린 키로 계속 서명할 수 있어야 합니다. 설치되어
   있으면 `sqv`가 그 서명을 검증해야 합니다. → Task 6 Step 1

---

### Task 1: 안전한 기본값과 가끔 실패하는 테스트

**Files:**
- Modify: `config.example.yaml:20`
- Modify: `internal/meta/cluster_test.go:505-545` (`TestJoinBesideOthers`)
- Modify: `internal/format/yum/merge_test.go:630-690` (`TestMergeDoesNotHoldRequests`)
- Modify: `CHANGELOG.md` (`[Unreleased]`)
- Modify: `docs/guide.md`. 예시 설정의 익명 읽기를 설명하는 곳이 있으면 고칩니다.

**Interfaces:** 없음

- [ ] **Step 1: 예시 설정을 바꿉니다.** `anonymousRead: true`를 `anonymousRead: false`로 바꾸고, 주석은
  `# 익명 다운로드 (기본 꺼짐. 공개 저장소만 저장소별 anonymousRead로 켜기)`로 바꿉니다. `grep -rn "anonymousRead: true"`로
  문서와 예시를 찾아, 기본값을 권하는 문장이 있으면 맞춥니다.
- [ ] **Step 2: `TestJoinBesideOthers`가 부하에 흔들리지 않게 고칩니다.** 실패 조건 `time.Since(start) > NodeTTL/2`는 부하가 있으면
  362ms 같은 값으로 넘칩니다. 고칠 방향은 둘 중 하나입니다.
  - 확인하려는 성질("join이 다른 노드의 TTL을 기다리지 않는다")을 시간 대신 상태로 확인합니다. 예: join이 끝난 시점에 기존 노드
    행이 그대로 살아 있음.
  - 한도를 `NodeTTL`(TTL 전체)로 늘립니다. 기다리는 버그가 있으면 TTL 이상 걸리므로 여전히 잡힙니다.
  둘 중 테스트 의도를 지키는 쪽을 고르고, 이유를 테스트 주석에 적습니다.
- [ ] **Step 3: `TestMergeDoesNotHoldRequests`를 고칩니다.** `-count=50 -race`에서 실패를 재현하고, 원인(50ms 요청 타임아웃,
  10ms `mergeWait` 등)을 찾아 고칩니다. 시간 값을 키우는 대신 동기화 지점(채널이나 훅)으로 바꾸는 것을 우선합니다.
- [ ] **Step 4: 실행합니다.**
  - `go test -race -count=50 -run 'TestJoinBesideOthers' ./internal/meta/`
  - `go test -race -count=50 -run 'TestMergeDoesNotHoldRequests' ./internal/format/yum/`
  - `go test ./...`
  기대 결과: 모두 PASS
- [ ] **Step 5: CHANGELOG `[Unreleased]` → `### Changed`에 적습니다.** "`config.example.yaml` now has `anonymousRead: false`;
  existing config files are unchanged."
- [ ] **Step 6: 커밋합니다.** `git commit -m "Safer example config; make two timing tests robust under load"`

### Task 2: SAML을 gosaml2로 교체

**Files:**
- Create: `internal/saml/attack_test.go`
- Modify: `internal/saml/sp.go`, `internal/saml/metadata.go`
- Delete: `internal/saml/xml.go`, `internal/saml/dsig.go`, `internal/saml/xmlenc.go`, 자체 정규화 파일(쓰는 곳이 없어지면)
- Modify: `internal/saml/samltest/samltest.go`. 서명을 `goxmldsig`로, 암호화를 `etree` + 표준 crypto로 만듭니다.
- Modify: `go.mod`, `go.sum`, `THIRD_PARTY_LICENSES.txt`, `CHANGELOG.md`

**Interfaces (유지):**
- `type SP struct { EntityID, ACSURL string; IdP *IdP; ValidateResponseSignature, ValidateAssertionSignature, AllowSHA1 bool;
  ClockSkew time.Duration; Key *rsa.PrivateKey; Cert *x509.Certificate; SignRequests bool }`
- `func (sp *SP) ParseResponse(encoded, requestID string, now time.Time) (*Assertion, error)`
- `func (sp *SP) AuthnRequestURL(relayState string, now time.Time) (id, target string, err error)`
- `func (sp *SP) Metadata() []byte`
- `func ParseMetadata(b []byte) (*IdP, error)`, `type IdP`, `type Assertion`, `func (a *Assertion) Values(name string) []string`
- `func Fingerprint(c *x509.Certificate) string`
- `func GenerateKeyPair(cn string) (keyPEM, certPEM string, err error)`
- `func ParseKeyPair(keyPEM, certPEM string) (*rsa.PrivateKey, *x509.Certificate, error)`
- 지울 것: `saml.Canonicalize`, `saml.CanonicalizeSignedInfo`. 지금은 `samltest`만 씁니다.

- [ ] **Step 1: 교체 전에 공격 사례 테스트를 씁니다(`attack_test.go`).** 지금 코드에서 모두 PASS해야 합니다. 테스트 응답은
  `samltest`로 만듭니다.
  - `TestRejectsSignatureWrapping`: 서명된 Assertion은 그대로 두고, 서명 안 된 두 번째 Assertion을 앞에 넣습니다. → 오류
  - `TestRejectsSignatureOverOtherElement`: 서명의 Reference URI가 다른 ID의 요소를 가리킵니다. → 오류
  - `TestRejectsUnsignedAssertion`: 서명이 하나도 없습니다. 두 Validate 플래그 조합 모두에서 → 오류
  - `TestRejectsCommentInjection`: NameID `admin<!---->@evil`이 서명된 상태입니다. → 성공하면 NameID가 정확히
    `admin@evil`이어야 하고, `admin`이면 안 됩니다.
  - `TestRejectsSHA1WhenOff`: RSA-SHA1 서명이고 `AllowSHA1=false`입니다. → 오류. `AllowSHA1=true`면 성공해야 합니다.
  - `TestSignaturePlacementMatrix`(Review Focus 1): 서명 위치 {Response, Assertion, 둘 다}와 플래그 {Response만, Assertion만,
    둘 다}의 9개 조합 각각에 대해 지금 결과(성공/실패)를 표로 고정합니다.
  - `TestEncryptedAssertion`: RSA-OAEP + AES-GCM, AES-CBC → 성공. PKCS#1 v1.5 키 전송 → 오류. 복호화 실패의 오류 문자열은
    원인과 관계없이 하나로 같아야 합니다.
  - `TestRejectsExpiredAndWrongAudience`: NotOnOrAfter가 지났거나, Audience가 다르거나, InResponseTo가 다릅니다. → 오류
- [ ] **Step 2: 실행합니다.** `go test ./internal/saml/ ./internal/ui/ ./internal/auth/` → PASS(교체 전 기준선)
- [ ] **Step 3: `samltest`가 자체 정규화 대신 `goxmldsig`의 `SigningContext`로 서명하게 바꿉니다.**
  - SHA-1, PrefixList, ECDSA 옵션(`SignOpts`)을 유지합니다.
  - `Encrypt`는 `etree`와 표준 crypto로 만듭니다.
  - 실행: `go test ./internal/saml/...`. 기대 결과: PASS(아직 검증은 옛 코드)
- [ ] **Step 4: `ParseResponse`를 `gosaml2.SAMLServiceProvider`로 다시 구현합니다.**
  - 구성: `IDPCertificateStore`는 `sp.IdP.Certs`, `SPKeyStore`는 `sp.Key`/`sp.Cert`이고, `ValidateEncryptionCert`를 켭니다.
  - **SHA-1:** `AllowSHA1=false`면 라이브러리에 넘기기 전에 응답의 모든 `SignatureMethod`와 `DigestMethod`를 검사해 SHA-1을
    거부합니다(엄격해지는 방향의 덧댐이라 허용).
  - **PKCS#1 v1.5:** 키 전송이 PKCS#1 v1.5면 복호화 전에 거부합니다.
  - **복호화 오류:** 모든 오류를 하나의 메시지로 바꿉니다.
  - **서명 위치:** Step 1의 9개 조합 결과가 같도록 맞춥니다. 라이브러리가 더 엄격해 결과가 성공에서 실패로 바뀌는 조합은 허용하고,
    테스트 표와 CHANGELOG에 적습니다.
  - `AuthnRequestURL`과 `Metadata`는 `encoding/xml`이나 `etree`로 씁니다.
- [ ] **Step 5: 쓰는 곳이 없어진 자체 XML 파서, 정규화, dsig, xmlenc 파일을 지웁니다.**
- [ ] **Step 6: 실행합니다.**
  - `go test -race ./internal/saml/... ./internal/ui/ ./internal/auth/`
  - `go vet ./...`
  - `bash scripts/third-party-licenses.sh --check`
  기대 결과: PASS
- [ ] **Step 7: CHANGELOG `[Unreleased]`에 적습니다.**
  - `### Changed`: "SAML responses are parsed and verified with gosaml2/goxmldsig instead of our own XML code."
  - `### Removed`: 받지 않게 된 입력이 있으면 적습니다.
- [ ] **Step 8: 커밋합니다.** `git commit -m "saml: verify and decrypt responses with gosaml2"`

### Task 3: OIDC ID 토큰 검증을 go-jose로 교체

**Files:**
- Modify: `internal/oidc/oidc.go`(`keyFor`, `jwks`, ID 토큰 검증부)
- Delete: `internal/oidc/jwt.go`
- Create: `internal/oidc/attack_test.go`
- Modify: `go.mod`, `go.sum`, `THIRD_PARTY_LICENSES.txt`, `CHANGELOG.md`

**Interfaces (유지):** `New(cfg meta.OIDC) (*Provider, error)`, `(*Provider).Discover`, `AuthURL`, `Exchange(ctx, code,
redirectURI, verifier, nonce string) (Identity, error)`, `Random() string`, `type Identity`, `type StatusError`.
`internal/oidc/oidctest`의 `Server`도 유지합니다.

- [ ] **Step 1: 교체 전에 공격 사례 테스트를 씁니다(`attack_test.go`, `oidctest` 사용).** 지금 코드에서 PASS해야 합니다.
  - `TestRejectsAlgNone`: `alg: none` → 오류
  - `TestRejectsHS256WithPublicKey`: RSA 공개키를 HMAC 키로 쓴 HS256 → 오류
  - `TestAllowsOnlyRS256AndES256`: RS384와 PS256 → 오류. RS256과 ES256(P-256) → 성공
  - `TestRejectsExpiredWrongAudIssNonce`: exp가 지남, aud가 다름, iss가 다름, nonce가 다름 → 각각 오류
  - `TestUnknownKidRefetchesAtMostOncePerMinute`(Review Focus 3): 모르는 kid 토큰을 두 번 보냅니다. → JWKS 요청은 한 번만,
    두 번째는 오류. 키를 교체한 뒤 1분이 지나면 다시 받아서 성공
- [ ] **Step 2: 실행합니다.** `go test ./internal/oidc/... ./internal/auth/ ./internal/ui/` → PASS
- [ ] **Step 3: `go-jose/v4`로 교체합니다.**
  - `jose.ParseSigned`(또는 `jwt.ParseSigned`)에 허용 알고리즘 `[]jose.SignatureAlgorithm{jose.RS256, jose.ES256}`을 넘깁니다.
  - JWKS는 `jose.JSONWebKeySet`으로 읽고, kid 선택과 1분 재요청 규칙은 지금 코드를 그대로 씁니다.
  - claims 검사(iss, aud, exp, nbf, nonce, 시계 오차)는 `jwt.Expected`와 지금 코드 중 지금 동작과 같은 쪽을 씁니다.
- [ ] **Step 4: 실행합니다.**
  - `go test -race ./internal/oidc/... ./internal/auth/ ./internal/ui/`
  - `bash scripts/third-party-licenses.sh --check`
  기대 결과: PASS
- [ ] **Step 5: CHANGELOG에 적고 커밋합니다.** `git commit -m "oidc: verify ID tokens with go-jose"`

### Task 4: S3 SigV4와 노드 간 인증 퍼징, CI 연결

**Files:**
- Create: `internal/s3api/fuzz_test.go`, `internal/cluster/fuzz_test.go`
- Create: `scripts/fuzz.sh`
- Modify: `.github/workflows/ci.yml`(test job에 단계 추가)
- Create: `.github/workflows/fuzz.yml`

**Interfaces:**
- Consumes:
  - `s3api`: `parseHeader(r *http.Request, h string) (sigRequest, error)`, `parseQuery(r *http.Request) (sigRequest, error)`,
    `newBody(r *http.Request, sig *signer, limit int64) (*body, error)`
  - `cluster`: `(*Signer).Verify(r *http.Request, now time.Time, self string) (string, error)`
- Produces: `scripts/fuzz.sh [seconds]`. 기본은 대상당 20초입니다. 모든 퍼징 대상을 차례로 돌리고, 하나라도 실패하면 0이 아닌
  코드로 끝납니다.

- [ ] **Step 1: 퍼징 대상을 씁니다.** 각 대상은 패닉하지 않아야 하고, 한 입력에 2초를 넘기지 않아야 하며, 메모리를 무한정 잡지
  않아야 합니다.
  - `FuzzParseAuthorizationHeader(f, header string)`: `parseHeader`에 임의 Authorization 값을 넣습니다. 오류가 아니면 credential의
    날짜, 리전, 서비스가 비어 있지 않아야 합니다.
  - `FuzzParsePresignedQuery(f, rawQuery string)`: `parseQuery`. 성공하면 만료가 1초~7일 범위여야 합니다.
  - `FuzzChunkedBody(f, body []byte, trailer bool)`: aws-chunked 본문을 `newBody`로 끝까지 읽습니다. 성공하면 읽은 바이트 수가
    선언한 `x-amz-decoded-content-length`와 같아야 합니다.
  - `FuzzClusterVerify(f, headers map 대신 4개 string)`: `X-CC-Cluster-*` 헤더 조합으로 `Verify`를 부릅니다. 올바른 키로
    서명하지 않은 입력이 성공하면 실패입니다.
  - 시드 말뭉치: `sigv4_test.go`의 AWS 예제 요청과 `cluster` 테스트의 정상 서명을 `f.Add`로 넣습니다.
- [ ] **Step 2: `scripts/fuzz.sh`를 씁니다.** 대상 목록을 스크립트 안에 고정합니다(위 4개 + 기존 `internal/xz`, `internal/zstd`
  퍼징). 각 대상에 `go test -run='^$' -fuzz="^${name}\$" -fuzztime="${secs}s" "./${pkg}"`를 실행합니다.
- [ ] **Step 3: 짧게 실행합니다.** `bash scripts/fuzz.sh 10` → 모두 PASS. 퍼징이 실패하면 `testdata/fuzz/`에 남은 입력이 가리키는
  버그를 고치고, 그 입력은 회귀 테스트로 커밋합니다.
- [ ] **Step 4: CI에 연결합니다.**
  - `ci.yml` test job의 `go test -race` 다음에 `- name: fuzz (short)` / `run: bash scripts/fuzz.sh 20`을 넣습니다.
  - `fuzz.yml`: `schedule: cron "0 18 * * 0"`(매주 월요일 03:00 KST)와 `workflow_dispatch`로 돕니다.
  - `fuzz.yml`은 `bash scripts/fuzz.sh 600`을 돌리고, 실패하면 `testdata/fuzz`를 artifact로 올립니다.
  - `permissions: contents: read`로 두고, actions 버전은 `ci.yml`과 같게 고정합니다.
- [ ] **Step 5: 커밋합니다.** `git commit -m "Fuzz the S3 SigV4 parsers, aws-chunked bodies and cluster signatures in CI"`

### Task 5: LDAP 클라이언트를 go-ldap으로 교체

**Files:**
- Modify: `internal/ldap/directory.go`(Client가 go-ldap 연결을 씀)
- Delete: `internal/ldap/conn.go`, `internal/ldap/ber/`, `internal/ldap/filter.go`의 `CompileFilter` 구현. `EscapeFilter`,
  `UserFilter`, `GroupFilter`는 남깁니다.
- Modify: `internal/ldap/ldap_test.go`(BER 내부 테스트는 지우거나 공개 동작 테스트로 옮김), `internal/ldap/ldaptest`
- Modify: `go.mod`, `go.sum`, `THIRD_PARTY_LICENSES.txt`, `CHANGELOG.md`

**Interfaces (유지):**
- `type Client`
- `(*Client).Authenticate(ctx, cfg meta.LDAP, name, password string) (User, error)`
- `(*Client).Find(ctx, cfg meta.LDAP, id string) (User, error)`
- `(*Client).Diagnose(ctx, cfg meta.LDAP, name, password string) []Step`
- `type User`, `type Step`, `type DialError`, `ErrAmbiguous`, `ErrNoSuchUser`, `ErrInvalidCredentials`
- `GroupMatches`, `MapRoles`, `EscapeFilter`, `UserFilter`, `GroupFilter`
- `CompileFilter(s string) ([]byte, error)`: 관리 화면이 필터 문법을 확인하는 데 씁니다. 내부를 go-ldap의 `ldap.CompileFilter`로
  바꿉니다. 반환값이 BER 바이트가 아니어도 되면 `error`만 돌려주는 `CheckFilter(s string) error`로 바꾸고 호출 두 곳을 고칩니다.

- [ ] **Step 1: 교체 전 기준선을 확인합니다.** 지금 테스트 중 공개 동작을 보는 것이 그대로 PASS하는지 확인합니다.
  `TestAuthenticate`, `TestFilterInjection`, `TestSearchAmbiguous`, `TestFind`, `TestStartTLSAndLDAPS`, `TestReadTimeout`,
  `TestCancelBetweenOperations`, `TestDiagnose*`, `TestOversizedMessageRejected`, `TestHighCardinalityEntryRejected`,
  `TestSearchReferenceIgnored`, `TestNoticeOfDisconnection`, `TestDialErrorPhases`, `TestStaticGroups`,
  `TestGroupSearchBounded`(Review Focus 4)입니다. BER을 직접 보는 `TestBERRoundTrip`과 `TestMalformedResponses`의 바이트 수준
  사례는 Step 3에서 정리합니다.
- [ ] **Step 2: `Client`의 연결, Bind, StartTLS, Search를 go-ldap으로 바꿉니다.**
  - 지금 한도를 go-ldap 옵션이나 호출부에서 유지합니다.
    - 메시지 최대 크기
    - 항목당 속성값 수
    - 검색 결과 수(`SizeLimit`)
    - 읽기 타임아웃
    - ctx 취소
  - go-ldap에 메시지 크기 한도가 없으면 그 테스트(`TestOversizedMessageRejected`)는 "메모리를 무한정 잡지 않는다"는 의도에 맞게
    결과 수와 시간 한도로 바꾸고, 바뀐 점을 CHANGELOG에 적습니다.
- [ ] **Step 3: BER 내부 테스트를 정리합니다.** 공개 동작으로 옮길 수 있는 사례(잘린 응답 → 오류)는 `ldaptest` 서버로 옮기고,
  나머지는 지웁니다.
- [ ] **Step 4: 실행합니다.**
  - `go test -race ./internal/ldap/... ./internal/auth/ ./internal/ui/`
  - `bash scripts/third-party-licenses.sh --check`
  기대 결과: PASS
- [ ] **Step 5: CHANGELOG에 적고 커밋합니다.** `git commit -m "ldap: talk to directories with go-ldap"`

### Task 6: PGP 서명을 ProtonMail/go-crypto로 교체

**Files:**
- Modify: `internal/pgp/pgp.go`, `internal/pgp/unlock.go`
- Modify: `internal/pgp/pgp_test.go`, `internal/pgp/unlock_test.go`(사용자 쪽 동작만 남김)
- Modify: `go.mod`, `go.sum`, `THIRD_PARTY_LICENSES.txt`, `CHANGELOG.md`

**Interfaces (유지):**
- `type Key`, `ParsePrivateKey(armored string) (*Key, error)`
- `(*Key).KeyID() string`, `Fingerprint() string`, `SignerFingerprint() string`, `PublicKey() string`
- `(*Key).DetachSign(data []byte, now time.Time) (string, error)`, `ClearSign(text []byte, now time.Time) (string, error)`
- `PublicKeyID(armored string) (string, error)`, `Unlock(armored, passphrase string) (string, error)`

- [ ] **Step 1: 기준선 테스트를 확인하거나 추가합니다(Review Focus 5).** 지금 PASS해야 합니다.
  - `TestSignsWithGpgKeys`: `testdata`의 RSA, ECDSA P-256, Ed25519 키로 DetachSign과 ClearSign을 합니다. `sqv`가 있으면 검증하고,
    없으면 go-crypto의 검증기로 확인합니다(교체 뒤에도 같은 검사).
  - `TestUnlockPassphrase`: 비밀번호가 맞으면 성공하고, 틀리면 오류입니다.
  - `TestSigningSubkeyPreferred`: 서명 서브키가 있으면 `SignerFingerprint`가 그 서브키여야 합니다.
  - `TestSHA256Digest`: 서명의 해시 알고리즘이 SHA-256이어야 합니다.
- [ ] **Step 2: `github.com/ProtonMail/go-crypto/openpgp`(v1 API)로 다시 구현합니다.**
  - 키 읽기와 Unlock은 `openpgp.ReadArmoredKeyRing`과 `PrivateKey.Decrypt`로 합니다.
  - 서명은 `openpgp.ArmoredDetachSign`과 `clearsign.Encode`로 하고, 설정에서 `DefaultHash: crypto.SHA256`과 `Time: now`를 줍니다.
  - 파일 머리의 "Nothing here verifies"는 서명만 한다는 뜻이므로 유지합니다. "x/crypto/openpgp is deprecated…" 문단은 "uses the
    maintained ProtonMail fork"로 고칩니다.
- [ ] **Step 3: 실행합니다.**
  - `go test -race ./internal/pgp/... ./internal/format/apt/ ./internal/format/yum/`
  - `bash scripts/third-party-licenses.sh --check`
  기대 결과: PASS
- [ ] **Step 4: CHANGELOG에 적고 커밋합니다.** `git commit -m "pgp: sign apt and yum metadata with ProtonMail/go-crypto"`

### Task 7: xz·zstd 압축 해제를 라이브러리로 교체

**Files:**
- Modify: `internal/xz/xz.go`(`NewReader`, `NewLZMAReader`를 `ulikunitz/xz` 위의 얇은 래퍼로)
- Keep: `internal/xz`의 `StoredWriter`(쓰기 전용이라 유지)
- Modify: `internal/zstd/zstd.go`(`NewReader`를 `klauspost/compress/zstd` 위의 래퍼로)
- Modify: `internal/xz/xz_test.go`, `internal/zstd/zstd_test.go`(기존 퍼징 대상은 래퍼를 대상으로 유지)
- Modify: `go.mod`, `go.sum`, `THIRD_PARTY_LICENSES.txt`, `CHANGELOG.md`

**Interfaces (유지):**
- `xz.NewReader(r io.Reader, opts xz.Options) (io.Reader, error)`, `xz.NewLZMAReader(r io.Reader, opts xz.Options) (io.Reader, error)`
- `type xz.Options struct{ MaxWindow int }`, `const xz.DefaultMaxWindow = 8 << 20`
- `xz.NewStoredWriter(w io.Writer) *StoredWriter`
- `zstd.NewReader(r io.Reader, opts zstd.Options) (io.Reader, error)`, `type zstd.Options`(지금 필드 유지)

- [ ] **Step 1: 압축 폭탄 테스트를 쓰거나 확인합니다(Review Focus 2).** 지금 PASS해야 합니다.
  - `TestXZRejectsLargeWindow`: 사전 크기를 64MiB로 선언한 xz 스트림 → `Options{}`에서 오류
  - `TestXZMaxWindowOption`: `Options{MaxWindow: 64 << 20}`에서는 성공
  - `TestZstdRejectsLargeWindow`: zstd 프레임의 Window_Size가 `zstd.Options` 한도를 넘음 → 오류
  - `TestDecodesRealPackages`: `testdata`의 .deb(data.tar.xz, data.tar.zst), conda `.conda`, yum `primary.xml.zst`/`.xz` →
    내용 sha256이 같아야 합니다. 테스트 데이터가 없으면 `xz`와 `zstd` CLI로 만든 작은 파일을 testdata에 추가합니다.
- [ ] **Step 2: 래퍼를 구현합니다.**
  - **xz:** `xz.ReaderConfig{DictCap: opts.maxWindow(), SingleStream: false}`. 라이브러리가 선언 크기만으로 거부하지 않으면 스트림
    헤더의 사전 크기를 먼저 읽어 거부합니다(느슨해지지 않게).
  - **lzma:** `lzma.ReaderConfig{DictCap: …}`
  - **zstd:** `zstd.NewReader(r, zstd.WithDecoderMaxWindow(한도), zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))`.
    반환 타입이 `io.Reader`이므로 decoder를 닫을 시점이 필요합니다. 끝까지 읽거나 오류가 나면 `Close`하는 래퍼를 씁니다.
- [ ] **Step 3: 쓰는 곳이 없어진 자체 디코더 코드를 지웁니다.**
- [ ] **Step 4: 실행합니다.**
  - `go test -race ./internal/xz/ ./internal/zstd/ ./internal/format/apt/ ./internal/format/yum/ ./internal/format/conda/ ./internal/format/p2/`
  - `bash scripts/fuzz.sh 10`
  - `bash scripts/third-party-licenses.sh --check`
  기대 결과: PASS
- [ ] **Step 5: CHANGELOG에 적고 커밋합니다.** `git commit -m "xz, zstd: decompress with ulikunitz/xz and klauspost/compress"`

### Task 8: 신뢰 신호

**Files:**
- Create: `.github/workflows/scorecard.yml`
- Modify: `.github/workflows/release.yml`(SBOM 생성, 첨부, attestation)
- Create: `docs/security/threat-model.md`
- Modify: `README.md`, `README.en.md`(배지와 "프로젝트 상태" 절)
- Modify: `SECURITY.md`(위협 모델 링크)

**Interfaces:** 없음

- [ ] **Step 1: `scorecard.yml`을 만듭니다.**
  - 트리거: `ossf/scorecard-action`(버전 고정)을 `push: branches [main]`, 주간 `schedule`, `branch_protection_rule`에서 돌립니다.
  - `publish_results: true`, SARIF를 code scanning에 올립니다.
  - `permissions`: 최상위 `read-all`, job에는 `security-events: write`, `id-token: write`.
- [ ] **Step 2: Scorecard가 깎는 항목 중 저장소 안에서 고칠 수 있는 것을 고칩니다.**
  - workflow 최상위 `permissions` 최소화
  - 서드파티 action을 커밋 SHA로 고정(주석에 버전). Dependabot이 SHA를 갱신하게 `.github/dependabot.yml`의
    `github-actions`를 확인합니다.
  - GitHub 설정(브랜치 보호, 코드 리뷰 요구)은 바꾸지 않고, 최종 보고에 "사용자가 할 일"로 적습니다.
- [ ] **Step 3: 릴리스에 SBOM을 붙입니다.**
  - `release.yml`의 바이너리 패키징 다음에
    `go run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@<고정 버전> app -json -output commandcenter-$VERSION.cdx.json -main .`를
    넣습니다. 메인 패키지 경로는 `Dockerfile`의 빌드 경로와 같게 합니다.
  - 생성한 SBOM을 GitHub Release 첨부와 `SHA256SUMS`에 넣습니다.
  - 이미지 서명 단계 다음에 `cosign attest --yes --type cyclonedx --predicate commandcenter-$VERSION.cdx.json <image>@<digest>`를
    넣습니다.
  - 확인: 로컬에서 같은 `cyclonedx-gomod` 명령으로 SBOM을 만들고, `go.mod`의 직접 의존성이 모두 들어 있는지 봅니다.
- [ ] **Step 4: `docs/security/threat-model.md`를 씁니다(한국어, guide와 같은 문체).**
  - **신뢰 경계와 막는 장치:** 공개 HTTP(인증, 저장소 권한), S3 포트(SigV4, 키 권한), 내부 복제 포트(HMAC, 대상 포함,
    ±5분, 외부 `X-CC-Forwarded` 거부), 관리자 API(비밀번호/세션 + UI 헤더), 외부 IdP·LDAP(라이브러리 검증, 인증서 확인),
    원격 프록시 대상(관리자가 정함)
  - **가정:** 관리자를 신뢰합니다. 그래서 관리자가 정한 경로, 원격 주소, 인증서 검증 끄기는 위협으로 보지 않습니다. CodeQL
    Won't fix 근거를 경고 번호와 함께 표로 둡니다(#6, #8~#14, #17, #18, #21, #25~#27, #30, #34, PR #28의 경로 경고).
  - **범위 밖:** DoS의 완전한 방어, 호스트 침해
- [ ] **Step 5: README 두 파일에 "프로젝트 상태" 절을 넣습니다.** 내용은 다섯 가지입니다.
  - 1.0 전이라는 점
  - 지원 정책(최신 릴리스만)
  - 권장 용도: 시험, 내부 운영. 핵심 백업은 다른 저장소와 병행
  - Scorecard 배지
  - 위협 모델 링크
  과장 없이 씁니다.
- [ ] **Step 6: 확인합니다.**
  - `actionlint`가 있으면 돌리고, 없으면 `docker run --rm -v "$PWD":/repo -w /repo rhysd/actionlint:<고정> -color`로 돌립니다.
  - `bash test/helm/...`처럼 기존 검사 중 workflow를 보는 것이 있으면 함께 돌립니다.
  기대 결과: 오류 없음
- [ ] **Step 7: 커밋합니다.** `git commit -m "OpenSSF Scorecard, release SBOM and attestation, threat model, project status"`

### Task 9: 복제 모드 장시간 장애 시험

**Files:**
- Create: `test/chaos/replication-chaos.sh`
- Create: `test/chaos/README.md`(실행 방법, 통과 기준)
- Create: `.github/workflows/chaos.yml`
- Reuse: `test/smoke/replication/compose.yaml`, `test/smoke/replication/haproxy.cfg`, `test/smoke/s3-lib.sh`

**Interfaces:**
- Produces: `test/chaos/replication-chaos.sh`. 환경 변수 `CHAOS_DURATION`(기본 `2h`), `CHAOS_CONVERGE`(기본 `30m`),
  `CHAOS_SEED`(기본은 시각)를 받습니다. 끝나면 `chaos: ok` 또는 `chaos: FAIL <이유>`를 출력하고 종료 코드로 알립니다.

- [ ] **Step 1: 구성을 올립니다.**
  - smoke의 compose 구성(노드 3대 + HAProxy + PostgreSQL)을 씁니다.
  - 시험용 설정으로 `cluster.repairEvery: 2m`을 덮어씁니다. 환경 변수로 줄 수 없으면 compose override 파일을
    `test/chaos/`에 둡니다.
  - raw hosted 버킷 `chaos`와 Docker hosted 저장소를 만듭니다.
- [ ] **Step 2: 부하 루프를 씁니다(백그라운드).**
  - 비율은 S3 PutObject(1KiB~8MiB 무작위) 60%, DeleteObject 15%, 멀티파트(3파트, 5MiB) 15%, Docker push(작은 이미지 태그
    변경) 10%입니다.
  - 성공 응답을 받은 PUT은 `키 sha256`을 `written.log`에, 성공한 DELETE는 `deleted.log`에 적습니다.
  - 503(정족수 없음)은 실패로 세지 않고 기록만 합니다.
- [ ] **Step 3: 장애 루프를 씁니다(백그라운드, `CHAOS_SEED`로 재현 가능).**
  - 30~180초마다 다음 중 하나를 합니다.
    - (a) 노드 하나 `docker kill` → 20~120초 뒤 `start`
    - (b) 노드 하나 네트워크 끊기(`docker network disconnect`) → 되붙이기
    - (c) 드물게(10%): 디스크 비우기. smoke 검사 6과 같은 절차입니다. 노드를 멈추고,
      `POST /-/api/replicas/{id}/decommission`, 볼륨을 비우고, 다시 띄웁니다.
  - 한 번에 장애는 하나뿐입니다. 다음 장애 전에 이전 노드가 `/-/api/status/ready`로 돌아와야 합니다.
- [ ] **Step 4: 수렴과 판정을 씁니다.**
  - `CHAOS_DURATION`이 지나면 부하를 멈추고 장애를 모두 걷어냅니다.
  - `CHAOS_CONVERGE` 안에서 반복해 확인합니다. 모든 노드의 `GET /-/api/replicas`가 active이고 backlog가 0이어야 합니다.
    (b) `written.log`에서 지우지 않은 모든 키의 blob이 각 노드 디스크(`docker exec … sha256sum`)에 있고 sha256이 맞아야 합니다.
  - `deleted.log`의 모든 키는 각 노드에 직접 보낸 `HEAD`가 404여야 합니다.
  - 기한 안에 못 맞추면 `chaos: FAIL`과 함께 빠진 키, 노드, backlog 수를 출력하고, 각 노드의 로그를 `test/chaos/.work/`에
    남깁니다.
- [ ] **Step 5: 로컬에서 짧게 돌립니다.** `CHAOS_DURATION=10m CHAOS_CONVERGE=10m bash test/chaos/replication-chaos.sh` → `chaos: ok`
- [ ] **Step 6: `chaos.yml`을 만듭니다.**
  - `workflow_dispatch`이고, 입력은 `duration`(기본 `2h`), `converge`(기본 `30m`), `seed`입니다.
  - `timeout-minutes: 300`, `permissions: contents: read`
  - 실패하면 `test/chaos/.work/`를 artifact로 올립니다.
- [ ] **Step 7: `test/e2e.sh`의 검사 목록에는 넣지 않습니다(시간이 길어서).** `docs/guide.md`의 복제 모드 절에 "릴리스 전 장애
  시험" 한 줄과 실행 방법 링크를 넣습니다.
- [ ] **Step 8: 커밋합니다.** `git commit -m "Long-running chaos test for replication mode"`
