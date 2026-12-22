# 제재 주소 스크리닝

지갑 주소가 미국 재무부 OFAC의 SDN(제재 대상) 목록에 올라 있는지 확인하는 기능이다. 목록을 주기적으로 받아 PostgreSQL에 저장하는 워커와, 저장된 목록에 주소를 대조하는 API로 이루어진다.

## 무엇을 답하는가

주소 하나에 대해 세 가지 중 하나를 답한다.

| 상태 | 뜻 |
| --- | --- |
| `listed` | 지금 저장된 목록에 올라 있다 |
| `delisted` | 예전 목록에는 있었고 지금은 빠졌다 |
| `not_listed` | 목록에서 본 적이 없다 |

`listed`와 `delisted`에는 근거가 붙는다. 어느 당사자의 주소인지, 어떤 제재 프로그램인지, 언제 지정됐는지다. 모든 응답에는 대조한 목록의 발행일과 마지막 동기화 시각이 함께 나간다. 답이 얼마나 최신인지를 호출하는 쪽이 판단할 수 있어야 하기 때문이다.

`not_listed`는 "목록에 없다"는 뜻이고 "안전하다"는 뜻이 아니다. OFAC도 목록에 실린 주소가 해당 당사자의 주소 전부는 아니라고 밝히고 있다.

## 흐름

```mermaid
flowchart LR
    OFAC[OFAC SDN_ADVANCED.XML] -->|하루 한 번 내려받기| W[workers: sanctions-list-sync]
    W -->|한 트랜잭션으로 반영| PG[(PostgreSQL)]
    C[클라이언트] -->|GET / POST| API[api: /v1/screening/addresses]
    API -->|주소로 조회| PG
```

코드는 기존 계층을 그대로 따른다.

| 계층 | 파일 | 하는 일 |
| --- | --- | --- |
| 도메인 | `packages/domain/sanctions.go` | 주소 정규화, 기존 목록과 새 목록의 차이 계산 |
| 외부 데이터 | `packages/providers/ofac_sanctions.go` | 목록 내려받기와 XML 파싱 |
| 저장 | `packages/db/sanctions.go` | 동기화 트랜잭션, 주소 조회 |
| 워커 | `apps/workers/sanctions_list_sync.go` | 받기 → 검사 → 반영 → 실행 기록 |
| API | `apps/api/internal/{server,service,repository}` | 입력 검증, 상태 판정, 응답 |

도메인 계층은 I/O를 하지 않는다. 차이 계산(`PlanSanctionsListSync`)은 시계도 DB도 읽지 않는 순수 함수라서 추가, 삭제, 복귀, 변경, 중복 같은 경우를 표 형태의 테스트로 모두 덮었다.

## 목록 읽기

OFAC는 여러 형식으로 목록을 내는데, 가상자산 주소가 별도 필드로 들어 있는 것은 `SDN_ADVANCED.XML`뿐이다. 주소는 `Digital Currency Address - ETH`처럼 자산별 필드로 실려 있다.

- 파일이 100MB를 넘어서 통째로 메모리에 올리지 않고 앞에서부터 흘려 읽는다. 문서는 참조값, 당사자, 제재 항목 순서로 되어 있어서 한 번만 훑으면 된다. 당사자 가운데 가상자산 주소를 가진 쪽만 남겨 두었다가 뒤에 나오는 제재 항목에서 프로그램과 지정일을 붙인다.
- 자산 종류, 당사자 유형, 프로그램을 가리키는 ID는 코드에 박지 않고 파일 앞부분의 참조값에서 읽는다. OFAC가 새 자산을 추가해도 코드를 고칠 필요가 없다.
- 문서 구조가 예상과 다르면 빈 목록이 아니라 오류를 돌려준다. 빈 목록으로 처리하면 "모든 주소가 삭제됐다"와 구분할 수 없다.

EVM 주소는 소문자로 바꿔 저장하고 조회한다. 대소문자가 섞인 표기는 체크섬일 뿐 같은 주소이기 때문이다. 비트코인이나 트론처럼 대소문자가 주소의 일부인 형식은 발행된 그대로 둔다. EVM 주소는 어느 자산 이름으로 실렸든(`ETH`, `USDT`, `USDC`, `ARB`, `BSC` 등) 같은 키로 찾는다.

## 저장 구조

`infra/migrations/postgres/0029_sanctioned_addresses.sql`

`sanctioned_addresses`의 한 행은 "어느 목록의, 어느 당사자가, 어느 자산 이름으로 가진, 어느 주소"다. 같은 주소가 두 당사자 아래에 실리는 일이 실제로 있어서 주소만으로는 키가 되지 않는다. 기본 키는 `(list_source, entity_uid, asset_symbol, address)`이고, 조회는 주소만으로 하므로 `address`에 인덱스를 따로 두었다.

목록에서 빠진 주소는 행을 지우지 않고 `removed_at`만 채운다. 그래야 "예전에 제재 대상이었다"는 사실을 답할 수 있다.

`sanctions_list_state`는 목록마다 한 행이고, 저장된 목록의 발행일과 마지막 동기화 시각을 담는다.

## 동기화 규칙

목록은 매번 전체가 발행되므로, 무엇이 바뀌었는지는 받는 쪽이 저장본과 비교해서 알아내야 한다.

1. 저장된 행 읽기, 차이 계산, 쓰기를 한 트랜잭션에서 한다. 조회하는 쪽은 이전 목록이나 새 목록 중 하나만 보게 되고, 중간에 실패하면 이전 목록이 그대로 남는다.
2. 트랜잭션을 시작하면서 목록 단위로 advisory lock을 잡는다. 워커 둘이 동시에 돌아도 같은 저장본을 보고 각자 계획을 세우는 일이 없다.
3. 쓰기 전에 두 가지를 검사한다. 주소가 하나도 없는 발행본은 거부하고, 저장된 주소의 절반 넘게 삭제하게 되는 발행본도 거부한다. 지정 해제로 여러 주소가 한 번에 빠진 적은 있지만(2025년 3월 Tornado Cash), 저장된 주소 대부분이 사라지는 것은 내려받기가 깨졌을 때 나오는 모습이다. 한도는 `QORVI_SANCTIONS_SYNC_MAX_REMOVAL_RATIO`로 바꿀 수 있다.
4. 실행 결과는 성공이든 실패든 `job_runs`에 남긴다. 추가, 삭제, 복귀, 변경 건수와 실패한 단계가 들어간다.

## API

```
GET  /v1/screening/addresses/{address}
POST /v1/screening/addresses          {"addresses": ["0x...", "..."]}   한 번에 최대 100개
```

```json
{
  "list": {
    "source": "ofac_sdn",
    "publishedOn": "2026-12-18",
    "lastSyncedAt": "2026-12-22T03:12:19Z",
    "lastChangedAt": "2026-12-22T03:11:58Z",
    "activeAddresses": 1081,
    "stale": false
  },
  "results": [
    {
      "address": "0x7F19720A857F834887FC9a7bC0a0fBe7Fc7f8102",
      "normalizedAddress": "0x7f19720a857f834887fc9a7bc0a0fbe7fc7f8102",
      "addressFamily": "evm",
      "status": "listed",
      "matches": [
        {
          "listSource": "ofac_sdn",
          "entityUid": "30518",
          "entityName": "Secondeye Solution",
          "entityType": "entity",
          "programs": ["CYBER2", "ELECTION-EO13848"],
          "listedOn": "2021-04-15",
          "assetSymbol": "ETH",
          "publishedAddress": "0x7F19720A857F834887FC9A7bC0a0fBe7Fc7f8102",
          "active": true,
          "firstSeenAt": "2026-12-22T03:11:58Z"
        }
      ]
    }
  ]
}
```

잘못된 "깨끗함" 응답이 나갈 수 있는 길을 막아 두었다.

- 목록이 한 번도 동기화되지 않았으면 `200`에 빈 결과를 주지 않고 `503`을 준다.
- `0x`로 시작하는데 20바이트가 아닌 주소는 `400`으로 거부한다. 그대로 조회하면 일치하는 행이 없어서 오타가 `not_listed`로 보이게 된다.
- 마지막 동기화가 72시간보다 오래됐으면 `list.stale`이 `true`가 된다.

## 실행

```bash
# 테이블 만들기
./scripts/dev-migrate.sh

# 목록 받아서 저장 (하루 한 번 실행하도록 스케줄러에 등록한다)
QORVI_WORKER_MODE=sanctions-list-sync corepack pnpm dev:workers
```

| 환경 변수 | 기본값 | 뜻 |
| --- | --- | --- |
| `QORVI_SANCTIONS_OFAC_SDN_URL` | OFAC 공식 주소 | 목록을 받을 주소 |
| `QORVI_SANCTIONS_SYNC_MAX_REMOVAL_RATIO` | `0.5` | 한 번에 삭제를 허용하는 비율. `1`이면 검사를 끈다 |

## 테스트

단위 테스트는 DB 없이 돈다. 실제 SQL을 검증하는 통합 테스트는 PostgreSQL 주소를 주었을 때만 돈다.

```bash
QORVI_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5433/qorvi \
  go test ./packages/db/ -run Sanctions
```

통합 테스트는 테스트마다 스키마를 새로 만들어 마이그레이션을 적용하고 끝나면 지운다. 추가 → 변경 없음 → 삭제와 변경 → 복귀로 이어지는 나흘 치 시나리오, 승인 거부 시 되돌림, 워커 네 개 동시 실행을 확인한다. 동시 실행 테스트는 advisory lock을 빼면 실패한다.

파서 테스트는 `packages/providers/testdata/ofac/`의 견본 파일을 쓴다. 실제 파일과 같은 구조이고, 안에 든 당사자와 주소는 모두 지어낸 것이다.

## 측정

2026-12-18 발행본 기준이다. Apple M4 노트북 한 대에서 API와 PostgreSQL 14를 같이 띄우고 루프백으로 요청했다. 운영 환경의 수치가 아니다.

| 항목 | 값 |
| --- | --- |
| 목록 크기 | 129MB, 당사자 19,635 |
| 가상자산 주소 | 1,081개 (당사자 114, EVM 137개) |
| 파싱 | 1.7초, 끝난 뒤 힙 3MB |
| 첫 동기화 (내려받기 포함) | 21초 |
| 변경 없는 재동기화 (내려받기 제외) | 1.7초 |

| 요청 | 동시 요청 수 | p50 | p95 | p99 |
| --- | --- | --- | --- | --- |
| 주소 1개 조회 | 1 | 0.11ms | 0.12ms | 0.19ms |
| 주소 1개 조회 | 32 | 0.75ms | 1.49ms | 1.78ms |
| 주소 100개 조회 | 1 | 0.52ms | 0.63ms | 0.67ms |
| 주소 100개 조회 | 32 | 5.19ms | 9.74ms | 15.92ms |

행이 천 개 남짓이라 지금은 인덱스가 있든 없든 속도 차이가 거의 없다. 인덱스는 조회 경로를 스키마에 적어 두는 역할이 더 크다.

## 한계

- 주소가 목록에 직접 올라 있는지만 본다. 제재 주소와 거래로 이어지는지는 [노출 추적](exposure-tracing.md)이 보고, 둘을 등급으로 줄이는 것은 [위험 평가](sanctions-risk.md)가 한다.
- 대조하는 목록은 OFAC SDN 하나다.
- 엔드포인트에 인증과 호출 제한이 없다.
- 목록 상태와 일치 행을 쿼리 두 번으로 읽는다. 그 사이에 동기화가 끝나면 응답의 발행일이 일치 행보다 한 발행본 이전일 수 있다.
- 워커는 한 번 실행하고 끝난다. 주기는 바깥 스케줄러가 정한다.
- 컴플라이언스 도구가 아니다. 규제 요건을 충족하는 스크리닝이나 위험 평가를 대신하지 않는다.
