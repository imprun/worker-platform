package platform

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/imprun/worker-platform/internal/apppackage"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func ateExample(t *testing.T) (Worker, WorkerProfile) {
	t.Helper()
	file, err := os.Open("../../examples/echo/ate-worker.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	w, err := ReadWorker(file)
	if err != nil {
		t.Fatal(err)
	}
	file, err = os.Open("../../examples/echo/ate-profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	p, err := ReadWorkerProfile(file)
	if err != nil {
		t.Fatal(err)
	}
	return w, p
}

func TestATERevisionUsesEffectiveExecutionSettings(t *testing.T) {
	w, p := ateExample(t)
	p.Spec.CPU = "1"
	first, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	p.Spec.CPU = "1000m"
	w.Spec.Trigger.Hostname = "other.example.test"
	next, err := BuildATEPlan(w, p)
	if err != nil || next.Revision != first.Revision {
		t.Fatalf("equivalent execution settings changed revision: %s, %v", next.Revision, err)
	}
	p.Spec.Egress = []EgressRule{{Protocol: "tlsPassthrough", Hostname: "example.com", Port: 443}}
	next, err = BuildATEPlan(w, p)
	if err != nil || next.Revision == first.Revision {
		t.Fatalf("egress policy must be part of the revision: %s, %v", next.Revision, err)
	}
	p.Metadata.Namespace = "other"
	if _, err := BuildATEPlan(w, p); err == nil {
		t.Fatal("accepted a profile from another namespace")
	}
}

func TestATEExecutionRevisionProofUsesVersionedTemplate(t *testing.T) {
	w, p := ateExample(t)
	legacyImage, err := BuildATEPlan(w, p)
	if err != nil || legacyImage.Template.GetMetadata().GetName() != "wp-echo-f73ef46dc9081ffc1f" {
		t.Fatalf("legacy template identity changed: %v, %v", legacyImage.Template.GetMetadata(), err)
	}
	p.Spec.RuntimeImage = w.Spec.Image
	p.Spec.ExecutionRevisionProof = executionRevisionProofV1
	if _, err := BuildATEPlan(w, p); err == nil {
		t.Fatal("accepted execution proof from a standalone image")
	}
	w.Spec.Image = ""
	w.Spec.AppPackage = "packages.example.test/workers/echo@sha256:" + strings.Repeat("2", 64)
	p.Spec.Egress = []EgressRule{{Protocol: "tlsPassthrough", Hostname: "packages.example.test", Port: 443}}
	proven, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(proven.Template.GetContainers()[0].GetEnv(), func(env *ate.EnvVar) bool {
		return env.GetName() == apppackage.ExecutionRevisionEnv && env.GetValue() == proven.Revision
	}) || !strings.Contains(string(proven.Route.Spec), proven.Actor.GetMetadata().GetName()) {
		t.Fatal("execution revision was not bound to the routed template")
	}
	p.Spec.ExecutionRevisionProof = ""
	legacy, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Template.GetMetadata().GetName() == proven.Template.GetMetadata().GetName() ||
		len(legacy.Template.GetContainers()[0].GetEnv()) != 1 {
		t.Fatal("proof reused or mutated the legacy packaged template")
	}
	p.Spec.ExecutionRevisionProof = executionRevisionProofV1
	p.Spec.PoolID = "different-approved-pool"
	another, err := BuildATEPlan(w, p)
	if err != nil || another.Revision == proven.Revision {
		t.Fatalf("same package on a different pool shared an execution revision: %q, %v", another.Revision, err)
	}
}

func TestATEDirectDeploymentGatesRouteAndReusesRevisions(t *testing.T) {
	w, p := ateExample(t)
	control := &ateFixture{
		templates: map[string]*ate.ActorTemplate{},
		actors:    map[string]*ate.Actor{},
		policies:  map[string]*ate.EgressPolicy{},
	}
	cluster := &ateClusterFixture{gateway: w.Spec.Trigger.Gateway}
	probeError := errors.New("application is not ready")
	failProbe := false
	d := ATEDeployment{
		Control: control, Cluster: cluster, PollInterval: time.Millisecond,
		Ready: func(_ context.Context, _ *ate.ObjectRef, revision string) (bool, error) {
			if revision != "" {
				t.Fatalf("legacy deployments must not require runtime proof: %s", revision)
			}
			if failProbe {
				return false, probeError
			}
			return true, nil
		},
	}
	first, err := d.Deploy(t.Context(), w, p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.mutations, []string{"template", "actor", "policy", "resume"}) || cluster.publications != 1 {
		t.Fatalf("unexpected provisioning: %v; publications %d", control.mutations, cluster.publications)
	}
	previous := string(cluster.route.Spec)
	upgrade := w
	upgrade.Spec.Image = strings.Replace(w.Spec.Image, strings.Repeat("1", 64), strings.Repeat("2", 64), 1)
	failProbe = true
	if _, err := d.Deploy(t.Context(), upgrade, p); !errors.Is(err, probeError) {
		t.Fatalf("expected readiness failure, got %v", err)
	}
	if string(cluster.route.Spec) != previous || cluster.publications != 1 {
		t.Fatal("failed rollout changed the current route")
	}
	failProbe = false
	stale := errors.New("newer generation")
	d.BeforePublish = func(context.Context) error { return stale }
	if _, err := d.Deploy(t.Context(), upgrade, p); !errors.Is(err, stale) {
		t.Fatalf("expected publication guard to reject a ready candidate, got %v", err)
	}
	if string(cluster.route.Spec) != previous || cluster.publications != 1 {
		t.Fatal("superseded rollout changed the current route")
	}
	d.BeforePublish = nil
	upgraded, err := d.Deploy(t.Context(), upgrade, p)
	if err != nil || upgraded.ActorUID == first.ActorUID {
		t.Fatalf("upgrade did not select another Actor: %+v, %v", upgraded, err)
	}
	rolledBack, err := d.Deploy(t.Context(), w, p)
	if err != nil || rolledBack.ActorUID != first.ActorUID || string(cluster.route.Spec) != previous {
		t.Fatalf("rollback did not reuse the original Actor: %+v, %v", rolledBack, err)
	}
	if len(control.mutations) != 8 || cluster.publications != 3 {
		t.Fatalf("reusing revisions performed unexpected mutations: %v; publications %d", control.mutations, cluster.publications)
	}

	cluster.route.Metadata.Annotations[OwnerAnnotation] = w.Metadata.Namespace + "/" + w.Metadata.Name
	if _, err := d.Deploy(t.Context(), w, p); err == nil || len(control.mutations) != 8 {
		t.Fatalf("ATE deployment accepted a route owned by another deployer: %v", err)
	}
}

func TestATEFailedGatewayConfirmationRestoresActiveRoute(t *testing.T) {
	for _, name := range []string{"candidate ACK fails", "candidate publish reply lost", "rollback Gateway fails", "rollback route replaced"} {
		t.Run(name, func(t *testing.T) {
			w, p := ateExample(t)
			cluster := &ateClusterFixture{gateway: w.Spec.Trigger.Gateway}
			deployment := testATEDeployment(cluster)
			if _, err := deployment.Deploy(t.Context(), w, p); err != nil {
				t.Fatal(err)
			}
			previous := string(cluster.route.Spec)
			w.Spec.Image = strings.Replace(w.Spec.Image, strings.Repeat("1", 64), strings.Repeat("2", 64), 1)
			candidateError := errors.New("후보 게시 확인 실패")
			rollbackError := errors.New("복구 Gateway 확인 실패")
			cluster.gatewayErrors = map[int]error{2: candidateError}
			if name == "candidate publish reply lost" {
				cluster.publishErrors = map[int]error{2: candidateError}
				// A release can move to another Gateway. Rollback must check the original listener.
				w.Spec.Trigger.Gateway.Name = "new-gateway"
			}
			if name == "rollback Gateway fails" {
				cluster.gatewayErrors[3] = rollbackError
			}
			rollbackReads := 0
			cluster.observe = func(current Route) Route {
				if current.Metadata.Generation == 3 {
					rollbackReads++
					if name == "rollback route replaced" {
						current.Metadata.UID = "different-http-route"
					}
					if rollbackReads == 1 && name != "rollback route replaced" {
						// Old ACKs remain until the Gateway controller observes the restored spec.
						stale := *current.Status
						stale.Parents = slices.Clone(stale.Parents)
						stale.Parents[0].Conditions = slices.Clone(stale.Parents[0].Conditions)
						for i := range stale.Parents[0].Conditions {
							stale.Parents[0].Conditions[i].ObservedGeneration = 2
						}
						current.Status = &stale
					}
				}
				return current
			}
			_, err := deployment.Deploy(t.Context(), w, p)
			if !errors.Is(err, candidateError) {
				t.Fatalf("후보 게시 오류가 누락되었습니다: %v", err)
			}
			wantUnconfirmed := name == "rollback Gateway fails" || name == "rollback route replaced"
			if errors.Is(err, ErrRouteRecoveryUnconfirmed) != wantUnconfirmed ||
				(name == "rollback Gateway fails" && !errors.Is(err, rollbackError)) {
				t.Fatalf("경로 복구 여부가 예상과 다릅니다: %v", err)
			}
			if string(cluster.route.Spec) != previous || cluster.publications != 3 {
				t.Fatalf("이전 배포 복구가 수행되지 않았습니다: %d", cluster.publications)
			}
			if !wantUnconfirmed && (rollbackReads < 2 || cluster.lastGateway != cluster.gateway) {
				t.Fatalf("이전 Gateway와 복구 세대의 응답을 확인하지 않았습니다: %d, %+v", rollbackReads, cluster.lastGateway)
			}
		})
	}
}

func TestATEInitialPublicationFailureLeavesRouteUnconfirmed(t *testing.T) {
	w, p := ateExample(t)
	failure := errors.New("최초 게이트웨이 확인 실패")
	cluster := &ateClusterFixture{gateway: w.Spec.Trigger.Gateway, gatewayErrors: map[int]error{1: failure}}
	deployment := testATEDeployment(cluster)
	result, err := deployment.Deploy(t.Context(), w, p)
	if !errors.Is(err, failure) || !errors.Is(err, ErrRouteRecoveryUnconfirmed) || result.ActorUID != "" {
		t.Fatalf("최초 배포 실패를 확인된 리비전으로 보고했습니다: %+v, %v", result, err)
	}
	cluster.route = nil
	if err := deployment.restorePreviousRoute(t.Context(), Route{Metadata: RouteMetadata{ObjectName: w.Metadata}}, nil); err != nil {
		t.Fatalf("이전 라우트가 없던 상태를 확인하지 못했습니다: %v", err)
	}
}

func TestATEExecutionProofGatesRoutePublication(t *testing.T) {
	w, p := ateExample(t)
	p.Spec.RuntimeImage = w.Spec.Image
	p.Spec.ExecutionRevisionProof = executionRevisionProofV1
	w.Spec.Image = ""
	w.Spec.AppPackage = "packages.example.test/workers/echo@sha256:" + strings.Repeat("2", 64)
	p.Spec.Egress = []EgressRule{{Protocol: "tlsPassthrough", Hostname: "packages.example.test", Port: 443}}
	plan, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	cluster := &ateClusterFixture{gateway: w.Spec.Trigger.Gateway}
	probeErr := errors.New("unexpected execution revision")
	reported := ""
	changeActor := false
	control := &ateFixture{
		templates: map[string]*ate.ActorTemplate{},
		actors:    map[string]*ate.Actor{},
		policies:  map[string]*ate.EgressPolicy{},
	}
	deployment := ATEDeployment{
		Control: control,
		Cluster: cluster, PollInterval: time.Millisecond,
		Ready: func(_ context.Context, ref *ate.ObjectRef, revision string) (bool, error) {
			if !proto.Equal(ref, objectRef(plan.Actor.GetMetadata())) || revision != plan.Revision {
				t.Fatalf("probe targeted the wrong Actor or execution revision: %v %s", ref, revision)
			}
			if revision != reported {
				return false, probeErr
			}
			if changeActor {
				control.actors[ref.GetName()].Metadata.Uid = "replacement-actor"
			}
			return true, nil
		},
	}
	if _, err := deployment.Deploy(t.Context(), w, p); !errors.Is(err, probeErr) || cluster.publications != 0 {
		t.Fatalf("unverified execution published a route: %d, %v", cluster.publications, err)
	}
	reported = plan.Revision
	changeActor = true
	if _, err := deployment.Deploy(t.Context(), w, p); err == nil || cluster.publications != 0 {
		t.Fatalf("an Actor replaced during the proof probe published a route: %d, %v", cluster.publications, err)
	}
	changeActor = false
	result, err := deployment.Deploy(t.Context(), w, p)
	if err != nil || result.Revision != reported || result.ActorUID == "" || cluster.publications != 1 {
		t.Fatalf("proof did not publish the selected revision: %+v, %v", result, err)
	}
}

func TestATERouteRestoreDoesNotOverwriteLaterPublication(t *testing.T) {
	w, p := ateExample(t)
	previous, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	previous.Route.Metadata.UID = "same-route"
	previous.Route.Metadata.Generation = 1
	w.Spec.Image = strings.Replace(w.Spec.Image, strings.Repeat("1", 64), strings.Repeat("2", 64), 1)
	candidate, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	competing := candidate.Route
	competing.Metadata.UID = "same-route"
	competing.Metadata.Generation = 3
	cluster := &ateClusterFixture{route: &competing}
	deployment := ATEDeployment{Cluster: cluster}
	if err := deployment.restorePreviousRoute(t.Context(), candidate.Route, &previous.Route); !errors.Is(err, ErrRouteRecoveryUnconfirmed) {
		t.Fatalf("이후 게시가 있어 이전 라우트 복구가 확인되지 않아야 합니다: %v", err)
	}
	if cluster.publications != 0 {
		t.Fatal("실패한 배포의 복구가 이후 세대를 덮어썼습니다")
	}
}

func TestHTTPWorkerUIDIsolatesRevisions(t *testing.T) {
	w, p := ateExample(t)
	local, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	ref := &metav1.OwnerReference{
		APIVersion: "workerplatform.imprun.dev/v1alpha3", Kind: w.Kind, Name: w.Metadata.Name, UID: "worker-1",
	}
	d := ATEDeployment{WorkerOwner: ref}
	first, err := d.plan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision == local.Revision || first.Route.owns(local.Route) ||
		len(first.Route.Metadata.OwnerReferences) != 1 || first.Route.Metadata.OwnerReferences[0].UID != ref.UID {
		t.Fatal("Kubernetes-owned route or Actor overlaps the file-based deployment")
	}
	ref.UID = "worker-2"
	next, err := d.plan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision == first.Revision || next.Route.owns(first.Route) {
		t.Fatal("a new HTTPWorker UID inherited an earlier deployment")
	}
}

func TestATERouteRequiresCurrentGatewayListenerStatus(t *testing.T) {
	w, p := ateExample(t)
	plan, err := BuildATEPlan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	c := &ateClusterFixture{gateway: w.Spec.Trigger.Gateway}
	if err := c.Publish(t.Context(), plan.Route, nil); err != nil {
		t.Fatal(err)
	}
	if !c.route.acceptedBy(c.gateway) {
		t.Fatal("current Gateway listener conditions should satisfy publication")
	}
	c.route.Metadata.Generation++
	if c.route.acceptedBy(c.gateway) {
		t.Fatal("stale conditions accepted")
	}
	c.route.Status.Parents[0].Conditions[0].ObservedGeneration++
	c.route.Status.Parents[0].Conditions[1].ObservedGeneration++
	c.route.Status.Parents[0].ParentRef.SectionName = "other"
	if c.route.acceptedBy(c.gateway) {
		t.Fatal("a different listener's conditions accepted")
	}
}

type ateFixture struct {
	ate.ControlClient
	templates map[string]*ate.ActorTemplate
	actors    map[string]*ate.Actor
	policies  map[string]*ate.EgressPolicy
	mutations []string
}

func (f *ateFixture) GetActorTemplate(_ context.Context, r *ate.GetActorTemplateRequest, _ ...grpc.CallOption) (*ate.ActorTemplate, error) {
	if value := f.templates[r.GetActorTemplate().GetName()]; value != nil {
		return proto.CloneOf(value), nil
	}
	return nil, status.Error(codes.NotFound, "template")
}

func (f *ateFixture) CreateActorTemplate(_ context.Context, r *ate.CreateActorTemplateRequest, _ ...grpc.CallOption) (*ate.ActorTemplate, error) {
	value := proto.CloneOf(r.GetActorTemplate())
	value.Metadata.Uid = "template-" + value.Metadata.Name
	f.templates[value.Metadata.Name] = value
	f.mutations = append(f.mutations, "template")
	return proto.CloneOf(value), nil
}

func (f *ateFixture) GetActor(_ context.Context, r *ate.GetActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	if value := f.actors[r.GetActor().GetName()]; value != nil {
		return proto.CloneOf(value), nil
	}
	return nil, status.Error(codes.NotFound, "actor")
}

func (f *ateFixture) CreateActor(_ context.Context, r *ate.CreateActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	value := proto.CloneOf(r.GetActor())
	value.Metadata.Uid = "actor-" + value.Metadata.Name
	value.Status = &ate.ActorStatus{State: ate.ActorState_ACTOR_STATE_SUSPENDED}
	f.actors[value.Metadata.Name] = value
	f.mutations = append(f.mutations, "actor")
	return nil, status.Error(codes.Unavailable, "committed before response was lost")
}

func (f *ateFixture) GetActorEgressPolicy(_ context.Context, r *ate.GetActorEgressPolicyRequest, _ ...grpc.CallOption) (*ate.EgressPolicy, error) {
	if value := f.policies[r.GetActor().GetName()]; value != nil {
		return proto.CloneOf(value), nil
	}
	return nil, status.Error(codes.NotFound, "policy")
}

func (f *ateFixture) CreateActorEgressPolicy(_ context.Context, r *ate.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ate.EgressPolicy, error) {
	value := proto.CloneOf(r.GetEgressPolicy())
	value.Metadata.Uid = "policy-" + r.GetActor().GetName()
	f.policies[r.GetActor().GetName()] = value
	f.mutations = append(f.mutations, "policy")
	return proto.CloneOf(value), nil
}

func (f *ateFixture) ResumeActor(_ context.Context, r *ate.ResumeActorRequest, _ ...grpc.CallOption) (*ate.ResumeActorResponse, error) {
	name := r.GetActor().GetName()
	if f.policies[name] == nil {
		return nil, status.Error(codes.FailedPrecondition, "resume before policy")
	}
	value := f.actors[name]
	assignment := &ate.WorkerAssignment{}
	if err := protojson.Unmarshal([]byte(`{
		"worker":{"name":"worker"}, "workerPool":"echo-arm64-dev", "workerNamespace":"ate-system",
		"workerPod":"test-worker", "workerPodUid":"pod-uid",
		"sandboxRuntime":{"sandboxClass":"gvisor","version":{"attributes":[{"key":"architecture","value":"arm64"}]}}
	}`), assignment); err != nil {
		return nil, err
	}
	value.Status = &ate.ActorStatus{State: ate.ActorState_ACTOR_STATE_RUNNING, WorkerAssignment: assignment}
	f.mutations = append(f.mutations, "resume")
	return &ate.ResumeActorResponse{Actor: proto.CloneOf(value), Resumed: true}, nil
}

func testATEDeployment(cluster *ateClusterFixture) ATEDeployment {
	return ATEDeployment{
		Control: &ateFixture{
			templates: map[string]*ate.ActorTemplate{},
			actors:    map[string]*ate.Actor{},
			policies:  map[string]*ate.EgressPolicy{},
		},
		Cluster: cluster, PollInterval: time.Millisecond,
		Ready: func(context.Context, *ate.ObjectRef, string) (bool, error) { return true, nil },
	}
}

type ateClusterFixture struct {
	gateway       GatewayRef
	lastGateway   GatewayRef
	route         *Route
	publications  int
	gatewayErrors map[int]error
	publishErrors map[int]error
	observe       func(Route) Route
}

func (*ateClusterFixture) CheckWorkerPool(context.Context, WorkerProfile) error { return nil }
func (*ateClusterFixture) CheckPrivateProductionGateway(context.Context, GatewayRef, string) error {
	return nil
}
func (f *ateClusterFixture) GatewayProgrammed(_ context.Context, gateway GatewayRef) (bool, error) {
	f.lastGateway = gateway
	err := f.gatewayErrors[f.publications]
	return err == nil, err
}
func (f *ateClusterFixture) Read(context.Context, ObjectName) (*Route, error) {
	if f.observe == nil || f.route == nil {
		return f.route, nil
	}
	observed := f.observe(*f.route)
	return &observed, nil
}

func TestProductionRouteRequiresThePinnedActorAndCurrentOwnedRoute(t *testing.T) {
	w, p := ateExample(t)
	p.Spec.RuntimeImage, w.Spec.Image = w.Spec.Image, ""
	p.Spec.ExecutionRevisionProof = executionRevisionProofV1
	w.Spec.AppPackage = "packages.example.test/workers/echo@sha256:" + strings.Repeat("2", 64)
	p.Spec.Egress = []EgressRule{{Protocol: "tlsPassthrough", Hostname: "packages.example.test", Port: 443}}
	w.Spec.ProductionRelease = &ProductionReleasePin{
		Profile: ObjectPin{UID: "profile", Generation: 1}, WorkerPool: ObjectPin{UID: "pool", Generation: 1},
		GatewayUID: "gateway",
	}
	owner := metav1.OwnerReference{APIVersion: "workerplatform.imprun.dev/v1alpha3", Kind: "HTTPWorker",
		Name: w.Metadata.Name, UID: "prod-worker-uid"}
	plan, err := (ATEDeployment{WorkerOwner: &owner}).plan(w, p)
	if err != nil {
		t.Fatal(err)
	}
	ref := w.Spec.Trigger.Gateway
	gateway := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GatewayAPI + "/v1", "kind": "Gateway",
		"metadata": map[string]any{"name": ref.Name, "namespace": ref.Namespace, "uid": "gateway", "generation": int64(1)},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Programmed", "status": "True", "observedGeneration": int64(1)}}},
	}}
	plan.Route.Metadata.UID, plan.Route.Metadata.Generation = "route-uid", 2
	for _, observed := range []int64{1, 2} {
		plan.Route.Status = &RouteStatus{Parents: []RouteParentStatus{{
			ParentRef: RouteParentRef{Name: ref.Name, Namespace: ref.Namespace, SectionName: ref.SectionName},
			Conditions: []Condition{{Type: "Accepted", Status: "True", ObservedGeneration: observed},
				{Type: "ResolvedRefs", Status: "True", ObservedGeneration: observed}},
		}}}
		var route unstructured.Unstructured
		if data, err := json.Marshal(plan.Route); err != nil {
			t.Fatal(err)
		} else if err := route.UnmarshalJSON(data); err != nil {
			t.Fatal(err)
		}
		client := fake.NewSimpleDynamicClient(runtime.NewScheme(), &route)
		if err := client.Tracker().Create(gatewaysResource, gateway, ref.Namespace); err != nil {
			t.Fatal(err)
		}
		cluster := KubernetesClient{Client: client}
		got, err := cluster.ProductionRouteReady(t.Context(), w, p, owner, plan.Revision,
			plan.Actor.GetMetadata().GetName(), plan.Actor.GetMetadata().GetAtespace())
		if err != nil || got != (observed == 2) {
			t.Fatalf("wrong route status for generation %d: %v %v", observed, got, err)
		}
		if ready, err := cluster.ProductionRouteReady(t.Context(), w, p, owner, plan.Revision,
			"other-actor", plan.Actor.GetMetadata().GetAtespace()); err == nil || ready {
			t.Fatalf("unrelated Actor reported ready: %v %v", ready, err)
		}
	}
}
func (f *ateClusterFixture) Publish(_ context.Context, route Route, _ *Route) error {
	f.publications++
	generation := int64(f.publications)
	route.Metadata.UID = "route"
	route.Metadata.Generation = generation
	route.Status = &RouteStatus{Parents: []RouteParentStatus{{
		ParentRef: RouteParentRef{Name: f.gateway.Name, Namespace: f.gateway.Namespace, SectionName: f.gateway.SectionName},
		Conditions: []Condition{
			{Type: "Accepted", Status: "True", ObservedGeneration: generation},
			{Type: "ResolvedRefs", Status: "True", ObservedGeneration: generation},
		},
	}}}
	f.route = &route
	return f.publishErrors[f.publications]
}
