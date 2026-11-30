package platform

import (
	"context"
	"testing"

	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type activeActorControl struct {
	ate.ControlClient
	actor   *ate.Actor
	deleted *ate.DeleteActorRequest
}

func (s *activeActorControl) GetActor(context.Context, *ate.GetActorRequest, ...grpc.CallOption) (*ate.Actor, error) {
	if s.actor == nil {
		return nil, status.Error(codes.NotFound, "actor absent")
	}
	return s.actor, nil
}

func (s *activeActorControl) DeleteActor(_ context.Context, req *ate.DeleteActorRequest, _ ...grpc.CallOption) (*ate.Actor, error) {
	s.deleted = req
	return s.actor, nil
}

func TestRetireActiveActorRequiresExactUIDAndObservedAbsence(t *testing.T) {
	identity := OwnedActiveActor{Atespace: "development", Name: "worker", UID: "expected", WorkerUID: "owner", WorkerNamespace: "workspace"}
	control := &activeActorControl{actor: &ate.Actor{
		Metadata:      &ate.ResourceMetadata{Atespace: "development", Name: "worker", Uid: "replacement", Version: 7},
		ActorTemplate: &ate.ObjectRef{Atespace: "development", Name: "worker"},
	}}
	done, err := RetireActiveActor(t.Context(), control, identity)
	if done || err == nil || control.deleted != nil {
		t.Fatal("an Actor replacement must never be deleted")
	}
	control.actor.Metadata.Uid = identity.UID
	control.actor.ActorTemplate.Name = "replacement-template"
	done, err = RetireActiveActor(t.Context(), control, identity)
	if done || err == nil || control.deleted != nil {
		t.Fatal("a different ActorTemplate must prevent retirement")
	}
	control.actor.ActorTemplate.Name = identity.Name
	done, err = RetireActiveActor(t.Context(), control, identity)
	if done || err != nil || control.deleted.GetOptions().GetUid() != identity.UID || control.deleted.GetOptions().GetVersion() != 7 {
		t.Fatalf("conditional deletion did not retain pending state: done=%v err=%v", done, err)
	}
	control.actor = nil
	done, err = RetireActiveActor(t.Context(), control, identity)
	if !done || err != nil {
		t.Fatalf("previously accepted deletion must finish after confirming absence: done=%v err=%v", done, err)
	}
}
