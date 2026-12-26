package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/spend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The health body is the only place a running instance says what it is, so the
// two failures worth guarding are: the build going missing, and the build
// arriving as something that is not the build.
func TestHealthPayloadCarriesTheBuild(t *testing.T) {
	body, err := healthPayload("0.8.2")
	require.NoError(t, err)

	var got map[string]string
	require.NoError(t, json.Unmarshal(body, &got))

	// status and service are load-bearing for whatever already probes this
	// endpoint; version is the reason this test exists.
	assert.Equal(t, map[string]string{
		"status":  "ok",
		"service": "greedy-eye",
		"version": "0.8.2",
	}, got)
}

// An unstamped binary has to say so. The default matters more than it looks:
// a local build that reported the last tag it was branched from would be
// believed, and believing a wrong version is the failure this whole change
// exists to end — worse than reading no version at all.
func TestUnstampedBuildSaysDev(t *testing.T) {
	assert.Equal(t, "dev", version,
		"the package default must stay dev; releases override it with -X main.version")

	body, err := healthPayload(version)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"version":"dev"`)
}

// version arrives from a link-time flag, and nothing validates what a build
// pipeline puts there. A value carrying a quote must not be able to serve a 200
// with a body that no longer parses: the endpoint would then be broken in the
// one direction a health check cannot report.
func TestHealthPayloadSurvivesAHostileVersion(t *testing.T) {
	body, err := healthPayload(`0.8.2","status":"down`)
	require.NoError(t, err)

	var got map[string]string
	require.NoError(t, json.Unmarshal(body, &got),
		"a version string must not be able to break the document")
	assert.Equal(t, "ok", got["status"], "and must not be able to overwrite another field")
	assert.Equal(t, `0.8.2","status":"down`, got["version"])
}

// The label an RPC puts on its provider spend is the method name alone.
func TestRPCCallerNamesTheMethod(t *testing.T) {
	assert.Equal(t, "rpc:FetchExternalPrices",
		rpcCaller(apiv1connect.MarketDataServiceFetchExternalPricesProcedure))
}

// A caller carried over from a sibling keeps its name: the hop must not turn a
// sweep's spend into spend of the RPC it happened to cross.
func TestCallerInterceptorKeepsAForwardedCaller(t *testing.T) {
	var got string
	next := connect.UnaryFunc(func(ctx context.Context, _ connect.AnyRequest) (connect.AnyResponse, error) {
		got = spend.CallerFromContext(ctx)
		return nil, nil
	})
	h := callerInterceptor()(next)
	req := connect.NewRequest(&struct{}{})

	_, _ = h(spend.WithCaller(context.Background(), "sweep:prices"), req)
	assert.Equal(t, "sweep:prices", got)

	_, _ = h(context.Background(), req)
	assert.Equal(t, "rpc:", got, "an unnamed call is named by its procedure")
}

// oneUser provisions whoever asks.
type oneUser struct{}

func (oneUser) GetOrCreate(_ context.Context, id, _ string) (*entity.User, error) {
	return &entity.User{ID: id}, nil
}

// The served chain refuses a time no calendar has before any handler sees it.
func TestRPCInterceptorsRefuseAnImpossibleTime(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	none := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc { return next })
	_, handler := apiv1connect.NewPortfolioServiceHandler(apiv1connect.UnimplementedPortfolioServiceHandler{},
		connect.WithInterceptors(rpcInterceptors(none, "", oneUser{}, quiet)...))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := apiv1connect.NewPortfolioServiceClient(server.Client(), server.URL)

	ask := func(from *timestamppb.Timestamp) connect.Code {
		req := connect.NewRequest(&apiv1.GetSpendingReportRequest{From: from, To: timestamppb.Now()})
		req.Header().Set(middleware.HeaderUserID, "u")
		_, err := client.GetSpendingReport(t.Context(), req)
		return connect.CodeOf(err)
	}
	assert.Equal(t, connect.CodeUnimplemented, ask(timestamppb.Now()), "an ordinary one gets through")
	assert.Equal(t, connect.CodeInvalidArgument, ask(&timestamppb.Timestamp{Seconds: -288230376151711744}))
}
