//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/foxcool/greedy-eye/internal/service/automation"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/service/user"
	"github.com/foxcool/greedy-eye/internal/store"
)

// TestLists_RefuseAMalformedPageToken: ignored, a broken token answered the
// first page again, and a client walking pages repeated rows or never ended.
func TestLists_RefuseAMalformedPageToken(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	pf, md, au, us := NewPortfolioStore(pool), NewMarketDataStore(pool), NewAutomationStore(pool), NewUserStore(pool)

	lists := map[string]func(token string) error{
		"portfolios": func(token string) error {
			_, _, err := pf.ListPortfolios(ctx, portfolio.ListPortfoliosOpts{PageToken: token})
			return err
		},
		"accounts": func(token string) error {
			_, _, err := pf.ListAccounts(ctx, portfolio.ListAccountsOpts{PageToken: token})
			return err
		},
		"holdings": func(token string) error {
			_, _, err := pf.ListHoldings(ctx, portfolio.ListHoldingsOpts{PageToken: token})
			return err
		},
		"assets": func(token string) error {
			_, _, err := md.ListAssets(ctx, marketdata.ListAssetsOpts{PageToken: token})
			return err
		},
		"rules": func(token string) error {
			_, _, err := au.ListRules(ctx, automation.ListRulesOpts{PageToken: token})
			return err
		},
		"rule executions": func(token string) error {
			_, _, err := au.ListRuleExecutions(ctx, automation.ListRuleExecutionsOpts{PageToken: token})
			return err
		},
		"users": func(token string) error {
			_, _, err := us.ListUsers(ctx, user.ListUsersOpts{PageToken: token})
			return err
		},
	}
	for name, list := range lists {
		assert.ErrorIs(t, list("not a token"), store.ErrInvalidArgument, name)
		assert.NoError(t, list(idPageToken("0197a0de-0000-7000-8000-000000000001")), "%s: a well-formed token is a position", name)
	}
}
