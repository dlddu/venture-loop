# venture-loop 인프라 설계

> 시스템 설계: [system-design.md](system-design.md)

작성일: 2026-12-11 · 갱신: 2026-12-12 (1·2단계 구축 결과 반영)

통제부와 실험 모두 기존 k3s 클러스터에 Flux GitOps로 올린다. 실험은 한 레포(`venture-experiments`)의 디렉터리 하나이고, 클러스터에서는 실험마다 네임스페이스로 격리한다. AI의 모든 쓰기는 행동 게이트웨이 한 곳을 지나며, 쓰기 자격증명은 게이트웨이만 가진다. 공개 트래픽은 CDN 없이 클러스터의 Traefik으로 바로 들어오고, WAF와 요청 수 제한을 거친다.

## 배치 원칙

통제부와 실험을 같은 k3s 클러스터에 두되, 실험마다 네임스페이스로 격리한다. Flux나 통제부가 멈춰도 이미 떠 있는 실험 Pod는 계속 돌고 매출도 계속 난다. 통제부 장애는 "새 변경이 없다"는 뜻일 뿐이다.

| 영역 | 위치 | 이유 |
| --- | --- | --- |
| 통제부 (행동 게이트웨이, 장부, 정산, 결제 수신기) | k3s `venture-loop` 네임스페이스, 레포 `dlddu/venture-loop` | 이미 운영 중인 클러스터라 추가 고정비가 거의 없다. 기존 배포 표준(pr-gate, deploy 브랜치, flux-cd-apps)을 그대로 쓴다 |
| 실험 | 레포 `dlddu/venture-experiments`의 `experiments/<이름>/`, 클러스터에서는 실험마다 `exp-<이름>` 네임스페이스 | 레포 생성이 필요 없어 실험을 PR 하나로 열고 닫는다(GitHub App 토큰으로는 레포를 만들 수 없다). 정식으로 올릴 실험만 나중에 레포를 분리한다 |
| 공개 경로 | `*.dlddu.dev` → 클러스터 LB → Traefik(websecure, Let's Encrypt) → WAF(`traefik/waf`, coraza-forward-auth) + 요청 수 제한 | CDN과 AWS WAF 없이 시작한다. 인증서는 호스트마다 Traefik이 받는다. CDN은 트래픽이 생기면 다시 판단한다 |
| 결제 | Polar(판매대행, Merchant of Record). 지금은 샌드박스 | 세무 책임을 넘긴다. 상품·결제 링크는 게이트웨이가 만들고, 결제 웹훅만 공개로 받는다 |
| 장부 | 게이트웨이 PVC(EFS)의 해시 체인 JSONL | 추가만 된다. 앞 줄을 고치거나 지우면 기동을 거부한다 |
| 장부 사본 | S3 버킷 `kubernetes-venture-loop-audit`, 객체 잠금(Governance, 365일) | 통제부가 뚫려도 기록을 지우거나 고칠 수 없다 |
| 사람 화면 | PocketAide 푸시 + GitHub 커밋 상태(`review/manual-approval`) 승인 | 새 앱 없이 기존 알림과 수동 승인 흐름을 재사용한다 |

Supabase, Vercel, CloudFront는 쓰지 않는다.

## 흐름

에이전트는 게이트웨이에만 쓰기를 요청할 수 있다. 게이트웨이의 쓰기는 GitHub PR(실험 변경)과 Polar API(상품·결제 링크) 두 가지다. Flux가 PR 결과를 실험 네임스페이스에 반영한다. 돈과 기록은 반대로 들어오기만 한다: Polar 결제 웹훅은 장부로, 장부 사본은 지울 수 없는 S3로 간다.

```
에이전트 ──MCP──▶ 행동 게이트웨이 ──▶ Polar API (상품, 결제 링크)
                   │  └──▶ GitHub PR (venture-experiments)  ──▶ Flux ──▶ exp-<이름>
                   ▼
고객 ──▶ <이름>.dlddu.dev (Traefik, WAF) ──▶ 실험 앱
고객 결제 ──▶ Polar ──웹훅──▶ hooks.dlddu.dev/webhooks/polar ──▶ 장부 ──매일──▶ S3(객체 잠금)
```

## 행동 게이트웨이

에이전트는 외부 서비스의 쓰기 자격증명을 하나도 갖지 않는다. 모든 쓰기는 MCP로 행동 게이트웨이(`POST /mcp`, `request_action`)를 호출하고, 게이트웨이가 정책을 확인한 뒤 자기만 가진 자격증명으로 실행한다.

1. 에이전트가 행동을 요청한다: 행동 이름, 대상 실험, 파라미터, 사유. 금액은 에이전트가 보낸 값이 아니라 실행기가 파라미터에서 읽은 값(예: 상품 가격)으로 판정한다.
2. 게이트웨이가 이미지에 빌드된 정책(`policy/actions.json`)으로 판정한다: 허용, 거부, 사람 승인.
3. 요청과 판정을 장부에 `action_request`로 남긴다. 기록이 안 되면 거부한다.
4. 허용이고 실행기가 있으면 실행하고, 결과를 `action_result`로 남긴다.
5. 사람 승인이면 PocketAide로 푸시한다. 승인 뒤 실행하는 경로는 3단계에서 붙인다.

행동은 목록으로 정의하고, 목록에 없는 행동은 모두 거부한다.

| 행동 | 판정 | 실행기 |
| --- | --- | --- |
| `experiment.pause` | 항상 허용(쓰기 스위치가 꺼져도) | 3단계 |
| `experiment.pr`, `experiment.create` | 허용 | 3단계 |
| `product.create`, `product.update` | 허용, 가격 50달러 초과는 사람 승인 | Polar |
| `product.archive`, `checkout_link.create` | 허용 | Polar |
| `spend` | 허용, 한도 0(사람이 정하기 전까지 모든 지출 거부) | 없음 |
| `support.reply` | 허용 | 없음 |
| `experiment.delete`, `platform.protected_change` | 사람 승인 | 없음 |
| `spend.long_term`, `outreach.new` | 거부 | 없음 |

- **쓰기 스위치**: 처음에는 꺼져 있다. 꺼져 있으면 쓰기 행동은 모두 거부되고 실험 일시정지만 허용된다. 사람이 `POST /admin/writes`(ADMIN_TOKEN)로 켜고 끄며, 바뀔 때마다 장부에 남고 푸시가 간다. `WRITES_FORCE_DISABLED=true`면 무조건 꺼진다.
- **실험별 격리**: Polar 상품을 만들 때 게이트웨이가 메타데이터 `experiment`를 넣고, 게이트웨이가 그 실험을 위해 만든 상품만 바꿀 수 있다(소유 정보는 장부에서 복원). 사람이 만든 상품이나 다른 실험의 상품은 건드리지 못한다.
- **에이전트 토큰**: `POST /admin/agents`로 에이전트마다 발급하고 `DELETE /admin/agents/{이름}`으로 폐기한다. 원문은 발급 응답에만 나오고 장부에는 SHA-256만 남는다. 발급·폐기는 푸시로 알린다.
- **보호 경로**: `policy/`, `internal/gateway/decide.go`, `internal/ledger/`, 보호 장치 자신. 이 경로를 바꾸는 PR은 `review/manual-approval` 커밋 상태가 있어야 `protected-paths` 체크(pull_request_target, base 스크립트)를 통과한다.
- **금액 한도는 두 곳에서 막는다.** 게이트웨이의 판정과, ResourceQuota·결제사 설정 같은 게이트웨이 바깥의 한도다.

## 계정과 자격증명

| 서비스 | 격리 단위 | 자격증명 | 가진 쪽 |
| --- | --- | --- | --- |
| GitHub | 플랫폼 레포 `venture-loop`, 실험 레포 `venture-experiments` | GitHub App 설치 토큰(단기) | 게이트웨이(3단계) |
| Polar | 조직 1개(샌드박스), 실험마다 상품 | Organization Access Token(SSM `/flux-cd/venture-loop/polar`, 범위: products·checkout_links), 웹훅 서명 키(같은 파라미터) | 게이트웨이 |
| 에이전트 | 에이전트마다 토큰 1개 | 게이트웨이가 발급, 해시만 장부에 | 각 에이전트 |
| 관리자 | — | ADMIN_TOKEN(SSM `/flux-cd/venture-loop/secrets`, terraform) | 사람(클러스터 안 일회성 파드로 사용) |
| k3s 실험 네임스페이스 | 실험마다 `exp-<이름>` | 실험 Pod에는 서비스 계정 토큰이 없다 | 해당 없음 |
| AWS S3 | 감사 버킷 | IAM 역할 `kubernetes-venture-loop`, PutObject만 | 장부 사본 CronJob |
| AI API | 에이전트 역할마다 | API 키 + 지출 한도 | 각 에이전트(3단계) |
| 클러스터 읽기(배포 확인) | 게이트웨이 서비스 계정의 기존 Role | Kustomization get, Deployment get·list만. 새 권한 없음 | 게이트웨이 |
| 개발 에이전트 Job | 운영 에이전트와 같은 네임스페이스·Role | Claude 토큰과 작업 파일만. 게이트웨이 토큰도 GitHub 자격증명도 없다 | 개발 Job |

k3s 안의 네임스페이스는 세 종류다.

- `venture-loop`: 행동 게이트웨이(장부·정산·결제 수신기 포함). Polar 토큰과 관리자 토큰은 여기 Secret에만 있다. MCP와 관리 엔드포인트는 내부 전용이고, 공개는 `POST hooks.dlddu.dev/webhooks/polar` 한 경로뿐이다.
- `venture-experiments`: Flux 객체(GitRepository, 실험별 Kustomization)와 실험별 서비스 계정만 있다. 실험 Pod는 없다.
- `exp-<이름>`: 실험 앱. 아래 플랫폼 규칙이 걸린다.

Polar, 은행, 도메인 등록 기관의 소유자 계정은 사람만 갖고 2단계 인증을 건다.

## 배포 파이프라인

**플랫폼 (venture-loop 레포)**

```
venture-loop/
  main.go
  policy/              행동 목록, 한도                     (보호)
  internal/gateway/    판정(decide.go, 보호)·실행·에이전트 토큰
  internal/ledger/     해시 체인 장부                       (보호)
  internal/payments/   Polar 웹훅 서명 검증·파싱
  internal/settle/     실험별 정산
  internal/polar/      Polar 상품·결제 링크 실행기
  internal/server/     HTTP(MCP, 관리, 웹훅)
  internal/notify/     PocketAide 푸시
  internal/snapshot/   장부 사본
  internal/smoke/      배포 확인(머지된 실험 변경이 뜨는지, 안 뜨면 되돌림)
  internal/dev/        개발 에이전트(소유자 이슈를 Job 으로 고쳐 PR)
  internal/report/     주간 리포트(지표와 등급 후보를 이슈로)
  agent/dev/           개발 에이전트 Job 이미지
  deploy/              kustomize base + overlays(prod, e2e)
  docs/
```

1. PR이 열리면 단일 필수 체크 `pr-gate`가 단위 테스트와 kind e2e(게이트웨이 스위치·정책, 결제 웹훅→정산, 에이전트 토큰)를 돌린다.
2. 보호 경로를 건드리는 PR은 `protected-paths` 체크까지 통과해야 머지된다.
3. main에 머지되면 커밋 SHA 태그 이미지를 발행하고 `deploy` 브랜치에 pin한다. Flux가 반영한다.

**실험 (venture-experiments 레포)**

```
experiments/<이름>/
  experiment.yaml   name, hypothesis, public
  app/              Dockerfile 과 코드
  deploy/           kustomize. Deployment·Service·ConfigMap·Job·CronJob 만, `image: web`
```

1. **PR 규칙**: PR 하나는 실험 하나만 바꾼다. 실험 규칙(허용 kind, `image: web`, Secret·서비스 계정·호스트 네트워크 금지)은 `protected-paths` 체크가 base 브랜치의 스크립트로 검사한다. `experiments/` 밖(플랫폼)을 바꾸면 사람 승인이 필요하다. `pr-gate`는 검사와 바뀐 실험의 이미지 빌드를 돌린다.
2. **배포**: main에 머지되면 실험 이미지를 `ghcr.io/dlddu/venture-experiments/<이름>:<app 트리 해시>`로 발행한다(내용이 같으면 다시 빌드하지 않는다). 그리고 `platform/`을 렌더해 `deploy` 브랜치에 쓴다. Flux가 `platform/`을 적용한다.
3. **플랫폼이 실험마다 만드는 것**(실험 PR은 바꿀 수 없다):
   - 네임스페이스 `exp-<이름>`: Pod Security `restricted`, ResourceQuota(CPU 요청 500m, 메모리 요청 512Mi·한도 1Gi, Pod 6, PVC 0), LimitRange.
   - NetworkPolicy: 들어오는 건 Traefik만, 나가는 건 DNS와 인터넷만. 클러스터·노드·사설망·메타데이터 주소는 막는다.
   - 입장 정책(ValidatingAdmissionPolicy): 실험 Pod는 Secret을 마운트하거나 env로 읽을 수 없고 서비스 계정 토큰도 없다.
   - 실험의 `deploy/`는 그 네임스페이스의 허용된 kind만 만질 수 있는 서비스 계정으로 Flux가 적용한다.
   - 공개 실험은 `https://<이름>.dlddu.dev`(WAF + 요청 수 제한).
4. **종료**: 디렉터리를 지우면 그 실험의 네임스페이스와 Kustomization이 지워진다. Polar 상품은 `product.archive`로 판매를 멈춘다.

**DB가 필요해지면 (EFS 위 SQLite 규칙)**

지금 실험에는 볼륨이 없다(PVC 한도 0). 실험이 DB를 필요로 하면 플랫폼에 볼륨을 추가하고 다음을 고정한다.

- 쓰는 Pod는 1개: `replicas: 1`, 배포 전략 `Recreate`.
- 볼륨은 Flux prune에서 제외한다.
- 매일 SQLite 온라인 백업을 S3에 올린다.
- 쓰기가 많아지거나 Pod가 여러 개 필요해지면 그 실험만 관리형 DB로 옮긴다. 매출이 생긴 뒤에 사람이 정한다.

## 자율 개발과 배포 확인

| 기능 | 하는 일 | 권한 |
| --- | --- | --- |
| 배포 확인(`SMOKE=on`) | `experiment.pr`로 연 PR이 머지되면 변경이 뜰 때까지 본다. 20분 안에 안 뜨면 되돌림 PR을 연다. 새 실험은 되돌릴 곳이 없어 일시정지한다 | Kustomization get, Deployment get·list만. 되돌림 PR은 게이트웨이의 GitHub App |
| 개발 에이전트(`DEV_RUNS=on`) | 소유자가 `agent:ready`를 붙인 이슈를 Job으로 고친다. 게이트웨이가 그 결과 파일로 PR을 연다 | Job은 운영 에이전트와 같은 네임스페이스·Role, 토큰 없음 |
| 주간 리포트(`WEEKLY_REPORT=on`) | 월요일 09시(KST) 지난 7일 지표를 이슈로 낸다. 등급 후보만 적고 등급은 바꾸지 않는다 | 기존 GitHub App |

**예산**: 사람이 정하고 배포 env로 둔다. 바꾸려면 PR이다.

| 에이전트 | 시각(KST) | 횟수 | 회당 |
| --- | --- | --- | --- |
| 운영 | 02–05시 | 하루 4회 | 30분 |
| 개발 | 06–08시 | 하루 3회 | 30분 |

- 둘 다 한 번에 하나만 돌고, 횟수는 장부에서 센다. 재시작해도 초기화되지 않는다.
- **머지**: `.agent/autonomy.yml` 등급을 따른다. 지금은 모두 L0이라 사람이 머지한다. 정책·장부·결제·권한·CI 같은 `always_human` 경로는 등급과 관계없이 사람이 머지한다.
- **기록**: 장부에 `smoke_result`, `dev_run`, `weekly_report`가 남는다. 배포 확인 실패와 개발 `agent:stuck`은 푸시된다.

## 돈의 흐름

돈은 외부 서비스 사이에서만 움직이고, 장부는 그 사실을 받아 적기만 한다. 은행 이체 API는 연결하지 않는다.

| 흐름 | 경로 | 한도를 거는 곳 |
| --- | --- | --- |
| 매출 | 고객 → Polar → 정산 → 전용 계좌 | 해당 없음 |
| 실험 지출 | 전용 계좌 → 가상카드 | 카드 한도(`spend` 정책 한도는 아직 0) |
| 클러스터 | 기존 AWS 계정 비용 | 실험마다 ResourceQuota |
| AI API | 에이전트별 키 | 키별 지출 한도 |
| 수익 회수 | 전용 계좌 → 개인 계좌 | 사람만 한다 |

**장부에 적는 방법**

- **결제 수신기**(`POST /webhooks/polar`): Standard Webhooks 서명(5분 허용)을 검증한 주문 이벤트(`order.paid`, `order.refunded`)만 `payment_event`로 남긴다. 같은 `webhook-id`의 재전송은 한 번만 센다. 서명 키가 없으면 503으로 꺼져 있다.
- **실험 귀속**: 주문 또는 상품 메타데이터의 `experiment`. 없으면 `unassigned`.
- **정산**: 실험·통화별 매출(할인 후·세금 전 `net_amount`), 환불, Polar 수수료(주문의 `platform_fee_amount`, 없으면 5% + 50¢로 추정하고 건수를 센다), 비용, 순이익. 장부만으로 계산하므로 S3 사본으로 누구나 다시 정산할 수 있다. 매일 전날(KST) 정산을 장부에 `settlement`로 남기고, `GET /admin/settlement?date=`로 조회한다.
- **사본**: 매일 03:17(KST) CronJob이 해시 체인을 검증한 뒤 장부를 S3 객체 잠금 버킷에 올린다. 외부 서비스 기록과 맞지 않으면 외부 기록이 맞는 것으로 본다.

## 긴급 중단

긴급 중단은 세 단계다. 1·2단계는 조건이 맞으면 자동으로 발동하고, 사람도 버튼 하나로 누를 수 있다. 다시 켜는 것은 모두 사람이 한다.

| 단계 | 범위 | 하는 일 | 자동 발동 조건 |
| --- | --- | --- | --- |
| 1. 실험 중단 | 실험 하나 | replicas 0과 공개 경로 제거, 상품 판매 중지 | 실험 예산 초과, 오류 급증, 결제 분쟁 발생 |
| 2. 에이전트 중단 | 모든 쓰기 | 게이트웨이 쓰기 스위치를 끈다(지금 구현됨). 개발 에이전트도 스위치가 꺼져 있으면 새 실행을 시작하지 않는다. 운영 중인 실험은 그대로 둔다 | 전체 일일 지출 한도 초과, 거부된 행동 요청이 짧은 시간에 반복됨 |
| 3. 자격증명 회수 | 모든 자격증명 | GitHub App 설치 정지, 에이전트 토큰·Polar 토큰 폐기·재발급, 카드 동결 | 없음. 유출이 의심될 때 사람이 절차서대로 실행한다 |

1단계는 Git 변경을 기다리지 않는다. 게이트웨이가 그 실험의 Flux 동기화를 멈추고 바로 replicas를 0으로 줄인 뒤, 같은 상태를 Git에도 기록한다. 2단계가 실제로 동작하는지는 한 달에 한 번 자동 훈련으로 확인한다.

## 관측과 알림

사람에게 푸시가 가는 것은 "결정이 필요하다"와 "사고가 났다", 그리고 권한이 바뀐 일(쓰기 스위치, 에이전트 토큰)이다. 나머지는 대시보드와 분기 리포트로만 본다.

| 등급 | 예 | 경로 |
| --- | --- | --- |
| 결정 필요 | 사람 승인 요청, 한도 증액 제안 | PocketAide 푸시 + 승인 |
| 권한 변경 | 쓰기 스위치 켜짐·꺼짐, 에이전트 토큰 발급·폐기 | PocketAide 푸시 |
| 사고 | 긴급 중단 자동 발동, 결제 분쟁, 정산 실패 | PocketAide 푸시 즉시 |
| 정보 | 실험 시작·종료, 배포, 주간 수치 | 푸시 없음. 대시보드와 분기 리포트 |

- **플랫폼**: 기존 클러스터 모니터링(Grafana)에 게이트웨이 판정 수, 정산 성공 여부, 에이전트 실행 실패를 올린다.
- **실험**: 실험 Pod의 로그와 오류율, 주기적으로 랜딩 페이지와 결제 흐름을 눌러보는 점검.
- **돈**: 실험별 매출, 비용, 순이익, 종료까지 남은 일수.
- **작업 기록**: 에이전트가 한 일의 요약은 기존 OpenSearch에 쌓는다.

## 비용 원칙

- **통제부와 실험**: 기존 클러스터에 얹는다. 실험을 여는 데 추가 고정비가 거의 들지 않는다.
- **실험당 상한**: ResourceQuota로 CPU·메모리를 묶는다. 트래픽이 몰려도 요금이 튀지 않고 그 실험만 느려진다.
- **공개 경로**: CDN과 매니지드 WAF가 없어 트래픽 종량 요금이 없다. WAF는 클러스터 안의 공유 판정 서비스 하나다.
- **AI API**: 규칙 기반 검사를 먼저 돌리고 이상할 때만 AI를 부른다. 큰 모델은 드물게, 반복 작업은 작은 모델을 쓴다.
- **배분**: 클러스터 비용과 에이전트 실행 비용도 실험별 자원 요청량으로 나눠 순이익에 넣는다(정산의 `cost` 항목).
- **상한**: 동시에 돌릴 수 있는 실험 수는 클러스터 용량이 정한다. 노드 추가는 고정비를 늘리는 일이라 사람이 승인한다.

## 구축 순서

1. **안전장치** — 완료(2026-12-11)
   - 게이트웨이(행동 목록, 기본 거부, 쓰기 스위치), 해시 체인 장부, 보호 경로, PocketAide 푸시, S3 객체 잠금 사본.
   - 완료 기준: 스위치를 끄면 모든 쓰기 요청이 거부된다.
2. **측정** — 완료(2026-12-12)
   - Polar(샌드박스) 결제 수신기와 일일 정산, 게이트웨이의 Polar 상품·결제 링크 행동, 에이전트 토큰 발급.
   - `*.dlddu.dev` 와일드카드 DNS, `hooks.dlddu.dev` 공개 경로.
   - 실험 단일 레포 `venture-experiments`와 실험 격리 플랫폼, 점검용 실험 `test`(test.dlddu.dev).
   - 완료 기준: 게이트웨이로 만든 상품의 테스트 결제가 장부에 들어오고 실험별 순이익이 계산되었다.
3. **실행**
   - 게이트웨이에 `experiment.pr`(venture-experiments PR), `experiment.pause` 실행기와 승인 후 실행 경로를 붙인다.
   - 빌더·운영 에이전트를 돌리고, 실험 주기 점검을 붙인다.
   - 완료 기준: 첫 실험이 에이전트의 PR로 공개되고, 첫 매출이 장부에 들어온다.
4. **자율 검토**
   - reconciler 루프를 실험 단위로 확장하고 검토자 에이전트와 자동 머지 규칙을 붙인다.
   - 긴급 중단 1·2단계 자동 발동과 월간 훈련을 켠다.
   - 완료 기준: 한 달 동안 정책 안의 작업이 사람 승인 없이 처리되었고 규칙 위반이 0건이다.
5. **발굴과 확장**
   - 발굴 에이전트에 읽기 전용 웹 접근을 주고, 실험별 지출 수단을 자동화한다.
   - 완료 기준: 실험층 전체의 순이익이 자본층 수익률을 넘는다.

## 사람이 정할 것

- [x] 판매대행 결제사: Polar. 지금은 샌드박스, 조직 기본 통화 USD.
- [x] 도메인: `dlddu.dev` 하위 주소를 실험에 쓴다(apex·www는 GitHub Pages).
- [x] 공개 경로: CDN 없이 Traefik + WAF(coraza-forward-auth) + 요청 수 제한.
- [x] 실험 레포: 단일 레포, 정식화할 때 분리.
- [ ] 실제 판매 전환: Polar 운영 조직과 정산 계좌, `POLAR_API_URL`을 운영으로 바꾸는 PR.
- [ ] 가상카드 발급사: 카드마다 한도를 걸 수 있는 곳. 없으면 카드 1장과 서비스별 지출 상한으로 대신한다.
- [ ] 법적 주체와 전용 계좌.
- [ ] 금액: 위험자본 한도, 월 AI 예산, 전체 일일 지출 한도(`spend` 정책 한도, 긴급 중단 2단계 기준).
- [ ] 에이전트 실행 위치: k8s Job으로 새로 만들지, 기존 세션 플랫폼을 쓸지.
