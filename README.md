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
- 알림: 승인 요청과 쓰기 스위치 변경을 PocketAide 푸시로 보낸다(`POCKET_AIDE_URL`). PocketAide 앱에 `venture-loop/venture-loop`이 호출자로 등록돼 있어야 받는다.
- 장부 사본: CronJob `venture-loop-ledger-snapshot`이 매일 03:17(KST) 해시 체인을 검증한 뒤 감사 버킷(S3 객체 잠금)에 올린다. 체인이 깨져 있으면 Job이 실패한다.
- 보호 경로(`.github/protected-paths.txt`): 정책·판정 코드·장부를 바꾸는 PR은 `review/manual-approval` 커밋 상태가 있어야 통과한다.
- 배포: k3s 표준 구조(`pr-gate`, SHA 태그 이미지, `deploy` 브랜치, Flux).
