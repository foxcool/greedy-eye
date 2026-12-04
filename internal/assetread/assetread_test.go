package assetread

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// fakeLister serves the requested ids as assets, pageSize at a time, with the
// token naming the offset of the next page. failOn makes the n-th call (from 1)
// fail; stallOn makes it return an empty page that still carries a token.
type fakeLister struct {
	pageSize int
	failOn   int
	stallOn  int
	repeatOn int
	calls    []*apiv1.ListAssetsRequest
}

func (f *fakeLister) ListAssets(_ context.Context, req *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	f.calls = append(f.calls, proto.CloneOf(req.Msg)) // the caller may reuse its request
	n := len(f.calls)
	if n == f.failOn {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("market data down"))
	}
	if n == f.stallOn {
		return connect.NewResponse(&apiv1.ListAssetsResponse{NextPageToken: "stuck"}), nil
	}
	if n == f.repeatOn {
		return connect.NewResponse(&apiv1.ListAssetsResponse{
			Assets: []*apiv1.Asset{{Id: req.Msg.Ids[0]}}, NextPageToken: req.Msg.GetPageToken(),
		}), nil
	}
	if len(req.Msg.Ids) > MaxIDs {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d ids", len(req.Msg.Ids)))
	}
	start := 0
	if tok := req.Msg.GetPageToken(); tok != "" {
		start, _ = strconv.Atoi(tok)
	}
	size := f.pageSize
	if size == 0 {
		size = int(req.Msg.GetPageSize())
	}
	end := min(start+size, len(req.Msg.Ids))
	resp := &apiv1.ListAssetsResponse{}
	for _, id := range req.Msg.Ids[start:end] {
		resp.Assets = append(resp.Assets, &apiv1.Asset{Id: id})
	}
	if end < len(req.Msg.Ids) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	return connect.NewResponse(resp), nil
}

func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("asset-%04d", i)
	}
	return out
}

func collect(t *testing.T, r Lister, in []string) ([]string, error) {
	t.Helper()
	var got []string
	err := Each(context.Background(), r, in, func(a *apiv1.Asset) { got = append(got, a.GetId()) })
	return got, err
}

func TestEach_SplitsIntoBatchesOfMaxIDs(t *testing.T) {
	f := &fakeLister{}
	in := ids(MaxIDs + 1)

	got, err := collect(t, f, in)

	require.NoError(t, err)
	assert.Equal(t, in, got)
	require.Len(t, f.calls, 2)
	assert.Len(t, f.calls[0].Ids, MaxIDs)
	assert.Len(t, f.calls[1].Ids, 1)
	assert.Equal(t, int32(1), f.calls[1].GetPageSize(), "a batch asks for its own size")
}

func TestEach_FollowsPagesWithinABatch(t *testing.T) {
	f := &fakeLister{pageSize: 300}
	in := ids(MaxIDs + 10)

	got, err := collect(t, f, in)

	require.NoError(t, err)
	assert.Equal(t, in, got, "every asset once, in order")
	// 1000 ids in pages of 300 is four calls; the second batch fits one.
	require.Len(t, f.calls, 5)
	assert.Equal(t, "300", f.calls[1].GetPageToken())
	assert.Empty(t, f.calls[4].GetPageToken(), "a new batch starts without the previous batch's token")
}

func TestEach_EmptyPageWithTokenStops(t *testing.T) {
	f := &fakeLister{stallOn: 1}

	got, err := collect(t, f, ids(MaxIDs+1))

	require.ErrorIs(t, err, ErrStalled)
	assert.Empty(t, got)
	assert.Len(t, f.calls, 1, "the stuck token is not followed, and no later batch is read")
}

func TestEach_RepeatedTokenStops(t *testing.T) {
	f := &fakeLister{pageSize: 300, repeatOn: 2}

	_, err := collect(t, f, ids(MaxIDs))

	require.ErrorIs(t, err, ErrStalled)
	assert.Len(t, f.calls, 2, "a page that hands back its own token is not replayed")
}

func TestEach_ErrorOnTheSecondBatchKeepsWhatWasRead(t *testing.T) {
	f := &fakeLister{failOn: 2}
	in := ids(2*MaxIDs + 1)

	got, err := collect(t, f, in)

	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Equal(t, in[:MaxIDs], got, "fn saw the first batch before the failure")
	assert.Len(t, f.calls, 2, "the third batch is not read after a failure")
}

func TestEach_NoIDsNoCall(t *testing.T) {
	f := &fakeLister{}

	got, err := collect(t, f, nil)

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, f.calls)
}

// nilLister answers with no response and no error.
type nilLister struct{}

func (nilLister) ListAssets(context.Context, *connect.Request[apiv1.ListAssetsRequest]) (*connect.Response[apiv1.ListAssetsResponse], error) {
	return nil, nil
}

func TestEach_NoResponseIsAnError(t *testing.T) {
	_, err := collect(t, nilLister{}, ids(1))
	require.Error(t, err)
}
