# 개발 워커 앱 API

## 개발 워커풀 할당

운영자가 준비한 ATE 풀을 개발 네임스페이스의 `WorkerProfile`로 연결하고, Run API 설정의 `workerPools`에 항목을 추가한다. 예를 들어 `{"organizationId":"org-uuid","id":"http-standard","displayName":"개발 HTTP 표준 풀","profile":"arm64-dev"}`를 등록한다. 해당 조직의 프로젝트에도 기존 `projects` 설정이 필요하다. 새 프로젝트에서 콘솔 할당으로 프로필을 관리할 때는 `approvedProfiles`를 빈 배열로 둔다. 기존 정적 승인 프로필은 계속 사용할 수 있다.

- 조직 관리자가 `GET /projects/{project}/worker-pool-candidates`에서 후보와 할당 상태를 조회한다. `PUT /projects/{project}/worker-pool-assignments/{workerPoolId}`로 프로젝트에 할당한다. 두 경로 모두 API Platform의 `GET /projects/{project}/worker-pool-access`에 조직 관리 권한을 확인한다.
- 프로젝트 조회 권한이 있는 사용자는 `GET /projects/{project}/worker-pool-assignments`에서 할당된 항목만 조회한다. 콘솔은 이 결과로 앱 등록 프로필과 개발 배포 대상 선택지를 채운다.
- 개발 배포 요청에 `workerPoolAssignmentId`를 보내면 서버가 인증된 조직·프로젝트의 할당에서 프로필을 해석한다. 할당 ID를 생략한 경우 최초 배포는 등록 프로필을 사용하고, 현재 배포에 프로필이 지정된 경우 그 대상을 유지한다. UID 또는 세대가 바뀐 프로필은 기존 할당으로 제출할 수 없다. 리소스 버전, 패키지 갱신과 동일 재시도 계약은 유지한다.

`examples/books/app`은 제한된 샘플 목록을 제공하는 OCI 앱이다. Echo와 같은 공통 런타임과 패키징 도구를 사용한다. 개발 배포 후 `{"query":"한강"}`을 보내면 도서 두 건을 반환한다. 동일 프로젝트의 기존 API에서 고정 경로 POST 연산을 개발 `POST /invoke`에 연결해 같은 응답을 확인한다.

앱 서버에는 인증된 요청에서 조직과 프로젝트를 결정하는 권한 검사, 프로젝트별 승인 프로필과 앱별 개발 호스트 설정, PostgreSQL 및 범위가 제한된 Kubernetes 클라이언트가 필요하다. Run API의 `-worker-app-config-file` 플래그로 경로를 활성화한다. API Platform은 권한 검사를 활성화하고 `worker-app-access` 경로를 제공해야 한다. 워커 API는 해당 HTTPS 서버에 사용자 Bearer 토큰을 전달하여 조직·프로젝트 범위를 확인한다.

콘솔이 `X-Org-Id`를 보낼 때 Run API는 그 조직도 권한 서버에 전달한다. 인증된 조직과 일치할 때만 프로젝트 조회나 변경이 가능하다.

같은 네임스페이스에 `deploy/run-api/worker-app-rbac.yaml`을 적용한다. 활성화한 Run API Deployment에 `serviceAccountName: worker-app-api`, `automountServiceAccountToken: true` 및 설정 파일 볼륨을 지정한다. 설정의 예는 다음과 같다.

```json
{
  "platformURL": "https://platform.example.test",
  "developmentDomain": "workers.dev.example.test",
  "echoPackage": "packages.example.test/demo/echo@sha256:1111111111111111111111111111111111111111111111111111111111111111",
  "gateway": {"name":"worker-dev","namespace":"worker-dev","sectionName":"https"},
  "router": {"name":"actor-router","namespace":"ate-system","port":443},
  "projects": [
    {"organizationId":"org-uuid","projectId":"project-uuid","approvedProfiles":["arm64-dev"]}
  ]
}
```

프로젝트는 API Platform의 고정 조직·프로젝트 ID로 설정한다. 개발 Gateway의 리스너, DNS와 TLS 인증서는 앱 ID를 하위 도메인으로 사용하는 호스트를 처리해야 한다.

## 등록과 배포

`POST /projects/demo/worker-apps`

```json
{
  "name": "배송 결과",
  "profile": "arm64-dev",
  "package": {
    "repository": "packages.example.test/demo/shipping",
    "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
  }
}
```

Echo를 등록할 때는 `package`에 `{"sample":"echo"}`를 보낸다. 앱 이름, 프로필과 패키지가 일치하는 등록 재시도는 동일한 앱 ID를 반환한다. 같은 프로젝트·이름으로 다른 프로필이나 패키지를 등록하면 `409`를 반환한다. 등록 결과는 `GET /projects/demo/worker-apps`에서 조회한다.

등록 응답의 `id`로 `PUT /projects/demo/worker-apps/{app}/environments/development`에 `{}`를 보내면 등록한 패키지의 개발 배포가 시작된다. 응답은 `202`다. 패키지를 바꿀 때는 같은 URL에 새 `package`와 직전 조회 응답의 `resourceVersion`을 보낸다. 버전 충돌 시 최신 상태를 다시 조회한다.

## 배포 상태 예시

`GET /projects/demo/worker-apps/{app}/environments/development`에서 v2 시도가 실패하고 v1이 마지막 활성 리비전인 상태의 예다.

```json
{
  "appId": "app-432a17e30a00f4e540234a812bdaa00bc1ef",
  "projectId": "project-demo",
  "environment": "development",
  "operation": {"method": "POST", "path": "/invoke"},
  "resourceVersion": "48283",
  "active": {
    "generation": 1,
    "revision": "echo-v1",
    "appPackage": "packages.example.test/demo/shipping@sha256:1111111111111111111111111111111111111111111111111111111111111111"
  },
  "latestAttempt": {
    "generation": 2,
    "appPackage": "packages.example.test/demo/shipping@sha256:2222222222222222222222222222222222222222222222222222222222222222",
    "state": "failed",
    "reason": "DeploymentPending"
  }
}
```

`latestAttempt.state`는 `queued`, `preparing`, `failed`, `ready` 중 하나다. 첫 게시 전에는 `active`가 생략된다. 상태의 `ready`는 컨트롤러가 게시를 확인했다는 의미다. Gateway 인증과 실제 JSON 왕복은 호출 기록에서 확인한다.

같은 패키지의 재시도를 즉시 요청하려면 `resourceVersion`과 현재 시도한 `package`를 그대로 보내고 `retry: true`를 추가한다. 같은 리소스 버전의 중복 재시도는 하나로 처리한다. 컨트롤러는 기존 배포와 Actor 리비전을 재사용하고 준비 점검을 다시 실행한다.

## API 연산 연결 대상 조회

`GET /projects/demo/worker-apps/{app}/environments/development/target`는 프로젝트에 등록된 앱의 `appId`, `projectId`, `environment`, `operation`을 반환한다. 같은 프로젝트의 등록 앱은 첫 배포 전에도 조회할 수 있다. 활성 배포가 준비되면 응답에 내부 HTTPS `url`과 활성 `revision`이 추가된다. 다른 프로젝트의 앱 ID는 `404`를 반환한다.

Gateway에 연결할 때는 등록 프로젝트와 지원 연산을 확인하고, 개발 배포 전에는 URL과 활성 리비전이 모두 있는지 다시 확인한다. 같은 앱의 활성 리비전이 바뀌어도 대상 URL은 유지된다.

## 콘솔 JSON 테스트

`POST /projects/demo/worker-apps/{app}/environments/development/invoke`에 64 KiB 이내 JSON 값을 보낸다. 프로젝트 변경 권한과 활성 배포가 필요하다. Run API는 설정된 내부 개발 Gateway의 HTTPS 앱 호스트만 사용한다. 개발 앱 Gateway는 Run API에서 접근할 수 있는 내부 리스너로 구성한다.

Echo 요청과 응답 예시는 다음과 같다.

```json
{"hello":"world"}
```

```json
{"status":200,"body":{"hello":"world"}}
```

`status`는 앱에서 받은 HTTP 상태다. Echo는 JSON을 Actor 로컬 `requests.jsonl`에 남긴다. 호출 응답은 앱에서 받은 값이며 로그 파일의 별도 백업이나 API Platform Gateway의 배포·인증 상태를 나타내지 않는다.

## 워커 앱과 개발 경로 제거

`DELETE /projects/demo/worker-apps/{app}`에는 앱의 프로젝트 변경 권한이 필요하다. API Platform의 워커 앱 삭제 예약을 먼저 배포한다. Run API는 삭제 요청을 프로젝트에 저장하고 API Platform에서 같은 요청의 승인 여부를 확인한다.

- `409`는 저장된 API 설정이나 호출 중일 수 있는 개발 Gateway 배포가 앱을 사용한다는 뜻이다. 앱 상세의 영향 목록에서 연결을 해제한 뒤 개발 Gateway에 다시 배포하거나 기존 배포를 내리고 완료를 확인한다. 이 응답 뒤에도 기존 배포가 유지된다.
- `202`는 승인 뒤 개발 리소스 정리가 진행 중임을 뜻한다. 같은 URL에 `DELETE`를 다시 보내 완료를 확인할 수 있다.
- `503`은 API Platform이 승인 여부를 반환하지 못한 상태다. 같은 URL의 재요청은 진행 중인 삭제를 계속 확인한다.
- `204`는 소유한 HTTPWorker와 동일 이름의 HTTPRoute가 사라지고 앱이 프로젝트 목록에서 제거된 상태다. 같은 이름으로 등록하면 기존 연결에서 쓰던 ID와 다른 ID를 받는다.

이 요청은 개발 호출 경로와 워커 앱 등록을 제거한다. ATE의 Actor와 ActorTemplate은 기존 런타임 리소스 보존 범위를 따른다. Actor가 제거되면 그 Actor의 로컬 Echo 기록도 함께 사라진다.

## 운영 릴리스 준비

Platform API가 승인한 고정 패키지를 준비하는 서비스용 경로다. Run API를 시작할 때
`-worker-production-config-file`, `-worker-production-token-file`, `-worker-production-listen`을 모두 지정하면
별도 HTTPS 리스너에서만 이 경로를 사용할 수 있다. 토큰은 승인 입력을 전달하는 Platform API 서비스
전용이며 Job 및 개발 앱 리스너에는 이 경로를 등록하지 않는다.

`GET /projects/{projectId}/worker-apps/{appId}/environments/production/target`은 등록된 앱의
`organizationId`, `projectId`, `appId`, `workerPoolAssignmentId`, `targetRevision`을 반환한다.
승인할 때 조회한 할당 ID와 대상 리비전을 함께 고정한다. 대상 리비전은 서버의 운영 대상 설정과
리소스 고정값을 묶은 64자리 소문자 해시다.

`PUT /projects/{projectId}/worker-apps/{appId}/environments/production/releases/{promotionId}`는 고정
`buildUuid`, `sourceRevision`(64자리 소문자 해시), `package`의 `repository`와 `digest`, 서버가 승인한
`workerPoolAssignmentId`와 `targetRevision`을 받는다. 새 접수에는 현재 대상 리비전이 필요하다.
대상 리비전이 바뀌면 `409`로 새 승인을 요구한다. `202`는 PostgreSQL 접수 상태다. 이미 접수된
승인은 저장된 입력으로 재시도한다. 대상 리비전이 추가되기 전에 접수된 승인도 동일한 기존 입력으로
재시도할 수 있다. 같은 승인에 다른 앱이나 입력이 들어오면 `409`다. 같은 경로의 `GET`에서
`preparing`, `ready`, `failed`, `uncertain` 및 사유를 조회한다. 현재 증거가 유효한 `ready` 응답에는
검증한 `executionRevision`과 내부 `url`이 포함된다.

설정 JSON의 `scope`에 고정 `organizationId`와 `projectId`를 지정한다. `target`은 `namespace`,
`domain`, `workerPoolAssignmentId`, `profile`, `gateway`, `router`, `pin`으로 구성한다. `pin`에는
`profile` 및 `workerPool`의 `uid`·`generation`과 `gatewayUid`를 지정한다. 최상위 `tlsCertFile`과
`tlsKeyFile`로 리스너의 TLS 신원을 설정한다. 운영 네임스페이스는 개발과 달라야 하며, 같은 이름을
가진 승인 리소스가 교체되면 새 승인으로 준비한다.

활성화 전에 새 HTTPWorker CRD와 컨트롤러를 배포하고 `executionRevisionProof: v1`을 지원하는
신뢰할 수 있는 런타임 digest를 운영 프로필에 고정한다. 운영 HTTPWorker를 감시하는 컨트롤러와
사설 Gateway는 해당 운영 네임스페이스에 둔다. Gateway 전용 HTTPS 리스너는 `allowedRoutes`를
`Same`으로 제한하고 `workerplatform.imprun.dev/private-production: "true"` 라벨과 승인된 UID를
사용한다. 이 라벨을 붙이기 전에 사설 DNS, ClusterIP 데이터 경로, WSO2와 내부 준비 확인 주체만
허용하는 네트워크 정책을 확인한다. Run API 서비스 계정에는 운영 HTTPWorker의 조회·생성·갱신,
해당 프로필·풀·Gateway·HTTPRoute의 조회 권한을 제공한다.

준비 서비스는 접수를 기록하고 고유한 `wpr-…` HTTPWorker를 생성한다. API 응답이 끊겨도 같은
이름과 소유권·명세를 대조해 기존 UID를 확인하고 DB에 기록한 뒤 컨트롤러 게시를 허용한다.
소유한 고정 경로, 최신 Gateway 상태, 실제 내부 호출에서 관찰한 실행 리비전과 패키지 digest를
대조한다. 내부 호출은 런타임에서 거절되는 JSON으로 확인해 앱 코드를 실행하지 않는다.
운영 릴리스가 남은 앱의 삭제는 차단된다. WSO2 트래픽 전환, 승인 복구 및 운영 릴리스의 정리는
이후 단계에서 연결한다.
