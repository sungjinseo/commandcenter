# 업로드 방화벽 설계 (hosted 저장소의 최소 방어막)

날짜: 2026-12-29 · 상태: 검토 반영본

## 왜 만드는가

hosted 저장소 업로드를 개발자들에게 연다. 지금 방화벽(OSV)은 proxy가 내주는
파일에만 걸리고, hosted는 평가해서 보고만 한다. 개발자가 올리는 파일이 다른
사람의 빌드로 퍼지기 전에 막는 최소한의 관문이 필요하다.

개발자가 올리는 것은 두 종류다.

- **외부 라이브러리**: 밖에서 받아 손으로 올리는 공개 패키지(예: Spring Boot 신버전).
- **사내 라이브러리**: 팀이 빌드한 패키지.

설치 환경은 두 가지이고, 한 설치가 둘 사이를 오가지는 않는다.

- **인터넷이 되는 설치**: 공식 저장소와 바로 대조한다.
- **인터넷이 안 되는 설치(폐쇄망)**: trivy.db처럼 바깥에서 만든 데이터를 관리자가 들여와 대조한다.
  취약점 데이터는 지금처럼 OSV 덤프를, 체크섬은 이 설계의 "체크섬 묶음"을 들여온다.

## 목표

1. hosted 업로드에 OSV 검사(악성 패키지, 심각도 기준, allowList)를 건다.
2. 외부 라이브러리 저장소: 올라온 파일이 공식 배포본과 같은지 체크섬으로 대조한다.
   공식 배포본에 없거나 내용이 다르면 거부하고, 대조할 근거가 없으면 "검증 대기"로 붙잡는다.
3. 폐쇄망: 인터넷이 되는 PC에서 반입할 파일 폴더로 체크섬 묶음을 만들고, 관리자가 폐쇄망 서버에 들여온다.
4. 사내 라이브러리 저장소: 정해 둔 이름 공간(예: `com.회사.*`, `@회사/*`)만 올릴 수 있게 해서
   공개 패키지 이름으로 group에서 진짜 패키지를 가리는 것(의존성 혼동)을 막는다.
5. 막지 않고 기록만 하는 시범(audit) 모드로 먼저 돌려 볼 수 있다.

## 하지 않는 것

- 라이선스 정책, 공개된 지 얼마 안 된 버전 보류, 업로드 파일 속 비밀번호·키 검사(나중에 따로).
  라이선스는 나중에 넣는다면 패키지 메타데이터(SPDX)로 시작한다(데이터 구매 불필요).
- 이미 올라와 있는 파일을 소급해 거부하는 것. 기존 파일은 지금처럼 hosted 평가가 보고한다.
- Maven, npm, PyPI 밖의 포맷에 대한 체크섬 대조.
- 인터넷이 되는 Command Center에서 체크섬 묶음을 내보내는 기능(묶음은 CLI로만 만든다).
- 묶음 파일의 서명. 들여오기는 관리자만 하고, 반입 경로의 무결성은 운영 절차(해시 확인)로 지킨다.

## 실패로 보는 것

- 대조하지 못한 외부 라이브러리가 아무 표시 없이 통과하는 것.
- 개발자가 왜 막혔는지 모르는 것. 거부와 검증 대기 응답은 이유를 본문에 담는다.
- 방화벽을 켜는 순간 기존 빌드가 갑자기 깨지는 것. 그래서 audit 모드가 있다.
- 개발자가 파일과 체크섬을 함께 들고 와서 스스로 검증을 통과시키는 것.
  체크섬 묶음은 관리자만 들여온다.

## 고른 방법

검토한 방법은 세 가지다.

- **A. 지금 방화벽을 hosted 업로드까지 넓히기**: OSV 검사, 이름 공간 규칙, audit 모드.
  작지만 버전은 진짜인데 내용이 바뀐 jar를 못 거른다.
- **B. A에 공식 배포본 대조 추가 (선택)**: 외부 라이브러리 저장소의 파일을 공식 체크섬과 맞춰 본다.
- **C. Sonatype급 정책 엔진**: B에 라이선스, 신규 버전 보류, 비밀 검사까지. "최소한의 방어막"을 넘는다.

사용자가 B를 골랐다. 손으로 들여오는 외부 라이브러리에서 가장 실질적인 위험이
공식 배포본과 다른 파일이기 때문이다.

폐쇄망의 체크섬 근거는 세 가지를 검토했다: (1) 반입할 파일 폴더로 CLI가 묶음을 만든다,
(2) 인터넷이 되는 Command Center에서 내보낸다, (3) 둘 다. 사용자가 (1)을 골랐다.
인터넷 쪽에 Command Center 서버가 없어도 되고, 파일을 반입하는 사람이 같은 폴더로 한 번 더 실행하면 된다.

## 설계

### 설정

hosted 저장소에도 `firewall` 키를 허용하고 필드를 더한다(지금 `validateFirewall`은 proxy만 허용하므로 바꾼다).

```yaml
- name: maven-thirdparty
  format: maven
  type: hosted
  firewall:
    enabled: true
    mode: enforce            # enforce(기본) | audit
    blockMalicious: true     # proxy와 같은 뜻
    blockSeverityAtLeast: high
    allowList: []
    verify: true             # 외부 라이브러리 저장소: 공식 배포본 대조
    verifyAgainst: maven-central   # 선택. 같은 포맷의 proxy 저장소. 인터넷이 되는 설치에서 원격 대조에 쓴다
- name: maven-internal
  format: maven
  type: hosted
  firewall:
    enabled: true
    namespaces: ['^com\.example\.']  # 사내 라이브러리 저장소
```

- `verify`와 `namespaces`는 함께 쓸 수 없다(한 저장소는 외부용이거나 사내용이다). 둘 다 없으면 OSV 검사만 한다.
- `verify`는 maven, npm, pypi만 된다(그 밖은 400). `verifyAgainst`는 같은 포맷의 proxy여야 하고,
  그 proxy의 원격 URL, 인증, HTTP 프록시, 신뢰 저장소, 캐시를 쓴다. `verifyAgainst`가 없으면
  들여온 체크섬 묶음만 근거로 쓴다(폐쇄망 설치의 설정).
- `namespaces`는 컴포넌트 좌표 이름에 맞추는 RE2 정규식이다. 좌표는 `vuln.FromComponent`의
  `Coordinate()`와 같은 형식(Maven은 `groupId:artifactId`, npm 스코프는 `@scope/name`)이다.
  `namespaces`와 hosted `firewall`은 OSV 대상 포맷(`config.FirewallFormats`: npm, pypi, maven, go, cargo,
  nuget, rubygems, composer, conan, r)에만 쓸 수 있다. 의존성 혼동이 일어나는 패키지 관리자가 이 포맷들이고,
  나머지 포맷까지 넓히면 업로드 처리기 수가 두 배가 된다(계획 단계 결정).
- `mode`는 proxy에도 적용된다. proxy의 audit 모드는 기록만 하고 파일을 내준다.
- REST(Command Center 확장 필드), 웹 UI 저장소 편집, config.yaml 모두 같은 필드.

### 판정 저장 (새 표)

지금 `firewall_quarantine`은 요청마다 OSV로 다시 판정한 결과의 기록일 뿐이고 상태를 지키지 않는다.
업로드 판정은 파일 단위로 저장하는 새 표에 둔다.

`upload_verdicts(repo, path, sha256, coordinate, version, state, reason, detail, uploaded_by, created_at, updated_at)`,
키는 `(repo, path)`.

- `state`: `passed`, `pending`, `rejected`, `released`, `audit`.
- `reason`: `vulnerability`, `namespace`, `checksum-mismatch`, `not-upstream`, `no-evidence`.
- 파일을 다시 올리거나 지우면 그 행도 바뀌거나 지워진다. Maven 한 버전의 jar, pom, sources는 각각 행이다.
  화면과 API는 좌표·버전으로 묶어 보여 준다.

### 올릴 때 (hosted, enforce 모드)

포맷 업로드 처리기가 파일을 저장하기 전에, 순서대로:

1. **이름 공간**(`namespaces`): 맞지 않으면 403, 본문에 허용된 이름 공간. 저장하지 않는다.
2. **OSV**: proxy 방화벽과 같은 판정(`Blocking`). 걸리면 403, 본문에 권고 ID. 저장하지 않는다.
   온라인 조회 실패는 로컬 DB로만 판정한다(proxy와 같다).
3. **공식 배포본 대조**(`verify`): 아래 규칙. 다르면 403(`checksum-mismatch`), 공식 배포본에 없으면
   403(`not-upstream`). 저장하지 않는다. 근거를 얻지 못하면 저장하고 `pending`(`no-evidence`).

`pending` 파일의 업로드 응답은 포맷이 원래 주는 성공 응답이다(Maven deploy 같은 클라이언트가 멈추지 않게).
본문이나 헤더에 검증 대기임을 알린다(포맷이 허용하는 범위에서). 내려받으면 403 "검증 대기".

audit 모드에서는 거부와 대기 대신 `audit` 상태와 이유를 기록하고 통과시킨다.

외부 라이브러리 저장소(`verify`)에서는 웹·REST 업로드의 POM 자동 생성(`generate-pom`)을 400으로 거부하고
공식 POM을 함께 올리라고 안내한다. 생성된 POM은 공식본과 맞지 않고 의존성 정보도 없기 때문이다.

### 공식 배포본 대조

| 포맷 | 대조하는 파일 | 공식 체크섬 |
|------|---------------|-------------|
| maven | 업로드된 파일 전부(jar, pom, war, sources, javadoc, module, asc 등). 서버가 만드는 체크섬 파일·`maven-metadata.xml`은 제외 | 원격의 `<경로>.sha1` |
| npm | tarball | 원격 패키지 문서의 `versions[v].dist.integrity`(sha512), 없으면 `shasum`(sha1) |
| pypi | wheel/sdist | 원격 simple 인덱스 링크의 `#sha256=` |

근거를 찾는 순서:

1. **들여온 체크섬 묶음**에 그 파일이 있으면 그것으로 판정한다.
2. `verifyAgainst` proxy의 **캐시**에 같은 경로의 파일이 있으면 그 체크섬과 비교한다.
3. `verifyAgainst` proxy의 **원격**에 묻는다(시간 제한 15초). 404·410이면 `not-upstream`으로 거부.
4. 위에서 근거를 못 얻으면(연결 실패, 5xx, proxy offline·blocked, `verifyAgainst` 없음) `pending`.

묶음에 있는데 체크섬이 다르면 `checksum-mismatch`. 묶음에 없다는 사실만으로는 거부하지 않는다(`pending`).

### 체크섬 묶음 (폐쇄망)

**만들기**: 인터넷이 되는 PC에서 서브커맨드 하나로 만든다.

```
commandcenter checksum-bundle -format maven -dir ./spring-boot-3.5 -out springboot.ccsum
commandcenter checksum-bundle -format npm   -dir ./npm-tarballs   -out npm.ccsum
commandcenter checksum-bundle -format pypi  -dir ./wheels         -out pypi.ccsum
```

- `-dir`의 파일에서 좌표를 읽는다. Maven은 저장소 레이아웃 경로(`org/springframework/.../x.jar`)이고,
  레이아웃이 아닌 평평한 폴더는 jar 옆의 pom(또는 jar 안의 `META-INF/maven/**/pom.properties`)으로 좌표를 찾는다.
  npm은 tarball 안의 `package.json`, PyPI는 파일 이름 규칙(wheel/sdist).
- 각 파일의 공식 체크섬을 공식 저장소(`-remote`, 기본 Maven Central, registry.npmjs.org, pypi.org)에서 받는다.
  사내 미러를 쓰려면 `-remote`를 준다. HTTP 프록시는 환경 변수를 따른다.
- 받은 공식 체크섬과 폴더의 파일을 미리 비교해서, 다르거나 공식 배포본에 없는 파일은 묶음에 넣지 않고
  화면에 줄로 알린다(종료 코드 1). 반입 전에 손상·위조를 발견하게 하기 위해서다.
- 묶음은 JSON Lines 하나(gzip 가능): 첫 줄 헤더(`version`, `created`, `remote`, `tool version`), 이어서
  파일마다 `{format, path, coordinate, version, sha1, sha256, sha512(있으면)}`. 사람이 열어 볼 수 있다.
  끝에 묶음의 sha256을 출력해 반입 절차에서 대조하게 한다.

**들여오기**: 관리자만. `POST /-/api/firewall/checksums/import`(본문이 묶음 파일), 웹 UI 방화벽 화면의 버튼.

- 크기 제한은 OSV 가져오기와 같은 방식(`maxImportMiB`와 `maxUploadMiB` 중 작은 값).
- 체크섬은 표 `upstream_checksums(format, path, sha1, sha256, sha512, coordinate, version, bundle, imported_at)`,
  키 `(format, path)`에 넣는다. 같은 경로가 다른 체크섬으로 다시 들어오면 덮어쓰지 않고 그 줄을 거부해 알린다.
- 들여오기가 끝나면 그 포맷의 `pending` 파일을 곧바로 다시 대조한다.
- 활동 이벤트 `firewall.checksums.import`.

### 검증 대기 풀기

- 예약 작업 `firewall.verify-pending`이 `pending`을 다시 대조한다(인터넷이 되는 설치에서 일시적인 원격 실패용.
  폐쇄망은 묶음을 들여올 때 다시 대조한다). 같으면 `passed`, 다르면 `rejected`(파일은 남기되 계속 403. 관리자가 지운다).
- 관리자 해제는 그 파일의 sha256만 승인한다(`released`). 버전 전체를 allowList에 넣지 않는다.
  allowList는 악성·취약점 판정까지 면제하기 때문이다. 같은 경로에 다른 내용이 다시 올라오면 다시 판정한다.
- 취약점(`vulnerability`)으로 막힌 것은 지금처럼 allowList 해제를 쓴다(그 목적이 맞다).
- 목록: `GET /-/api/firewall/uploads?repository=&state=`. 해제: `POST /-/api/firewall/uploads/release`(admin).
  기존 `/-/api/firewall/quarantine`은 proxy용으로 그대로 둔다.

### 내려받을 때

hosted의 다운로드(group 경유 포함)에서:

- `upload_verdicts`가 `pending`이거나 `rejected`이면 403과 이유. 이 확인은 DB 조회 실패 시 막는다(fail closed).
- OSV 판정(나중에 알려진 취약점)은 지금 proxy와 같은 `Firewall`로 하고, fail open도 지금과 같다.

### 이벤트

- 처음 거부·격리될 때 `firewall.blocked`에 이유와 저장소 유형을 더한다.
- `pending`이 풀리면 `firewall.verified`, `rejected`로 바뀌면 `firewall.blocked`.

## 제약

- 업로드 경로의 성능: 원격 대조는 업로드마다 HTTP 요청 1~2개, 시간 제한 15초.
- 노드 여러 대: 판정과 체크섬은 DB에 있으므로 모든 노드에 같다. 예약 작업은 지금처럼 하나만 돈다.
- 스키마: 새 표 두 개(`upload_verdicts`, `upstream_checksums`). 1.0.0 전이라 이전 호환은 느슨해도 된다.
- 기존 `Release`는 proxy만 받는다. hosted 해제는 위의 새 API다.
- 문서: 운영 가이드 "취약점 데이터와 방화벽(OSV)"과 "저장소 키", 사용자 매뉴얼 "문제가 생겼을 때"(403 이유와 검증 대기)를 함께 고친다.

## 남겨 둔 결정 (구현하는 사람이 정함)

- 업로드 처리기 안에서 판정을 넣는 정확한 자리(포맷마다 저장 직전의 공통 지점).
- `pending` 업로드 응답에 검증 대기를 알리는 방법(헤더 이름 등).
- 예약 작업 주기의 기본값과 설정 이름.
- 묶음 파일 확장자와 gzip 여부의 기본값.
