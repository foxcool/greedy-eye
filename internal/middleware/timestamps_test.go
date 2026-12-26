package middleware

import (
	"context"
	"math"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

func TestTimestampInterceptor(t *testing.T) {
	served := 0
	call := TimestampInterceptor()(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
		served++
		return nil, nil
	})
	at := func(from, to *timestamppb.Timestamp) connect.AnyRequest {
		return connect.NewRequest(&apiv1.GetSpendingReportRequest{From: from, To: to})
	}
	now := timestamppb.Now()
	for _, req := range []connect.AnyRequest{
		at(nil, nil),
		at(timestamppb.New(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)), timestamppb.New(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC))),
		connect.NewRequest(&struct{}{}), // not a message
	} {
		_, err := call(t.Context(), req)
		require.NoError(t, err)
	}
	assert.Equal(t, 3, served)

	second := &apiv1.ImportTransactionItem{ExecutedAt: &timestamppb.Timestamp{Nanos: -1}}
	for want, req := range map[string]connect.AnyRequest{
		"from: not a time": at(&timestamppb.Timestamp{Seconds: math.MinInt64 / 32}, now),
		"to: not a time":   at(now, &timestamppb.Timestamp{Seconds: math.MaxInt64}),
		"transactions: executed_at: not a time": connect.NewRequest(&apiv1.ImportTransactionsRequest{
			Transactions: []*apiv1.ImportTransactionItem{{ExecutedAt: now}, second}}),
	} {
		_, err := call(t.Context(), req)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.ErrorContains(t, err, want)
	}
	assert.Equal(t, 3, served, "no refused request reached a handler")
}
