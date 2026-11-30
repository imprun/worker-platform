# Kubernetes CRD로 ATE에 배포

`worker-controller`는 적용된 `HTTPWorker`와 `WorkerProfile`을 감시한다. `HTTPWorker`는 호출 주소와 `spec.appPackage` 또는 `spec.image`를 지정한다. 같은 네임스페이스의 `WorkerProfile`은 Atespace·WorkerPool·CPU·메모리·egress 정책을 지정하며, 패키지 워커에는 `spec.runtimeImage`도 제공한다. 두 CRD의 API 버전은 `workerplatform.imprun.dev/v1alpha3`다. [공통 런타임과 앱 패키지](../examples/echo/README.md#공통-런타임으로-echo-패키지-배포)

`spec.executionRevisionProof: v1`은 패키지 워커의 실행 리비전 확인을 활성화한다. 이 필드를 사용하기 전에 CRD와 컨트롤러를 갱신하고, 해당 기능을 포함한 신뢰된 런타임 이미지의 digest를 `spec.runtimeImage`에 고정한다. 설정을 추가하면 새 ActorTemplate과 Actor를 준비한다. 필드를 생략한 기존 프로필의 리비전과 템플릿은 그대로 사용된다.

컨트롤러는 예상 리비전을 ActorTemplate 환경에 전달하고, ATE Router를 통한 `GET /readyz` 응답에서 일치하는 값 하나를 받은 뒤 경로를 게시한다. 런타임은 `POST /invoke`에도 `X-Imprun-Worker-Execution-Revision`을 내려준다. 이 값은 패키지, 런타임, 풀, 실행 정책을 포함한 실행 계획의 리비전이다. ATE가 할당한 개별 Actor UID와 Job 시도는 별도 식별자를 사용한다.

```mermaid
sequenceDiagram
    actor User as 운영자
    participant K as Kubernetes API
    participant C as worker-controller
    participant A as ATE Control
    participant R as ATE Router
    participant G as Gateway
    User->>K: kubectl apply
    K-->>C: 워커 또는 프로필 변경
    C->>A: 리비전의 ActorTemplate·Actor·egress 정책 확인
    C->>A: Actor 재개 후 풀·샌드박스·아키텍처 확인
    C->>R: mTLS GET /readyz
    Note over G,R: 준비 확인 중 기존 Actor로 POST 전달
    R-->>C: HTTP 200
    C->>K: 워커·프로필 UID와 세대 재확인
    C->>K: 소유권·UID·세대 비교 후 HTTPRoute 갱신
    K-->>G: 같은 URL의 대상 Actor 갱신
    G->>R: mTLS POST 전달
    C->>K: Route Accepted 및 ResolvedRefs, Gateway Programmed 확인
    C->>K: status.active와 현재 세대의 Ready 기록
```

## 개발계 설치

ARM64 gVisor를 지원하는 ATE 개발계와 Gateway API 구현체를 준비한다. 예제는 `wp-echo-example` 네임스페이스와 Atespace, `echo-arm64-dev` 풀, ClusterIP Gateway를 사용한다. 샌드박스 설정과 노드 라벨은 개발계 설치 값에 맞춘다. 공유 ATE 설치에서는 기존 Actor 템플릿의 풀 선택 조건과 가용 CPU를 확인한 뒤 시험 풀을 만든다. [Echo 개발계 준비](../examples/echo/README.md#개발계-준비)

아래는 저장소 루트의 POSIX 셸에서 실행한다. `KUBE_CONTEXT`와 `ATE_ADMIN_TOKEN_FILE`은 개발계와 Atespace 관리자 토큰을 가리킨다. `ATE_CA`와 `ROUTER_CA`는 각 서버 CA 파일이다. `ROUTER_CERT`와 `ROUTER_KEY`는 Router에서 허가한 개발계 클라이언트 인증서와 키다. `CONTROLLER_IMAGE`에는 컨트롤러를 빌드해 게시한 OCI digest 주소를 넣는다. [컨트롤러 이미지 레시피](../Dockerfile.controller)

```sh
k() { kubectl --context "$KUBE_CONTEXT" "$@"; }
ate_admin() { kubectl ate --context "$KUBE_CONTEXT" --token-file "$ATE_ADMIN_TOKEN_FILE" "$@"; }
ns=wp-echo-example

k apply -f deploy/crds
k wait --for=condition=Established --timeout=60s \
  crd/httpworkers.workerplatform.imprun.dev crd/workerprofiles.workerplatform.imprun.dev
k create -f examples/echo/namespace.yaml
ate_admin create atespace "$ns"
policy="$(mktemp)"
sed 's/:echo-deployer$/:worker-controller/' examples/echo/access-policy.yaml > "$policy"
ate_admin create access-policy -a "$ns" -f "$policy"
rm -f -- "$policy"
k create -f examples/echo/workerpool.yaml
k -n "$ns" create secret tls router-client --cert="$ROUTER_CERT" --key="$ROUTER_KEY"
k -n "$ns" create configmap ate-trust \
  --from-file="control-ca.crt=$ATE_CA" --from-file="router-ca.crt=$ROUTER_CA"
k -n ate-system create configmap wp-echo-example-router --from-file="ca.crt=$ROUTER_CA"
k create -f examples/echo/gateway.yaml
k -n "$ns" apply -f deploy/controller/rbac.yaml
k apply -f examples/echo/controller-access.yaml
k apply -f examples/echo/router-ingress.yaml

# 예제 Service 별칭으로 접속하고 Router의 실제 DNS 이름으로 TLS를 검증한다.
sed '/-router-url=/c\
            - -router-url=https://wp-echo-example-router.ate-system.svc:443\
            - -router-server-name=atenet-router.ate-system.svc' deploy/controller/deployment.yaml |
  k set image --local -f - controller="$CONTROLLER_IMAGE" -o yaml |
  k -n "$ns" apply -f -
k -n "$ns" rollout status deployment/worker-controller --timeout=90s
```

컨트롤러는 네임스페이스 하나를 감시한다. 같은 네임스페이스의 Gateway를 읽고 `HTTPRoute`를 게시한다. 다른 네임스페이스의 WorkerPool은 지정한 풀에 대한 `get` 권한으로 확인한다. 프로필과 Gateway 리스너는 운영자가 승인한다. 승인된 리스너에서 각 호스트·경로에 워커 하나를 배정한다. 컨트롤러와 Gateway는 Router에 접속할 때 각각 허가된 mTLS 신원을 제시한다. [컨트롤러 RBAC](../deploy/controller/rbac.yaml) · [개발 풀과 네트워크 접근 권한](../examples/echo/controller-access.yaml)

예제 Deployment는 복제본 하나를 사용한다. CA 또는 Router 클라이언트 인증서를 교체하면 `kubectl -n wp-echo-example rollout restart deployment/worker-controller`로 컨트롤러에 반영한다.

## 적용·업데이트·롤백

이 절은 `spec.image`를 사용하는 독립 이미지 예제다. `ECHO_IMAGE_V1`, `ECHO_IMAGE_V2`는 `/readyz`와 `POST /invoke`를 구현한 ARM64 이미지의 OCI digest 주소다. 두 버전의 응답이 구분되는 앱을 사용한다. [HTTPWorker](../examples/echo/httpworker.yaml) · [WorkerProfile](../examples/echo/workerprofile.yaml)

```sh
apply_echo() {
  sed "s|image: .*|image: $1|" examples/echo/httpworker.yaml | k apply -f -
}

wait_echo() {
  generation="$(k -n "$ns" get httpworker echo -o jsonpath='{.metadata.generation}')"
  k -n "$ns" wait --for="jsonpath={.status.active.generation}=$generation" \
    --timeout=120s httpworker/echo
}

k apply -f examples/echo/workerprofile.yaml
apply_echo "$ECHO_IMAGE_V1"
wait_echo
k -n "$ns" get httpworker echo -o yaml
```

별도 터미널에서 `kubectl -n wp-echo-example get svc -l gateway.networking.k8s.io/gateway-name=echo`로 Gateway Service 이름을 확인하고 `kubectl -n wp-echo-example port-forward svc/<이름> 8080:80`을 실행한다.

```sh
call_echo() {
  curl -fsS -H 'Host: echo.example.test' -H 'Content-Type: application/json' \
    --data '{"message":"echo-example"}' http://127.0.0.1:8080/invoke
}

call_echo
first_actor="$(k -n "$ns" get httpworker echo -o jsonpath='{.status.active.actorUID}')"
apply_echo "$ECHO_IMAGE_V2"
wait_echo
call_echo
apply_echo "$ECHO_IMAGE_V1"
wait_echo
test "$(k -n "$ns" get httpworker echo -o jsonpath='{.status.active.actorUID}')" = "$first_actor"
call_echo
```

새 배포가 게시됐는지는 `metadata.generation`, `status.active.generation`, `Ready` 조건의 `observedGeneration`과 `status`를 함께 확인한다. 프로필만 바뀌면 `status.observedProfile.generation`과 `status.active.profile.generation`이 변경을 보여준다. `status.active.actorUID`는 마지막으로 게시를 확인한 Actor이고, `worker`와 `workerPod`는 게시 시점의 배정이다.

리비전은 HTTPWorker의 UID와 유효 실행 설정으로 계산한다. 같은 HTTPWorker에 이전 digest와 실행 설정을 다시 적용하면 이전 Actor를 조회해 사용한다. 업데이트와 `HTTPWorker` 삭제 후에도 ATE의 이전 리비전은 남는다. 시험 계정을 정리할 때는 해당 Atespace 소유의 Actor와 ActorTemplate을 확인해 제거한다. `HTTPWorker`를 삭제하면 Kubernetes가 그 UID에 소속된 HTTPRoute를 정리한다. [Actor와 Atespace 정리 순서](../examples/echo/README.md#예제-정리)

## 개발계 검증

Kubernetes v1.36.6, Gateway API v1.6.1, agentgateway v1.7.0, ATE v1.0.0의 별도 ARM64 gVisor 풀에서 실행했다. 이미지 태그만 있는 명세는 API 서버에서 거부됐다. `kubectl apply`로 v1 → v2 → v1을 적용하는 동안 `POST http://echo.example.test/invoke`의 측정 요청 40건이 모두 HTTP 200을 반환했다.

| 적용 | 확인한 응답과 Actor |
| --- | --- |
| v1 | CRD 1세대가 게시된 후 v1 응답을 받았다. |
| v2 | 후보가 `RESUMING`인 동안 v1 응답과 기존 라우트 대상을 31회 확인했다. 후보가 `RUNNING`이고 준비 확인을 통과한 뒤 같은 URL에서 v2 응답을 받았다. |
| v1 롤백 | HTTPRoute UID가 유지됐고 첫 v1 Actor UID가 복원됐다. Atespace에는 같은 두 Actor만 남았다. |

### OCI 앱의 배포 상태

`status.active.revision`과 `status.active.appPackage`는 컨트롤러가 Actor 준비와 HTTPRoute 수락을 확인한 마지막 배포를 식별한다. `status.observedGeneration`, `status.observedAppPackage`, `Ready` 조건의 사유는 최근 처리한 배포 시도를 나타낸다. 클라이언트는 `metadata.generation`이 관찰된 세대보다 높으면 새 요청이 아직 컨트롤러에 반영되기 전으로 표시할 수 있다.

| 배포 단계 | 활성 패키지 | 최근 시도와 Ready 사유 |
| --- | --- | --- |
| 최초 준비 | 없음 | v1 · `Preparing` |
| 최초 게시 | v1 | v1 · `Published` |
| 업데이트 준비 | v1 | v2 · `Preparing` |
| 업데이트 시도 실패, 재시도 가능 | v1 | v2 · `DeploymentPending` |
| 업데이트 게시 | v2 | v2 · `Published` |

패키지 필드는 이미지 기반 워커와 기존 상태 레코드에서 비어 있을 수 있다. 활성 리비전은 컨트롤러의 게시 확인 결과이며, 인증된 개발 Gateway 요청에서 실제로 응답한 리비전은 호출 결과로 검증한다.

새 리비전의 라우트를 기록한 뒤 Gateway 확인에 실패하면 이전 활성 라우트를 복구한다. 동일한 UID·소유자에서 실패한 시도가 기록한 세대와 명세가 그대로일 때만 되돌린다. 이미 더 새 라우트가 반영되었으면 해당 변경을 보존한다. 라우트 복구가 실패하면 최근 시도에 `RouteRecoveryUnconfirmed`를 표시한다. 이때 활성 리비전은 마지막 게시 확인값이며, 실제 응답은 Gateway 재호출로 확인해야 한다.

## 개발 앱 삭제 시 활성 Actor 정리

격리된 개발 Atespace에서 등록 앱 삭제와 함께 마지막으로 게시된 동기 Actor를 정리하려면 Run API의 워커 앱 설정에 `actorRetirement`를 추가한다. `atespace`는 전용 개발 공간이다. `control`에는 `address`, `caFile`, `tokenFile`을 지정한다. TLS 호스트 이름 재정의가 필요한 환경은 `serverName`을 함께 지정한다. 서비스 계정에는 해당 Atespace의 Actor 조회와 삭제만 허용한다. 설정을 생략한 배포는 기존 삭제 흐름을 사용한다.

Platform API의 삭제 예약 확인 후 Run API가 HTTPWorker와 Actor의 UID를 PostgreSQL에 기록한다. HTTPWorker와 HTTPRoute가 모두 사라지면 ATE에 같은 UID와 버전으로 삭제를 요청한다. ATE에서 Actor가 사라질 때까지 `202 Accepted`로 삭제 대기를 유지한다. 이 기록이 남은 상태에서 연동 설정을 제거하면 `503 Service Unavailable`로 재시도할 수 있다. 인스턴스 교체 전에도 같은 개발 네임스페이스와 Atespace를 사용한다.

이 경로는 등록된 동기 개발 앱의 마지막 게시 Actor를 정리한다. Job 실행, 보존 중인 Production 릴리스, 수동 관리 HTTPWorker, 이전 리비전과 준비 중 실패한 Actor는 각 수명주기에 따라 관리한다. 이미 삭제된 앱에서 누락된 Actor 소유권은 별도로 확인한다.
