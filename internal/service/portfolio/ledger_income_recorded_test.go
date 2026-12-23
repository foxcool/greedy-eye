package portfolio

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedLedgerStore serves the events of a ledgerStore one per page, in the
// order of their refs.
type pagedLedgerStore struct{ *ledgerStore }

func (s pagedLedgerStore) ListLedgerEvents(ctx context.Context, opts ListLedgerOpts) ([]*entity.LedgerEvent, string, error) {
	all, _, err := s.ledgerStore.ListLedgerEvents(ctx, opts)
	if err != nil || len(all) == 0 {
		return nil, "", err
	}
	slices.SortFunc(all, func(a, b *entity.LedgerEvent) int { return cmp.Compare(a.ExternalRef, b.ExternalRef) })
	i := 0
	if opts.PageToken != "" {
		if i, err = strconv.Atoi(opts.PageToken); err != nil {
			return nil, "", err
		}
	}
	next := ""
	if i+1 < len(all) {
		next = strconv.Itoa(i + 1)
	}
	return all[i : i+1], next, nil
}

func recordIncome(t *testing.T, s *ledgerStore, source string, op entity.BrokerIncome) {
	t.Helper()
	e, err := brokerIncomeEvent(testAccountID, source, "asset-"+op.Currency, op)
	require.NoError(t, err)
	_, err = s.CreateLedgerEvent(context.Background(), e)
	require.NoError(t, err)
}

// What another source recorded says nothing about this one's payments: neither
// the same content nor the same ref there suppresses a payout here.
func TestReadBrokerIncome_AnotherSourceDoesNotSuppress(t *testing.T) {
	at := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	sameContent := payment("op-1", "coupon", "10", "RUB", at)
	sameRef := payment("op-2", "coupon", "20", "RUB", at)
	s := newLedgerStore()
	elsewhere := sameContent
	elsewhere.ID = "their-ref"
	recordIncome(t, s, "manual", elsewhere)
	recordIncome(t, s, "manual", sameRef)

	out := incomeHandler(s, &incomeSyncer{income: []entity.BrokerIncome{sameContent, sameRef}}).
		readBrokerIncome(context.Background(), brokerAccount(), false)

	require.Empty(t, out.errors)
	assert.Equal(t, int32(2), out.eventsCreated)
	assert.NotNil(t, s.events["sync:tinvest|op-1"], "the same content")
	assert.NotNil(t, s.events["sync:tinvest|op-2"], "the same ref")
}

// Records are read to the last page. The payment there comes back under a new
// id, which the store's unique ref would let through as a second row.
func TestReadBrokerIncome_RecordOnTheSecondPageIsRecognised(t *testing.T) {
	at := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	first, second := payment("op-1", "coupon", "10", "RUB", at), payment("op-2", "coupon", "20", "RUB", at)
	s := newLedgerStore()
	recordIncome(t, s, "sync:tinvest", first)
	recordIncome(t, s, "sync:tinvest", second)
	renamed := second
	renamed.ID = "op-2-renamed"

	out := incomeHandler(pagedLedgerStore{s}, &incomeSyncer{income: []entity.BrokerIncome{first, renamed}}).
		readBrokerIncome(context.Background(), brokerAccount(), false)

	require.Empty(t, out.errors)
	assert.Zero(t, out.eventsCreated)
	assert.Len(t, s.events, 2)
}

// A new event names the paper that paid it. A tax that names no income has no
// payer even when its operation mentions a paper, and is written without one.
func TestReadBrokerIncome_PayerOfNewEvents(t *testing.T) {
	at := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	naming := func(op entity.BrokerIncome) entity.BrokerIncome {
		op.PayerRef = "paper-1"
		return op
	}
	s := newLedgerStore()
	h := incomeHandler(s, &incomeSyncer{income: []entity.BrokerIncome{
		naming(payment("op-dividend", "dividend", "10", "RUB", at)),
		naming(payment("op-tax", "tax", "-1", "RUB", at)),
	}}).WithMarketDataClient(&boundCatalogue{
		mockMDClient: &mockMDClient{autoAsset: true},
		assets:       []*apiv1.Asset{boundAsset("payer", "tinvest", "paper-1")},
	})

	out := h.readBrokerIncome(context.Background(), brokerAccount(), false)
	require.Empty(t, out.errors)
	require.Equal(t, int32(2), out.eventsCreated)
	assert.Equal(t, "payer", s.events["sync:tinvest|op-dividend"].PayerAssetID)
	assert.Empty(t, s.events["sync:tinvest|op-tax"].PayerAssetID)
}
