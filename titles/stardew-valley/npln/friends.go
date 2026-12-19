package npln

import (
	"context"
	"log"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	friendspb "github.com/openpak/npln/proto/friends/v1"
	"github.com/openpak/npln/redact"
)

type friendsServer struct {
	friendspb.UnimplementedFriendsServer
}

func (s *friendsServer) ActivateUser(ctx context.Context, req *friendspb.ActivateUserRequest) (*friendspb.ActivateUserResponse, error) {
	log.Printf("[Friends] ActivateUser %s", redact.Seg(req.GetName()))
	return &friendspb.ActivateUserResponse{}, nil
}

func blockingUser(tenant, myUID, blockedBaas string) *friendspb.BlockingUser {
	uid := userID(blockedBaas)
	return &friendspb.BlockingUser{
		Name:         tenant + "/users/" + myUID + "/blockingUsers/" + uid,
		BlockingUser: tenant + "/users/" + uid,
		NsaId:        blockedBaas,
	}
}

func (s *friendsServer) ListBlockingUsers(ctx context.Context, req *friendspb.ListBlockingUsersRequest) (*friendspb.ListBlockingUsersResponse, error) {
	out := &friendspb.ListBlockingUsersResponse{}
	pid, ok := callerPID(ctx)
	if !ok {
		return out, nil
	}
	me, err := lookupAccount(pid)
	if err != nil {
		return out, nil
	}
	tenant := tenantFromCtx(ctx)
	for _, b := range me.Blocks {
		if b != "" {
			out.BlockingUsers = append(out.BlockingUsers, blockingUser(tenant, me.UserID(), b))
		}
	}
	return out, nil
}

func friendUser(tenant, myUID string, f Friend) *friendspb.FriendUser {
	return &friendspb.FriendUser{
		Name:       tenant + "/users/" + myUID + "/friendUsers/" + f.UserID(),
		FriendUser: tenant + "/users/" + f.UserID(),
		NsaId:      f.BaasUserID,
		// Both directions of presence are on, as between real friends; left empty the client may
		// treat the friend as presence-less (measurement, 2026-09-01).
		Relationship: &friendspb.FriendUser_Relationship{PresenceDeliverable: true, PresenceReceivable: true},
	}
}

func (s *friendsServer) ListFriendUsers(ctx context.Context, req *friendspb.ListFriendUsersRequest) (*friendspb.ListFriendUsersResponse, error) {
	out := &friendspb.ListFriendUsersResponse{}
	pid, ok := callerPID(ctx)
	if !ok {
		return out, nil
	}
	me, err := lookupAccount(pid)
	if err != nil {
		return out, nil
	}
	for _, f := range me.Friends {
		out.FriendUsers = append(out.FriendUsers, friendUser(tenantFromCtx(ctx), me.UserID(), f))
	}
	return out, nil
}

// SubscribeFriendUsers streams the OpenPak friend graph once, then keep-alives for the session's
// life (the client treats a close as "friends lost"). Shape: FriendAccounts[{nsa_id, users}].
func (s *friendsServer) SubscribeFriendUsers(req *friendspb.SubscribeFriendUsersRequest, stream friendspb.Friends_SubscribeFriendUsersServer) error {
	ctx := stream.Context()
	ka := durationpb.New(50 * time.Second)
	first := &friendspb.SubscribeFriendUsersResponse{KeepAliveInterval: ka}
	if pid, ok := callerPID(ctx); ok {
		if me, err := lookupAccount(pid); err == nil {
			tenant := tenantFromCtx(ctx)
			for _, f := range me.Friends {
				first.FriendAccounts = append(first.FriendAccounts, &friendspb.SubscribeFriendUsersResponse_FriendAccount{
					NsaId: f.BaasUserID,
					Users: []*friendspb.FriendUser{friendUser(tenant, me.UserID(), f)},
				})
			}
			for _, b := range me.Blocks {
				if b == "" {
					continue
				}
				first.BlockingAccounts = append(first.BlockingAccounts, &friendspb.SubscribeFriendUsersResponse_BlockingAccount{
					NsaId: b,
					Users: []*friendspb.BlockingUser{blockingUser(tenant, me.UserID(), b)},
				})
			}
			log.Printf("[Friends] Subscribe pid=%s -> %d friend(s), %d blocked", redact.Tag(pid), len(me.Friends), len(first.BlockingAccounts))
		}
	}
	if err := stream.Send(first); err != nil {
		return err
	}
	t := time.NewTicker(20 * time.Second) // well inside the announced 50 s
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := stream.Send(&friendspb.SubscribeFriendUsersResponse{KeepAliveInterval: ka}); err != nil {
				return nil
			}
		}
	}
}
