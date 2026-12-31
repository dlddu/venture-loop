# venture-loop

AI가 구축·운영·유지보수를 맡고, 사람은 규칙과 되돌릴 수 없는 결정만 맡는 무인 수익 실험 플랫폼.

작은 수익 실험을 여러 개 돌리고, AI 운영비를 뺀 순이익으로 살릴 것과 접을 것을 고른다. 안전장치는 프롬프트가 아니라 인프라(카드 한도, 권한, 예산 차단)에 둔다.

## 문서

- [시스템 설계](docs/system-design.md): 원칙, 시스템 구조, 사람이 결정하는 것, 플랫폼 아키텍처, 리스크, 구축 순서
- [인프라 설계](docs/infrastructure.md): k3s·EFS SQLite·CloudFront 배치, 행동 게이트웨이, 자격증명, 배포 파이프라인, 긴급 중단, 비용

## 구성 (1단계: 안전장치)

- `main.go`, `internal/`: 행동 게이트웨이. 에이전트는 `/mcp`(MCP)로 `request_action`을 부르고, 게이트웨이가 정책으로 판정해 장부에 남긴다.
- `policy/actions.json`: 행동 목록. 목록에 없는 행동은 거부되고, 이미지에 함께 빌드된다.
- `internal/ledger`: 추가만 되는 장부(해시 체인 JSONL, `DATA_DIR/ledger.jsonl`). 앞 줄을 고치거나 지우면 기동을 거부한다.
- 쓰기 스위치: 처음에는 꺼져 있다. 꺼져 있으면 모든 쓰기 행동이 거부되고, 실험 일시정지만 허용된다. `POST /admin/writes`(ADMIN_TOKEN)로 켜고 끈다. `WRITES_FORCE_DISABLED=true`면 무조건 꺼진다.
- 에이전트 토큰: `POST /admin/agents`(ADMIN_TOKEN)로 에이전트마다 발급하고 `DELETE /admin/agents/{이름}`으로 폐기한다. 토큰 원문은 발급 응답에만 나오고, 장부에는 SHA-256만 남는다. 같은 이름으로 다시 발급하면 옛 토큰은 바로 멈춘다. 재시작이나 terraform 없이 적용된다. `AGENT_TOKENS` 환경 변수는 kind e2e용으로만 남겨 둔다.
- 알림: 승인 요청과 쓰기 스위치 변경을 PocketAide 푸시로 보낸다(`POCKET_AIDE_URL`). PocketAide 앱에 `venture-loop/venture-loop`이 호출자로 등록돼 있어야 받는다.
- 장부 사본: CronJob `venture-loop-ledger-snapshot`이 매일 03:17(KST) 해시 체인을 검증한 뒤 감사 버킷(S3 객체 잠금)에 올린다. 체인이 깨져 있으면 Job이 실패한다.
- 보호 경로(`.github/protected-paths.txt`): 정책·판정 코드·장부를 바꾸는 PR은 `review/manual-approval` 커밋 상태가 있어야 통과한다.
- 배포: k3s 표준 구조(`pr-gate`, SHA 태그 이미지, `deploy` 브랜치, Flux).

## 구성 (2단계: 측정)

- 상품 관리: `product.create`·`product.update`·`product.archive`·`checkout_link.create` 행동. 에이전트가 `request_action`으로 요청하면 게이트웨이가 정책으로 판정한 뒤 Polar API를 직접 호출하고(`internal/polar`), 결과를 장부에 `action_result`로 남긴다. 금액은 에이전트가 보낸 값이 아니라 params의 가격(USD 센트)으로 판정하고, 50달러를 넘으면 사람 승인. 상품 메타데이터 `experiment`는 게이트웨이가 넣고, 게이트웨이가 그 실험을 위해 만든 상품만 바꿀 수 있다. API는 `POLAR_API_URL`(기본 샌드박스).

- 결제 수신(`POST /webhooks/polar`): Polar 주문 웹훅(`order.paid`, `order.refunded`)을 Standard Webhooks 서명(5분 허용)으로 검증한 뒤 장부에 `payment_event`로 남긴다. 같은 `webhook-id`의 재전송은 한 번만 센다. `POLAR_WEBHOOK_SECRET`이 비어 있으면 503으로 꺼져 있다. 인터넷에 열리는 유일한 경로다.
- 실험 귀속: 주문 또는 상품 메타데이터의 `experiment` 값. 없으면 `unassigned`.
- 정산(`internal/settle`): 실험·통화별로 매출(할인 후·세금 전 `net_amount`), 환불, Polar 수수료(주문의 `platform_fee_amount`, 없으면 결제액 5% + 50¢로 추정하고 `fees_estimated`에 건수를 센다), 비용(`cost` 항목), 순이익을 장부만으로 계산한다. 매일 전날(KST) 정산을 장부에 `settlement`로 한 번 남기고, `GET /admin/settlement?date=YYYY-MM-DD`(ADMIN_TOKEN)로 아무 날이나 볼 수 있다. 금액은 최소 단위(센트)다.

## 구성 (3단계: 실행)

- 운영 화면(`https://venture-loop.llkm.nl/`, Authelia 로그인): 실험 목록(실험 레포 main 의 `experiment.yaml` + 클러스터 상태 + 30일 매출·순이익, 공개 실험은 사이트 링크), 쓰기 스위치 켜기·끄기, 에이전트 실행(오늘 사용량, 보고, 지금 실행), 정산(오늘·30일), 최근 요청 30건, 실험 긴급 중단. 모든 조작은 사유를 받아 `owner:<사용자>` 로 장부에 남는다. 폼은 사용자별 서명 토큰과 Origin 확인으로 다른 사이트에서 보낼 수 없다.
- 금액 승인 페이지: 금액이 행동의 `approval_above`를 넘은 요청(예: 50달러 초과 상품)은 PocketAide 승인이 아니라 venture-loop 의 승인 페이지(`https://venture-loop.llkm.nl/approvals`, Authelia 로그인)에서만 답한다. 자동 응답으로 돈이 승인되는 일을 막기 위해서다. 푸시에 페이지 링크가 붙는다. 이 포트(8081)는 네트워크 정책으로 Traefik 만 들어온다.
- 승인 후 실행: 그 밖에 정책이 사람에게 보내는 요청(예: 실험 삭제)은 PocketAide 승인으로 열린다. 게이트웨이가 15초마다 답을 확인하고, 승인되면 그때의 쓰기 스위치·정책 거부·한도로 다시 확인한 뒤 실행한다. PocketAide 가 자동 응답으로 바로 승인한 경우는 장부에 `pocket-aide (auto)` 로 남는다. PocketAide 가 없을 때는 `GET/POST /admin/approvals`로 사람이 답한다.
- `experiment.pause`: 실험의 Flux Kustomization 을 멈추고(Flux 가 되돌리지 않게) 그 네임스페이스의 Deployment 를 모두 0 으로 줄인다. 안전 행동이라 쓰기 스위치가 꺼져 있어도 허용된다. 다시 켜는 것은 사람이 한다. 권한은 실험 플랫폼이 실험 네임스페이스마다 이 서비스 계정에 준다.
- `experiment.pr`: 실험 하나의 변경을 venture-experiments PR 로 연다. params 는 `title`, `body`, `files`(`path` 와 `content`·`content_base64`·`delete` 중 하나)이고, 경로는 `experiments/<실험>/` 아래로만 붙는다(`..`, 절대 경로, `.git` 거부, 파일 100개·전체 2MB 까지). GitHub App 토큰은 그 레포의 contents·pull_requests 쓰기로만 좁혀 받는다. PR 은 squash 자동 머지를 켜 두고, 머지 여부는 그 레포의 pr-gate·protected-paths 가 정한다. 결과는 PR 번호·주소·브랜치(`venture-loop/<실험>/<요청 id>`)·자동 머지 여부다. 키는 SSM `/flux-cd/venture-loop/github-app` → Secret `venture-loop-github-app` 파일로 읽는다.
- `experiment.delete`: 실험 하나를 통째로 정리한다. 정책상 사람 승인이고, 자동 응답이 있는 PocketAide 가 아니라 venture-loop 승인 페이지로만 간다(금액 승인과 같은 길). 승인되면 같은 GitHub App 이 `experiments/<실험>/` 아래 파일을 모두 지운 커밋에 `review/manual-approval` 상태를 붙인 뒤 PR(`venture-loop/<실험>/delete-<요청 id>`)을 열고 자동 머지를 켠다. 상태 쓰기에는 App 의 Commit statuses 권한이 필요하고, 이 토큰만 따로 받는다. 권한이 없으면 PR 은 사람 승인 상태를 기다린다. `experiment.pr` 로 `experiment.yaml` 을 지우는 요청은 거부한다(venture-experiments 의 scope 검사도 제거를 사람 승인으로 본다).
- 배포 확인(`internal/smoke`, `SMOKE=on`): `experiment.pr` 로 연 PR 이 머지되면 그 변경이 실제로 뜰 때까지 매분 본다. 뜬 것의 기준은 deploy 브랜치의 `Source-Commit` 이 그 머지를 포함하고, 실험의 Flux Kustomization 이 그 deploy 커밋을 적용해 Ready 이고, 네임스페이스의 Deployment 가 모두 롤아웃·가용이며, 공개 실험은 `https://<실험>.dlddu.dev/` 가 5xx 가 아닌 것이다(클러스터 안에서 그 주소에 닿지 않으면 롤아웃으로 판단). 머지 후 `SMOKE_DEADLINE`(20분) 안에 뜨지 않으면 `experiments/<실험>/` 을 머지 전 상태로 되돌리는 PR(`venture-loop/<실험>/revert-<머지>`)을 같은 App 으로 열고 자동 머지를 켠다. 머지 전에 없던 새 실험은 되돌릴 곳이 없고 제거는 사람 몫이라 `experiment.pause` 로 멈춘다. 결과는 장부 `smoke_result`(pass·revert·pause·skip·error)로 남고 실패는 푸시된다. 사람이 연 PR 이나 되돌림 리허설은 `POST /admin/smoke` `{pr, experiment, by, reason}`(ADMIN_TOKEN)로 지켜보게 하고, `GET /admin/smoke` 로 결과를 본다. 권한은 이미 있는 것만 쓴다(Kustomization get, Deployment get/list).
- 개발 에이전트(`internal/dev`, `agent/dev/`, `DEV_RUNS=on`): venture-loop 자신의 이슈를 고친다. 소유자가 쓰고 소유자가 `agent:ready` 를 붙인 이슈(가장 오래된 것부터)를 06–08시 KST, 하루 3회, 회당 30분, 한 번에 하나, 쓰기 스위치가 켜져 있을 때만 집는다.
  - Job(`dev-run-<n>`, 이미지 `venture-loop-dev-agent`)은 레포를 공개 주소로 클론하고 `.agent/RULES.md` 를 규칙으로 Claude Code 를 돌린 뒤 로컬 검사(gofmt·vet·test -race)를 최대 두 번 더 고친다. 바뀐 파일을 로그에 찍을 뿐 커밋·푸시하지 않는다. 게이트웨이 토큰도 GitHub 자격 증명도 없다(Claude 토큰과 작업 파일만).
  - 게이트웨이가 그 파일로 브랜치 `agent/issue-<이슈>-run-<n>` 과 PR(`Closes #이슈`)을 연다. 같은 GitHub App, 토큰은 venture-loop 레포·contents/pull_requests/issues 쓰기·checks 읽기로 좁힌다. 이슈 라벨은 `agent:working` → `agent:pr`.
  - CI(`pr-gate`)가 실패하면 같은 브랜치에 고치는 실행을 한 번 더 하고, 두 번째도 실패하면 `agent:stuck` 과 푸시. 검사 실패·변경 없음·Job 실패도 `agent:stuck`. 사용량 한도면 이슈를 `agent:ready` 로 돌려 다음 날 다시.
  - 머지는 `.agent/autonomy.yml` 등급을 따른다. 판정기(`.github/workflows/agent-risk.yml`, `scripts/agent_risk.py`, base 브랜치 것)가 `risk:low`/`risk:human` 라벨을 붙이고, 등급이 L1 이상이며 저위험일 때만 자동 머지를 켠다. 지금은 모두 L0 이라 사람이 머지한다.
  - 장부 `dev_run`, `GET /admin/dev`.
- 주간 리포트(`internal/report`, `WEEKLY_REPORT=on`): 월요일 09시 KST 에 venture-loop 이슈(라벨 `report`)로 지난 7일을 낸다. 개발 에이전트는 작업 종류별 이슈·PR·머지·무수정 머지(사람 커밋 없음)·7일 내 되돌림(`Reverts …#N`)·stuck·비용(Claude Code 추정치, 실패 실행 포함)·연속 무수정 머지, 실험은 실험 PR 수와 배포 확인 결과(통과·되돌림·일시정지)와 누적 실패율. 등급 후보(L0→L1 연속 무수정 20건, 출발값)를 적을 뿐 등급은 바꾸지 않는다. 장부 `weekly_report` 로 한 주 한 번.
- 에이전트 실행(`internal/runs`, `agent/`): 게이트웨이가 정해진 시각에 `venture-loop-agents` 네임스페이스에 Job 을 만들어 Claude Code(`agent/Dockerfile`)를 한 번 돌린다. 지침은 `agent/PLAYBOOK.md`.
  - 예산(배포 env, 바꾸려면 PR): 02–05시 KST 매시 한 번, 하루 4회(사람이 `POST /admin/runs`로 시작한 것도 포함), 회당 30분(Job `activeDeadlineSeconds`), 한 번에 하나, 모델 sonnet. 횟수는 장부(`agent_run`)에서 세므로 재시작해도 초기화되지 않는다.
  - 자격 증명: 실행마다 게이트웨이가 토큰 `run-<번호>` 를 발급해 Job 이 소유한 Secret 으로 넘기고, 끝나면 폐기한다. Claude 토큰은 SSM `/flux-cd/venture-loop/claude-code`(session-platform 토큰 사본, 따로 관리 예정) → Secret `venture-loop-claude-code`.
  - 도구: MCP `history`(이전 실행 보고와 최근 요청), `gateway_status`, `settlement`, `request_action`, 실험 레포 읽기 전용 사본, 웹 조회. 셸과 파일 쓰기는 없다.
  - 끝나면: 에이전트의 마지막 보고(`VL_RESULT` 줄)를 장부에 남기고 푸시한다. 구독 사용량 한도에 걸리면(종료 코드 75) 그날 남은 실행은 건너뛴다.
  - 쓰기 스위치가 꺼져 있으면 에이전트는 상황을 보고 계획만 남긴다.
- 지표(`METRICS_LISTEN_ADDR`, 9090 `/metrics`, Alloy 만 접근): `venture_loop_build_info`, `_writes_enabled`, `_pending_approvals`, `_ledger_entries`, `_requests_total{action,verdict}`, `_action_results_total{action,result}`, `_webhooks_total{result}`(프로세스 시작 이후), `_agent_runs_total{outcome}`, `_agent_run_running`, `_agent_runs_today`, `_agent_runs_daily_cap`, `_agent_run_last_start/end_timestamp_seconds`, `_agent_run_cost_usd_total`, `_revenue_minor`·`_net_profit_minor`·`_orders{experiment,currency,window=30d|today}`. 웹훅 말고는 모두 장부에서 매번 계산한다. 알림 규칙은 infrastructure `grafana-alerting`.
- 에이전트 로그: 실행의 단계마다(말, 도구 호출, 도구 결과) 한 줄씩 파드 로그로 내보내고, Alloy 가 Loki 로 보낸다(`{namespace="venture-loop-agents"}`).

- 사람에게 묻기(`internal/questions`): 에이전트는 MCP `ask_owner` 로 사람만 정할 수 있는 결정을 묻는다(선택지 2~4개, 추천과 이유, 기한, 답이 없을 때의 기본값). 장부(`question_asked`/`question_answered`)에 남고, "결정 필요 #N" 푸시가 간다(22–08시에 생긴 질문은 08시 KST 에). 사람은 운영 화면의 "결정 대기"에서 답하고, 기한이 지나면 기본값이 답이 된다. 답은 다음 실행의 `history` 에 들어간다. 열린 질문은 3개까지. 언제 묻는지는 `agent/PLAYBOOK.md` "사람에게 묻기".
- 에이전트에게 지시(`internal/instructions`): 사람이 운영 화면의 "에이전트에게 지시" 칸에 적으면 장부(`instruction_given`)에 남고, 다음 실행이 `history` 의 `instructions` 에서 읽어 가장 먼저 처리한다. "지시하고 지금 실행"은 하루 실행 횟수 안에서 바로 실행을 시작한다. 에이전트는 MCP `report_instruction` 으로 진행 중·완료·못 함을 적고(`instruction_reported`), 화면에 그대로 보인다. 열린 지시는 5건까지, 취소할 수 있다(`instruction_cancelled`). 지시는 권한이 아니다: 쓰기 스위치·정책·승인은 그대로 적용된다.

## 무인 개발 (플랫폼 코드)

venture-loop 자신의 코드도 이슈 → 에이전트 → PR 로 고친다. 등급과 규칙은 `.agent/`(보호 경로)에 있다.

- 등급: `.agent/autonomy.yml`. 작업 종류(bugfix·feature·maintenance)마다 L0~L3, 지금은 모두 **L0**(PR 까지 무인, 머지는 사람). `always_human` 경로는 등급과 관계없이 사람이 머지한다.
- 에이전트 규칙: `.agent/RULES.md`(개발 에이전트의 CLAUDE.md).
- 이슈 템플릿 3종(버그·기능 스펙·유지보수). 상태 라벨 `agent:ready` → `agent:working` → `agent:pr`, 막히면 `agent:stuck`, 사람 경로면 `agent:needs-human`. **`agent:ready` 는 레포 소유자가 쓴 이슈에 소유자가 붙인 것만** 유효하다. 다른 사람이 쓴 이슈는 소유자가 옮겨 적은 뒤 붙인다.

