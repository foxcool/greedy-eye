package portfolio

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

// GetUnattendedOperator says whose own accounts serve work with no user in
// context.
func (h *Handler) GetUnattendedOperator(
	ctx context.Context,
	_ *connect.Request[apiv1.GetUnattendedOperatorRequest],
) (*connect.Response[apiv1.UnattendedOperator], error) {
	if err := adminOnly(ctx); err != nil {
		return nil, err
	}
	userID, chosenAt, err := h.store.UnattendedOperator(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(unattendedOperatorToProto(userID, chosenAt)), nil
}

// SetUnattendedOperator chooses that user, or nobody. It moves whose provider
// plan the instance spends, so only an admin may call it.
func (h *Handler) SetUnattendedOperator(
	ctx context.Context,
	req *connect.Request[apiv1.SetUnattendedOperatorRequest],
) (*connect.Response[apiv1.UnattendedOperator], error) {
	if err := adminOnly(ctx); err != nil {
		return nil, err
	}
	userID := req.Msg.GetUserId()
	if (userID == "") != req.Msg.GetNobody() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("set exactly one of user_id and nobody"))
	}
	chosenAt, err := h.store.SetUnattendedOperator(ctx, userID)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(unattendedOperatorToProto(userID, chosenAt)), nil
}

func adminOnly(ctx context.Context) error {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	if !user.IsAdmin() {
		return connect.NewError(connect.CodePermissionDenied, errors.New("only admins may see or change the unattended operator"))
	}
	return nil
}

func unattendedOperatorToProto(userID string, chosenAt time.Time) *apiv1.UnattendedOperator {
	out := &apiv1.UnattendedOperator{UserId: userID}
	if !chosenAt.IsZero() {
		out.ChosenAt = timestamppb.New(chosenAt)
	}
	return out
}
