package platform

import (
	"context"
	"errors"
	"time"

	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// OwnedActiveActor is a published Actor identity recorded before its HTTPWorker is deleted.
type OwnedActiveActor struct {
	Atespace        string `json:"atespace"`
	Name            string `json:"name"`
	UID             string `json:"uid"`
	WorkerUID       string `json:"workerUid"`
	WorkerNamespace string `json:"workerNamespace"`
}

// RetireActiveActor confirms absence on a subsequent request after accepting deletion.
func RetireActiveActor(ctx context.Context, control ate.ControlClient, identity OwnedActiveActor) (bool, error) {
	if control == nil || identity.Atespace == "" || identity.Name == "" || identity.UID == "" ||
		identity.WorkerUID == "" || identity.WorkerNamespace == "" {
		return false, errors.New("incomplete active Actor retirement identity")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ref := &ate.ObjectRef{Atespace: identity.Atespace, Name: identity.Name}
	actor, err := control.GetActor(ctx, &ate.GetActorRequest{Actor: ref})
	if status.Code(err) == codes.NotFound {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	meta, template := actor.GetMetadata(), actor.GetActorTemplate()
	if meta.GetUid() != identity.UID || meta.GetName() != identity.Name || meta.GetAtespace() != identity.Atespace ||
		template.GetName() != identity.Name || template.GetAtespace() != identity.Atespace {
		return false, errors.New("refusing retirement of a different Actor")
	}
	if meta.GetDeleteTime() != nil {
		return false, nil
	}
	_, err = control.DeleteActor(ctx, &ate.DeleteActorRequest{Actor: ref,
		Options: &ate.DeleteOptions{Uid: identity.UID, Version: meta.GetVersion()},
	})
	if status.Code(err) == codes.NotFound {
		return true, nil
	}
	return false, err
}
