# Command Center 사용자 매뉴얼

Command Center에 처음 접속한 사람이 저장소를 찾고, 빌드 도구에 연결해 패키지를 받고 올리기까지를 차례대로 안내합니다. 서버를 설치하고 운영하는 방법은 [운영 가이드](guide.md)에 있습니다.

- [1. 시작하기 전에](#1-시작하기-전에)
- [2. 로그인과 화면 둘러보기](#2-로그인과-화면-둘러보기)
- [3. 저장소 고르기](#3-저장소-고르기)
- [4. 비밀번호 대신 쓸 토큰 만들기](#4-비밀번호-대신-쓸-토큰-만들기)
- [5. 빌드 도구 연결하기](#5-빌드-도구-연결하기)
- [6. 웹 화면에서 올리기](#6-웹-화면에서-올리기)
- [7. 찾기와 지우기](#7-찾기와-지우기)
- [8. S3로 파일 다루기](#8-s3로-파일-다루기)
- [9. 문제가 생겼을 때](#9-문제가-생겼을-때)

## 1. 시작하기 전에

관리자에게 다음 세 가지를 받아 두세요.

| 받을 것 | 예 | 쓰는 곳 |
|---|---|---|
| 서버 주소 | `https://cc.example.com` | 웹 화면, 모든 빌드 도구 설정 |
| 계정 | 사용자 이름과 비밀번호, 또는 회사 SSO(LDAP · OIDC · SAML) | 로그인 |
| 쓸 수 있는 저장소와 권한 | `maven-public` 읽기, `maven-releases` 올리기 | 빌드 도구 설정 |

이 매뉴얼의 예시는 서버 주소를 `<서버 주소>`로, 저장소 이름을 `maven-public`, `npm-all`처럼 흔히 쓰는 이름으로 적었습니다. 실제 이름은 웹 화면의 저장소 목록에서 확인하세요.

## 2. 로그인과 화면 둘러보기

브라우저에서 `<서버 주소>`를 열면 대시보드가 나옵니다.

1. 오른쪽 위 **로그인**을 누르고 사용자 이름과 비밀번호를 넣습니다. LDAP 계정도 같은 칸에 넣습니다. OIDC나 SAML로 회사 SSO를 쓰는 곳이면 로그인 창에 **…(으)로 로그인** 버튼이 함께 나옵니다.
2. 로그인하면 오른쪽 위 사용자 메뉴에서 **계정**, **API 토큰**, **S3 액세스 키**, **로그아웃**을 고를 수 있습니다.
3. 오른쪽 위의 **KO/EN** 버튼으로 언어를, 테마 버튼으로 밝게 · 어둡게를 바꿉니다.

왼쪽 사이드바의 WORKSPACE 묶음이 사용자가 주로 쓰는 메뉴입니다.

| 메뉴 | 하는 일 |
|---|---|
| 대시보드 | 주요 저장소와 바로가기 |
| 저장소 탐색 | 저장소 목록, 저장소 안의 폴더와 파일 |
| 검색 | 이름 · 버전으로 패키지 찾기 |
| 업로드 | 브라우저로 Maven · npm · PyPI 패키지 올리기(올릴 권한이 있을 때만 보임) |

권한이 없는 메뉴와 저장소는 보이지 않습니다. 찾는 저장소가 목록에 없으면 관리자에게 권한을 요청하세요.

로그인 세션은 일정 시간(기본 12시간) 쓰지 않거나 로그인한 지 7일이 지나면 끝납니다. 다시 로그인하면 됩니다.

## 3. 저장소 고르기

**저장소 탐색**에 나오는 저장소는 세 종류입니다.

| 유형 | 뜻 | 언제 쓰나 |
|---|---|---|
| **group** | 여러 저장소를 하나로 묶은 것 | **받을 때.** 사내 패키지와 공개 패키지를 한 주소로 받습니다. |
| **hosted** | 사내에서 올린 패키지를 보관 | **올릴 때.** 빌드 결과물을 여기에 올립니다. |
| **proxy** | Maven Central, npmjs 같은 공개 저장소를 대신 받아 보관 | 보통 직접 쓰지 않고 group을 통해 씁니다. |

받을 때는 group 주소를, 올릴 때는 hosted 주소를 쓰는 것이 기본입니다. group에 올리기 대상(hosted)이 지정되어 있으면 group 주소로 올려도 그 hosted에 저장됩니다.

저장소 주소는 `<서버 주소>/repository/<저장소 이름>/` 형식입니다. Docker만 다르게 `<서버 호스트>/<저장소 이름>/<이미지>`를 씁니다.

**설정을 복사해 쓰는 법:** 저장소 탐색에서 저장소 이름을 누르면 오른쪽에 저장소 정보와 **클라이언트 설정**이 나옵니다. 그 저장소에 맞는 `settings.xml`, `.npmrc`, `pip.conf`, `GOPROXY` 같은 설정을 복사 버튼으로 바로 가져갈 수 있습니다. 아래 5장의 예시보다 이 화면의 설정이 서버 주소와 저장소 이름까지 맞춰져 있어 정확합니다.

## 4. 비밀번호 대신 쓸 토큰 만들기

빌드 도구와 CI 설정 파일에는 로그인 비밀번호 대신 토큰을 넣으세요. 토큰은 비밀번호를 바꿔도 그대로 쓸 수 있고, 새어 나가면 그 토큰만 폐기하면 됩니다.

### API 토큰

1. 사용자 메뉴 → **API 토큰**을 엽니다.
2. 새 토큰을 만들면 `cc_…`로 시작하는 값이 **한 번만** 나옵니다. 바로 복사해 안전한 곳에 두세요. 다시 볼 수 없습니다.
3. 설정 파일에서 **비밀번호 자리에 토큰을** 넣습니다. 사용자 이름은 본인 사용자 이름 그대로입니다.

```text
사용자 이름: alice
비밀번호:   cc_xxxxxxxxxxxxxxxx
```

`Authorization: Bearer <토큰>` 헤더로도 쓸 수 있습니다. 토큰은 만료되지 않으며, 계정이 비활성화되면 함께 막힙니다. 토큰을 잃어버렸으면 지우고 새로 만드세요.

### 사용자 토큰(관리자가 켠 경우)

관리자가 사용자 토큰을 켜 두었다면, 사용자 이름 자리에 넣을 **이름 코드**와 비밀번호 자리에 넣을 **패스 코드**를 한 쌍으로 받을 수 있습니다. 설정 파일이 새어 나가도 계정 이름이 드러나지 않습니다. 관리자가 "사용자 토큰 필수"로 정한 곳에서는 저장소에 비밀번호로 접속할 수 없고 토큰만 받습니다.

## 5. 빌드 도구 연결하기

자주 쓰는 도구의 최소 설정입니다. `<사용자>`와 `<토큰>`은 4장에서 만든 값입니다. 서버가 `http://`이면 도구마다 따로 허용 설정이 필요할 수 있습니다(9장 참고). 여기 없는 포맷(Cargo, NuGet, RubyGems, Composer, Conda, Conan, R, APT, Yum, Swift, Terraform 등)은 운영 가이드의 [포맷별 클라이언트 설정](guide.md#포맷별-클라이언트-설정)을 보세요.

### Maven

`~/.m2/settings.xml`에 계정과 받을 주소를 넣습니다.

```xml
<settings>
  <servers>
    <server><id>commandcenter</id><username>&lt;사용자&gt;</username><password>&lt;토큰&gt;</password></server>
  </servers>
  <mirrors>
    <mirror><id>commandcenter</id><mirrorOf>*</mirrorOf>
      <url>&lt;서버 주소&gt;/repository/maven-public/</url></mirror>
  </mirrors>
</settings>
```

SNAPSHOT 의존성을 받아야 하면 클라이언트 설정 화면의 설정을 그대로 쓰세요. `central`을 SNAPSHOT이 켜진 채로 다시 선언하는 profile이 들어 있습니다.

올릴 때는 `pom.xml`에 올릴 저장소를 적고 `mvn deploy`를 실행합니다. `<id>`는 `settings.xml`의 `<server>`와 같아야 합니다.

```xml
<distributionManagement>
  <repository><id>commandcenter</id><url>&lt;서버 주소&gt;/repository/maven-releases/</url></repository>
  <snapshotRepository><id>commandcenter</id><url>&lt;서버 주소&gt;/repository/maven-snapshots/</url></snapshotRepository>
</distributionManagement>
```

이미 올린 릴리스 버전은 다시 올릴 수 없습니다(400). 새 버전 번호를 쓰세요.

### Gradle

`settings.gradle.kts`(또는 `build.gradle.kts`)에서 Maven 저장소로 지정합니다.

```kotlin
repositories {
    maven {
        url = uri("<서버 주소>/repository/maven-public/")
        credentials {
            username = providers.gradleProperty("ccUser").get()
            password = providers.gradleProperty("ccToken").get()
        }
    }
}
```

`~/.gradle/gradle.properties`에 `ccUser=<사용자>`, `ccToken=<토큰>`을 넣어 두면 빌드 파일에 비밀값이 남지 않습니다. 올릴 때는 `maven-publish` 플러그인의 `publishing.repositories`에 hosted 주소를 같은 방식으로 적습니다. `http://` 주소에는 `isAllowInsecureProtocol = true`가 필요합니다.

### npm · yarn · pnpm

```bash
npm config set registry <서버 주소>/repository/npm-all/
npm login --registry <서버 주소>/repository/npm-all/
```

`npm login`에 사용자 이름과 비밀번호를 넣으면 서버가 토큰을 발급해 `~/.npmrc`에 저장합니다. 이후 `npm install`, `npm publish`가 그대로 동작합니다. CI처럼 로그인할 수 없는 곳에서는 `.npmrc`에 API 토큰을 넣으세요.

```ini
registry=<서버 주소>/repository/npm-all/
//<서버 호스트>/repository/npm-all/:_authToken=<토큰>
```

- `npm publish`는 group에 지정된 hosted 저장소에 저장됩니다. 같은 버전은 다시 publish할 수 없습니다(403).
- yarn 4는 막 올린 지 하루가 안 된 버전을 기본으로 받지 않습니다. 사내 패키지를 바로 받으려면 `.yarnrc.yml`의 `npmPreapprovedPackages`에 넣으세요.

### PyPI(pip · uv · twine)

```bash
pip config set global.index-url <서버 주소>/repository/pypi-all/simple/
```

로그인 없이 읽을 수 없는 서버라면 주소에 계정을 넣거나(`https://<사용자>:<토큰>@<서버 호스트>/repository/pypi-all/simple/`) keyring을 쓰세요. 올릴 때는 twine으로 hosted 주소에 올립니다. 주소는 반드시 `/`로 끝나야 합니다.

```bash
twine upload --repository-url <서버 주소>/repository/pypi-hosted/ -u <사용자> -p <토큰> dist/*
```

### Docker

```bash
docker login <서버 호스트>                       # 사용자 이름과 토큰
docker pull <서버 호스트>/docker-all/nginx:1.29
docker tag app:1.0 <서버 호스트>/docker-hosted/team/app:1.0
docker push <서버 호스트>/docker-hosted/team/app:1.0
```

이미지 이름은 `<서버 호스트>/<저장소 이름>/<이미지 경로>:<태그>`입니다. 서버가 `https://`가 아니면 Docker 데몬의 `insecure-registries`에 서버 호스트를 넣어야 합니다.

### Helm

```bash
helm repo add cc <서버 주소>/repository/helm-all --username <사용자> --password <토큰>
helm repo update
helm install app cc/demo --version 1.0.0

# 차트 올리기
curl -u <사용자>:<토큰> --upload-file demo-1.0.0.tgz <서버 주소>/repository/helm-hosted/
```

OCI 방식(`helm push oci://…`)을 쓰려면 Docker 저장소 주소를 씁니다.

### Go

```bash
go env -w GOPROXY=<서버 주소>/repository/go-all
go env -w GONOSUMDB=example.com      # 사내 모듈 경로 접두사
```

사내 모듈은 공개 체크섬 DB에 없으므로 `GONOSUMDB`에 경로 접두사를 넣습니다. `GOPRIVATE`는 프록시를 건너뛰게 하므로 쓰지 마세요.

### raw(일반 파일)

설치 파일, 문서, 스크립트처럼 패키지 형식이 없는 파일은 raw 저장소에 경로 그대로 둡니다. 별도 클라이언트 없이 HTTP로 씁니다.

```bash
curl -u <사용자>:<토큰> -T installer.sh <서버 주소>/repository/raw-hosted/tools/installer.sh   # 올리기
curl -O <서버 주소>/repository/raw-hosted/tools/installer.sh                                  # 받기
curl -u <사용자>:<토큰> -X DELETE <서버 주소>/repository/raw-hosted/tools/installer.sh       # 지우기
```

같은 경로에 다시 올리면 기본 설정에서는 거부됩니다(400). 브라우저로 폴더 주소(`…/raw-hosted/tools/`)를 열면 파일 목록이 보입니다.

## 6. 웹 화면에서 올리기

빌드 도구 없이 파일 하나를 올릴 때는 **업로드** 메뉴를 씁니다. Maven, npm, PyPI hosted 저장소에 올릴 권한이 있을 때만 보입니다.

| 포맷 | 올리는 법 |
|---|---|
| Maven | 파일(여러 개 가능)과 Group ID, Artifact ID, Version, Packaging을 넣습니다. "이 좌표로 POM 파일 만들기"를 켜면 POM을 만들어 함께 올립니다. `.pom`을 같이 고르면 좌표를 거기서 읽습니다. |
| npm | `.tgz` 하나를 고르면 이름과 버전을 파일에서 읽어 보여 줍니다. |
| PyPI | wheel이나 sdist 하나를 고르면 이름과 버전을 파일 이름에서 읽습니다. 파일 안의 메타데이터와 다르면 거부됩니다. |

성공하면 "업로드했습니다."와 저장소 탐색으로 가는 링크가 나옵니다. 다른 포맷은 5장의 명령으로 올리세요.

## 7. 찾기와 지우기

### 찾기

- 오른쪽 위 검색창(`/` 키로 바로 이동)이나 사이드바의 **검색**에 이름이나 버전을 두 글자 이상 넣습니다.
- 이름은 대소문자를 가리지 않는 부분 일치입니다. 버전은 정확히 일치해야 하고, `1.2.*`처럼 `*`를 쓸 수 있습니다.
- Maven은 Group Id · Artifact Id, npm은 Scope · Name으로 좁혀 찾을 수 있습니다.
- 결과를 누르면 컴포넌트 정보와 함께 **패키지 사용**이 나옵니다. 도구를 고르면 `pom.xml` 의존성, `npm install`, `pip install` 같은 사용 예를 복사할 수 있습니다.
- group 저장소는 검색 대상이 아니고, 그 멤버 저장소에서 찾습니다. 한 번에 100개씩 나오며 "다음 결과 보기"로 이어서 봅니다.

### 지우기

잘못 올린 버전은 hosted 저장소에서 지울 수 있습니다. 그 저장소에 지울 권한(`delete`)이 있어야 합니다.

- 저장소 탐색이나 검색 결과에서 컴포넌트를 열고 **컴포넌트 삭제**를 누릅니다. Maven은 파일 화면의 **Asset 삭제**로 파일 하나만 지울 수도 있습니다.
- npm은 `npm unpublish <패키지>@<버전>`, raw는 `curl -X DELETE`로도 지웁니다.
- 지운 버전과 같은 번호로 다시 올릴 수는 있지만, 내용이 다르면 이미 받아 둔 쪽의 잠금 파일(`package-lock.json`, `go.sum` 등)과 맞지 않아 설치가 실패합니다. 새 버전 번호를 쓰세요.

## 8. S3로 파일 다루기

관리자가 S3 호환 API를 켜 두었다면, aws CLI · rclone · restic · Velero 같은 S3 도구로 raw 저장소에 파일을 올리고 받을 수 있습니다. 켜져 있는지는 사용자 메뉴의 **S3 액세스 키** 화면에서 알 수 있습니다. 꺼져 있으면 안내만 나옵니다.

- **버킷 = raw hosted 저장소.** 버킷은 웹 화면에서 raw hosted 저장소로 만들어 둔 것을 씁니다. S3 도구로 버킷을 만들거나 지울 수는 없으니 관리자에게 저장소를 요청하세요.
- **같은 파일.** S3로 올린 객체는 `<서버 주소>/repository/<저장소>/<키>`로도 받을 수 있고, 반대도 됩니다.
- **권한.** 키는 만든 사람의 저장소 권한을 그대로 씁니다.

### 키 만들기

1. 사용자 메뉴 → **S3 액세스 키** → **새 키 만들기**를 누릅니다.
2. 액세스 키 ID와 비밀 키, 바로 붙여 넣을 aws CLI · rclone 설정이 **한 번만** 나옵니다. 창을 닫으면 비밀 키는 다시 볼 수 없습니다.
3. 화면에 나온 S3 주소(예: `http://cc.example.com:9000`)를 endpoint로 씁니다. 한 사람이 키를 10개까지 만들 수 있습니다.

### aws CLI 예

```bash
export AWS_ACCESS_KEY_ID=<액세스 키 ID> AWS_SECRET_ACCESS_KEY=<비밀 키>
export AWS_DEFAULT_REGION=us-east-1 AWS_ENDPOINT_URL=<S3 주소>
aws s3 cp ./backup.tar.gz s3://backup/2026/
aws s3 ls s3://backup/2026/
```

### rclone 예

```ini
# ~/.config/rclone/rclone.conf
[cc]
type = s3
provider = Other
endpoint = <S3 주소>
region = us-east-1
access_key_id = <액세스 키 ID>
secret_access_key = <비밀 키>
```

```bash
rclone copy ./site cc:backup/site
```

S3 도구에서 주소 방식을 **path style**로 두어야 합니다(`버킷.호스트` 형식은 지원하지 않습니다). region은 관리자가 따로 정하지 않았다면 `us-east-1`입니다. boto3, s3cmd, Velero, CloudNativePG 백업 설정은 운영 가이드의 [S3 호환 API](guide.md#s3-호환-api)에 있습니다.

## 9. 문제가 생겼을 때

| 증상 | 원인과 해결 |
|---|---|
| **401 Unauthorized** | 계정이나 토큰이 틀렸거나 빠졌습니다. 토큰이 폐기되었을 수도 있으니 새 토큰을 만들어 넣으세요. API 토큰을 Basic 인증에 쓸 때는 사용자 이름이 토큰 주인과 같아야 합니다. |
| 웹 화면에서 업로드만 401 | 브라우저가 저장소 주소에 대해 예전 로그인 정보를 기억하고 있습니다. 브라우저에 저장된 이 사이트의 로그인 정보를 지우고 다시 시도하세요. |
| **403 Forbidden** | 로그인은 됐지만 그 저장소에 권한이 없습니다. 관리자에게 필요한 권한(읽기 · 올리기 · 지우기)과 저장소 이름을 알려 주세요. npm에서 같은 버전을 다시 publish해도 403입니다. |
| **400 Bad Request** | 이미 있는 릴리스 버전이나 경로를 다시 올렸거나, 패키지 내용이 규칙에 맞지 않습니다. Maven · Gradle 로그에는 코드만 나오므로 같은 요청을 `curl`로 보내 응답 본문의 이유를 확인하세요. |
| **404 Not Found** | 저장소 이름이나 경로가 틀렸거나, 그 버전이 없습니다. group 저장소는 멤버 순서대로 찾으므로 사내 패키지와 같은 이름의 공개 패키지가 가려질 수 있습니다. |
| **413 Payload Too Large** | 업로드 크기 한도(기본 1024 MiB)를 넘었습니다. 더 큰 파일이 필요하면 관리자에게 요청하세요. |
| **429 Too Many Requests** | 로그인을 여러 번 실패해 잠시 막혔습니다. 잠깐 기다렸다가 맞는 비밀번호나 토큰으로 다시 시도하세요. |
| **503 Service Unavailable** | 저장소가 점검 중(Offline)이거나 서버가 잠시 바쁩니다. 잠시 뒤 다시 시도하고, 계속되면 관리자에게 알리세요. |
| 인증서 오류(`x509`, `PKIX`, `certificate verify failed`) | 서버가 사내 CA 인증서를 씁니다. 관리자에게 CA 인증서를 받아 OS나 도구(Java `cacerts`, `NODE_EXTRA_CA_CERTS`, pip `--cert`)에 등록하세요. |
| `http://` 주소가 거부됨 | 서버가 HTTPS가 아니면 도구마다 허용 설정이 필요합니다: Gradle `isAllowInsecureProtocol = true`, pip `trusted-host`, Docker `insecure-registries`, yarn 4 `unsafeHttpWhitelist`, dotnet `--allow-insecure-connections`. |
| S3 `SignatureDoesNotMatch` | endpoint 주소, region, path style 설정을 확인하세요. 프록시를 거친다면 `Host` 헤더가 바뀌지 않아야 합니다. |
| S3 `RequestTimeTooSkewed` | 내 컴퓨터 시계가 서버와 15분 넘게 다릅니다. 시계를 맞추세요. |

관리자에게 문의할 때는 다음을 함께 보내면 빨리 해결됩니다.

- 실행한 명령이나 누른 메뉴
- 오류 메시지와 HTTP 상태 코드
- 저장소 이름, 사용자 이름(비밀번호와 토큰은 보내지 마세요)
- 일어난 시각
