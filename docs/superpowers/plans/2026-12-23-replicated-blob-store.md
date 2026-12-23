# 노드 간 blob 복제 구현 계획

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 노드 3대가 각자의 로컬 디스크만 쓰고 파일 blob store를 서로 복제해, 공유 `dataDir` 없이 active-active 고가용성으로 동작하게 한다.

**Architecture:** `internal/blob`에 로컬 `dir` backend를 감싸는 `replicated` backend를 둔다. 쓰기는 정족수 `max(과반, 2)`의 `active` 복제본에 저장되어야 성공이다. 빠진 사본은 DB의 대기열과 주기적인 전체 점검으로 채운다. 노드끼리는 내부 포트(`cluster.listen`)에서 HMAC 서명 HTTP로 통신한다. 업로드 세션은 시작한 노드에 남기고, 다른 노드가 받은 요청은 그 노드로 그대로 넘긴다.

**Tech Stack:** Go 1.27(표준 라이브러리 `crypto/hkdf`, `net/http/httputil`), PostgreSQL, Helm.

**Spec:** `docs/superpowers/specs/2026-12-23-replicated-blob-store-design.md`

## Global Constraints

- 복제 모드(`cluster.replication: true`)가 꺼져 있으면 지금의 코드 경로, probe, 헬스 체크, 성능이 그대로다. 모든 태스크는 "꺼진 경우 기존 테스트가 그대로 통과"를 지킨다.
- 쓰기 정족수 = `max(floor(active/2)+1, 2)`. `joining` 사본은 세지 않는다. 자기 자신도 센다.
- 성공(2xx)으로 응답한 쓰기는 2개 이상의 `active` 복제본에 있다.
- DB가 참조하는 blob은 어떤 경로로도 마지막 사본까지 지우지 않는다. 지우는 판단은 `GCStore`와 같은 조건(복구 모드, 저널 보존 집합, `gcScope`, 진행 중인 이동)을 따른다.
- 복제본 ID 파일: `<dataDir>/replica-id`. 같은 ID에 살아 있는 다른 노드가 있으면 시작을 거부한다.
- 복제 모드는 비밀값 키가 필수다. 없으면 시작을 거부한다.
- 복제 대상: default store와 이름 붙은 파일 store, 그 meta 객체. S3/Azure/GCS store와 `tmp/`는 복제하지 않는다.
- 노드 간 인증: 비밀값 키에서 HKDF-SHA256(info `"commandcenter cluster v1"`)으로 파생한 키의 HMAC-SHA256. 타임스탬프 허용 창은 ±5분.
- 새 구조 버전 `schemaVersion = 10`. 테이블은 expand-only로 추가하고, 첫 복제본이 등록될 때 `raiseCompat(ctx, q, 10)`.
- Go 명령은 `bash scripts/go.sh <args>`로 돌린다(로컬 Go 없음, PostgreSQL 컨테이너를 띄운다).
- 커밋 메시지 끝: `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`

## Review Focus

1. **피어가 느리거나 응답 도중 끊김:** 피어 쓰기에 시간 제한(기본 30초 + 바이트당 여유)이 없으면 업로드가 멈춘다. 정족수를 채우면 느린 피어를 기다리지 않고 대기열로 넘겨야 한다. → Task 5 `TestReplicatedPutSlowPeerQueued`
2. **피어가 같은 sha에 다른 내용(손상된 사본)을 갖고 있음:** 받는 쪽과 읽는 쪽 모두 sha256과 크기를 검증해야 한다. 손상된 사본으로 읽기가 대체되면 안 된다. → Task 4 `TestInternalPutRejectsWrongDigest`, Task 5 `TestReplicatedOpenSkipsCorruptPeer`
3. **같은 blob을 두 노드가 동시에 업로드(중복 제거 경합):** 사본이 이중으로 생기거나 mtime 갱신이 빠지면 안 된다. → Task 5 `TestReplicatedConcurrentSameBlob`
4. **디스크가 가득 찬 피어:** 그 피어의 실패가 업로드 실패(`ErrDiskFull`)로 번지면 안 된다. 정족수만 채우면 성공이고, 상태 검사가 그 피어를 보여 줘야 한다. → Task 5 `TestReplicatedPutPeerDiskFull`
5. **세션 주인이 `decommissioned`이거나 알 수 없는 복제본:** 넘길 대상이 없으면 무한 재시도나 500이 아니라 `BLOB_UPLOAD_UNKNOWN`/`NoSuchUpload`. → Task 9 `TestForwardOwnerGone`

---

## 파일 구조

| 파일 | 역할 |
|---|---|
| `internal/config/config.go` | `Cluster` 설정 절 |
| `internal/meta/replicas.go` (새) | `replicas`, `replication_backlog`, `upload_sessions` 테이블 접근 |
| `internal/meta/dialect.go`, `meta.go` | DDL과 `schemaVersion = 10` |
| `internal/cluster/` (새 패키지) | 복제본 ID 파일, 서명, 피어 클라이언트, 내부 HTTP 핸들러, 요청 넘기기 |
| `internal/blob/replicated.go` (새) | `replicated` backend |
| `internal/repo/store.go` | 복제 모드에서 파일 store를 `replicated`로 열기 |
| `internal/app/replication.go` (새) | 연결: 등록, 복구 작업자, 상태 검사, 지표 |
| `internal/app/app.go` | 리스너, GC 연동 |
| `internal/format/docker/blobs.go`, `internal/s3api/multipart.go` | 세션 등록 |
| `internal/nexusapi/nexusapi.go`, `internal/ui/` | 준비 상태 분리, 복제본 API와 화면 |
| `deploy/helm/commandcenter/` | 복제 모드 |
| `docs/guide.md` | 운영 안내 |
| `test/smoke/s3-backup-tools.sh` (새), `test/smoke/replication-smoke.sh` (새) | smoke |

---

### Task 0: barman-cloud와 Velero 호환성 확인 (복제와 무관, 병행 가능)

**Files:**
- Create: `test/smoke/s3-backup-tools.sh`
- Modify: `.github/workflows/smoke.yml`(수동 smoke 워크플로에 항목 추가), `docs/guide.md`("S3 호환 API" 절의 도구 목록)

**Interfaces:**
- Consumes: 지금의 `test/smoke/s3-smoke.sh`가 CC를 띄우고 S3 키를 만드는 방식(그대로 복사하지 말고 공통 부분은 함수로 뽑아 source).
- Produces: 확인된 S3 기능 차이 목록(있으면). 이 태스크의 결과물로 이슈를 따로 만든다.

- [ ] **Step 1: 스크립트 작성.** 한 대짜리 CC(PostgreSQL 포함)를 docker로 띄우고 raw hosted 저장소 `backups`를 버킷으로 쓴다.
  - barman-cloud: `ghcr.io/cloudnative-pg/postgresql` 이미지에 든 `barman-cloud-backup`/`barman-cloud-wal-archive`/`barman-cloud-restore`로 PostgreSQL 컨테이너 하나를 백업하고, 새 컨테이너에 복원해 테이블 행 수를 비교한다. `--endpoint-url http://cc:9000`, 경로 방식.
  - Velero: `velero/velero` 이미지와 `velero/velero-plugin-for-aws`로 kind 클러스터의 네임스페이스 하나(ConfigMap 2개)를 백업, 삭제, 복원하고 ConfigMap 내용을 비교한다. BackupStorageLocation `s3ForcePathStyle: "true"`, `s3Url: http://<cc>:9000`, `region: us-east-1`.
- [ ] **Step 2: 실행.** Run: `bash test/smoke/s3-backup-tools.sh` Expected: `barman-cloud: ok`, `velero: ok`.
- [ ] **Step 3: 실패하면** 실패한 S3 요청(CC 로그의 `api=s3` 행)을 모아 차이 목록을 만들고 사용자에게 보고한다. 이 계획 안에서 고치지 않는다.
- [ ] **Step 4: Commit** `test(s3): smoke barman-cloud and Velero against the S3 API`

---

### Task 1: `cluster` 설정 절

**Files:**
- Modify: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  ```go
  type Cluster struct {
      Replication  bool       `yaml:"replication"`
      Listen       string     `yaml:"listen"`       // 기본 ":8082"
      AdvertiseURL string     `yaml:"advertiseURL"` // 환경 변수 COMMANDCENTER_CLUSTER_ADVERTISE_URL이 우선
      TLS          ClusterTLS `yaml:"tls"`
      RepairEvery  Duration   `yaml:"repairEvery"`  // 전체 점검 주기, 기본 24h
      RepairRateMiB int       `yaml:"repairRateMiB"` // 복구 수신 속도 상한, 기본 100
  }
  type ClusterTLS struct{ CertFile, KeyFile, CAFile string }
  // Config에 추가: Cluster Cluster `yaml:"cluster"`
  ```

- [ ] **Step 1: 실패하는 테스트.** `TestClusterConfig`: (a) 절이 없으면 `Replication=false`이고 다른 검증을 하지 않는다. (b) `replication: true`에 `advertiseURL`이 없으면 Parse 오류 `cluster.advertiseURL is required with cluster.replication`. (c) `advertiseURL`이 `http`/`https` 절대 URL이 아니면 오류. (d) `listen` 기본값 `":8082"`, `repairEvery` 기본 24h, `repairRateMiB` 기본 100. (e) `tls.certFile`과 `tls.keyFile`은 둘 다 있거나 둘 다 없어야 한다. (f) 환경 변수가 파일 값을 덮어쓴다(이 검사는 `app` 쪽이 환경을 읽는다면 그쪽 테스트로 옮긴다. 기존 `databaseEnv` 처리 방식을 따른다).
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/config -run TestClusterConfig` Expected: FAIL(필드 없음)
- [ ] **Step 3: 구현.** 기본값은 `DataDir` 기본값을 채우는 곳(`config.go:541` 근처)에서 채운다.
- [ ] **Step 4:** 같은 명령 Expected: PASS
- [ ] **Step 5: Commit** `config: cluster section for blob replication`

---

### Task 2: DB 테이블과 접근 함수

**Files:**
- Create: `internal/meta/replicas.go`, `internal/meta/replicas_test.go`
- Modify: `internal/meta/dialect.go`(DDL), `internal/meta/meta.go`(`schemaVersion = 10`과 주석, `schemaCompat`은 7 그대로), `TestSchemaCompat`의 표

**Interfaces:**
- Produces:
  ```go
  type ReplicaState string // "joining", "active", "decommissioned"
  type Replica struct {
      ID, AdvertiseURL, NodeID string
      State                    ReplicaState
      LastSeen, CreatedAt      time.Time
      Alive                    bool // LastSeen이 NodeTTL보다 최근
  }
  func (d *DB) RegisterReplica(ctx context.Context, id, advertiseURL, nodeID string) (Replica, error)
  func (d *DB) TouchReplica(ctx context.Context, id, nodeID string) error           // 하트비트마다
  func (d *DB) ListReplicas(ctx context.Context) ([]Replica, error)
  func (d *DB) SetReplicaState(ctx context.Context, id string, s ReplicaState) error
  var ErrReplicaInUse = errors.New("replica is in use by another live node")

  type BacklogItem struct{ Store, SHA256, Replica string; Queued time.Time }
  func (d *DB) QueueReplication(ctx context.Context, items []BacklogItem) error     // 같은 키는 한 번
  func (d *DB) TakeBacklog(ctx context.Context, replica string, limit int) ([]BacklogItem, error)
  func (d *DB) DoneBacklog(ctx context.Context, items []BacklogItem) error
  func (d *DB) BacklogLen(ctx context.Context) (map[string]int64, error)            // 복제본별

  type UploadSession struct{ ID, Kind, Repo, Replica string; Started time.Time } // Kind: "docker", "s3"
  func (d *DB) StartUploadSession(ctx context.Context, s UploadSession) error
  func (d *DB) UploadSessionOwner(ctx context.Context, kind, id string) (replica string, err error) // 없으면 ErrNotFound
  func (d *DB) EndUploadSession(ctx context.Context, kind, id string) error
  func (d *DB) ListUploadSessions(ctx context.Context, kind, repo string) ([]UploadSession, error)
  func (d *DB) ExpireUploadSessions(ctx context.Context, olderThan time.Time) (int, error)

  // 복구의 전체 점검용: repos가 참조하는 서로 다른 blob을 sha 순서로 흘려보낸다.
  func (d *DB) StreamBlobsInRepos(ctx context.Context, repos []string, fn func(sha string, size int64) error) error
  ```
- DDL:
  - `replicas(id TEXT PK, advertise_url TEXT, node_id TEXT, state TEXT, last_seen BIGINT, created_at BIGINT)`
  - `replication_backlog(store TEXT, sha256 TEXT, replica TEXT, queued_at BIGINT, PRIMARY KEY(replica, store, sha256))`
  - `upload_sessions(kind TEXT, id TEXT, repo TEXT, replica TEXT, started_at BIGINT, PRIMARY KEY(kind, id))`
  - 모든 TEXT는 기존처럼 `COLLATE "C"`.

- [ ] **Step 1: 실패하는 테스트**(`metatest`로 실제 PostgreSQL):
  - `TestRegisterReplica`: 처음 등록하면 `State == "joining"`이다. 같은 ID를 다른 `nodeID`로 등록할 때, 기존 행이 살아 있으면 `ErrReplicaInUse`, `NodeTTL`이 지났으면 성공하고 `NodeID`가 바뀐다. 첫 등록 뒤 `schema_version.compat == 10`이다. schema 9의 살아 있는 노드가 있으면 첫 등록이 `raiseCompat` 오류로 거부된다.
  - `TestRegisterReplicaKeepsState`: `active`인 행을 같은 ID로 다시 등록해도 `active`이고, `decommissioned`면 등록을 거부한다(`replica %s was removed: start it with an empty data directory`).
  - `TestBacklog`: 같은 키를 두 번 넣어도 한 행이다. `TakeBacklog(replica, 2)`는 그 복제본의 행만 오래된 순으로 최대 2개를 준다. `DoneBacklog` 뒤 `BacklogLen`이 줄어든다.
  - `TestUploadSessions`: 시작, 주인 조회, 종료, 나열(kind와 repo로 거름), `ExpireUploadSessions`.
  - `TestStreamBlobsInRepos`: 두 저장소에 같은 blob이 있으면 한 번만, sha 순서로 나온다. 빈 `repos`는 아무것도 내지 않는다.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/meta -run 'TestRegisterReplica|TestBacklog|TestUploadSessions|TestStreamBlobsInRepos|TestSchemaCompat'` Expected: FAIL
- [ ] **Step 3: 구현.** `RegisterReplica`는 한 트랜잭션에서 `raiseCompat(ctx, tx, 10)`(행이 처음일 때만)과 upsert를 한다. "살아 있음"은 `nodes` 테이블과 같은 `NodeTTL` 규칙.
- [ ] **Step 4:** 같은 명령 Expected: PASS. 이어서 `bash scripts/go.sh test ./internal/meta` 전체 PASS.
- [ ] **Step 5: Commit** `meta: replicas, replication backlog and upload session tables (schema 10)`

---

### Task 3: 복제본 정체성과 노드 간 서명

**Files:**
- Create: `internal/cluster/identity.go`, `internal/cluster/sign.go`, 각 `_test.go`

**Interfaces:**
- Produces:
  ```go
  // dataDir/replica-id를 읽고, 없으면 32자리 hex를 만들어 0600으로 쓴다(fsync 뒤 rename).
  func LoadReplicaID(dataDir string) (string, error)

  type Signer struct{ /* hkdf 파생 키 */ }
  func NewSigner(secretKey []byte) (*Signer, error)
  // 헤더 X-CC-Cluster-Time, X-CC-Cluster-From(복제본 ID), X-CC-Cluster-Sig를 붙인다.
  // 서명 대상: method + "\n" + path + "?" + rawQuery + "\n" + time + "\n" + from
  func (s *Signer) Sign(r *http.Request, from string)
  func (s *Signer) Verify(r *http.Request, now time.Time) (from string, err error) // 창 ±5분
  ```
  본문은 서명하지 않는다. blob 본문은 sha256으로 검증하고, 넘긴 요청의 본문은 주인 노드가 평소대로 인증한다.

- [ ] **Step 1: 실패하는 테스트.**
  - `TestLoadReplicaID`: 두 번 부르면 같은 값이다. 파일 내용이 hex 32자가 아니면 오류(`replica-id is corrupt`)를 내고 덮어쓰지 않는다.
  - `TestSignVerify`: 서명한 요청은 통과한다. 경로, 쿼리, 메서드, from 중 하나를 바꾸면 거부한다. 다른 비밀값 키로 서명하면 거부한다. 시각이 6분 어긋나면 거부한다.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/cluster` Expected: FAIL
- [ ] **Step 3: 구현.** `crypto/hkdf.Key(sha256.New, secretKey, nil, "commandcenter cluster v1", 32)`, `hmac.Equal`.
- [ ] **Step 4:** 같은 명령 Expected: PASS
- [ ] **Step 5: Commit** `cluster: replica identity file and node-to-node request signing`

---

### Task 4: 내부 blob API와 피어 클라이언트

**Files:**
- Create: `internal/cluster/peer.go`(클라이언트), `internal/cluster/server.go`(내부 핸들러), 각 `_test.go`

**Interfaces:**
- Consumes: Task 3 `Signer`.
- Produces:
  ```go
  // 이 노드의 로컬 store를 이름으로 찾는다. 복제 backend의 로컬 쪽(dir)만 노출한다.
  type LocalStores interface {
      Local(store string) (blob.LocalBackend, bool)
  }
  func NewServer(self string, sig *Signer, stores LocalStores, forward http.Handler) http.Handler

  type Peer struct{ ID, URL string }
  type Client struct{ /* http.Client, Signer, self */ }
  func NewClient(self string, sig *Signer, tlsCfg *tls.Config) *Client
  func (c *Client) PutBlob(ctx context.Context, p Peer, store, sha string, size int64, body io.Reader) error
  func (c *Client) TouchOrPut(ctx context.Context, p Peer, store, sha string, size int64, open func() (io.ReadCloser, error)) error
  func (c *Client) GetBlob(ctx context.Context, p Peer, store, sha string, rng string) (io.ReadCloser, int64, error) // ErrNotFound
  func (c *Client) StatBlob(ctx context.Context, p Peer, store, sha string) (blob.Info, error)
  func (c *Client) RemoveIfOlder(ctx context.Context, p Peer, store, sha string, cutoff time.Time) (removed bool, err error)
  func (c *Client) PutMeta / GetMeta / ListMeta / RemoveMeta  // blob.metaBackend와 같은 의미
  ```
  내부 경로(모두 `/internal/v1/` 아래):
  - `PUT stores/{store}/blobs/{sha}`(헤더 `X-CC-Size`)
  - `POST stores/{store}/blobs/{sha}/touch`(있으면 mtime 갱신 204, 없으면 404 → 클라이언트가 PUT)
  - `GET`, `HEAD stores/{store}/blobs/{sha}`(Range 지원)
  - `DELETE stores/{store}/blobs/{sha}?olderThan=<unix ms>`(지웠으면 204, mtime이 더 새로우면 409)
  - `PUT`, `GET`, `DELETE stores/{store}/meta/{key...}`, `GET stores/{store}/meta?prefix=`
  - `/internal/v1/forward/{api}/...` → `forward` 핸들러(Task 9)
- 이 태스크에서 `internal/blob`에 다음을 노출한다:
  ```go
  // dir backend의 로컬 연산. put은 tmp 경유이고, sha256과 크기를 검증한다.
  type LocalBackend interface {
      PutVerified(r io.Reader, sha string, size int64) error // 불일치면 ErrDigestMismatch
      Touch(sha string) (bool, error)
      Open(sha string) (File, error)
      Stat(sha string) (Info, error)
      RemoveIfOlder(sha string, cutoff time.Time) (bool, error)
      // + metaBackend 메서드
  }
  var ErrDigestMismatch = errors.New("blob content does not match its digest")
  ```

- [ ] **Step 1: 실패하는 테스트**(`httptest`로 서버 두 개):
  - `TestInternalPutGet`: PUT 뒤 GET이 같은 내용을 준다. Range `bytes=2-5`가 그 부분을 준다. HEAD의 크기가 맞다.
  - `TestInternalPutRejectsWrongDigest`: 다른 내용으로 PUT하면 422이고, 파일이 남지 않는다(`tmp/`도 비어 있음).
  - `TestInternalTouch`: 있는 blob은 mtime이 갱신되고, 없으면 404다. `TouchOrPut`은 404면 PUT으로 넘어간다.
  - `TestInternalRemoveIfOlder`: cutoff보다 오래된 사본은 지우고, 새로 갱신된 사본은 409로 남긴다.
  - `TestInternalUnsigned`: 서명이 없거나 틀리면 401이고, 어떤 파일도 만들지 않는다.
  - `TestInternalUnknownStore`: 없는 store는 404.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/cluster ./internal/blob` Expected: FAIL
- [ ] **Step 3: 구현.** 받는 쪽은 `blob.Store`의 tmp에 쓰며 해시하고, 검증한 뒤 `dir.put`과 같은 rename으로 넣는다. 클라이언트 시간 제한: 연결 5초, 전송은 `30s + size/(10 MiB/s)`.
- [ ] **Step 4:** 같은 명령 Expected: PASS
- [ ] **Step 5: Commit** `cluster: internal blob API between replicas`

---

### Task 5: `replicated` backend

**Files:**
- Create: `internal/blob/replicated.go`, `internal/blob/replicated_test.go`
- Modify: `internal/blob/blob.go`(`Store.RemoveIfOlder`, `Store.LocalOnly`)

**Interfaces:**
- Consumes: Task 4 `LocalBackend`, `Client` 메서드(아래 `Peers` 인터페이스로 받아 순환 import를 피한다).
- Produces:
  ```go
  type Peers interface {
      // 쓰기 대상: self를 뺀 active와 joining. activeCount는 self 포함 active 수.
      Targets() (active, joining []PeerRef, activeCount int)
      Put(ctx context.Context, p PeerRef, store, sha string, size int64, open func() (io.ReadCloser, error)) error // TouchOrPut 의미
      Get(ctx context.Context, p PeerRef, store, sha, rng string) (io.ReadCloser, int64, error)
      Stat(ctx context.Context, p PeerRef, store, sha string) (Info, error)
      RemoveIfOlder(ctx context.Context, p PeerRef, store, sha string, cutoff time.Time) (bool, error)
      // meta 연산도 같은 식
      Queue(store, sha string, missing []PeerRef) // replication_backlog에 넣는다
  }
  type PeerRef struct{ ID, URL string }
  var ErrNoQuorum = errors.New("not enough replicas to store the blob")

  func OpenReplicated(root, storeName string, peers Peers) (*Store, error)
  func Quorum(active int) int // max(active/2+1, 2)
  func (s *Store) RemoveIfOlder(sha string, cutoff time.Time) error // 복제면 모든 사본, 아니면 기존 Remove와 같음
  func (s *Store) LocalOnly() *Store // 복제면 로컬 dir만 보는 Store, 아니면 s
  func (s *Store) Replicated() bool
  ```
- 동작:
  - `put`: 로컬에 넣은 뒤 피어에 병렬로 `Put`. `active` 성공 수(자기 포함)가 `Quorum(activeCount)`에 닿으면 바로 반환하고, 아직 진행 중이거나 실패한 피어는 `Queue`. 정족수에 못 닿으면 `ErrNoQuorum`. 로컬 사본은 남기고 GC 나이 보호에 맡긴다.
  - `open`/`stat`: 로컬 먼저, 없으면 `active` 피어를 차례로 묻는다. 받은 본문은 sha256을 계산하며 흘려보낸다. 전체 읽기면 로컬에도 저장(read repair)한다. 끝에서 불일치면 읽기 오류를 내고 저장하지 않는다. Range면 저장하지 않고 `Queue`.
  - `walk`: 로컬만.
  - `remove`: `RemoveIfOlder(sha, time.Now())`와 같다.
  - meta: put은 blob과 같은 정족수, get은 로컬 먼저 그다음 피어, list는 로컬과 닿는 피어의 합집합(중복 제거, 사전순).

- [ ] **Step 1: 실패하는 테스트**(가짜 `Peers`: 메모리 맵과 실패, 지연 주입):
  - `TestQuorum`: `Quorum(1)=2, Quorum(2)=2, Quorum(3)=2, Quorum(4)=3, Quorum(5)=3`.
  - `TestReplicatedPutQuorum`: active 3(자기 포함), 피어 하나 실패 → 성공하고 그 피어가 Queue에 들어간다. 피어 둘 실패 → `ErrNoQuorum`.
  - `TestReplicatedPutSingleActive`: active 1(자기만), joining 피어 하나 → `ErrNoQuorum`(joining은 세지 않음).
  - `TestReplicatedPutSlowPeerQueued`: 피어 하나가 10초 지연 → 1초 안에 반환하고 그 피어가 Queue에 들어간다.
  - `TestReplicatedPutPeerDiskFull`: 피어 하나가 `ErrDiskFull` → 성공, Queue.
  - `TestReplicatedConcurrentSameBlob`: 같은 내용을 고루틴 8개가 동시에 Write → 모두 성공, 로컬 파일 하나, 피어마다 사본 하나.
  - `TestReplicatedDedupTouchesPeers`: 이미 있는 blob을 다시 Write → 피어에 Put(touch)이 간다.
  - `TestReplicatedOpenFallback`: 로컬에 없고 피어에 있으면 읽힌다. 읽은 뒤 로컬에 생긴다. Range 읽기 뒤에는 로컬에 생기지 않고 Queue에 들어간다.
  - `TestReplicatedOpenSkipsCorruptPeer`: 첫 피어의 내용이 틀리면 읽기가 오류로 끝나고 로컬에 저장하지 않는다. `Stat`이 피어를 고를 때 크기가 틀린 피어는 건너뛴다.
  - `TestReplicatedRemoveIfOlder`: 피어 둘 중 하나는 mtime이 새로움 → 그 사본은 남고, 다른 사본과 로컬은 지워진다.
  - `TestReplicatedMetaList`: 로컬과 피어의 키 합집합이 사전순으로 나온다.
  - `TestLocalOnly`: `LocalOnly().Open`은 피어에 묻지 않는다.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/blob -run 'Quorum|Replicated|LocalOnly' -race` Expected: FAIL
- [ ] **Step 3: 구현.**
- [ ] **Step 4:** 같은 명령 Expected: PASS. 이어서 `bash scripts/go.sh test ./internal/blob -race` 전체 PASS.
- [ ] **Step 5: Commit** `blob: replicated backend with write quorum and read fallback`

---

### Task 6: 앱 연결(등록, 리스너, store 열기, 준비 상태)

**Files:**
- Create: `internal/app/replication.go`, `internal/app/replication_test.go`
- Modify: `internal/app/app.go`(시작 순서, `Serve`의 리스너, `openBlobStores`), `internal/repo/store.go`(`OpenStore`에 `Peers` 전달), `internal/nexusapi/nexusapi.go`(`statusWritable`), 새 엔드포인트 `GET /-/api/status/ready`(`internal/ui`의 상태 라우트 옆), `internal/nexusapi/openapi.go`

**Interfaces:**
- Consumes: Task 1~5 전부.
- Produces:
  ```go
  // app 패키지
  type replication struct {
      self    string        // 복제본 ID
      db      *meta.DB
      client  *cluster.Client
      // 복제본 목록 캐시(하트비트마다 갱신, 5초 이하)
  }
  func newReplication(cfg *config.Config, db *meta.DB, nodeID string, key []byte, log *slog.Logger) (*replication, error)
  func (r *replication) Targets() (active, joining []blob.PeerRef, activeCount int) // blob.Peers 구현
  func (r *replication) HasQuorum() bool // 살아 있는 active 수 >= Quorum(activeCount)
  // repo 패키지
  func OpenStoreWith(dataDir string, bs meta.BlobStore, peers blob.Peers) (*blob.Store, error) // peers==nil이면 OpenStore와 같음
  ```
- 시작 순서(복제 모드): 비밀값 키 확인 → `LoadReplicaID(dataDir)` → `RegisterReplica` → store 열기 → 내부 리스너 시작(`cluster.listen`, 선택 TLS) → 공개 리스너.
- `TouchReplica`는 기존 노드 하트비트(`Member.beat`)와 같은 주기로 부른다.
- 준비 상태:
  - `GET /-/api/status/ready`: `DB.Ready` 그대로(지금 writable의 조건). 복제 모드와 무관하게 항상 있다.
  - `/service/rest/v1/status/writable`: 복제 모드에서 `HasQuorum()`도 요구한다. 꺼져 있으면 지금과 같다.
  - 정족수가 없을 때의 업로드는 `ErrNoQuorum` → 각 포맷이 503으로 매핑한다(`ErrDiskFull`의 매핑 지점을 찾아 같은 곳에 추가하고, S3 API는 `ServiceUnavailable`).

- [ ] **Step 1: 실패하는 테스트**(`internal/app`, 노드 3개를 각자 다른 `dataDir`, 같은 DB로 `New`하고 `httptest`로 공개·내부 핸들러를 띄우는 헬퍼 `threeReplicas(t)`를 만든다. 기존 `twoApps`의 방식을 따른다):
  - `TestReplicationUploadEverywhere`: 노드 A에 raw 업로드 → B와 C의 로컬 디스크에 같은 sha 파일이 있고, B에서 내려받으면 같은 내용이다.
  - `TestReplicationOneDown`: C의 내부 서버를 닫음 → A 업로드 성공, B에서 다운로드 성공, `replication_backlog`에 C 몫 1행.
  - `TestReplicationTwoDown`: B, C를 닫음 → A 업로드 503, A 다운로드(기존 blob) 200, `/status/writable` 503, `/-/api/status/ready` 200.
  - `TestReplicationDuplicateReplicaID`: B의 `dataDir/replica-id`를 A의 값으로 바꾸고 새로 `New` → `ErrReplicaInUse`로 실패.
  - `TestReplicationRequiresSecretKey`: 비밀값 키 없이 복제 모드 → 시작 실패.
  - `TestReplicationOffUnchanged`: 복제 모드 꺼짐 → 기존 `/status/writable` 동작과 store 타입이 그대로(`Replicated() == false`).
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/app -run 'TestReplication' -race` Expected: FAIL
- [ ] **Step 3: 구현.** 테스트에서는 `joining → active`를 직접 `SetReplicaState`로 바꾼다(자동 전환은 Task 8).
- [ ] **Step 4:** 같은 명령 Expected: PASS. 이어서 `bash scripts/go.sh test ./internal/app ./internal/nexusapi ./internal/repo` PASS.
- [ ] **Step 5: Commit** `app: run file blob stores replicated in replication mode`

---

### Task 7: GC 연동

**Files:**
- Modify: `internal/app/app.go`(`GCStore`, `gcWalk`)
- Test: `internal/app/gc_blobstore_test.go`, `internal/app/replication_test.go`

**Interfaces:**
- Produces:
  ```go
  // GCStore에서 "무엇이 쓰이는가"를 정하는 부분을 떼어 낸다. skip이 true면 지우지 않는다(복구 모드 등).
  func (a *App) gcInUse(ctx context.Context, storeName string) (inUse func(sha string) (bool, error), skip bool, err error)
  // gcWalk의 마지막 bs.Remove(sha)를 bs.RemoveIfOlder(sha, cutoff)로 바꾼다.
  ```
- [ ] **Step 1: 실패하는 테스트.**
  - `TestReplicationGCRemovesEverywhere`: 참조 없는 오래된 blob이 세 노드에 있음 → GC 한 번 뒤 세 노드 모두에서 사라진다.
  - `TestReplicationGCKeepsRefreshedCopy`: GC가 걷는 사이 B의 사본 mtime을 갱신(중복 제거 업로드 흉내) → B의 사본은 남는다.
  - `TestReplicationGCRecoveryMode`: 복구 모드 → 아무것도 지우지 않는다.
  - 기존 `gc_blobstore_test.go` 전체가 그대로 통과한다(복제 모드 꺼짐).
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/app -run 'GC' -race` Expected: 새 테스트 FAIL
- [ ] **Step 3: 구현.** 동작을 바꾸지 않는 리팩터링(`gcInUse` 떼어 내기)을 먼저 하고 기존 테스트로 확인한 뒤, `RemoveIfOlder`로 바꾼다.
- [ ] **Step 4:** 같은 명령 Expected: PASS
- [ ] **Step 5: Commit** `gc: remove replicated blobs only where their copy is old enough`

---

### Task 8: 복구 작업자(대기열, 전체 점검, joining → active)

**Files:**
- Create: `internal/app/repair.go`, `internal/app/repair_test.go`

**Interfaces:**
- Consumes: Task 2 `TakeBacklog`/`DoneBacklog`/`StreamBlobsInRepos`, Task 5 `LocalOnly`, Task 7 `gcInUse`.
- Produces:
  ```go
  type repairer struct{ /* app, replication, rate limiter */ }
  func (r *repairer) run(ctx context.Context)                      // 노드마다 하나
  func (r *repairer) drainBacklog(ctx context.Context) (int, error) // 2초마다
  func (r *repairer) fullCheck(ctx context.Context) (fetched, removed, missing int, err error)
  ```
- 전체 점검(store마다):
  1. `ReposForStore(snapshot, store)`와 진행 중인 이동의 저장소에 대해 `StreamBlobsInRepos`. 로컬에 없거나 크기가 다르면 `active` 피어에서 받아 넣는다(속도 상한 `repairRateMiB`).
  2. 어느 피어에도 없는 blob은 `missing`으로 세고 로그(`a referenced blob has no copy on any replica`)를 남긴다. 상태 검사(Task 10)가 이 수를 보여 준다.
  3. 로컬 정리: `gcWalk(store.LocalOnly(), inUse, cutoff)`. `inUse`와 `skip`은 `gcInUse`에서 받는다. cutoff는 GC 작업의 기본 나이와 같다.
- 시작할 때, `joining`일 때, 복구 모드가 풀린 뒤에는 바로 한 번 돈다. 그 외에는 `repairEvery` 주기로 돈다. `joining` 복제본은 첫 전체 점검이 오류 없이 끝나면 `SetReplicaState(active)`.
- 여러 노드의 전체 점검이 겹쳐도 된다(각자 자기 디스크만 고친다).

- [ ] **Step 1: 실패하는 테스트.**
  - `TestRepairBacklog`: C를 닫고 3개 업로드 → C를 다시 열고 `drainBacklog` → C 로컬에 3개, 대기열 0.
  - `TestRepairFullCheckFillsWipedDisk`: C의 `blobs/` 디렉터리를 비움 → `fullCheck`가 모두 채운다(`fetched == n`).
  - `TestRepairJoiningBecomesActive`: 새 `dataDir`로 네 번째 노드 D를 띄움 → `joining`, `fullCheck` 뒤 `active`, 그 뒤 `Quorum(4) == 3`이 쓰기에 적용된다.
  - `TestRepairRemovesUnreferencedLocal`: D 로컬에만 있는 참조 없는 오래된 blob → 지워진다. 참조된 blob → 남는다.
  - `TestRepairMissingEverywhere`: DB에 asset은 있는데 어느 노드에도 blob이 없음 → `missing == 1`이고 아무것도 지우지 않는다.
  - `TestRepairRecoveryModeNoDelete`: 복구 모드 → 채우기는 하지만 지우지 않는다.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/app -run TestRepair -race` Expected: FAIL
- [ ] **Step 3: 구현.**
- [ ] **Step 4:** 같은 명령 Expected: PASS
- [ ] **Step 5: Commit** `app: repair missing replica copies from the backlog and a full check`

---

### Task 9: 업로드 세션 등록과 넘기기

**Files:**
- Create: `internal/cluster/forward.go`, `internal/cluster/forward_test.go`
- Modify: `internal/format/docker/blobs.go`(`startUpload`, 세션 종료·만료 지점), `internal/s3api/multipart.go`(`createUpload`, `completeUpload`, `abortUpload`, `listUploads`), `internal/app/app.go`(공개·S3 핸들러를 감싸기), `internal/blob/blob.go`(`SweepTmp`가 세션 파일을 지울 때 콜백)

**Interfaces:**
- Consumes: Task 2 `UploadSession` 함수들, Task 3 `Signer`, Task 6 `replication`.
- Produces:
  ```go
  // 포맷 핸들러가 쓴다. 복제 모드가 꺼져 있으면 nil이고, 호출하는 쪽은 nil을 확인한다.
  type SessionRegistry interface {
      Start(ctx context.Context, kind, id, repo string) error
      End(ctx context.Context, kind, id string) error
      List(ctx context.Context, kind, repo string) ([]meta.UploadSession, error) // S3 ListMultipartUploads
  }
  // 세션 요청이면 주인을 찾아 넘긴다. 주인이 자기거나 세션이 없으면 next로.
  func Forwarder(api string, self string, sessionOf func(*http.Request) (kind, id string, ok bool),
      owner func(ctx context.Context, kind, id string) (cluster.Peer, bool, error), sig *Signer, client *http.Client, next http.Handler) http.Handler
  func DockerSessionOf(r *http.Request) (kind, id string, ok bool) // /v2/<name>/blobs/uploads/<32 hex>
  func S3SessionOf(r *http.Request) (kind, id string, ok bool)     // 쿼리 uploadId
  ```
- 넘기기 규칙:
  - 요청은 그대로 보낸다(메서드, 경로, 쿼리, `Host`, 모든 헤더, 본문 스트리밍). 붙이는 것은 클러스터 서명, `X-CC-Forwarded: 1`, `X-CC-Client-Addr`(원래 클라이언트 IP)뿐이다.
  - 받는 쪽 `/internal/v1/forward/{public|s3}/...`는 서명을 확인하고, `X-CC-Client-Addr`를 원격 주소로 삼아(로그와 IP 제한용) 공개 또는 S3 핸들러를 그대로 부른다. `X-CC-Forwarded`가 있으면 다시 넘기지 않는다.
  - 주인 복제본이 `decommissioned`이거나 닿지 않으면 넘기지 않고 next로 보낸다. 로컬에 세션이 없으므로 기존 코드가 `BLOB_UPLOAD_UNKNOWN`/`NoSuchUpload`를 낸다.
  - 응답은 상태, 헤더, 본문을 그대로 돌려준다(`httputil.ReverseProxy`, `FlushInterval: -1`).
- `ListMultipartUploads`는 복제 모드에서 `SessionRegistry.List`로 답한다.

- [ ] **Step 1: 실패하는 테스트.**
  - `TestForwardDockerChunked`(`internal/app`): A에서 POST로 세션 시작 → PATCH 두 번은 B로, PUT은 C로 보냄 → 201, 매니페스트 푸시까지 성공. 실제 Docker 클라이언트의 흐름은 smoke에서 본다.
  - `TestForwardS3Multipart`: A에서 CreateMultipartUpload → 파트 1은 B, 파트 2는 C, Complete는 B → 객체가 생기고 sha가 맞다. SigV4(aws-chunked 포함) 서명이 그대로 통과한다.
  - `TestForwardOwnerGone`: A에서 세션 시작 → A를 `decommissioned`로 바꾸고 B로 PATCH → 404 `BLOB_UPLOAD_UNKNOWN`. S3는 `NoSuchUpload`.
  - `TestForwardNoLoop`: `X-CC-Forwarded`가 붙은 요청은 주인이 달라도 넘기지 않는다.
  - `TestForwardRejectsUnsigned`: 서명 없이 내부 forward 경로를 부르면 401.
  - `TestSessionRowsLifecycle`: 세션 시작에 행 생성, 완료·취소·`SweepTmp` 만료에 행 삭제.
  - `TestListMultipartUploadsAcrossNodes`: A와 B에서 시작한 업로드가 C의 ListMultipartUploads에 둘 다 나온다.
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/cluster ./internal/app -run 'Forward|SessionRows|ListMultipart' -race` Expected: FAIL
- [ ] **Step 3: 구현.**
- [ ] **Step 4:** 같은 명령 Expected: PASS. 이어서 `bash scripts/go.sh test ./internal/format/docker ./internal/s3api` PASS.
- [ ] **Step 5: Commit** `cluster: forward upload session requests to the replica that holds them`

---

### Task 10: 복제본 관리 API, 상태 검사, 지표, 화면

**Files:**
- Modify: `internal/ui/`(노드 API 옆에 복제본 API, 상태 검사 목록), `internal/ui` 웹 화면의 시스템 상태 `Cluster` 카드(기존 프런트엔드 파일), `internal/metrics/`(지표 등록), `internal/openapi`
- Test: 각 패키지의 기존 테스트 파일에 추가

**Interfaces:**
- Produces:
  - `GET /-/api/replicas` → `[{id, advertiseURL, state, alive, lastSeen, backlog, diskFree}]`(관리자 또는 지표 권한)
  - `POST /-/api/replicas/{id}/decommission`(관리자). 결과의 `active`가 2 미만이면 409 `at least 2 active replicas must remain`.
  - 상태 검사 `Blob replication`: 실패 조건은 (a) 닿지 않는 `active` 복제본이 2분 넘게 있음, (b) 어떤 복제본의 대기열이 10분 동안 줄지 않음, (c) 마지막 전체 점검의 `missing > 0`, (d) `HasQuorum() == false`. 메시지에 복제본 ID와 원인을 넣는다.
  - 지표: `commandcenter_replication_backlog{replica}`, `commandcenter_replication_repaired_blobs_total`, `commandcenter_replication_repaired_bytes_total`, `commandcenter_replication_peer_write_failures_total{replica}`, `commandcenter_replication_quorum_failures_total`, `commandcenter_replication_missing_blobs`.
  - 활동 이벤트 `cluster.replica.decommission`(행위자 = 관리자).
- [ ] **Step 1: 실패하는 테스트.** `TestReplicasAPI`(목록, 권한 403, decommission 뒤 쓰기 대상에서 빠짐, 2 미만이면 409), `TestReplicationHealthCheck`(조건 (a)~(d)를 하나씩 만들어 실패 메시지 확인), `TestReplicationMetrics`(이름과 레이블).
- [ ] **Step 2:** Run: `bash scripts/go.sh test ./internal/ui ./internal/app ./internal/metrics -run 'Replica|Replication'` Expected: FAIL
- [ ] **Step 3: 구현.** 화면은 기존 `Cluster` 카드에 복제본 표를 덧붙인다. 새 화면은 만들지 않는다.
- [ ] **Step 4:** 같은 명령 Expected: PASS. 웹 UI에 테스트 스크립트가 있으면(`npm test` 등) 그것도 PASS.
- [ ] **Step 5: Commit** `ui: replica list, decommission, replication health check and metrics`

---

### Task 11: Helm 차트 복제 모드

**Files:**
- Modify: `deploy/helm/commandcenter/values.yaml`, `values.schema.json`, `templates/_helpers.tpl`, `templates/statefulset.yaml`, `templates/_pod.tpl`, `templates/service.yaml`, `templates/pdb.yaml`, `templates/secret-config.yaml`, `templates/deployment.yaml`, `templates/pvc.yaml`, `templates/tests/`, `README.md`

**Interfaces:**
- Produces(values):
  ```yaml
  replication:
    enabled: false
    port: 8082
    tls: { secretName: "" }   # tls.crt, tls.key, ca.crt
  ```
- 규칙:
  - `replication.enabled`면 `replicaCount` 기본 3, 3 미만이면 `fail "replication needs replicaCount >= 3"`. StatefulSet(`podManagementPolicy: Parallel`) + `volumeClaimTemplates`(ReadWriteOnce, `persistence.size`, `persistence.storageClass`). `deployment.yaml`과 공유 `pvc.yaml`은 그리지 않는다. `persistence.existingClaim`과 함께 쓰면 `fail`.
  - headless Service `<fullname>-replicas`(`clusterIP: None`, `publishNotReadyAddresses: true`, 포트 `replication.port`만). 일반 Service, Ingress, HTTPRoute에는 내부 포트가 없다.
  - 환경 변수 `POD_NAME`(fieldRef)과 `COMMANDCENTER_CLUSTER_ADVERTISE_URL=http(s)://$(POD_NAME).<fullname>-replicas.<ns>.svc:<port>`. 설정 파일에 `cluster.replication: true`, `cluster.listen`.
  - readinessProbe 경로는 `/-/api/status/ready`(복제 모드일 때만).
  - PDB `maxUnavailable: 1`(`commandcenter.ha` 조건에 복제 모드를 더함).
  - 비밀값 키 Secret이 없으면 `fail`.
  - 차트 테스트: 세 Pod 모두 `/-/api/replicas`에서 `active`인지 확인.
- [ ] **Step 1: 실패하는 테스트.** `helm template`으로 렌더링 검증을 하는 스크립트가 차트 테스트나 CI에 있으면 거기에 경우를 추가한다(없으면 `test/helm/replication-template.sh`를 만들어 `helm template` 결과를 grep으로 검사): 복제 모드의 StatefulSet replicas 3, volumeClaimTemplates 있음, headless Service 있음, 일반 Service에 8082 없음, readiness 경로, `replicaCount: 2`면 실패, 꺼진 경우 렌더링 결과가 바뀌지 않음(기존 출력과 diff).
- [ ] **Step 2:** Run: 그 스크립트(로컬에 helm이 없으므로 `docker run --rm -v "$PWD":/w -w /w alpine/helm:3 ...`) Expected: FAIL
- [ ] **Step 3: 구현.**
- [ ] **Step 4:** 같은 명령 Expected: PASS. `helm lint`(같은 이미지) PASS.
- [ ] **Step 5: Commit** `helm: replication mode with a volume per pod`

---

### Task 12: smoke와 운영 안내

**Files:**
- Create: `test/smoke/replication-smoke.sh`, `test/smoke/replication/compose.yaml`
- Modify: `test/smoke/s3-backup-tools.sh`(Task 0, 복제 구성에서도 돌 수 있게 대상 주소를 인자로), `.github/workflows/smoke.yml`, `docs/guide.md`, `CHANGELOG.md`

- [ ] **Step 1: compose 구성.** PostgreSQL 하나, CC 노드 3개(볼륨 각각, 같은 설정과 비밀값 키, `advertiseURL`만 다름), 앞에 nginx 로드밸런서(라운드 로빈, 세션 고정 없음, 헬스 체크 `/-/api/status/ready`).
- [ ] **Step 2: 스크립트.** 순서대로:
  1. 세 복제본이 `active`가 될 때까지 기다린다.
  2. 로드밸런서를 거쳐 기존 `s3-smoke.sh`(aws cli, boto3, s3cmd, rclone, restic, Terraform)와 `docker-smoke.sh`를 돌린다.
  3. `s3-backup-tools.sh`(barman-cloud, Velero)를 돌린다.
  4. 노드 하나를 `docker stop` → 다시 2와 3의 일부(aws cli 업로드·다운로드, docker push/pull)를 돌린다.
  5. 그 노드를 `docker start` → `/-/api/replicas`의 대기열이 0이 될 때까지 기다리고, 세 노드의 `blobs/` 파일 목록이 같은지 비교한다.
  6. 노드 둘을 멈춤 → 다운로드 성공, 업로드 503을 확인한다.
- [ ] **Step 3:** Run: `bash test/smoke/replication-smoke.sh` Expected: 마지막 줄 `replication smoke: ok`
- [ ] **Step 4: 안내 문서.** `docs/guide.md`의 "고가용성(여러 노드)"에 "공유 스토리지 없이(복제 모드)" 하위 절을 추가한다. 넣을 내용:
  - VM 3대 구성 예(블록 볼륨 마운트, `fstab`, UID 65532 소유권, `config.yaml`의 `cluster` 절, 방화벽: 공개 포트는 로드밸런서에, 8082는 노드끼리만)
  - 로드밸런서 헬스 체크를 `/-/api/status/ready`로 바꾸라는 안내와 이유
  - 정족수 규칙과 한 대·두 대 장애 때의 동작
  - 복제본 추가, 교체, 제거 절차
  - PostgreSQL 복원 뒤 복제본 목록 확인 절차
  - `exportRoot`가 노드 로컬일 때의 주의
  - "S3 용도는 VM 권장, Pod 구성은 테스트·검증용"
  - 차트 값 표에 `replication.*`를 추가하고, `CHANGELOG.md`의 Unreleased에 항목을 적는다.
- [ ] **Step 5: Commit** `test, docs: replication smoke and operator guide`

---

## 자체 점검 결과

- 설계의 각 절과 태스크: 1절 → T1, 2절 → T2·T3·T6, 3절 → T5·T6, 4절 → T5, 5절 → T5, 6절 → T9, 7절 → T8, 8절 → T7·T8, 9절 → T8·T10, 9-1절 → T2(`RegisterReplicaKeepsState`)·T8(복구 모드)·T12(문서), 10절 → T3·T4, 11절 → T6·T10, 12절 → T11·T12, 13절 → T12, 작업 순서 0 → T0.
- 이름 일관성: `Quorum`, `ErrNoQuorum`, `RemoveIfOlder`, `LocalOnly`, `Replicated`, `PeerRef`, `SessionRegistry`, `gcInUse`를 위 Interfaces와 같은 이름으로 썼다.
