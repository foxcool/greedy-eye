//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	storecrypto "github.com/foxcool/greedy-eye/internal/store/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTestUser(t *testing.T, s *UserStore) *entity.User {
	t.Helper()
	id := uuid.Must(uuid.NewV7()).String()
	user, err := s.GetOrCreate(context.Background(), id, id+"@test.local")
	require.NoError(t, err, "user creation failed")
	return user
}

func TestAccountCapabilitiesRoundtrip(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "shared moralis key",
		Type:         entity.AccountTypeService,
		Data:         map[string]string{"api_key": "secret"},
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup, entity.CapabilityMarketData},
		SystemScopes: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)

	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, entity.AccountTypeService, got.Type)
	assert.ElementsMatch(t, []entity.AccountCapability{entity.CapabilityOnchainLookup, entity.CapabilityMarketData}, got.Capabilities)
	assert.ElementsMatch(t, []entity.AccountCapability{entity.CapabilityOnchainLookup}, got.SystemScopes)

	// Accounts created without capabilities load as empty, not nil-breaking.
	plain, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "plain wallet",
		Type:   entity.AccountTypeWallet,
		Data:   map[string]string{"address": "0xabc"},
	})
	require.NoError(t, err)
	gotPlain, err := s.GetAccount(ctx, plain.ID)
	require.NoError(t, err)
	assert.Empty(t, gotPlain.Capabilities)
	assert.Empty(t, gotPlain.SystemScopes)
}

func TestCreateAccountRejectsInvalidCapabilities(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	_, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "wallet cannot trade",
		Type:         entity.AccountTypeWallet,
		Capabilities: []entity.AccountCapability{entity.CapabilityTrading},
	})
	require.ErrorIs(t, err, store.ErrInvalidArgument)
}

func TestUpdateAccountValidatesMergedCapabilities(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "exchange",
		Type:         entity.AccountTypeExchange,
		Capabilities: []entity.AccountCapability{entity.CapabilityTrading, entity.CapabilityMarketData},
		SystemScopes: []entity.AccountCapability{entity.CapabilityMarketData},
	})
	require.NoError(t, err)

	// Dropping market_data from capabilities would orphan the existing system scope.
	_, err = s.UpdateAccount(ctx, &entity.Account{
		ID:           created.ID,
		Capabilities: []entity.AccountCapability{entity.CapabilityTrading},
	}, []string{"capabilities"})
	require.ErrorIs(t, err, store.ErrInvalidArgument)

	// Dropping both together is consistent and allowed.
	updated, err := s.UpdateAccount(ctx, &entity.Account{
		ID:           created.ID,
		Capabilities: []entity.AccountCapability{entity.CapabilityTrading},
		SystemScopes: []entity.AccountCapability{},
	}, []string{"capabilities", "system_scopes"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []entity.AccountCapability{entity.CapabilityTrading}, updated.Capabilities)
	assert.Empty(t, updated.SystemScopes)
}

// TestConvertManualAccountToWallet pins the conversion path every non-EVM
// adapter needs (personal-feb): accounts entered by hand during the manual
// import become live-synced wallets once their chain has an adapter.
//
// Type and capabilities must move in one update — a wallet may not keep
// manual_positions, so splitting the change across two calls leaves the
// account in a state the merged validation rejects.
func TestConvertManualAccountToWallet(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	manual, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "dot-controller",
		Type:         entity.AccountTypeManual,
		Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
	})
	require.NoError(t, err)

	// Flipping the type alone strands manual_positions on a wallet.
	_, err = s.UpdateAccount(ctx, &entity.Account{
		ID:   manual.ID,
		Type: entity.AccountTypeWallet,
	}, []string{"type"})
	require.ErrorIs(t, err, store.ErrInvalidArgument)

	converted, err := s.UpdateAccount(ctx, &entity.Account{
		ID:           manual.ID,
		Type:         entity.AccountTypeWallet,
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
		Data:         map[string]string{"address": "15oF4u...", "chain": "polkadot"},
	}, []string{"type", "capabilities", "data"})
	require.NoError(t, err)

	assert.Equal(t, entity.AccountTypeWallet, converted.Type)
	assert.ElementsMatch(t, []entity.AccountCapability{entity.CapabilityPortfolioSync}, converted.Capabilities)
	assert.Equal(t, "polkadot", converted.Data["chain"], "chain drives syncer routing")
	assert.Equal(t, "15oF4u...", converted.Data["address"])
}

func TestListSystemAccountsByCapability(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	admin := createTestUser(t, users)
	other := createTestUser(t, users)

	shared, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       admin.ID,
		Name:         "system moralis",
		Type:         entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup},
		SystemScopes: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)

	// Personal capability without system scope must not be returned.
	_, err = s.CreateAccount(ctx, &entity.Account{
		UserID:       other.ID,
		Name:         "personal moralis",
		Type:         entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)

	got, err := s.ListSystemAccountsByCapability(ctx, entity.CapabilityOnchainLookup)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, shared.ID, got[0].ID)

	empty, err := s.ListSystemAccountsByCapability(ctx, entity.CapabilityMarketData)
	require.NoError(t, err)
	assert.Empty(t, empty)

	_, err = s.ListSystemAccountsByCapability(ctx, "")
	require.ErrorIs(t, err, store.ErrInvalidArgument)
}

func TestListUserAccountsByCapability(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	other := createTestUser(t, users)

	mine, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       owner.ID,
		Name:         "my moralis",
		Type:         entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)

	// Someone else's account with the same capability must not leak in.
	_, err = s.CreateAccount(ctx, &entity.Account{
		UserID:       other.ID,
		Name:         "foreign moralis",
		Type:         entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)

	got, err := s.ListUserAccountsByCapability(ctx, owner.ID, entity.CapabilityOnchainLookup)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, mine.ID, got[0].ID)

	empty, err := s.ListUserAccountsByCapability(ctx, owner.ID, entity.CapabilityMarketData)
	require.NoError(t, err)
	assert.Empty(t, empty)

	_, err = s.ListUserAccountsByCapability(ctx, "", entity.CapabilityOnchainLookup)
	require.ErrorIs(t, err, store.ErrInvalidArgument)
}

// TestAccountDisabledFlag: the flag is written only through its field, keeps
// the first stand-down when repeated, and comes back off. Capability lists
// still return a disabled account — the resolver reports it as passed over —
// but it does not make its owner a credential holder.
func TestAccountDisabledFlag(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	a, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       owner.ID,
		Name:         "lapsed moralis",
		Type:         entity.AccountTypeService,
		Capabilities: []entity.AccountCapability{entity.CapabilityOnchainLookup},
	})
	require.NoError(t, err)
	assert.False(t, a.Disabled(), "a new account is active")

	owners, err := s.ListCapabilityOwners(ctx, entity.CapabilityOnchainLookup)
	require.NoError(t, err)
	require.Contains(t, owners, owner.ID)

	marker := time.Now().Add(-48 * time.Hour)
	got, err := s.UpdateAccount(ctx, &entity.Account{ID: a.ID, DisabledAt: &marker}, []string{"disabled"})
	require.NoError(t, err)
	require.True(t, got.Disabled())
	first := *got.DisabledAt
	assert.WithinDuration(t, time.Now(), first, time.Minute, "the server's clock, not the caller's")
	assert.Equal(t, "lapsed moralis", got.Name, "only the flag is written")

	again, err := s.UpdateAccount(ctx, &entity.Account{ID: a.ID, DisabledAt: &marker}, []string{"disabled"})
	require.NoError(t, err)
	assert.True(t, first.Equal(*again.DisabledAt), "disabling again keeps the first time")

	renamed, err := s.UpdateAccount(ctx, &entity.Account{ID: a.ID, Name: "renamed"}, []string{"name"})
	require.NoError(t, err)
	assert.True(t, renamed.Disabled(), "a write that does not name the flag leaves it")

	listed, err := s.ListUserAccountsByCapability(ctx, owner.ID, entity.CapabilityOnchainLookup)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.True(t, listed[0].Disabled(), "listed with its flag, for the resolver to report")

	owners, err = s.ListCapabilityOwners(ctx, entity.CapabilityOnchainLookup)
	require.NoError(t, err)
	assert.NotContains(t, owners, owner.ID, "a disabled key makes nobody an operator")

	back, err := s.UpdateAccount(ctx, &entity.Account{ID: a.ID}, []string{"disabled"})
	require.NoError(t, err)
	assert.False(t, back.Disabled())
	assert.Nil(t, back.DisabledAt)
}

func TestPortfolioExcludedFromTotalsFlag(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	p, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: owner.ID, Name: "paper"})
	require.NoError(t, err)
	assert.False(t, p.ExcludedFromTotals, "a new portfolio counts toward totals")

	got, err := s.UpdatePortfolio(ctx, &entity.Portfolio{ID: p.ID, ExcludedFromTotals: true}, []string{"excluded_from_totals"})
	require.NoError(t, err)
	assert.True(t, got.ExcludedFromTotals)
	assert.Equal(t, "paper", got.Name, "only the flag is written")

	renamed, err := s.UpdatePortfolio(ctx, &entity.Portfolio{ID: p.ID, Name: "paper model"}, []string{"name"})
	require.NoError(t, err)
	assert.True(t, renamed.ExcludedFromTotals, "a write that does not name the flag leaves it")

	read, err := s.GetPortfolio(ctx, p.ID)
	require.NoError(t, err)
	assert.True(t, read.ExcludedFromTotals)

	listed, _, err := s.ListPortfolios(ctx, portfolio.ListPortfoliosOpts{UserID: owner.ID})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.True(t, listed[0].ExcludedFromTotals)

	back, err := s.UpdatePortfolio(ctx, &entity.Portfolio{ID: p.ID}, []string{"excluded_from_totals"})
	require.NoError(t, err)
	assert.False(t, back.ExcludedFromTotals)
}

// TestListHoldingsOmitExcludedFromTotals: the cross-portfolio read drops a
// flagged portfolio's holdings whether they name it themselves or inherit it
// from their account, and keeps holdings that belong to no portfolio.
func TestListHoldingsOmitExcludedFromTotals(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	asset := createTestAsset(t, assets, "Totals"+strings.ReplaceAll(uuid.NewString(), "-", "")[:8])

	main, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: owner.ID, Name: "real"})
	require.NoError(t, err)
	paper, err := s.CreatePortfolio(ctx, &entity.Portfolio{UserID: owner.ID, Name: "paper"})
	require.NoError(t, err)
	_, err = s.UpdatePortfolio(ctx, &entity.Portfolio{ID: paper.ID, ExcludedFromTotals: true}, []string{"excluded_from_totals"})
	require.NoError(t, err)

	newAccount := func(name, portfolioID string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{
			UserID:       owner.ID,
			Name:         name,
			Type:         entity.AccountTypeManual,
			Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
			PortfolioID:  portfolioID,
		})
		require.NoError(t, err)
		return a
	}
	newHolding := func(accountID, portfolioID string) string {
		h, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:     asset.ID,
			AccountID:   accountID,
			PortfolioID: portfolioID,
			Decimals:    8,
		}, entitytest.HoldingState{
			Source: entity.SourceManual,
		}))
		require.NoError(t, err)
		return h.ID
	}

	loose := newAccount("loose", "")
	paperAccount := newAccount("paper venue", paper.ID)
	inReal := newHolding(loose.ID, main.ID)
	unassigned := newHolding(loose.ID, "")
	inPaperOwn := newHolding(loose.ID, paper.ID)
	inPaperInherited := newHolding(paperAccount.ID, "")

	ids := func(opts portfolio.ListHoldingsOpts) []string {
		t.Helper()
		got, _, err := s.ListHoldings(ctx, opts)
		require.NoError(t, err)
		out := make([]string, 0, len(got))
		for _, h := range got {
			out = append(out, h.ID)
		}
		return out
	}

	assert.ElementsMatch(t, []string{inReal, unassigned},
		ids(portfolio.ListHoldingsOpts{UserID: owner.ID, OmitExcludedFromTotals: true}))
	assert.ElementsMatch(t, []string{inReal, unassigned, inPaperOwn, inPaperInherited},
		ids(portfolio.ListHoldingsOpts{UserID: owner.ID}), "without the option nothing is dropped")
	assert.ElementsMatch(t, []string{inPaperOwn, inPaperInherited},
		ids(portfolio.ListHoldingsOpts{PortfolioID: paper.ID}), "the flagged portfolio on its own is whole")
}

func newTestEncryptor(t *testing.T) *storecrypto.Encryptor {
	t.Helper()
	e, err := storecrypto.NewEncryptor(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	return e
}

// TestRewrapAccountDataCompletesARotation walks the whole two-step rotation:
// rows sealed under the old key, an instance configured with new + previous,
// the rewrap pass, and finally an instance that knows only the new key.
//
// The last assertion is the one that matters. Until the pass runs, dropping the
// previous key makes the row unreadable — and because the store fails the whole
// account row on a decryption error, that takes the wallet address down with
// the credentials, not just the secret.
func TestRewrapAccountDataCompletesARotation(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	ctx := context.Background()
	user := createTestUser(t, users)

	oldKey := bytes.Repeat([]byte{7}, 32)
	newKey := bytes.Repeat([]byte{9}, 32)
	encFor := func(t *testing.T, keys ...[]byte) *storecrypto.Encryptor {
		t.Helper()
		e, err := storecrypto.NewEncryptor(keys...)
		require.NoError(t, err)
		return e
	}

	data := map[string]string{"api_key": "top-secret", "address": "0xabc"}
	created, err := NewPortfolioStore(pool, WithEncryptor(encFor(t, oldKey))).
		CreateAccount(ctx, &entity.Account{
			UserID: user.ID,
			Name:   "sealed before rotation",
			Type:   entity.AccountTypeService,
			Data:   data,
		})
	require.NoError(t, err)

	// The new key alone cannot read it — this is the state a careless rotation
	// leaves the whole table in.
	_, err = NewPortfolioStore(pool, WithEncryptor(encFor(t, newKey))).GetAccount(ctx, created.ID)
	require.Error(t, err)

	// Configured with both, the instance keeps working while it is half rotated.
	rotating := NewPortfolioStore(pool, WithEncryptor(encFor(t, newKey, oldKey)))
	got, err := rotating.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, got.Data)

	res, err := rotating.RewrapAccountData(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Scanned, 1)
	assert.GreaterOrEqual(t, res.Rewritten, 1)

	// After the pass the previous key is no longer load bearing.
	afterward, err := NewPortfolioStore(pool, WithEncryptor(encFor(t, newKey))).GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, afterward.Data,
		"the row must open under the current key alone once it has been rewrapped")

	var rawData []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", created.ID).Scan(&rawData))
	assert.NotContains(t, string(rawData), "top-secret")
}

// TestRewrapAccountDataRewrapsEncryptedEmptyData is the regression for a pass
// that reported success and still left a row sealed under the retired key.
//
// An account with no data at all is still stored as a sealed blob — a manual
// account carries an encrypted `{}`. The first version of this pass treated an
// empty decrypted map as "nothing to seal" and skipped the row, so it was never
// re-sealed; dropping the previous key then made it unreadable, and with it the
// whole account. Emptiness of the plaintext says nothing about which key the
// ciphertext is under. Caught on the dev stand's gate.io account.
func TestRewrapAccountDataRewrapsEncryptedEmptyData(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	ctx := context.Background()
	user := createTestUser(t, users)

	oldKey := bytes.Repeat([]byte{7}, 32)
	newKey := bytes.Repeat([]byte{9}, 32)
	oldEnc, err := storecrypto.NewEncryptor(oldKey)
	require.NoError(t, err)

	created, err := NewPortfolioStore(pool, WithEncryptor(oldEnc)).CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "no data at all",
		Type:   entity.AccountTypeManual,
		Data:   map[string]string{},
	})
	require.NoError(t, err)

	rotatingEnc, err := storecrypto.NewEncryptor(newKey, oldKey)
	require.NoError(t, err)

	res, err := NewPortfolioStore(pool, WithEncryptor(rotatingEnc)).RewrapAccountData(ctx)
	require.NoError(t, err)
	assert.Equal(t, res.Scanned, res.Rewritten, "every scanned row must be re-sealed, empty data included")

	// The point: with the stale key gone, the row still opens. This is exactly
	// what VerifyAccountDataReadable checks after the rekey job's pass.
	checked, err := NewPortfolioStore(pool, WithEncryptor(rotatingEnc.Current())).
		VerifyAccountDataReadable(ctx)
	require.NoError(t, err, "an empty-data row left under the old key would surface here")
	assert.Equal(t, res.Scanned, checked)

	currentOnly, err := storecrypto.NewEncryptor(newKey)
	require.NoError(t, err)
	got, err := NewPortfolioStore(pool, WithEncryptor(currentOnly)).GetAccount(ctx, created.ID)
	require.NoError(t, err, "an empty-data row left under the old key takes the whole account down")
	assert.Empty(t, got.Data)
}

// TestRewrapAccountDataConvergesLegacyPlaintext: ADR-005 left pre-encryption
// rows readable and re-sealed them only if something happened to update them.
// The rewrap pass is what finally converges them.
func TestRewrapAccountDataConvergesLegacyPlaintext(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	ctx := context.Background()
	user := createTestUser(t, users)

	// Write a plaintext row the way a pre-ADR-005 instance would have.
	plain, err := NewPortfolioStore(pool).CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "legacy plaintext",
		Type:   entity.AccountTypeService,
		Data:   map[string]string{"api_key": "legacy-secret"},
	})
	require.NoError(t, err)

	var rawData []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", plain.ID).Scan(&rawData))
	require.Contains(t, string(rawData), "legacy-secret", "precondition: the row starts in plaintext")

	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	_, err = s.RewrapAccountData(ctx)
	require.NoError(t, err)

	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", plain.ID).Scan(&rawData))
	assert.NotContains(t, string(rawData), "legacy-secret")
	assert.Contains(t, string(rawData), `"sealed": "v1:`)

	got, err := s.GetAccount(ctx, plain.ID)
	require.NoError(t, err)
	assert.Equal(t, "legacy-secret", got.Data["api_key"])
}

// TestRewrapAccountDataKeepsAConcurrentUpdate: the pass reads every row, then
// writes every row. An account updated in between — a rotated broker token
// reaching its copies (personal-9m3i) — must keep the update, not get the
// pass's stale copy written over it. Before, the write was unconditional.
func TestRewrapAccountDataKeepsAConcurrentUpdate(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	user := createTestUser(t, NewUserStore(pool))

	// Plaintext row, so the pass has real work to do on it.
	created, err := NewPortfolioStore(pool).CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "rotated meanwhile", Type: entity.AccountTypeBroker,
		Data: map[string]string{"provider": "tinvest", "api_key": "old-token"},
	})
	require.NoError(t, err)

	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	rotated := map[string]string{"provider": "tinvest", "api_key": "new-token"}
	s.rewrapRead = func() {
		_, err := s.UpdateAccount(ctx, &entity.Account{ID: created.ID, Data: rotated}, []string{"data"})
		require.NoError(t, err)
	}

	res, err := s.RewrapAccountData(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Overtaken, 1)
	assert.Equal(t, res.Scanned, res.Rewritten+res.Overtaken)

	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, rotated, got.Data, "the update made during the pass survives it")
}

// TestRewrapAccountDataConvergesFirstLayout: rows sealed whole under "enc" come
// out of the pass with their identity in the open — the state the unique index
// on broker accounts needs (personal-gskb).
func TestRewrapAccountDataConvergesFirstLayout(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	enc := newTestEncryptor(t)
	s := NewPortfolioStore(pool, WithEncryptor(enc))
	user := createTestUser(t, NewUserStore(pool))

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "sealed whole", Type: entity.AccountTypeBroker,
	})
	require.NoError(t, err)
	data := map[string]string{"provider": "tinvest", "broker_account_id": "42", "api_key": "tok"}
	plain, err := json.Marshal(data)
	require.NoError(t, err)
	sealed, err := enc.Encrypt(created.ID, plain)
	require.NoError(t, err)
	firstLayout, err := json.Marshal(map[string]string{"enc": sealed})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE accounts SET data = $2 WHERE id = $1", created.ID, firstLayout)
	require.NoError(t, err)

	behind, err := s.CountAccountsNotInCurrentLayout(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, behind, 1, "precondition: the row starts in the first layout")

	_, err = s.RewrapAccountData(ctx)
	require.NoError(t, err)

	behind, err = s.CountAccountsNotInCurrentLayout(ctx)
	require.NoError(t, err)
	assert.Zero(t, behind)

	var brokerID string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT data->>'broker_account_id' FROM accounts WHERE id = $1", created.ID).Scan(&brokerID))
	assert.Equal(t, "42", brokerID)
	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, got.Data)
}

// TestBrokerAccountIdentityIsUniqueUnderConcurrency is the acceptance of
// personal-gskb at the layer that holds it: many writers racing to create the
// account for one broker account, real Postgres, real goroutines. Exactly one
// wins; every other one is told who did, so it can use that row.
func TestBrokerAccountIdentityIsUniqueUnderConcurrency(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	user := createTestUser(t, NewUserStore(pool))

	for _, mode := range []struct {
		name  string
		store *PortfolioStore
	}{
		{"encrypted", NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))},
		{"plaintext", NewPortfolioStore(pool)},
	} {
		t.Run(mode.name, func(t *testing.T) {
			brokerID := uuid.Must(uuid.NewV7()).String()
			const writers = 8
			errs := make(chan error, writers)
			start := make(chan struct{})
			for range writers {
				go func() {
					<-start
					_, err := mode.store.CreateAccount(ctx, &entity.Account{
						UserID: user.ID, Name: "racer", Type: entity.AccountTypeBroker,
						Data: map[string]string{"provider": "tinvest", "broker_account_id": brokerID, "api_key": "t"},
					})
					errs <- err
				}()
			}
			close(start)

			var won int
			for range writers {
				err := <-errs
				if err == nil {
					won++
					continue
				}
				require.ErrorIs(t, err, store.ErrAlreadyExists)
				assert.Contains(t, err.Error(), "already belongs to account")
			}
			assert.Equal(t, 1, won)

			var rows int
			require.NoError(t, pool.QueryRow(ctx,
				"SELECT count(*) FROM accounts WHERE data->>'broker_account_id' = $1", brokerID).Scan(&rows))
			assert.Equal(t, 1, rows, "one account per broker account, however many syncs raced")
		})
	}
}

// TestBrokerAccountIdentityUniquenessBoundaries: the index is per owner and per
// provider, and it holds for an update as much as for an insert.
func TestBrokerAccountIdentityUniquenessBoundaries(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	users := NewUserStore(pool)
	alice, bob := createTestUser(t, users), createTestUser(t, users)

	broker := func(owner, provider, id string) *entity.Account {
		return &entity.Account{
			UserID: owner, Name: "b", Type: entity.AccountTypeBroker,
			Data: map[string]string{"provider": provider, "broker_account_id": id},
		}
	}
	first, err := s.CreateAccount(ctx, broker(alice.ID, "tinvest", "777"))
	require.NoError(t, err)

	_, err = s.CreateAccount(ctx, broker(bob.ID, "tinvest", "777"))
	require.NoError(t, err, "another person holding the same broker account is legitimate")
	_, err = s.CreateAccount(ctx, broker(alice.ID, "otherbroker", "777"))
	require.NoError(t, err, "the id is the broker's, so another broker's 777 is another account")

	// The token account names no broker account and falls outside the index.
	_, err = s.CreateAccount(ctx, &entity.Account{
		UserID: alice.ID, Name: "token", Type: entity.AccountTypeBroker,
		Data: map[string]string{"provider": "tinvest", "api_key": "t"},
	})
	require.NoError(t, err)

	other, err := s.CreateAccount(ctx, broker(alice.ID, "tinvest", "888"))
	require.NoError(t, err)
	_, err = s.UpdateAccount(ctx, &entity.Account{
		ID: other.ID, Data: map[string]string{"provider": "tinvest", "broker_account_id": "777"},
	}, []string{"data"})
	require.ErrorIs(t, err, store.ErrAlreadyExists)
	assert.Contains(t, err.Error(), first.ID, "the update is told which account holds it")
}

// sealWholeForTest rewrites a row into the first layout, {"enc": …}, the way an
// instance before the open-plus-sealed layout stored it.
func sealWholeForTest(t *testing.T, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, enc *storecrypto.Encryptor, id string, data map[string]string) {
	t.Helper()
	plain, err := json.Marshal(data)
	require.NoError(t, err)
	sealed, err := enc.Encrypt(id, plain)
	require.NoError(t, err)
	firstLayout, err := json.Marshal(map[string]string{"enc": sealed})
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), "UPDATE accounts SET data = $2 WHERE id = $1", id, firstLayout)
	require.NoError(t, err)
}

// TestRewrapAccountDataLeavesStuckRowsAndConvergesTheRest: one row the pass
// cannot write back used to end it for the whole table, on every boot — and
// with it any key rotation. Two shapes that exist only in data written before
// this layout: a duplicate broker account sealed whole (outside the index
// until the pass opens it), and a user key that is now reserved.
func TestRewrapAccountDataLeavesStuckRowsAndConvergesTheRest(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	enc := newTestEncryptor(t)
	s := NewPortfolioStore(pool, WithEncryptor(enc))
	user := createTestUser(t, NewUserStore(pool))

	mk := func(name string, data map[string]string) string {
		a, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: name, Type: entity.AccountTypeBroker})
		require.NoError(t, err)
		sealWholeForTest(t, pool, enc, a.ID, data)
		return a.ID
	}
	brokerID := uuid.Must(uuid.NewV7()).String()
	dupA := mk("dup a", map[string]string{"provider": "tinvest", "broker_account_id": brokerID})
	dupB := mk("dup b", map[string]string{"provider": "tinvest", "broker_account_id": brokerID})
	reserved := mk("reserved", map[string]string{"provider": "tinvest", "sealed": "user value"})
	fine := mk("fine", map[string]string{"provider": "tinvest", "broker_account_id": brokerID + "-other"})

	res, err := s.RewrapAccountData(ctx)
	require.NoError(t, err, "a stuck row must not end the pass")
	require.Len(t, res.Stuck, 2)
	// Each entry starts with the id of the row left behind; a duplicate's
	// reason also names the row that holds the broker account.
	left := map[string]bool{}
	for _, entry := range res.Stuck {
		id, _, _ := strings.Cut(entry, ":")
		left[id] = true
	}
	assert.True(t, left[reserved])
	assert.True(t, left[dupA] != left[dupB], "exactly one of the duplicates is left behind; the other converges")

	var fineOpen bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT data ? 'sealed' FROM accounts WHERE id = $1", fine).Scan(&fineOpen))
	assert.True(t, fineOpen, "rows after a stuck one still converge")

	behind, err := s.CountAccountsNotInCurrentLayout(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, behind, 2, "the stuck rows stay visible to the convergence check")
}

// TestAccountDataLegacyKeyNamedSealedStaysReadable: before the key was
// reserved, a plaintext row could carry a user's own "sealed". It is not
// ciphertext, and reading it as such would fail the whole account.
func TestAccountDataLegacyKeyNamedSealedStaysReadable(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	user := createTestUser(t, NewUserStore(pool))
	plain := NewPortfolioStore(pool)

	created, err := plain.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "legacy", Type: entity.AccountTypeService})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE accounts SET data = '{"provider": "x", "sealed": "a note"}'::jsonb WHERE id = $1`, created.ID)
	require.NoError(t, err)

	for _, s := range []*PortfolioStore{plain, NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))} {
		got, err := s.GetAccount(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"provider": "x", "sealed": "a note"}, got.Data)
	}
}

// TestRewrapAccountDataDoesNotCallALegacySealedKeyConverged: the same row,
// carrying a credential in the open. The pass cannot write it back (the key is
// reserved now), and the convergence check must keep counting it — or the
// instance reports every row sealed while a token sits in plain jsonb, and
// stops looking on the next boot.
func TestRewrapAccountDataDoesNotCallALegacySealedKeyConverged(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	user := createTestUser(t, NewUserStore(pool))
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))

	created, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "legacy", Type: entity.AccountTypeService})
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`UPDATE accounts SET data = '{"api_key": "open-token", "sealed": "a note"}'::jsonb WHERE id = $1`, created.ID)
	require.NoError(t, err)

	res, err := s.RewrapAccountData(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, res.Stuck)

	var counted bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT NOT (data ? 'sealed' AND starts_with(data ->> 'sealed', 'v1:')) FROM accounts WHERE id = $1`,
		created.ID).Scan(&counted))
	assert.True(t, counted, "precondition: the predicate sees this row as not converged")
	behind, err := s.CountAccountsNotInCurrentLayout(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, behind, 1)
}

// TestBrokerAccountTakenIgnoresAForgedOwner: on an update the struct comes from
// the request, and its user_id is whatever the caller typed. The holder named in
// the refusal must be looked up under the STORED owner — otherwise the message
// tells the caller whether another person holds broker account X, and which of
// their accounts does.
func TestBrokerAccountTakenIgnoresAForgedOwner(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	users := NewUserStore(pool)
	attacker, victim := createTestUser(t, users), createTestUser(t, users)

	broker := func(owner, id string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{
			UserID: owner, Name: "b", Type: entity.AccountTypeBroker,
			Data: map[string]string{"provider": "tinvest", "broker_account_id": id},
		})
		require.NoError(t, err)
		return a
	}
	target := uuid.Must(uuid.NewV7()).String()
	victims := broker(victim.ID, target)
	own := broker(attacker.ID, target)
	other := broker(attacker.ID, uuid.Must(uuid.NewV7()).String())

	_, err := s.UpdateAccount(ctx, &entity.Account{
		ID: other.ID, UserID: victim.ID,
		Data: map[string]string{"provider": "tinvest", "broker_account_id": target},
	}, []string{"data"})
	require.ErrorIs(t, err, store.ErrAlreadyExists)
	assert.Contains(t, err.Error(), own.ID)
	assert.NotContains(t, err.Error(), victims.ID)
}

// TestRewrapAccountDataRefusesPlaintextMode: a pass with no key to seal with
// would scan every row and change nothing, which reads as success.
func TestRewrapAccountDataRefusesPlaintextMode(t *testing.T) {
	_, err := NewPortfolioStore(getTestPool(t)).RewrapAccountData(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrInvalidArgument)
}

func TestAccountDataEncryptionRoundtrip(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	ctx := context.Background()

	user := createTestUser(t, users)
	data := map[string]string{"api_key": "top-secret", "address": "0xabc"}

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "encrypted account",
		Type:   entity.AccountTypeService,
		Data:   data,
	})
	require.NoError(t, err)

	// On disk: the address in the open, the secret under "sealed".
	var rawData []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", created.ID).Scan(&rawData))
	assert.NotContains(t, string(rawData), "top-secret")
	assert.Contains(t, string(rawData), `"sealed": "v1:`)

	// Through the store: transparent decryption.
	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, got.Data)

	// Update re-encrypts.
	updatedData := map[string]string{"api_key": "rotated-secret"}
	updated, err := s.UpdateAccount(ctx, &entity.Account{ID: created.ID, Data: updatedData}, []string{"data"})
	require.NoError(t, err)
	assert.Equal(t, updatedData, updated.Data)
	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", created.ID).Scan(&rawData))
	assert.NotContains(t, string(rawData), "rotated-secret")

	// List paths decrypt too.
	listed, _, err := s.ListAccounts(ctx, portfolio.ListAccountsOpts{UserID: user.ID})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, updatedData, listed[0].Data)
}

func TestAccountDataLegacyPlaintextReadable(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	plain := NewPortfolioStore(pool)
	encrypted := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	ctx := context.Background()

	user := createTestUser(t, users)

	// Row written before encryption was enabled.
	legacy, err := plain.CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "legacy plaintext",
		Type:   entity.AccountTypeWallet,
		Data:   map[string]string{"address": "0xlegacy"},
	})
	require.NoError(t, err)

	got, err := encrypted.GetAccount(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"address": "0xlegacy"}, got.Data)
}

func TestAccountDataEncryptedUnreadableWithoutKey(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	encrypted := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	plain := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	created, err := encrypted.CreateAccount(ctx, &entity.Account{
		UserID: user.ID,
		Name:   "sealed",
		Type:   entity.AccountTypeService,
		Data:   map[string]string{"api_key": "sealed-secret"},
	})
	require.NoError(t, err)

	_, err = plain.GetAccount(ctx, created.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no master key")
}

// TestAccountDataSealsOnlySecrets is the storage half of personal-gskb: what an
// account IS (provider, broker account) has to be visible to SQL so a unique
// index can hold it, and what it can DO (credentials) must not be.
//
// Checked on the parsed jsonb, not on the map the store hands back — the map is
// identical in every layout, so only the bytes on disk can show which side of
// the seal a value is on.
func TestAccountDataSealsOnlySecrets(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	user := createTestUser(t, NewUserStore(pool))

	data := map[string]string{
		"provider":          "tinvest",
		"broker_account_id": "2052372295",
		"api_key":           "key-value-1",
		"api_secret":        "secret-value-2",
		// Not in the allowlist and not secret-looking by name either: the
		// case a name-based rule would have written in the open.
		"passphrase": "phrase-value-3",
		// An endpoint is not identity, and it can carry userinfo.
		"base_url": "https://user:url-token-4@proxy.internal/",
	}
	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "split", Type: entity.AccountTypeBroker, Data: data,
	})
	require.NoError(t, err)

	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT data FROM accounts WHERE id = $1", created.ID).Scan(&raw))
	var stored map[string]string
	require.NoError(t, json.Unmarshal(raw, &stored))
	assert.Equal(t, "tinvest", stored["provider"])
	assert.Equal(t, "2052372295", stored["broker_account_id"])
	assert.True(t, strings.HasPrefix(stored["sealed"], "v1:"), "secrets sit under the sealed key")
	assert.Len(t, stored, 3, "nothing but the open keys and the sealed blob")
	for _, secret := range []string{"key-value-1", "secret-value-2", "phrase-value-3", "url-token-4"} {
		assert.NotContains(t, string(raw), secret)
	}

	var provider, brokerID string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT data->>'provider', data->>'broker_account_id' FROM accounts WHERE id = $1", created.ID).
		Scan(&provider, &brokerID))
	assert.Equal(t, "tinvest", provider)
	assert.Equal(t, "2052372295", brokerID)

	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, got.Data)
}

// TestAccountDataSealsEvenNoSecrets: the sealed key is how SQL tells the layout
// apart, so a row without a single secret still carries it.
func TestAccountDataSealsEvenNoSecrets(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	user := createTestUser(t, NewUserStore(pool))

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "address only", Type: entity.AccountTypeWallet,
		Data: map[string]string{"address": "0xabc"},
	})
	require.NoError(t, err)

	var hasSealed bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT data ? 'sealed' FROM accounts WHERE id = $1", created.ID).Scan(&hasSealed))
	assert.True(t, hasSealed)

	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"address": "0xabc"}, got.Data)
}

// TestAccountDataFirstLayoutStillReadable: rows sealed whole before this change
// stay readable until the rewrap pass reaches them — or, with no rollback, the
// instance would lose every credential the moment it starts.
func TestAccountDataFirstLayoutStillReadable(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	enc := newTestEncryptor(t)
	s := NewPortfolioStore(pool, WithEncryptor(enc))
	user := createTestUser(t, NewUserStore(pool))

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "first layout", Type: entity.AccountTypeService,
	})
	require.NoError(t, err)

	data := map[string]string{"provider": "coingecko", "api_key": "first-layout-key"}
	plain, err := json.Marshal(data)
	require.NoError(t, err)
	sealed, err := enc.Encrypt(created.ID, plain)
	require.NoError(t, err)
	firstLayout, err := json.Marshal(map[string]string{"enc": sealed})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE accounts SET data = $2 WHERE id = $1", created.ID, firstLayout)
	require.NoError(t, err)

	got, err := s.GetAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, data, got.Data)
}

// TestAccountDataReservedKeysRefused: a user-supplied "enc" or "sealed" would be
// taken for ciphertext on the next read and fail the whole account row.
func TestAccountDataReservedKeysRefused(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	user := createTestUser(t, NewUserStore(pool))

	for _, mode := range []struct {
		name  string
		store *PortfolioStore
	}{
		{"encrypted", NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))},
		{"plaintext", NewPortfolioStore(pool)},
	} {
		for _, key := range []string{"enc", "sealed"} {
			t.Run(mode.name+"/"+key, func(t *testing.T) {
				_, err := mode.store.CreateAccount(ctx, &entity.Account{
					UserID: user.ID, Name: "reserved", Type: entity.AccountTypeService,
					Data: map[string]string{key: "v1:whatever"},
				})
				require.ErrorIs(t, err, store.ErrInvalidArgument)

				ok, err := mode.store.CreateAccount(ctx, &entity.Account{
					UserID: user.ID, Name: "reserved later", Type: entity.AccountTypeService,
				})
				require.NoError(t, err)
				_, err = mode.store.UpdateAccount(ctx, &entity.Account{
					ID: ok.ID, Data: map[string]string{key: "v1:whatever"},
				}, []string{"data"})
				require.ErrorIs(t, err, store.ErrInvalidArgument)
			})
		}
	}
}

// TestAccountDataKeyBothOpenAndSealedRefused: the writer never puts a key on
// both sides, so one that is was put there by hand, and picking a copy would be
// a guess about where the credential gets sent.
func TestAccountDataKeyBothOpenAndSealedRefused(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()
	s := NewPortfolioStore(pool, WithEncryptor(newTestEncryptor(t)))
	user := createTestUser(t, NewUserStore(pool))

	created, err := s.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "tampered", Type: entity.AccountTypeService,
		Data: map[string]string{"api_key": "k"},
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`UPDATE accounts SET data = data || '{"api_key": "planted"}'::jsonb WHERE id = $1`, created.ID)
	require.NoError(t, err)

	_, err = s.GetAccount(ctx, created.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "both open and sealed")
}

func TestHoldingProvenanceRoundtrip(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)

	account, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "manual stash",
		Type:         entity.AccountTypeManual,
		Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
	})
	require.NoError(t, err)

	asset, err := assets.CreateAsset(ctx, &entity.Asset{
		Symbol: "PROVBTC",
		Name:   "Provenance BTC",
		Type:   entity.AssetTypeCryptocurrency,
	})
	require.NoError(t, err)

	t.Run("each source persists and reads back", func(t *testing.T) {
		for _, source := range []entity.ProvenanceSource{entity.SourceSync, entity.SourceManual, entity.SourceLLMImport} {
			created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID:   asset.ID,
				AccountID: account.ID,
				Decimals:  8,
			}, entitytest.HoldingState{
				Source: source,
			}))
			require.NoError(t, err, "source %s", source)

			got, err := s.GetHolding(ctx, created.ID)
			require.NoError(t, err)
			assert.Equal(t, source, got.Source())
			assert.Empty(t, got.ImportID)
		}
	})

	t.Run("empty source rejected", func(t *testing.T) {
		_, err := s.CreateHolding(ctx, &entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Decimals:  8,
		})
		require.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	t.Run("unknown source rejected", func(t *testing.T) {
		_, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Decimals:  8,
		}, entitytest.HoldingState{
			Source: "spoofed",
		}))
		require.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	t.Run("import_id round-trip and list scan", func(t *testing.T) {
		importID := uuid.Must(uuid.NewV7()).String()
		created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Decimals:  8,
			ImportID:  importID,
		}, entitytest.HoldingState{
			Source: entity.SourceLLMImport,
		}))
		require.NoError(t, err)

		got, err := s.GetHolding(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, importID, got.ImportID)

		listed, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 100})
		require.NoError(t, err)
		var found *entity.Holding
		for _, h := range listed {
			if h.ID == created.ID {
				found = h
			}
		}
		require.NotNil(t, found, "imported holding missing from list")
		assert.Equal(t, entity.SourceLLMImport, found.Source())
		assert.Equal(t, importID, found.ImportID)
	})

	// Who excluded a holding travels with it. A row written before the author was
	// recorded reads back empty, which the sync path reads as the machine's — the
	// only reading that lets a repaired verdict release what it excluded.
	t.Run("exclusion author round-trip", func(t *testing.T) {
		created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Amount:    decimal.RequireFromString("100"),
			Decimals:  8,
		}, entitytest.HoldingState{
			Source:         entity.SourceSync,
			Excluded:       true,
			ExcludedSource: entity.ExcludedByQuarantine,
		}))
		require.NoError(t, err)

		got, err := s.GetHolding(ctx, created.ID)
		require.NoError(t, err)
		assert.True(t, got.Excluded())
		assert.Equal(t, entity.ExcludedByQuarantine, got.ExcludedSource())

		// The release: both fields move together, and the row comes back clean.
		got.SetExcluded(false, entity.ExclusionUnrecorded)
		_, err = s.UpdateHolding(ctx, got, []string{"excluded", "excluded_source"})
		require.NoError(t, err)

		released, err := s.GetHolding(ctx, created.ID)
		require.NoError(t, err)
		assert.False(t, released.Excluded())
		assert.Equal(t, entity.ExclusionUnrecorded, released.ExcludedSource())

		// And the list path scans the column too, not only the single read.
		user := entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Amount:    decimal.RequireFromString("1"),
			Decimals:  8,
			Chain:     "author-list",
		}, entitytest.HoldingState{
			Source:         entity.SourceSync,
			Excluded:       true,
			ExcludedSource: entity.ExcludedByUser,
		})
		user, err = s.CreateHolding(ctx, user)
		require.NoError(t, err)

		listed, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 200})
		require.NoError(t, err)
		var found *entity.Holding
		for _, h := range listed {
			if h.ID == user.ID {
				found = h
			}
		}
		require.NotNil(t, found)
		assert.Equal(t, entity.ExcludedByUser, found.ExcludedSource())
		assert.False(t, found.ReleasableBySync(), "a person's exclusion is not the sync's to lift")
	})

	// An imported row carries no stamp until a sync writes it; once one does,
	// the stamp persists beside the unchanged source, on both read paths.
	t.Run("synced_at round-trip on an adopted row", func(t *testing.T) {
		created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Amount:    decimal.RequireFromString("5"),
			Decimals:  8,
			Chain:     "synced-at",
		}, entitytest.HoldingState{
			Source: entity.SourceLLMImport,
		}))
		require.NoError(t, err)

		got, err := s.GetHolding(ctx, created.ID)
		require.NoError(t, err)
		assert.Nil(t, got.SyncedAt, "no sync has written an imported row")
		assert.False(t, got.Swept())

		at := time.Now().UTC().Truncate(time.Microsecond)
		got.SyncedAt = &at
		_, err = s.UpdateHolding(ctx, got, []string{"synced_at"})
		require.NoError(t, err)

		listed, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 200})
		require.NoError(t, err)
		var found *entity.Holding
		for _, h := range listed {
			if h.ID == created.ID {
				found = h
			}
		}
		require.NotNil(t, found)
		require.NotNil(t, found.SyncedAt)
		assert.True(t, at.Equal(*found.SyncedAt))
		assert.Equal(t, entity.SourceLLMImport, found.Source(), "the stamp does not rewrite provenance")
		assert.True(t, found.Swept())
	})

	// Two rows for one (account, asset) pair that differ only by chain: the row
	// is the position, and the chain is part of what identifies it. A pre-chain
	// row reads back as empty — never as "eth".
	t.Run("chain round-trip and per-chain rows", func(t *testing.T) {
		var ids []string
		for _, chain := range []string{"eth", "base", ""} {
			created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID:   asset.ID,
				AccountID: account.ID,
				Amount:    decimal.RequireFromString("100"),
				Decimals:  8,
				Chain:     chain,
			}, entitytest.HoldingState{
				Source: entity.SourceSync,
			}))
			require.NoError(t, err, "chain %q", chain)
			ids = append(ids, created.ID)

			got, err := s.GetHolding(ctx, created.ID)
			require.NoError(t, err)
			assert.Equal(t, chain, got.Chain)
		}

		listed, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 100})
		require.NoError(t, err)
		byID := map[string]*entity.Holding{}
		for _, h := range listed {
			byID[h.ID] = h
		}
		require.Len(t, byID, len(listed))
		assert.Equal(t, "eth", byID[ids[0]].Chain)
		assert.Equal(t, "base", byID[ids[1]].Chain)
		assert.Empty(t, byID[ids[2]].Chain)

		// Adoption of a pre-chain row is an update of the chain field alone.
		adopting := byID[ids[2]]
		adopting.Chain = "arbitrum"
		updated, err := s.UpdateHolding(ctx, adopting, []string{"chain"})
		require.NoError(t, err)
		assert.Equal(t, "arbitrum", updated.Chain)
	})

	// Liquidity is a vocabulary column: unknown ("") is a legitimate state and
	// the default, a typo is not — it would read as a class nothing aggregates.
	t.Run("liquidity round-trip and vocabulary guard", func(t *testing.T) {
		for _, liquidity := range []entity.Liquidity{
			entity.LiquidityLiquid, entity.LiquidityStaked, entity.LiquidityUnbonding,
			entity.LiquidityLocked, entity.LiquidityVesting, entity.LiquidityUnknown,
		} {
			created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID:   asset.ID,
				AccountID: account.ID,
				Amount:    decimal.RequireFromString("100"),
				Decimals:  8,
				Chain:     "cosmos",
				Liquidity: liquidity,
			}, entitytest.HoldingState{
				Source: entity.SourceSync,
			}))
			require.NoError(t, err, "liquidity %q", liquidity)

			got, err := s.GetHolding(ctx, created.ID)
			require.NoError(t, err)
			assert.Equal(t, liquidity, got.Liquidity)
		}

		_, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Decimals:  8,
			Liquidity: "mostly-liquid",
		}, entitytest.HoldingState{
			Source: entity.SourceSync,
		}))
		require.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	t.Run("delete holding", func(t *testing.T) {
		created, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: account.ID,
			Decimals:  8,
		}, entitytest.HoldingState{
			Source: entity.SourceManual,
		}))
		require.NoError(t, err)

		require.NoError(t, s.DeleteHolding(ctx, created.ID))
		_, err = s.GetHolding(ctx, created.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

// TestLedgerEventRoundtrip: an event and its legs are written together and
// read back together; a leg the database refuses takes the event with it.
func TestLedgerEventRoundtrip(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	account, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "ledger", Type: entity.AccountTypeManual})
	require.NoError(t, err)
	btc := createTestAsset(t, assets, "Ledger BTC")
	usdt := createTestAsset(t, assets, "Ledger USDT")
	executedAt := time.Date(2026, 3, 14, 12, 0, 0, 123456000, time.UTC)

	trade := func(ref string, quoteAssetID string) *entity.LedgerEvent {
		return &entity.LedgerEvent{
			AccountID: account.ID, Kind: entity.LedgerKindTrade, ExecutedAt: executedAt, ExternalRef: ref,
			Source: string(entity.SourceManual), Raw: []byte(`{"note":"as received"}`),
			Legs: []entity.LedgerLeg{
				{AssetID: btc.ID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(25), Decimals: 4, Chain: "bitcoin"},
				{AssetID: quoteAssetID, Direction: entity.LedgerOut, Role: entity.LedgerRoleCounter, Amount: decimal.NewFromInt(100), Decimals: 0},
			},
		}
	}

	created, err := s.CreateLedgerEvent(ctx, trade("ref-1", usdt.ID))
	require.NoError(t, err)

	got, next, err := s.ListLedgerEvents(ctx, portfolio.ListLedgerOpts{AccountID: account.ID})
	require.NoError(t, err)
	assert.Empty(t, next)
	require.Len(t, got, 1)
	ev := got[0]
	assert.Equal(t, created.ID, ev.ID)
	assert.Equal(t, entity.LedgerKindTrade, ev.Kind)
	assert.True(t, executedAt.Equal(ev.ExecutedAt))
	assert.Equal(t, "ref-1", ev.ExternalRef)
	assert.Equal(t, "manual", ev.Source)
	assert.JSONEq(t, `{"note":"as received"}`, string(ev.Raw))
	require.Len(t, ev.Legs, 2)
	assert.Equal(t, btc.ID, ev.Legs[0].AssetID)
	assert.Equal(t, "25", ev.Legs[0].Amount.String())
	assert.Equal(t, uint32(4), ev.Legs[0].Decimals)
	assert.Equal(t, "bitcoin", ev.Legs[0].Chain)
	assert.Equal(t, entity.LedgerOut, ev.Legs[1].Direction)
	assert.Empty(t, ev.Legs[1].Chain)

	t.Run("the same ref from the same source is already there", func(t *testing.T) {
		_, err := s.CreateLedgerEvent(ctx, trade("ref-1", usdt.ID))
		require.ErrorIs(t, err, store.ErrAlreadyExists)
	})

	t.Run("a refused leg takes its event with it", func(t *testing.T) {
		_, err := s.CreateLedgerEvent(ctx, trade("ref-2", uuid.Must(uuid.NewV7()).String()))
		require.Error(t, err)
		var n int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM ledger_events WHERE external_ref = 'ref-2'").Scan(&n))
		assert.Zero(t, n)
	})

	t.Run("an invalid event is refused before SQL", func(t *testing.T) {
		e := trade("ref-3", usdt.ID)
		e.Source = ""
		_, err := s.CreateLedgerEvent(ctx, e)
		require.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	t.Run("the CHECK refuses a fractional raw amount", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO ledger_legs (id, event_id, asset_id, direction, role, amount, decimals)
			VALUES ($1, $2, $3, 'in', 'fee', 1.5, 8)`, uuid.Must(uuid.NewV7()).String(), created.ID, btc.ID)
		require.Error(t, err)
	})

	t.Run("the CHECK refuses a kind Go would not write", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO ledger_events (id, account_id, kind, executed_at, source, raw, created_at, updated_at)
			VALUES ($1, $2, 'swap', NOW(), 'manual', '{}', NOW(), NOW())`, uuid.Must(uuid.NewV7()).String(), account.ID)
		require.Error(t, err)
	})
}

// TestLedgerCursorRoundtrip: a cursor is created and replaced per (account,
// chain), keeps its block past 2^31, and goes with its account.
func TestLedgerCursorRoundtrip(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	account, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "cursor", Type: entity.AccountTypeWallet,
		Data: map[string]string{"address": "0x0102030405060708090a0b0c0d0e0f1011121314"}})
	require.NoError(t, err)
	at := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	none, err := s.ListLedgerCursors(ctx, account.ID)
	require.NoError(t, err)
	assert.Empty(t, none)

	require.NoError(t, s.SaveLedgerCursor(ctx, &entity.LedgerCursor{AccountID: account.ID, Chain: "eth", Source: "sync:alchemy",
		NextBlock: 0, LastError: "not reconciled", CheckedAt: at, AdvancedAt: at}))
	require.NoError(t, s.SaveLedgerCursor(ctx, &entity.LedgerCursor{AccountID: account.ID, Chain: "eth", Source: "sync:alchemy",
		NextBlock: 3_000_000_000, Addresses: []string{"0xa", "0xb"}, Incomplete: "no internal", CoveredUntil: at.Add(-time.Hour), CheckedAt: at.Add(time.Hour), AdvancedAt: at.Add(time.Hour)}))
	require.NoError(t, s.SaveLedgerCursor(ctx, &entity.LedgerCursor{AccountID: account.ID, Chain: "base", Source: "sync:alchemy",
		NextBlock: 7, CheckedAt: at, AdvancedAt: at}))

	got, err := s.ListLedgerCursors(ctx, account.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "base", got[0].Chain)
	eth := got[1]
	assert.Equal(t, uint64(3_000_000_000), eth.NextBlock)
	assert.Equal(t, []string{"0xa", "0xb"}, eth.Addresses)
	assert.Empty(t, got[0].Addresses)
	assert.Equal(t, "no internal", eth.Incomplete)
	assert.True(t, at.Add(-time.Hour).Equal(eth.CoveredUntil))
	assert.Zero(t, got[0].CoveredUntil, "a cursor no read has dated stays undated")
	assert.Empty(t, eth.LastError, "a run that read clears the failure")
	assert.True(t, at.Add(time.Hour).Equal(eth.CheckedAt))

	t.Run("an invalid cursor is refused before SQL", func(t *testing.T) {
		err := s.SaveLedgerCursor(ctx, &entity.LedgerCursor{AccountID: account.ID, Chain: "eth", Source: "alchemy"})
		require.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	t.Run("cursors go with the account", func(t *testing.T) {
		require.NoError(t, s.DeleteAccountWithHoldings(ctx, account.ID))
		var n int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM ledger_cursors WHERE account_id = $1", account.ID).Scan(&n))
		assert.Zero(t, n)
	})
}

// TestInHoldingsTxRollsBackTheWholeSnapshot: a sync rewrites the picture of an
// account, so a run that dies halfway must leave the previous picture intact.
// Prod 2026-07-25 had the opposite: SyncAccount aborted at the caller's 10s
// deadline mid-write, and the account was left carrying rows from two different
// syncs, which reads as a complete portfolio and is not one.
func TestInHoldingsTxRollsBackTheWholeSnapshot(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)
	account, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "tx wallet",
		Type:         entity.AccountTypeWallet,
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
	})
	require.NoError(t, err)

	asset, err := assets.CreateAsset(ctx, &entity.Asset{
		Symbol: "TXATOM",
		Name:   "Transaction ATOM",
		Type:   entity.AssetTypeCryptocurrency,
	})
	require.NoError(t, err)

	// The snapshot the account already has: one row the next sync will refresh.
	existing, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
		AssetID:   asset.ID,
		AccountID: account.ID,
		Amount:    decimal.RequireFromString("100"),
		Decimals:  6,
		Liquidity: entity.LiquidityLiquid,
	}, entitytest.HoldingState{
		Source: entity.SourceSync,
	}))
	require.NoError(t, err)

	t.Run("a failed write undoes the ones before it", func(t *testing.T) {
		wantErr := errors.New("provider row rejected")
		err := s.InHoldingsTx(ctx, func(w portfolio.HoldingWriter) error {
			existing.Amount = decimal.RequireFromString("999")
			if _, err := w.UpdateHolding(ctx, existing, []string{"amount"}); err != nil {
				return err
			}
			if _, err := w.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID:   asset.ID,
				AccountID: account.ID,
				Amount:    decimal.RequireFromString("42"),
				Decimals:  6,
				Liquidity: entity.LiquidityStaked,
			}, entitytest.HoldingState{
				Source: entity.SourceSync,
			})); err != nil {
				return err
			}
			return wantErr // the sync gave up here — nothing above may survive
		})
		require.ErrorIs(t, err, wantErr)

		got, err := s.GetHolding(ctx, existing.ID)
		require.NoError(t, err)
		assert.Equal(t, "100", got.Amount.String(), "the update rolled back with the set")

		rows, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 100})
		require.NoError(t, err)
		assert.Len(t, rows, 1, "the staked row created before the failure rolled back too")
	})

	t.Run("a clean run commits every row", func(t *testing.T) {
		err := s.InHoldingsTx(ctx, func(w portfolio.HoldingWriter) error {
			existing.Amount = decimal.RequireFromString("250")
			if _, err := w.UpdateHolding(ctx, existing, []string{"amount"}); err != nil {
				return err
			}
			_, err := w.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID:   asset.ID,
				AccountID: account.ID,
				Amount:    decimal.RequireFromString("42"),
				Decimals:  6,
				Liquidity: entity.LiquidityStaked,
			}, entitytest.HoldingState{
				Source: entity.SourceSync,
			}))
			return err
		})
		require.NoError(t, err)

		got, err := s.GetHolding(ctx, existing.ID)
		require.NoError(t, err)
		assert.Equal(t, "250", got.Amount.String())

		rows, _, err := s.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: account.ID, PageSize: 100})
		require.NoError(t, err)
		assert.Len(t, rows, 2)
	})
}

// TestListStaleSyncTargets covers the selection the balance sweep runs on: which
// accounts are due, in what order, and which are never swept at all.
func TestListStaleSyncTargets(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)
	asset, err := assets.CreateAsset(ctx, &entity.Asset{
		Symbol: "STALEBTC", Name: "Stale BTC", Type: entity.AssetTypeCryptocurrency,
	})
	require.NoError(t, err)

	account := func(name string, typ entity.AccountType) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: name, Type: typ})
		require.NoError(t, err)
		return a
	}
	// holdingAt writes a holding and backdates it: updated_at is set by the
	// store, and the whole question here is how old that timestamp is.
	holdingAt := func(accountID string, updatedAt time.Time) {
		h, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   asset.ID,
			AccountID: accountID,
			Decimals:  8,
		}, entitytest.HoldingState{
			Source: entity.SourceSync,
		}))
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "UPDATE holdings SET updated_at = $1 WHERE id = $2", updatedAt, h.ID)
		require.NoError(t, err)
	}

	now := time.Now()
	fresh := account("fresh wallet", entity.AccountTypeWallet)
	holdingAt(fresh.ID, now.Add(-1*time.Hour))

	stale := account("stale wallet", entity.AccountTypeWallet)
	holdingAt(stale.ID, now.Add(-30*time.Hour))

	stalest := account("stalest exchange", entity.AccountTypeExchange)
	holdingAt(stalest.ID, now.Add(-200*time.Hour))

	neverSynced := account("never synced wallet", entity.AccountTypeWallet)

	manual := account("manual stash", entity.AccountTypeManual)
	holdingAt(manual.ID, now.Add(-500*time.Hour))

	// A broker account holding paper is swept like any other syncable account.
	broker := account("broker account 2052372295", entity.AccountTypeBroker)
	holdingAt(broker.ID, now.Add(-50*time.Hour))

	// The account carrying the broker's token is not one of them. It holds no
	// positions — it fans out to the accounts it discovers — so it would sit at
	// the head of the queue forever: NULL-fresh every hour, and never
	// complaining, which is the shape deferral does not catch.
	brokerCredential := account("T-Invest", entity.AccountTypeBroker)

	// Stale as anything here, and stood down by its owner (personal-2cw0).
	disabled := account("disabled wallet", entity.AccountTypeWallet)
	holdingAt(disabled.ID, now.Add(-300*time.Hour))
	disabled.DisabledAt = &now
	_, err = s.UpdateAccount(ctx, disabled, []string{"disabled"})
	require.NoError(t, err)

	got, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
	require.NoError(t, err)

	ids := make([]string, 0, len(got))
	for _, a := range got {
		ids = append(ids, a.ID)
	}
	assert.NotContains(t, ids, fresh.ID, "an account synced within the window is not due")
	assert.NotContains(t, ids, manual.ID, "a manual account has no provider to refresh it")
	assert.NotContains(t, ids, brokerCredential.ID,
		"a broker account with no positions is a credential, not a sweep target")
	assert.NotContains(t, ids, disabled.ID, "a disabled account is not swept, however stale")
	require.Contains(t, ids, neverSynced.ID)
	require.Contains(t, ids, stalest.ID)
	require.Contains(t, ids, stale.ID)
	require.Contains(t, ids, broker.ID, "a broker account goes stale like any other")

	// Never synced sorts first — it is the stalest state there is, not a fresh
	// one — then oldest confirmation first.
	assert.Equal(t, neverSynced.ID, ids[0])
	assert.Less(t, indexOf(ids, stalest.ID), indexOf(ids, stale.ID),
		"the account confirmed longest ago comes first")

	t.Run("limit is the provider budget", func(t *testing.T) {
		limited, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 2)
		require.NoError(t, err)
		require.Len(t, limited, 2, "a sweep takes what it can afford, the rest stays due")
		assert.Equal(t, neverSynced.ID, limited[0].ID)
	})

	// The count and the selection are one set described twice, and the run line
	// subtracts them to say how many are waiting behind the budget. They drifted
	// once already — the type filter lived in both, and admitting a third type
	// meant editing both (personal-c1nz). Ask them the same question instead of
	// trusting that they were edited together.
	t.Run("what is counted is what would be taken", func(t *testing.T) {
		all, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 1000)
		require.NoError(t, err)

		n, err := s.CountDueSyncTargets(ctx, "", now.Add(-12*time.Hour), now)
		require.NoError(t, err)
		assert.Equal(t, len(all), n)
	})

	t.Run("rejects a non-positive limit", func(t *testing.T) {
		_, err := s.ListStaleSyncTargets(ctx, now, now, 0)
		assert.ErrorIs(t, err, store.ErrInvalidArgument)
	})

	// A deferred account is skipped whatever its staleness, and that is the
	// whole point: staleness alone let an account whose source answered but
	// returned nothing keep the head of the queue, because a sync that writes
	// nothing does not move holdings.updated_at. Four such accounts held every
	// slot for two days in September 2026 while every other wallet waited.
	t.Run("an account standing down is skipped until its deadline", func(t *testing.T) {
		misses, next, err := s.RecordSyncMiss(ctx, stalest.ID, now, time.Hour, 24*time.Hour)
		require.NoError(t, err)
		assert.Equal(t, 1, misses)
		assert.WithinDuration(t, now.Add(time.Hour), next, time.Second,
			"the first miss costs one fire, not a day")

		got, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
		require.NoError(t, err)
		assert.NotContains(t, idsOf(got), stalest.ID,
			"the stalest account is deferred, so the queue moves on")
		assert.Contains(t, idsOf(got), stale.ID, "the healthy ones still get their turn")

		// Past the deadline it is due again — a stand-down is a delay, not a
		// removal: an account nobody re-offers is an account nobody notices
		// coming back.
		later, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now.Add(2*time.Hour), 10)
		require.NoError(t, err)
		assert.Contains(t, idsOf(later), stalest.ID)
	})

	t.Run("consecutive misses double the wait up to the cap", func(t *testing.T) {
		acct := account("repeatedly silent wallet", entity.AccountTypeWallet)
		holdingAt(acct.ID, now.Add(-100*time.Hour))

		var last time.Time
		for i, want := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour} {
			misses, next, err := s.RecordSyncMiss(ctx, acct.ID, now, time.Hour, 8*time.Hour)
			require.NoError(t, err)
			assert.Equal(t, i+1, misses)
			assert.WithinDuration(t, now.Add(want), next, time.Second, "miss %d", i+1)
			last = next
		}

		// The cap holds: a wallet broken for a month must still be re-offered
		// often enough that its repair is noticed by itself.
		_, next, err := s.RecordSyncMiss(ctx, acct.ID, now, time.Hour, 8*time.Hour)
		require.NoError(t, err)
		assert.WithinDuration(t, last, next, time.Second, "the wait stops doubling at the cap")

		// And forgiveness returns it to the queue at once, because backoff
		// earned while a credential was broken must not outlive the repair.
		// The answer is backdated so the account is still stale and only the
		// deferral is under test.
		require.NoError(t, s.RecordSyncAnswer(ctx, acct.ID, now.Add(-50*time.Hour)))
		got, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
		require.NoError(t, err)
		assert.Contains(t, idsOf(got), acct.ID)
	})

	// An account that has never held anything has no holding to date it. Its
	// source answering "nothing here" is a true answer, so it never stands
	// down either — before answered_at it was due on every fire and sorted
	// ahead of everyone, holding a slot of every run.
	t.Run("an empty account that answered waits its turn", func(t *testing.T) {
		empty := account("empty wallet", entity.AccountTypeWallet)

		got, err := s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
		require.NoError(t, err)
		assert.Contains(t, idsOf(got), empty.ID,
			"a new account gets its first turn without waiting a cycle")

		require.NoError(t, s.RecordSyncAnswer(ctx, empty.ID, now))
		got, err = s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
		require.NoError(t, err)
		assert.NotContains(t, idsOf(got), empty.ID, "an account that just answered is fresh")

		// Once the answer is older than the window it is due again, and it
		// sorts by that answer rather than ahead of everyone.
		later := now.Add(48 * time.Hour)
		got, err = s.ListStaleSyncTargets(ctx, later.Add(-12*time.Hour), later, 1000)
		require.NoError(t, err)
		ids := idsOf(got)
		require.Contains(t, ids, empty.ID)
		assert.Less(t, indexOf(ids, stalest.ID), indexOf(ids, empty.ID),
			"an account confirmed 200h ago goes before one that answered 48h ago")
		assert.Less(t, indexOf(ids, neverSynced.ID), indexOf(ids, empty.ID),
			"never answered is still the stalest state there is")

		// An answer never moves freshness backwards: a slow sync that
		// finishes after a newer one must not make the account look older.
		require.NoError(t, s.RecordSyncAnswer(ctx, empty.ID, now.Add(-100*time.Hour)))
		got, err = s.ListStaleSyncTargets(ctx, now.Add(-12*time.Hour), now, 10)
		require.NoError(t, err)
		assert.NotContains(t, idsOf(got), empty.ID)
	})
}

func idsOf(accounts []*entity.Account) []string {
	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	return ids
}

func indexOf(ids []string, id string) int {
	for i, v := range ids {
		if v == id {
			return i
		}
	}
	return -1
}

// TestListSweepDeferralsCountsTheQueueTheSweepIsHoldingBack: the sweep's own
// census, and the one place a deferral crosses owner boundaries. Its run line
// has to say how big a queue it is standing down, and a standing-down account
// is in neither of the other two numbers — the selection and the count both
// skip it — so left out here it appears nowhere at all (personal-g1zt).
func TestListSweepDeferralsCountsTheQueueTheSweepIsHoldingBack(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	mine := createTestUser(t, users)
	theirs := createTestUser(t, users)

	account := func(userID, name string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{
			UserID: userID, Name: name, Type: entity.AccountTypeWallet,
		})
		require.NoError(t, err)
		return a
	}

	now := time.Now()
	ours := account(mine.ID, "ours")
	other := account(theirs.ID, "theirs")
	expired := account(mine.ID, "wait already served")

	for _, a := range []*entity.Account{ours, other, expired} {
		_, _, err := s.RecordSyncMiss(ctx, a.ID, now, time.Hour, 24*time.Hour)
		require.NoError(t, err)
	}

	got, total, err := s.ListSweepDeferrals(ctx, now, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.ElementsMatch(t, []string{ours.ID, other.ID, expired.ID}, deferralIDs(got),
		"the sweep runs for everybody, so its census crosses owners")

	// A row whose wait has run out is not standing down any more: the table
	// keeps its miss count so the backoff goes on doubling instead of
	// restarting at an hour, but the account is due, and already counted as due.
	t.Run("a served wait is not a deferral", func(t *testing.T) {
		later, total, err := s.ListSweepDeferrals(ctx, now.Add(2*time.Hour), 10)
		require.NoError(t, err)
		assert.Zero(t, total)
		assert.Empty(t, later)
	})

	t.Run("the cap hides rows, never the count", func(t *testing.T) {
		sample, total, err := s.ListSweepDeferrals(ctx, now, 1)
		require.NoError(t, err)
		require.Len(t, sample, 1, "the list is a sample")
		assert.Equal(t, 3, total, "the total is not")
	})

	t.Run("rejects a non-positive limit", func(t *testing.T) {
		_, _, err := s.ListSweepDeferrals(ctx, now, 0)
		assert.ErrorIs(t, err, store.ErrInvalidArgument)
	})
}

func deferralIDs(ds []*entity.SyncDeferral) []string {
	ids := make([]string, 0, len(ds))
	for _, d := range ds {
		ids = append(ids, d.AccountID)
	}
	return ids
}

// TestSyncDeferralsAreScopedToTheirOwner: a deferral is operational detail about
// somebody's credential. Reading or forgiving another user's schedule would let
// one account holder decide when another's provider is retried — and, in the
// other direction, hide from them why their own balances are standing still.
func TestSyncDeferralsAreScopedToTheirOwner(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	mine := createTestUser(t, users)
	theirs := createTestUser(t, users)

	account := func(userID, name string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{
			UserID: userID, Name: name, Type: entity.AccountTypeWallet,
		})
		require.NoError(t, err)
		return a
	}

	now := time.Now()
	ours := account(mine.ID, "ours")
	other := account(theirs.ID, "theirs")

	for _, a := range []*entity.Account{ours, other} {
		_, _, err := s.RecordSyncMiss(ctx, a.ID, now, time.Hour, 24*time.Hour)
		require.NoError(t, err)
	}

	t.Run("reading sees only your own", func(t *testing.T) {
		got, err := s.ListSyncDeferrals(ctx, mine.ID, "")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, ours.ID, got[0].AccountID)
		assert.Equal(t, 1, got[0].Misses)
		assert.Nil(t, got[0].LastSyncedAt, "no holdings yet: never synced, not epoch")
	})

	t.Run("forgiving another owner's account frees nothing", func(t *testing.T) {
		freed, err := s.ClearSyncDeferrals(ctx, mine.ID, []string{other.ID})
		require.NoError(t, err)
		assert.Zero(t, freed, "named, not owned, not touched")

		still, err := s.ListSyncDeferrals(ctx, theirs.ID, "")
		require.NoError(t, err)
		require.Len(t, still, 1, "their deferral survived somebody else's reset")
	})

	t.Run("forgiving your own frees it, and an unowed account counts zero", func(t *testing.T) {
		freed, err := s.ClearSyncDeferrals(ctx, mine.ID, []string{ours.ID})
		require.NoError(t, err)
		assert.Equal(t, 1, freed)

		again, err := s.ClearSyncDeferrals(ctx, mine.ID, []string{ours.ID})
		require.NoError(t, err)
		assert.Zero(t, again, "forgiving a debt nobody owes is not an error")
	})

	t.Run("an empty list is refused rather than read as all", func(t *testing.T) {
		_, err := s.ClearSyncDeferrals(ctx, mine.ID, nil)
		assert.ErrorIs(t, err, store.ErrInvalidArgument)
	})
}

// TestChainFailuresRunUntilTheChainAnswers: a chain's run grows while it keeps
// failing, keeps the date it started, and ends the first sync it answers — and
// one chain answering does not end another's run (personal-isy9).
func TestChainFailuresRunUntilTheChainAnswers(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	user := createTestUser(t, users)
	acct, err := s.CreateAccount(ctx, &entity.Account{UserID: user.ID, Name: "dot-controller", Type: entity.AccountTypeWallet})
	require.NoError(t, err)

	t0 := time.Date(2026, 8, 27, 1, 30, 0, 0, time.UTC)
	t1, t2, t3 := t0.Add(time.Hour), t0.Add(2*time.Hour), t0.Add(3*time.Hour)

	_, err = s.RecordChainFailures(ctx, acct.ID, map[string]string{"hydration": "404"}, []string{"polkadot"}, t0)
	require.NoError(t, err)
	runs, err := s.RecordChainFailures(ctx, acct.ID, map[string]string{"hydration": "404 again", "astar": "timeout"}, nil, t1)
	require.NoError(t, err)
	require.Len(t, runs, 2)

	got, err := s.ListChainFailures(ctx, acct.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "hydration", got[0].Chain, "oldest run first")
	assert.Equal(t, 2, got[0].Failures)
	assert.True(t, got[0].FailingSince.Equal(t0), "the run keeps the date it started")
	assert.True(t, got[0].LastFailedAt.Equal(t1))
	assert.Equal(t, "404 again", got[0].LastError)
	assert.Equal(t, 1, got[1].Failures)

	// A sync that asked about neither chain ends neither run: silence from a
	// chain nobody asked is not an answer.
	_, err = s.RecordChainFailures(ctx, acct.ID, map[string]string{}, []string{"eth"}, t1)
	require.NoError(t, err)
	got, err = s.ListChainFailures(ctx, acct.ID)
	require.NoError(t, err)
	require.Len(t, got, 2, "neither run ended by a sync that did not ask")

	// astar answers, hydration does not: only astar's run ends.
	_, err = s.RecordChainFailures(ctx, acct.ID, map[string]string{"hydration": "404"}, []string{"astar"}, t2)
	require.NoError(t, err)
	got, err = s.ListChainFailures(ctx, acct.ID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "hydration", got[0].Chain)
	assert.Equal(t, 3, got[0].Failures)

	// A provider's page of text is kept as a bounded message, not stored whole.
	long := strings.Repeat("x", 5000)
	runs, err = s.RecordChainFailures(ctx, acct.ID, map[string]string{"hydration": long}, nil, t2)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Less(t, len([]rune(runs[0].LastError)), 600)

	// Every chain answers: nothing is dark.
	_, err = s.RecordChainFailures(ctx, acct.ID, nil, []string{"hydration", "astar"}, t3)
	require.NoError(t, err)
	got, err = s.ListChainFailures(ctx, acct.ID)
	require.NoError(t, err)
	assert.Empty(t, got)

	// A run belongs to its account and goes with it.
	_, err = s.RecordChainFailures(ctx, acct.ID, map[string]string{"hydration": "404"}, nil, t3)
	require.NoError(t, err)
	require.NoError(t, s.DeleteAccount(ctx, acct.ID))
	got, err = s.ListChainFailures(ctx, acct.ID)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestUnsolicitedAssets: an asset is unsolicited only while every live
// position in it came from sync and nobody recorded a ledger event on it; an
// event a sync wrote is not a person's record.
func TestUnsolicitedAssets(t *testing.T) {
	pool := getTestPool(t)
	s := NewPortfolioStore(pool)
	assets := NewMarketDataStore(pool)
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	account, err := s.CreateAccount(ctx, &entity.Account{
		UserID:       user.ID,
		Name:         "wallet",
		Type:         entity.AccountTypeManual,
		Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
	})
	require.NoError(t, err)

	hold := func(assetID, amount string, source entity.ProvenanceSource) {
		_, err := s.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID:   assetID,
			AccountID: account.ID,
			Decimals:  8,
			Amount:    decimal.RequireFromString(amount),
		}, entitytest.HoldingState{
			Source: source,
		}))
		require.NoError(t, err)
	}

	airdrop := createTestAsset(t, assets, "Unsolicited Airdrop")
	hold(airdrop.ID, "100", entity.SourceSync)

	traded := createTestAsset(t, assets, "Unsolicited Traded")
	hold(traded.ID, "100", entity.SourceSync)
	record := func(assetID, source string) {
		_, err := s.CreateLedgerEvent(ctx, &entity.LedgerEvent{
			AccountID: account.ID, Kind: entity.LedgerKindDeposit, ExecutedAt: time.Now(), Source: source,
			Legs: []entity.LedgerLeg{{AssetID: assetID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal,
				Amount: decimal.NewFromInt(1), Decimals: 8}},
		})
		require.NoError(t, err)
	}
	record(traded.ID, string(entity.SourceManual))
	// A sync's own record of the airdrop is not a person asking for it.
	record(airdrop.ID, entity.LedgerSyncSource("moralis"))

	entered := createTestAsset(t, assets, "Unsolicited Entered")
	hold(entered.ID, "100", entity.SourceSync)
	hold(entered.ID, "5", entity.SourceManual)

	gone := createTestAsset(t, assets, "Unsolicited Gone")
	hold(gone.ID, "0", entity.SourceSync)

	unheld := createTestAsset(t, assets, "Unsolicited Unheld")

	got, err := s.UnsolicitedAssets(ctx, []string{airdrop.ID, traded.ID, entered.ID, gone.ID, unheld.ID})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		airdrop.ID: true,
		traded.ID:  false,
		entered.ID: false,
		// No live position: nothing to judge, so absent rather than false.
	}, got)
}

// TestAccountSyncClaimAdmitsOneSyncAtATime: two syncs of one account each read
// the provider and then write, and the one that commits last wins whether or
// not it read last. The claim is what makes the second caller step aside, so
// it has to hold against a racing claim, survive a stale holder's release, and
// lapse when its holder never comes back.
func TestAccountSyncClaimAdmitsOneSyncAtATime(t *testing.T) {
	pool := getTestPool(t)
	users := NewUserStore(pool)
	s := NewPortfolioStore(pool)
	ctx := context.Background()

	owner := createTestUser(t, users)
	account := func(name string) *entity.Account {
		a, err := s.CreateAccount(ctx, &entity.Account{UserID: owner.ID, Name: name, Type: entity.AccountTypeWallet})
		require.NoError(t, err)
		return a
	}

	t.Run("a held claim refuses a second one until released", func(t *testing.T) {
		a := account("held")
		first, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		require.NotEmpty(t, first)

		second, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		assert.Empty(t, second)

		require.NoError(t, s.ReleaseAccountSync(ctx, a.ID, uuid.NewString()))
		again, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		assert.Empty(t, again, "only the holder's token releases the claim")

		require.NoError(t, s.ReleaseAccountSync(ctx, a.ID, first))
		next, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		assert.NotEmpty(t, next)
		assert.NotEqual(t, first, next)
	})

	t.Run("claims are per account", func(t *testing.T) {
		one, err := s.ClaimAccountSync(ctx, account("one").ID, time.Minute)
		require.NoError(t, err)
		other, err := s.ClaimAccountSync(ctx, account("other").ID, time.Minute)
		require.NoError(t, err)
		assert.NotEmpty(t, one)
		assert.NotEmpty(t, other)
	})

	t.Run("an expired claim is taken over and its holder cannot release the new one", func(t *testing.T) {
		a := account("crashed holder")
		stale, err := s.ClaimAccountSync(ctx, a.ID, -time.Second)
		require.NoError(t, err)
		require.NotEmpty(t, stale)

		fresh, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		require.NotEmpty(t, fresh, "a lapsed claim does not block the account")

		require.NoError(t, s.ReleaseAccountSync(ctx, a.ID, stale))
		blocked, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		assert.Empty(t, blocked, "the stale holder's release left the new claim in place")
	})

	t.Run("racing claims admit exactly one", func(t *testing.T) {
		a := account("raced")
		const racers = 8
		tokens := make(chan string, racers)
		start := make(chan struct{})
		for range racers {
			go func() {
				<-start
				tok, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
				assert.NoError(t, err)
				tokens <- tok
			}()
		}
		close(start)
		won := 0
		for range racers {
			if <-tokens != "" {
				won++
			}
		}
		assert.Equal(t, 1, won)
	})

	t.Run("deleting the account drops its claim", func(t *testing.T) {
		a := account("deleted")
		_, err := s.ClaimAccountSync(ctx, a.ID, time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.DeleteAccount(ctx, a.ID))

		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM account_sync_claims WHERE account_id = $1`, a.ID).Scan(&n))
		assert.Zero(t, n)
	})
}
