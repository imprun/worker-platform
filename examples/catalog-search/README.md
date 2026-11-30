# Catalog Search 워커 앱

가상의 도서 목록에서 제목 또는 저자를 검색합니다. `{"query":"빛"}`은 `달빛 도서관`과 `별빛 지도`를 목록 순서대로 반환합니다. 앱은 Go 표준 라이브러리로 동작합니다.

## 소스 실행

저장소 루트에서 테스트하고 앱 진입점을 실행합니다. 공통 Actor 런타임은 준비 확인에 `--check`를 사용하고, HTTP 요청의 JSON을 `input`으로 감싸 실행 파일의 표준 입력에 전달합니다. 실행 파일은 응답 JSON 한 개를 출력합니다. 검색어가 비어 있거나 문자열이 아니면 앱은 종료 코드 `2`를 반환하고 런타임은 HTTP 400으로 응답합니다. [공통 런타임 호출 계약](../echo/README.md#공통-런타임으로-echo-패키지-배포)

```sh
go test ./examples/catalog-search
go run ./examples/catalog-search --check
printf '%s\n' '{"input":{"query":"빛"}}' | go run ./examples/catalog-search
```

```json
{"items":[{"id":"catalog-101","title":"달빛 도서관","author":"Mina Park"},{"id":"catalog-102","title":"별빛 지도","author":"Hana Lee"}],"total":2}
```

## Linux ARM64 빌드와 OCI 게시

Go와 Python 3, `crane`을 준비합니다. `CATALOG_PUSH_REPOSITORY`는 개발자가 게시할 수 있는 전용 저장소 주소이고, `CATALOG_PULL_REPOSITORY`는 같은 저장소를 Actor에서 읽을 수 있는 주소입니다. 두 값에는 태그나 digest를 붙이지 않습니다. 게시 전에 레지스트리용 `crane` 인증을 구성합니다.

```sh
set -eu
: "${CATALOG_PUSH_REPOSITORY:?Set the catalog package push repository}"
: "${CATALOG_PULL_REPOSITORY:?Set the catalog package read repository}"
build_dir=$(mktemp -d)
tag="catalog-$(git rev-parse --short=12 HEAD)"

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
  -o "$build_dir/catalog-search" ./examples/catalog-search
digest=$(python3 scripts/build-app-package.py "$build_dir/catalog-search" "$build_dir/package")
crane push "$build_dir/package" "$CATALOG_PUSH_REPOSITORY:$tag"
test "$(crane digest "$CATALOG_PUSH_REPOSITORY:$tag")" = "$digest"
printf '%s@%s\n' "$CATALOG_PULL_REPOSITORY" "$digest"
```

패키저는 `app.json`의 `contractVersion`을 `v1`으로 설정해 실행 파일을 OCI 아티팩트에 담습니다. 운영자가 승인한 WorkerProfile의 공통 런타임 이미지가 이 digest로 패키지를 내려받아 실행합니다. Actor는 패키지 다운로드에 레지스트리 인증 정보를 보내지 않습니다. Actor에 허용된 HTTPS 읽기 주소와 제한된 게시 권한을 사용합니다. 사설 CA를 쓰는 경우 운영자가 `WorkerProfile.spec.appRegistryCA`를 구성합니다. [패키지 빌더](../../scripts/build-app-package.py) · [HTTPS 레지스트리 설정](../echo/README.md#공통-런타임으로-echo-패키지-배포)

## 개발 워커 앱으로 등록

1. 워커 액세스와 승인된 개발 프로필이 있는 프로젝트를 엽니다. 워커 앱에서 `Catalog Search`를 만들고 직접 게시한 패키지를 선택합니다. 출력한 `repository@sha256:…`의 저장소와 `sha256:…`를 각각 입력합니다.
2. Development에 배포합니다. 활성 리비전을 확인한 뒤 앱의 JSON 테스트에서 `{"query":"빛"}`을 보내 위 응답을 확인합니다.
3. 같은 프로젝트에서 REST API의 `POST /search` 연산을 앱의 `POST /invoke`에 연결합니다. 개발 Gateway에 배포하고 반영이 확인되면 API의 Test 화면에서 같은 JSON을 보냅니다. API 키 정책이 적용된 경로는 키 없이 HTTP 401, 테스트 키로 HTTP 200과 위 응답을 받아야 합니다. 확인한 활성 리비전과 응답의 `X-Imprun-Worker-Package-Digest`를 등록한 digest와 대조합니다.

[등록·배포 API](../../docs/worker-app-api.md#등록과-배포) · [개발 Gateway 검증](../../docs/worker-app-live-verification.md)
