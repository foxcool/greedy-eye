//go:build integration

package postgres

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/service/automation"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/service/user"
)

var errCut = errors.New("connection cut by the test")

// wire counts the bytes the server sent and, when left is armed, breaks the
// connection after that many more.
type wire struct {
	read atomic.Int64
	left atomic.Int64 // negative: unlimited
}

type cuttableConn struct {
	net.Conn
	w *wire
}

func (c cuttableConn) Read(p []byte) (int, error) {
	left := c.w.left.Load()
	if left == 0 {
		_ = c.Close()
		return 0, errCut
	}
	if left > 0 && int64(len(p)) > left {
		p = p[:left]
	}
	n, err := c.Conn.Read(p)
	c.w.read.Add(int64(n))
	if left > 0 {
		c.w.left.Add(-int64(n))
	}
	return n, err
}

// cuttablePool is a one-connection pool to the test database over w.
func cuttablePool(t *testing.T, w *wire) *pgxpool.Pool {
	t.Helper()
	w.left.Store(-1)
	cfg := testDB.Pool.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return cuttableConn{Conn: conn, w: w}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// TestListsRefuseACutOffRead: a list whose connection breaks halfway through the
// rows answers with an error. Answered as a shorter list, the rows left out read
// as rows that do not exist, and a sync creates those positions again.
func TestListsRefuseACutOffRead(t *testing.T) {
	const copies = 100
	pool := getTestPool(t)
	ctx := context.Background()
	f := newMoveFixture(t)
	rule := createTestAutomationRule(t, NewAutomationStore(pool), f.a.ID, f.user.ID)
	createTestAutomationExecution(t, NewAutomationStore(pool), rule.ID)
	_, err := f.store.CreateHolding(ctx, entitytest.Holding(entity.Holding{
		AssetID: f.cash.ID, AccountID: f.account.ID, Amount: decimal.NewFromInt(1),
	}, entitytest.HoldingState{Source: entity.SourceManual}))
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		table string
		list  func(*pgxpool.Pool) (int, error)
	}{
		"ListHoldings": {"holdings", func(p *pgxpool.Pool) (int, error) {
			got, _, err := NewPortfolioStore(p).ListHoldings(ctx, portfolio.ListHoldingsOpts{PageSize: maxPageSize})
			return len(got), err
		}},
		"ListPortfolios": {"portfolios", func(p *pgxpool.Pool) (int, error) {
			got, _, err := NewPortfolioStore(p).ListPortfolios(ctx, portfolio.ListPortfoliosOpts{UserID: f.user.ID, PageSize: maxPageSize})
			return len(got), err
		}},
		"ListRules": {"rules", func(p *pgxpool.Pool) (int, error) {
			got, _, err := NewAutomationStore(p).ListRules(ctx, automation.ListRulesOpts{PageSize: maxPageSize})
			return len(got), err
		}},
		"ListRuleExecutions": {"rule_executions", func(p *pgxpool.Pool) (int, error) {
			got, _, err := NewAutomationStore(p).ListRuleExecutions(ctx, automation.ListRuleExecutionsOpts{PageSize: maxPageSize})
			return len(got), err
		}},
		"ListUsers": {"users", func(p *pgxpool.Pool) (int, error) {
			got, _, err := NewUserStore(p).ListUsers(ctx, user.ListUsersOpts{PageSize: maxPageSize})
			return len(got), err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := pool.Exec(ctx, `
				INSERT INTO `+tc.table+`
				SELECT c.* FROM (SELECT t FROM `+tc.table+` t LIMIT 1) one, generate_series(1, $1) n,
					LATERAL jsonb_populate_record(one.t, jsonb_build_object('id', gen_random_uuid(), 'email', n || '@copies.test')) c`, copies)
			require.NoError(t, err)

			w := &wire{}
			cut := cuttablePool(t, w)
			_, err = tc.list(cut) // prepares the statement, so the next answer is rows alone
			require.NoError(t, err)
			before := w.read.Load()
			whole, err := tc.list(cut)
			require.NoError(t, err)
			require.GreaterOrEqual(t, whole, copies)

			w.left.Store((w.read.Load() - before) / 2)
			got, err := tc.list(cut)

			assert.ErrorIs(t, err, errCut, "%d of %d rows came back", got, whole)
			assert.Zero(t, got)
		})
	}
}
