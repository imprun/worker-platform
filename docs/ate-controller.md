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

예제 Deployment는 복제본 하나를 사용한다. CA와 TLS 서버 이름은 컨트롤러 시작 시 읽는다. CA를 바꾸면 승인된 신뢰 설정을 반영한 뒤 컨트롤러를 재시작한다. Router 클라이언트 인증서는 시작 시 검사하고 새 TLS 연결마다 마운트된 파일을 다시 읽는다. 이미 연결된 세션에는 다음 TLS 연결부터 새 인증서가 적용된다.

### Router 클라이언트 인증서 자동 갱신

기본 배포는 `router-client` Secret의 `tls.crt`와 `tls.key`를 읽는다. 같은 Secret을 갱신할 때 인증서와 키를 한 번에 바꾸고, Kubelet이 전체 디렉터리 마운트에 반영할 시간을 준다. 두 파일을 읽는 사이 세대가 바뀌어 짝이 맞지 않으면 그 연결은 실패하고 다음 연결에서 다시 읽는다. 시작 시 파일이 없거나, 새 연결에서 인증서가 만료됐거나 키가 맞지 않으면 오류를 반환한다.

전용 카나리에서 Kubelet이 발급과 회전을 맡게 하려면 Router가 ATE Pod Identity signer의 CA와 해당 네임스페이스·서비스 계정의 SPIFFE 신원을 허용하는지 먼저 확인한다. Router 서버 검증용 `-router-ca` 및 `-router-server-name`과 ATE Control 토큰 설정은 기존 값을 사용한다. Kubernetes 1.36에서는 `PodCertificateRequest` 기능과 `certificates.k8s.io/v1beta1/podcertificaterequests` API가 활성화되어 있어야 한다. [Kubernetes 1.36 projected volume 가이드](https://v1-36.docs.kubernetes.io/docs/concepts/storage/projected-volumes/#podcertificate-projected-volumes)

카나리 매니페스트를 만들 때 `-router-cert`와 `-router-key`를 `-router-client-bundle=/etc/ate/router/identity.pem` 하나로 교체한다. 같은 Pod의 `spec.template.spec`에 아래 설정을 합친다. 기존의 다른 컨테이너 인자, 보안 설정, 볼륨과 `/etc/ate/router` 디렉터리 전체 마운트를 유지한다. 아래 블록은 예제 이미지의 UID `65532`를 사용한다. `subPath`로 파일을 마운트하면 교체된 파일을 받지 못한다.

```yaml
securityContext:
  runAsUser: 65532
volumes:
  - name: router-client
    secret: null
    projected:
      defaultMode: 0400
      sources:
        - podCertificate:
            signerName: podidentity.podcert.ate.dev/identity
            keyType: ED25519
            maxExpirationSeconds: 3600
            credentialBundlePath: identity.pem
```

`secret: null`은 기존 볼륨의 Secret 항목을 제거하는 패치 값이다. 최종 매니페스트에는 해당 볼륨의 `projected`만 둔다. Gateway는 별도 소비자이므로 Gateway가 사용하는 Secret은 유지한다.

1. 매니페스트를 서버 dry-run으로 검증하고 전용 카나리에 적용한다. 요청한 1시간은 발급 수명의 상한이다. 첫 `PodCertificateRequest`가 `Issued`인지 확인하고 `status.notAfter`와 `status.beginRefreshAt`을 기록한다.
2. 앱과 OCI digest를 기록하고 새 TLS 연결에서 Router 준비 요청이 통과하는지 확인한다. 갱신 후 새 발급 요청의 유효 기간을 확인한다. 컨트롤러를 재시작하지 않고 전용 Router에서 새 TLS 연결을 만들고 이전에 실패한 동일 앱·digest의 배포를 재시도한다. 이전 활성 리비전의 응답과 카나리의 새 활성 리비전을 각각 확인한다.
3. 누락·만료·잘못된 인증서가 새 TLS 연결에서 거부되면 마운트와 발급 상태를 확인한다. 파일이 최신 세대로 바뀐 뒤 같은 요청을 재시도한다. 검증에는 발급 시각과 인증서 일련번호, HTTP 결과, 리비전 식별자를 사용한다.

로컬 회전 회귀 테스트는 `go test ./internal/ateclient -run 'TestRouter'`로 실행한다. 실제 mTLS 서버에 연결해 교체 전후의 인증서 일련번호와 만료·누락·불일치 이후 재시도를 확인한다.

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

새 리비전의 게시 또는 Gateway 확인이 실패하면 이전 활성 라우트를 복구한다. 동일한 UID와 소유자를 갖고 실패한 시도가 기록한 세대와 명세가 그대로일 때만 되돌린다. 더 새 라우트가 반영되었으면 해당 변경을 보존한다. 복구는 이전 Gateway 리스너가 복구된 세대의 `Accepted`와 `ResolvedRefs`를 보고하고 Gateway의 `Programmed`를 확인한 뒤 완료된다.

복구를 확인할 수 없으면 `RouteRecoveryUnconfirmed`를 표시한다. 첫 게시가 실패하고 라우트가 남았다면 생성 시도의 UID를 확인할 수 없으므로 삭제하지 않고 같은 상태를 표시한다. 이때 활성 리비전은 마지막 게시 확인값이다. Run API는 이후 게시가 확인될 때까지 앱 테스트와 연결 대상 제공을 보류한다.
## 개발 앱 삭제 시 활성 Actor 정리

격리된 개발 Atespace에서 등록 앱 삭제와 함께 마지막으로 게시된 동기 Actor를 정리하려면 Run API의 워커 앱 설정에 `actorRetirement`를 추가한다. `atespace`는 전용 개발 공간이다. `control`에는 `address`, `caFile`, `tokenFile`을 지정한다. TLS 호스트 이름 재정의가 필요한 환경은 `serverName`을 함께 지정한다. 서비스 계정에는 해당 Atespace의 Actor 조회와 삭제만 허용한다. 설정을 생략한 배포는 기존 삭제 흐름을 사용한다.

Platform API의 삭제 예약 확인 후 Run API가 HTTPWorker와 Actor의 UID를 PostgreSQL에 기록한다. HTTPWorker와 HTTPRoute가 모두 사라지면 ATE에 같은 UID와 버전으로 삭제를 요청한다. ATE에서 Actor가 사라질 때까지 `202 Accepted`로 삭제 대기를 유지한다. 이 기록이 남은 상태에서 연동 설정을 제거하면 `503 Service Unavailable`로 재시도할 수 있다. 인스턴스 교체 전에도 같은 개발 네임스페이스와 Atespace를 사용한다.

제한 모드에서는 `worker_apps.retirement_actor`를 읽을 수 있어야 한다. 위 연동을 활성화한 경우에만 해당 열의 `UPDATE`를 허용한다. 릴리스가 보존된 앱의 Actor 기록 변경은 삭제 예약과 같은 PostgreSQL 트리거에서 거부된다.

이 경로는 등록된 동기 개발 앱의 마지막 게시 Actor를 정리한다. Job 실행, 보존 중인 Production 릴리스, 수동 관리 HTTPWorker, 이전 리비전과 준비 중 실패한 Actor는 각 수명주기에 따라 관리한다. 이미 삭제된 앱에서 누락된 Actor 소유권은 별도로 확인한다.
