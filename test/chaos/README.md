# 복제 모드 장애 시험

`replication-chaos.sh`는 복제 모드(`cluster.replication`)의 노드 3대, PostgreSQL, HAProxy
(`test/smoke/replication/compose.yaml`)에 부하를 주면서 장애를 하나씩 일으키고, 끝난 뒤 모든 노드가
같은 상태로 돌아오는지 확인합니다. 릴리스 전에 돌립니다. 오래 걸리므로 `test/e2e.sh`에는 넣지 않습니다.

## 실행

```sh
bash test/chaos/replication-chaos.sh                                        # 2시간 + 수렴 최대 30분
CHAOS_DURATION=10m CHAOS_CONVERGE=10m bash test/chaos/replication-chaos.sh  # 짧게(약 15분)
```

docker(compose 플러그인 포함)와 bash가 필요합니다. 이미지(`commandcenter:smoke-chaos`)는 스크립트가 빌드하고,
끝나면 자기 compose 프로젝트(`commandcenter-chaos-<pid>`)의 컨테이너와 볼륨을 지웁니다. GitHub에서는
Actions > chaos > Run workflow(`duration`, `converge`, `seed`)로 돌립니다.

| 환경 변수 | 기본 | 뜻 |
|---|---|---|
| `CHAOS_DURATION` | `2h` | 부하와 장애를 주는 시간(`90s`, `30m`, `2h`) |
| `CHAOS_CONVERGE` | `30m` | 그 뒤 수렴해야 하는 기한 |
| `CHAOS_SEED` | 현재 시각 | 장애와 부하의 난수 씨앗. 같은 씨앗과 같은 bash 버전이면 장애의 종류·대상·간격·길이 순서가 같습니다 |
| `CHAOS_WRITERS` | `3` | 동시에 쓰는 부하의 수 |
| `CHAOS_PAUSE` | `15` | 부하 하나의 작업 사이에 쉬는 시간(초). 줄이면 더 많이 쓰며, 모든 노드가 그 전부를 가지므로 디스크가 노드 수만큼 듭니다 |
| `CHAOS_PORT` | `18097` | 로드밸런서의 호스트 포트 |
| `CHAOS_CORRUPT` | 없음 | `1`이면 음성 대조(아래) |

### 음성 대조: 판정이 실패할 수 있는지 확인

```sh
CHAOS_CORRUPT=1 CHAOS_SEED=7 CHAOS_DURATION=4m CHAOS_CONVERGE=1m bash test/chaos/replication-chaos.sh
```

처음 수렴한 직후에 살아 있는 객체 하나의 `cc1` 사본을 같은 크기의 다른 내용으로 덮어씁니다. 복구는 크기만 비교하므로
고치지 않고, 마지막 확인이 잡아서 `chaos: FAIL … 1 corrupt copies …`(종료 코드 1)로 끝나야 합니다. `chaos: ok`가
나오면 시험이 잘못된 것입니다.

## 하는 일

- 설정은 `cluster.repairEvery: 2m`이고, raw hosted 버킷 `chaos`와 Docker hosted 저장소 `docker-hosted`를 씁니다. 2분마다 도는
  전체 점검이 복제 대기열이 놓친 사본도 채우므로, 이 시험은 끝내 수렴하는지를 확인하며 대기열만의 동작을 따로
  확인하지는 않습니다.
- **부하**(`CHAOS_WRITERS`개가 동시에, 각자 하나씩): S3 PutObject(1KiB~8MiB, 2의 거듭제곱 구간마다 같은 확률) 60%, DeleteObject 15%,
  멀티파트(5MiB 3파트) 15%, Docker push(작은 이미지, 부하마다 태그 5개를 돌려 씀) 10%. 성공한 업로드는 `written.log`
  (Docker는 manifest가 가리키는 blob을 `docker-written.log`)에, 성공한 삭제는 `deleted.log`에 적습니다.
  결과는 모두 `load.log`에 남습니다(실패를 세는 규칙은 "실패로 세는 작업"). 응답을 못 받은 삭제는
  `unknown.log`에 적고 확인에서 뺍니다.
- **장애**(30~180초마다 하나, 이전 노드가 `/-/api/status/ready`로 돌아온 뒤에만 다음):
  - 45%: 노드 `docker kill`, 20~120초 뒤 `start`
  - 45%: 노드를 네트워크에서 끊고 20~120초 뒤 다시 연결
  - 10%: 디스크 교체. 노드를 멈추고 복제본을 decommission한 뒤 볼륨을 지우고 새 볼륨으로 띄웁니다. 세 복제본이
    모두 `active`일 때만 시작하고, 새 복제본이 `active`가 되어야 끝납니다.

## 실패로 세는 작업

실패한 부하 작업은 다음 둘을 **모두** 만족할 때만 봐줍니다(`excused.log`). 하나라도 봐주지 않는 작업이 있으면
`chaos: FAIL`입니다(`bad.log`).

- 장애와 겹침: 작업이 장애 구간에 걸쳐 있습니다. 구간은 장애 시작부터 그 노드가 `ready`로 돌아올 때까지이고,
  디스크 교체는 새 복제본이 `active`가 될 때까지입니다. 503과 깨진 연결은 구간이 끝난 뒤 10초까지 더 봐줍니다
  (노드마다의 복제본 목록이 최대 5초 늦습니다). 업로드 세션이 없어진 것은 그 10초를 주지 않고, 구간이 끝나기 전에
  시작한 작업만 봐줍니다. 겹침은 시각만 보며 어느 노드의 장애인지, 어떤 작업인지는 가리지 않습니다. 장애가 없을
  때의 실패는 503을 포함해 모두 실패입니다.
- 장애가 낼 수 있는 결과임: `503`, 시험이 정한 시간(S3 120초, push 180초)을 넘김, 로드밸런서까지의 연결이 깨짐
  (502, 504, 연결 실패·초기화·끊김, 읽기·연결 시간 초과, EOF), 장애 노드가 갖고 있던 업로드 세션이 없어짐
  (`NoSuchUpload`, `blob upload unknown`). 복제 모드는 세션을 가진 노드가 죽으면 그 업로드를 처음부터 다시
  하게 하기 때문입니다. 노드가 돌아온 뒤에 만든 세션이 없다고 나오면 장애로 설명되지 않으므로 실패입니다.

`500`, 그 밖의 4xx, 성공으로 응답한 push의 manifest를 읽지 못함(`unreadable`)은 장애 중이어도 실패입니다.

## 통과 기준

`CHAOS_DURATION` 뒤에 부하를 멈추고 장애를 모두 걷은 다음, `CHAOS_CONVERGE` 안에 1~3을 만족하고, 4까지
통과하면 `chaos: ok`입니다.

1. 세 노드 각각의 `GET /-/api/replicas`가 복제본 3개(decommission한 것 제외)를 모두 `active`, `alive`, backlog 0으로 보입니다.
2. 성공으로 응답하고 지우지 않은 모든 객체와 Docker blob이 세 노드의 디스크에 있고 내용의 sha256이 맞습니다.
3. 지운 모든 키의 `HEAD`가 노드마다 404이고, 남은 키는 200입니다.
4. 수렴한 뒤의 쓰기 확인: 노드마다 S3 PutObject와 멀티파트를 그 노드에 직접 보내고, 다음 노드에서 받아 sha256을
   비교하고, 삭제합니다. 로드밸런서로 Docker push를 한 번 합니다. 그 blob들도 60초 안에 세 디스크에 있어야 합니다.

그 밖에 다음도 `chaos: FAIL <이유>`(종료 코드 1)입니다: 봐주지 않는 실패 작업, 장애가 한 번도 없었음, 네 가지 부하
가운데 한 번도 성공하지 못한 것이 있음, 장애 뒤 노드가 300초 안에 준비되지 않음, 장애를 주지 않은 노드가 준비
상태가 아님, 새 복제본이 `active`가 안 됨.

## 로그(`test/chaos/.work/`)

| 파일 | 내용 |
|---|---|
| `faults.log` | 장애와 복귀 시각 |
| `load.log` | 작업마다 시각, 종류, 키, 시작·끝(초), 결과(`ok`, `503`, `timeout`, `error: …`, `unreadable: …`) |
| `fault-windows.log` | 장애 구간(시작·끝, 초)과 종류 |
| `bad.log`, `excused.log` | 실패한 작업 가운데 실패로 센 것과 봐준 것 |
| `written.log`, `docker-written.log`, `deleted.log`, `unknown.log` | 확인 대상 |
| `problems.log` | 마지막 확인에서 틀린 것(빠진 사본, 노드, backlog) |
| `cc1.log` 등 | 노드·HAProxy·PostgreSQL 로그. 디스크를 지우기 전 로그는 `cc*-before-wipe-*.log` |

다음 실행이 시작할 때 지웁니다.
