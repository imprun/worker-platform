# Development Run API의 PostgreSQL 권한

`run-api`의 기본 시작 모드는 `legacy`다. 기존 프로비저닝과 Production 리스너는 이 경로를 사용한다. 전용 Development 프로세스에서 `restricted`를 선택하면 Job과 Worker Apps 저장소를 검증한 뒤 시작한다. 런타임은 스키마 변경을 실행하지 않는다.

## 프로비저닝과 시작

1. Development Job 데이터베이스를 준비하고, Worker Apps DSN은 Production이 이미 사용하는 공통 앱 데이터베이스를 가리킨다. 두 DSN에는 별도 로그인 역할을 사용한다. `worker_apps`의 앱 키, 행 잠금, 운영 릴리스 외래 키를 공유한다.
2. 작업이 끝나면 종료하는 별도 프로세스에서 소유자 DSN으로 준비한다. 두 옵션 중 하나만 주면 해당 DB만 준비한다. 이 작업은 재실행할 수 있다.

   ~~~sh
   run-api -database-mode=migrate \
     -job-dsn-file=/provision/job-owner-dsn \
     -worker-app-dsn-file=/provision/app-owner-dsn
   ~~~

3. Runtime DSN의 로그인 역할에는 다음 권한을 부여한다. 두 역할 모두 개별 스키마 소유권·`CREATE` 권한과 소유자 역할 멤버십 없이 구성한다. Job 역할에는 Job 데이터베이스 권한을 주고, App 역할은 공통 앱 데이터베이스에만 연결하도록 제한한다.

   | 데이터베이스 | Runtime 권한 |
   | --- | --- |
   | Development Job | 스키마 `USAGE`, Job 마이그레이션 및 실행 테이블의 `SELECT`, 접수·게시 잠금에 필요한 열 쓰기 |
   | 공통 Worker Apps | 스키마 `USAGE`, `worker_apps`·`worker_pool_assignments`의 `SELECT`, 아래 열에 한정한 쓰기 |

   ~~~sql
   GRANT SELECT ON wp_job_migrations, wp_job_revisions, wp_job_runs, wp_job_attempts,
         wp_job_results, wp_job_site_sessions, wp_job_reauth_requests,
         wp_job_pool_limits, wp_job_publications TO worker_jobs_runtime;
   GRANT INSERT (namespace, worker, worker_uid, revision, idempotency_key, input,
                 deadline_at, site_session_id) ON wp_job_runs TO worker_jobs_runtime;
   GRANT UPDATE (epoch) ON wp_job_publications TO worker_jobs_runtime;
   ~~~

   사이트 세션을 활성화하는 배포에서는 추가 쓰기가 필요하다.

   ~~~sql
   GRANT INSERT (id, namespace, worker_uid, ref, version, encrypted_state, expires_at),
         UPDATE (version, encrypted_state, expires_at) ON wp_job_site_sessions TO worker_jobs_runtime;
   GRANT UPDATE (state, expected_version, completed_version)
       ON wp_job_reauth_requests TO worker_jobs_runtime;
   GRANT UPDATE (state, reason, due_at, lease_id, lease_until) ON wp_job_runs TO worker_jobs_runtime;
   ~~~

   Worker Apps 데이터베이스에서는 다음 권한을 사용한다. 풀 할당의 열 단위 `INSERT`는 풀 카탈로그를 구성한 경우 필수다.

   ~~~sql
   GRANT INSERT (organization_id, project_id, app_id, name, profile, package),
         UPDATE (deletion_request, deleted_at)
       ON worker_apps TO worker_apps_runtime;
   GRANT INSERT (organization_id, project_id, worker_pool_id, assignment_id,
                 profile, profile_uid, profile_generation)
       ON worker_pool_assignments TO worker_apps_runtime;
   ~~~

   삭제 흐름은 `worker_apps.retirement_actor`를 읽는다. 개발 Actor 회수를 구성한 경우에만 `GRANT UPDATE (retirement_actor) ON worker_apps TO worker_apps_runtime`를 추가한다. 기존 앱·릴리스가 들어 있는 데이터베이스에서는 소유자 프로비저닝을 다시 실행해 nullable `jsonb` 열과 해당 버전의 보호 트리거를 설치한다. [개발 Actor 회수 설정](ate-controller.md)

   운영 릴리스 테이블에는 권한을 부여하지 않는다. 테이블 전체 `INSERT`나 `UPDATE`, 허용 목록 밖의 열 쓰기는 시작 시 거부된다. 검사 범위에는 직접 권한, `PUBLIC`, 상속과 `SET ROLE`로 실제 행사할 수 있는 권한이 포함된다. 기존 공유 스키마에 `PUBLIC`의 CREATE가 부여된 환경에서는 관리자가 영향 범위를 먼저 확인한다.

4. 런타임은 제한 역할의 DSN과 기존 Worker Apps 설정을 사용한다.

   ~~~sh
   run-api -database-mode=restricted -namespace=worker-dev \
     -job-dsn-file=/run/dev/job-dsn -job-token-file=/run/dev/job-token \
     -worker-app-config-file=/run/dev/apps.json \
     -worker-app-dsn-file=/run/dev/app-dsn
   ~~~

   Job 마이그레이션 기록과 관계, 필수 런타임 권한, 앱 삭제 함수의 제품 본문과 실행 조건, 정확한 공통 앱 외래 키를 시작 전에 확인한다. 운영 릴리스가 있는 공통 DB에 Job DSN을 연결하거나 두 DSN에 같은 로그인을 사용하면 시작을 거부한다. 사용 중인 리스너의 `GET /readyz`를 확인한다.

## 삭제와 승격

Dev 요청은 기존 Platform의 `worker-app-access`에서 확인한 조직·프로젝트를 사용한다. 삭제 예약은 `worker_apps` 행을 잠근 상태에서 저장한다. 운영 릴리스가 있으면 DB 트리거가 예약과 소프트 삭제를 거부하고, API는 기존 `409` 응답을 반환한다. Production의 승격 준비도 동일한 앱 행을 잠근다. 예약 가능한 앱의 삭제는 기존 Platform 승인 요청과 저장된 예약 ID 대조를 거쳐 완료한다.

공통 DB의 삭제 예약·완료 트랜잭션에는 PostgreSQL의 `READ COMMITTED`를 사용한다. 잠금을 기다린 트리거는 이후의 스냅샷에서 릴리스 존재를 확인한다. 이 SQL 경계는 릴리스가 보존된 앱을 보호한다. 운영 릴리스가 없는 앱에 대해서는 기존 HTTP Platform 승인 계약이 권한 경계다. 그 앱의 삭제 열을 쓸 수 있는 SQL 런타임 자격 증명은 Run API 프로세스의 신뢰 경계 안에 둔다.

## 검증 및 복구

일회용 루프백 PostgreSQL을 만든 후 `WORKER_RESTRICTED_TEST_ADMIN_DSN_FILE`과 `WORKER_RESTRICTED_TEST_DATA_DIR`로 정확한 인스턴스를 지정한다. `go test -run '^TestRestrictedRunAPIWithPostgreSQL$' -v ./cmd/run-api`는 일회용 DB와 역할을 만들고 제거한다. 실제 Run API 리스너와 PostgreSQL, 테스트용 Platform HTTPS 및 Kubernetes 클라이언트를 사용한다.

Linux ARM64 검증에는 보호된 OCI ARC `imprun-oci-builds / arc-runner-set-imprun`에서 Worker 후보 SHA를 고정한 다음 아래 테스트 빌드를 사용한다. PostgreSQL 17을 일회용 루프백으로 시작하고, `WORKER_RESTRICTED_TEST_REQUIRED=1`로 필수 DSN 누락을 테스트 실패로 처리한다. 결과 이미지 게시는 필요 없다.

~~~sh
test "$RUNNER_ARCH" = ARM64
/buildkit-tools/buildctl build --frontend dockerfile.v0 --progress plain --no-cache \
  --local context=. --local dockerfile=. \
  --opt filename=scripts/Dockerfile.restricted-postgres --opt platform=linux/arm64
~~~

Platform의 조직·프로젝트 승인 검증은 API Platform 후보 SHA에 고정한다. Linux 빌더에서 C 컴파일러와 SQLite CGO를 사용해 `platform-api` 모듈의 `CGO_ENABLED=1 go test -count=1 -run '^TestWorkerAppProjectAccessThroughAuthenticatedServer$' -v ./internal/server`를 실행한다. 이어서 격리 통합에서 Worker의 HTTPS 권한 요청과 Platform 응답을 확인한다.

복구 시 Dev 리스너를 중지하고 Dev 런타임 역할을 회수한다. 보호 트리거는 기존 앱 및 릴리스 데이터와 호환되므로 유지할 수 있다. Dev 경로를 철수하고 트리거를 제거해야 할 경우에는 소유자가 `worker_apps_retirement_guard` 트리거부터 제거한 뒤 `worker_apps_guard_retirement()` 함수를 제거한다. 앱, Job 및 운영 릴리스 테이블은 기존 보관 절차를 따른다.
