package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/marks"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	storecrypto "github.com/foxcool/greedy-eye/internal/store/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

// PortfolioStore implements portfolio.Store using PostgreSQL.
type PortfolioStore struct {
	pool *pgxpool.Pool
	// encryptor seals accounts.data at rest (ADR-005); nil = plaintext mode.
	encryptor *storecrypto.Encryptor
	// rewrapRead, when set, runs between the rewrap pass reading every row and
	// writing them back — the window a concurrent update lands in. Tests only.
	rewrapRead func()
	// moveWritten, when set, runs after a portfolio move has written the
	// account and its holdings and before it commits — the window a concurrent
	// holdings write lands in. Tests only.
	moveWritten func()
	// log names the rows a list leaves out (skipAndLogUnreadable).
	log *slog.Logger
}

// Compile-time interface implementation check.
var _ portfolio.Store = (*PortfolioStore)(nil)

// PortfolioStoreOption configures a PortfolioStore.
type PortfolioStoreOption func(*PortfolioStore)

// WithEncryptor enables encryption at rest for accounts.data.
func WithEncryptor(e *storecrypto.Encryptor) PortfolioStoreOption {
	return func(s *PortfolioStore) { s.encryptor = e }
}

func NewPortfolioStore(pool *pgxpool.Pool, opts ...PortfolioStoreOption) *PortfolioStore {
	s := &PortfolioStore{pool: pool, log: slog.Default()}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// --- Portfolio methods ---

func (s *PortfolioStore) CreatePortfolio(ctx context.Context, p *entity.Portfolio) (*entity.Portfolio, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: portfolio is required", store.ErrInvalidArgument)
	}
	if p.Name == "" {
		return nil, fmt.Errorf("%w: portfolio name is required", store.ErrInvalidArgument)
	}
	if p.UserID == "" {
		return nil, fmt.Errorf("%w: user_id is required", store.ErrInvalidArgument)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	p.ID = id.String()

	dataJSON, err := json.Marshal(p.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal data: %w", err)
	}

	query := `
		INSERT INTO portfolios (id, user_id, name, description, data, excluded_from_totals, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW(), NOW())
		RETURNING created_at, updated_at`

	err = s.pool.QueryRow(ctx, query,
		p.ID,
		p.UserID,
		p.Name,
		nullableString(p.Description),
		dataJSON,
		p.ExcludedFromTotals,
	).Scan(&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create portfolio: %w", err)
	}

	return p, nil
}

func (s *PortfolioStore) GetPortfolio(ctx context.Context, id string) (*entity.Portfolio, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: portfolio ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid portfolio ID format", store.ErrInvalidArgument)
	}

	query := `
		SELECT id, user_id, name, description, data, excluded_from_totals, budget_amount, budget_currency_asset_id, created_at, updated_at
		FROM portfolios
		WHERE id = $1`

	var p entity.Portfolio
	var budget budgetColumns
	var description *string
	var dataJSON []byte

	err := s.pool.QueryRow(ctx, query, id).Scan(
		&p.ID,
		&p.UserID,
		&p.Name,
		&description,
		&dataJSON,
		&p.ExcludedFromTotals,
		&budget.amount,
		&budget.currencyID,
		&p.CreatedAt,
		&p.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("failed to get portfolio: %w", err)
	}

	p.Budget = budget.value()
	if description != nil {
		p.Description = *description
	}
	if err := json.Unmarshal(dataJSON, &p.Data); err != nil {
		return nil, fmt.Errorf("failed to unmarshal data: %w", err)
	}

	return &p, nil
}

// A change of excluded_from_totals drops the owner's mark on the portfolio, see
// marks.Mark.Basis.
//
// shortcut: the mark is a setting of another domain, changed here directly while
// all share one database (Debt 7 in docs/architecture.md).
func (s *PortfolioStore) UpdatePortfolio(ctx context.Context, p *entity.Portfolio, fields []string) (*entity.Portfolio, error) {
	if p == nil || p.ID == "" {
		return nil, fmt.Errorf("%w: portfolio with ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(p.ID) {
		return nil, fmt.Errorf("%w: invalid portfolio ID format", store.ErrInvalidArgument)
	}

	setClauses := []string{"updated_at = NOW()"}
	args := []any{p.ID}
	argIdx := 2

	for _, field := range fields {
		switch field {
		case "name":
			setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
			args = append(args, p.Name)
			argIdx++
		case "description":
			setClauses = append(setClauses, fmt.Sprintf("description = $%d", argIdx))
			args = append(args, nullableString(p.Description))
			argIdx++
		case "data":
			dataJSON, err := json.Marshal(p.Data)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal data: %w", err)
			}
			setClauses = append(setClauses, fmt.Sprintf("data = $%d", argIdx))
			args = append(args, dataJSON)
			argIdx++
		case "excluded_from_totals":
			setClauses = append(setClauses, fmt.Sprintf("excluded_from_totals = $%d", argIdx))
			args = append(args, p.ExcludedFromTotals)
			argIdx++
		}
	}

	query := fmt.Sprintf(`
		UPDATE portfolios
		SET %s
		WHERE id = $1
		RETURNING id, user_id, name, description, data, excluded_from_totals, budget_amount, budget_currency_asset_id, created_at, updated_at`,
		strings.Join(setClauses, ", "))

	var result entity.Portfolio
	var budget budgetColumns
	var description *string
	var dataJSON []byte

	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var excluded bool
		if err := tx.QueryRow(ctx, "SELECT excluded_from_totals FROM portfolios WHERE id = $1 FOR NO KEY UPDATE", p.ID).Scan(&excluded); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, query, args...).Scan(
			&result.ID,
			&result.UserID,
			&result.Name,
			&description,
			&dataJSON,
			&result.ExcludedFromTotals,
			&budget.amount,
			&budget.currencyID,
			&result.CreatedAt,
			&result.UpdatedAt,
		); err != nil {
			return err
		}
		if result.ExcludedFromTotals == excluded {
			return nil
		}
		_, err := tx.Exec(ctx, "UPDATE user_settings SET value = value #- ARRAY['portfolios', $3], updated_at = NOW() WHERE user_id = $1 AND key = $2",
			result.UserID, marks.SettingKey, result.ID)
		return err
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, p.ID)
		}
		return nil, fmt.Errorf("failed to update portfolio: %w", err)
	}

	result.Budget = budget.value()
	if description != nil {
		result.Description = *description
	}
	if err := json.Unmarshal(dataJSON, &result.Data); err != nil {
		return nil, fmt.Errorf("failed to unmarshal data: %w", err)
	}

	return &result, nil
}

// budgetColumns are the two of a budget as they are read; the database keeps both
// or neither.
type budgetColumns struct {
	amount     decimal.NullDecimal
	currencyID *string
}

func (b budgetColumns) value() *entity.Budget {
	if !b.amount.Valid || b.currencyID == nil {
		return nil
	}
	return &entity.Budget{Amount: b.amount.Decimal, CurrencyAssetID: *b.currencyID}
}

// SetPortfolioBudget writes the budget of a portfolio, nil to remove it, and
// returns when.
func (s *PortfolioStore) SetPortfolioBudget(ctx context.Context, id string, budget *entity.Budget) (time.Time, error) {
	var amount, currencyID *string
	if budget != nil {
		amount, currencyID = new(budget.Amount.String()), &budget.CurrencyAssetID
	}
	var at time.Time
	err := s.pool.QueryRow(ctx, `
		UPDATE portfolios SET budget_amount = $2::numeric, budget_currency_asset_id = $3, updated_at = NOW()
		WHERE id = $1 RETURNING updated_at`, id, amount, currencyID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, errNoPortfolio(id)
	}
	if err != nil {
		if cerr := constraintErrorf(err, "the budget cannot be set in this currency"); cerr != nil {
			return at, cerr
		}
		return at, fmt.Errorf("failed to set budget: %w", err)
	}
	return at, nil
}

func (s *PortfolioStore) DeletePortfolio(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: portfolio ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid portfolio ID format", store.ErrInvalidArgument)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	// The lock waits out writers already pointing an account, a holding or a
	// rule execution here, so the detach below sees them; later ones wait and
	// then fail the foreign key.
	err = tx.QueryRow(ctx, "SELECT id FROM portfolios WHERE id = $1 FOR UPDATE", id).Scan(new(string))
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("failed to lock portfolio: %w", err)
	}

	// Its accounts stay, outside any portfolio; the foreign key cannot do this
	// itself (see accounts_portfolios_account in schema.hcl).
	if _, err := tx.Exec(ctx, "UPDATE accounts SET portfolio_id = NULL WHERE portfolio_id = $1", id); err != nil {
		return fmt.Errorf("failed to detach accounts: %w", err)
	}
	// Same for holdings stamped with it (holdings_portfolios_holdings).
	if _, err := tx.Exec(ctx, "UPDATE holdings SET portfolio_id = NULL WHERE portfolio_id = $1", id); err != nil {
		return fmt.Errorf("failed to detach holdings: %w", err)
	}
	// And for executions that name it, which keep their history
	// (rule_executions_portfolios). Its rules still refuse the delete.
	if _, err := tx.Exec(ctx, "UPDATE rule_executions SET portfolio_id = NULL WHERE portfolio_id = $1", id); err != nil {
		return fmt.Errorf("failed to detach rule executions: %w", err)
	}

	result, err := tx.Exec(ctx, "DELETE FROM portfolios WHERE id = $1", id)
	if err != nil {
		if cerr := constraintErrorf(err, "cannot delete portfolio due to existing dependencies"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to delete portfolio: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: portfolio with ID %s", store.ErrNotFound, id)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *PortfolioStore) ListPortfolios(ctx context.Context, opts portfolio.ListPortfoliosOpts) ([]*entity.Portfolio, string, error) {
	limit := pageLimit(opts.PageSize)

	args := []any{}
	argIdx := 1
	whereClauses := []string{}
	accessColumns := "'', NULL::timestamptz, ''"

	if opts.UserID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("user_id = $%d", argIdx))
		args = append(args, opts.UserID)
		argIdx++
	}
	if opts.SharedWith != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("id IN (SELECT portfolio_id FROM portfolio_access WHERE user_id = $%d)", argIdx))
		const access = "(SELECT %s FROM portfolio_access WHERE portfolio_id = portfolios.id AND user_id = $%d)"
		accessColumns = fmt.Sprintf(access, "level", argIdx) + ", " + fmt.Sprintf(access, "accepted_at", argIdx) +
			", (SELECT u.name FROM users u WHERE u.id = portfolios.user_id)"
		args = append(args, opts.SharedWith)
		argIdx++
	}

	if opts.PageToken != "" {
		after, err := parseIDPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("id > $%d", argIdx))
		args = append(args, after)
		argIdx++
	}

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT id, user_id, name, description, data, excluded_from_totals, budget_amount, budget_currency_asset_id, %s, created_at, updated_at
		FROM portfolios
		%s
		ORDER BY id
		LIMIT $%d`,
		accessColumns, whereClause, argIdx)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list portfolios: %w", err)
	}
	defer rows.Close()

	portfolios := make([]*entity.Portfolio, 0, limit)
	for rows.Next() {
		var p entity.Portfolio
		var budget budgetColumns
		var description *string
		var dataJSON []byte

		var accessSince *time.Time
		if err := rows.Scan(
			&p.ID,
			&p.UserID,
			&p.Name,
			&description,
			&dataJSON,
			&p.ExcludedFromTotals,
			&budget.amount,
			&budget.currencyID,
			&p.Access,
			&accessSince,
			&p.OwnerName,
			&p.CreatedAt,
			&p.UpdatedAt,
		); err != nil {
			return nil, "", fmt.Errorf("failed to scan portfolio: %w", err)
		}
		if accessSince != nil {
			p.AccessSince = *accessSince
		}
		p.Budget = budget.value()

		if description != nil {
			p.Description = *description
		}
		if err := json.Unmarshal(dataJSON, &p.Data); err != nil {
			return nil, "", fmt.Errorf("failed to unmarshal data: %w", err)
		}

		portfolios = append(portfolios, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate portfolios: %w", err)
	}

	var nextPageToken string
	if len(portfolios) > limit {
		lastItem := portfolios[limit-1]
		portfolios = portfolios[:limit]
		nextPageToken = idPageToken(lastItem.ID)
	}

	return portfolios, nextPageToken, nil
}

// --- Account methods ---

const accountColumns = "id, user_id, name, description, type, data, capabilities, system_scopes, portfolio_id, created_at, updated_at, disabled_at"

// encDataKey marks the first encrypted layout of accounts.data, the whole map
// sealed as one blob: {"enc": "v1:..."} (ADR-005). Still read, no longer written.
const encDataKey = "enc"

// sealedDataKey holds the secrets of the second layout: the open keys sit
// beside it in plain jsonb, {"provider": "tinvest", ..., "sealed": "v1:..."}.
// The "v1:" inside is the cipher envelope's version, not the layout's — the
// layout is told by which key carries the ciphertext.
//
// It is written even when there are no secrets, so the layout a row is in is
// one SQL predicate away (`data ? 'sealed'`) rather than a decryption.
const sealedDataKey = "sealed"

// openDataKeys are the accounts.data keys stored in the open once a master key
// is configured. Everything else is sealed.
//
// An allowlist, not the name-based isSecretKey the API masks with: for display a
// misclassified key costs a visible value, for storage it costs a credential in
// every database dump. A new provider's "passphrase" or "mnemonic" lands sealed
// without anyone remembering to add it here.
//
// They are open so that SQL can see what an account IS — which provider, which
// address, which broker account — and a unique index can hold what discovery
// otherwise holds only in memory (personal-gskb). The price is that a dump shows
// every address and account number an owner has (ADR-005, second layout).
var openDataKeys = map[string]bool{
	providerDataKey:             true,
	"address":                   true,
	"addresses":                 true,
	"chain":                     true,
	entity.BrokerAccountDataKey: true,
	"root_ca":                   true,
	"tier":                      true,
	"period":                    true,
	"pro":                       true,
	"external_id":               true,
}

// uniqueViolation is the SQLSTATE of a unique index refusing a row.
const uniqueViolation = "23505"

// providerDataKey names the provider slug in accounts.data — one of the two
// identity keys the broker index reads, so the SQL below and the allowlist
// have to agree on it.
const providerDataKey = "provider"

// accountBrokerIdentityIndex is the unique index holding one account per
// (owner, provider, broker account) — schema.hcl, personal-gskb.
const accountBrokerIdentityIndex = "account_broker_identity"

// brokerAccountTaken turns a violation of accountBrokerIdentityIndex into
// store.ErrAlreadyExists naming the account that already holds the broker
// account, so the caller can use it instead of guessing. Any other error comes
// back nil.
//
// a is the row that was refused. The owner is read from the STORED row whenever
// there is one: on an update the struct comes from the request, and a user_id
// in it is whatever the caller typed — trusting it would let anyone ask whether
// another person holds broker account X, and get that person's account id back.
// Only a create, whose row does not exist yet, falls back to a.UserID, which the
// handler sets from the caller's identity.
func (s *PortfolioStore) brokerAccountTaken(ctx context.Context, err error, a *entity.Account) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != uniqueViolation || pgErr.ConstraintName != accountBrokerIdentityIndex {
		return nil
	}
	provider, brokerID := a.Data[providerDataKey], a.Data[entity.BrokerAccountDataKey]
	var holder string
	if lookupErr := s.pool.QueryRow(ctx, `
		SELECT h.id FROM accounts h
		WHERE h.user_id = COALESCE((SELECT user_id FROM accounts WHERE id = $2::uuid), NULLIF($1, '')::uuid)
		  AND h.id <> $2::uuid AND h.type = $3
		  AND h.data ->> $6 = $4 AND h.data ->> $7 = $5`,
		a.UserID, a.ID, accountTypeToString(entity.AccountTypeBroker), provider, brokerID,
		providerDataKey, entity.BrokerAccountDataKey).Scan(&holder); lookupErr != nil {
		// The violation is the fact; the name is a courtesy. Losing the
		// courtesy must not turn a duplicate into an internal error.
		return fmt.Errorf("%w: %s broker account %s already has an account", store.ErrAlreadyExists, provider, brokerID)
	}
	return fmt.Errorf("%w: %s broker account %s already belongs to account %s",
		store.ErrAlreadyExists, provider, brokerID, holder)
}

// marshalAccountData serializes the data map: open keys as they are, the rest
// sealed under sealedDataKey when encryption is enabled.
func (s *PortfolioStore) marshalAccountData(accountID string, data map[string]string) ([]byte, error) {
	// Refused in plaintext mode too: a row written now is read later by an
	// instance that may have a key, and it would try to open whatever a user
	// put under these names — failing the whole account row.
	for _, reserved := range []string{encDataKey, sealedDataKey} {
		if _, ok := data[reserved]; ok {
			return nil, fmt.Errorf("%w: data key %q is reserved by the storage format", store.ErrInvalidArgument, reserved)
		}
	}
	if s.encryptor == nil {
		plain, err := json.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal data: %w", err)
		}
		return plain, nil
	}

	open := make(map[string]string, len(data)+1)
	secrets := make(map[string]string, len(data))
	for k, v := range data {
		if openDataKeys[k] {
			open[k] = v
		} else {
			secrets[k] = v
		}
	}
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal data: %w", err)
	}
	sealed, err := s.encryptor.Encrypt(accountID, plain)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt data: %w", err)
	}
	open[sealedDataKey] = sealed
	return json.Marshal(open)
}

// unmarshalAccountData reads a stored data value in any of its three layouts:
// open keys beside a sealed secrets map, the whole map sealed under "enc", or
// legacy plaintext from before encryption.
func (s *PortfolioStore) unmarshalAccountData(accountID string, raw []byte) (map[string]string, error) {
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, readFailure(entity.ReadFailureCorrupt, fmt.Errorf("failed to unmarshal data: %w", err))
	}
	// The envelope check is what keeps this from claiming a legacy plaintext
	// row whose owner once stored their own value under "sealed": read as
	// ciphertext, that row would fail whole. As plaintext it stays readable,
	// and the rewrap pass names it as stuck on the reserved key.
	if sealed, ok := m[sealedDataKey]; ok && storecrypto.IsEnvelope(sealed) {
		return s.openSealedData(accountID, m, sealed)
	}
	sealed, ok := m[encDataKey]
	if !ok || len(m) != 1 {
		return m, nil // legacy plaintext row
	}
	if s.encryptor == nil {
		return nil, readFailure(entity.ReadFailureNoKey, fmt.Errorf("account %s data is encrypted but no master key is configured", accountID))
	}
	plain, err := s.encryptor.Decrypt(accountID, sealed)
	if err != nil {
		return nil, readFailure(entity.ReadFailureUndecryptable, fmt.Errorf("failed to decrypt data for account %s: %w", accountID, err))
	}
	var data map[string]string
	if err := json.Unmarshal(plain, &data); err != nil {
		return nil, readFailure(entity.ReadFailureCorrupt, fmt.Errorf("failed to unmarshal decrypted data: %w", err))
	}
	return data, nil
}

// openSealedData merges the open keys of a second-layout row with its sealed
// secrets.
func (s *PortfolioStore) openSealedData(accountID string, stored map[string]string, sealed string) (map[string]string, error) {
	if s.encryptor == nil {
		return nil, readFailure(entity.ReadFailureNoKey, fmt.Errorf("account %s data is encrypted but no master key is configured", accountID))
	}
	plain, err := s.encryptor.Decrypt(accountID, sealed)
	if err != nil {
		return nil, readFailure(entity.ReadFailureUndecryptable, fmt.Errorf("failed to decrypt data for account %s: %w", accountID, err))
	}
	var secrets map[string]string
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return nil, readFailure(entity.ReadFailureCorrupt, fmt.Errorf("failed to unmarshal decrypted data: %w", err))
	}

	data := make(map[string]string, len(stored)-1+len(secrets))
	for k, v := range stored {
		if k != sealedDataKey {
			data[k] = v
		}
	}
	for k, v := range secrets {
		// The writer puts a key on one side only, so a key on both was put
		// there by hand. Neither copy can be preferred without guessing which
		// one the account is meant to use — for base_url that is where the
		// credential gets sent.
		if _, dup := data[k]; dup {
			return nil, readFailure(entity.ReadFailureKeyConflict, fmt.Errorf("account %s data carries %q both open and sealed", accountID, k))
		}
		data[k] = v
	}
	return data, nil
}

// RewrapResult reports what a rewrap pass did.
type RewrapResult struct {
	// Scanned is every account row read.
	Scanned int
	// Rewritten is the rows re-sealed under the current key. After a successful
	// pass this equals Scanned: every row is re-sealed, including the ones whose
	// data is empty. An earlier version skipped those as "nothing to seal" and
	// left them sealed under the RETIRED key while reporting success — the dev
	// stand's gate.io account, an encrypted empty map, was unreadable the moment
	// the previous key was dropped. Emptiness of the plaintext says nothing
	// about which key the ciphertext is under.
	Rewritten int
	// Overtaken is the rows someone else wrote between the pass reading them and
	// writing them back. The pass leaves those alone: writing its copy would
	// revert a change it never saw — a rotated broker token (personal-9m3i)
	// silently swapped back for the old one. Whoever wrote them wrote with the
	// current key and layout, so Rewritten + Overtaken == Scanned is success;
	// anything short of it is in Stuck.
	Overtaken int
	// Stuck names the rows the pass could open but not write back, with why: a
	// key the storage format now reserves, or a second account for a broker
	// account another row already holds (a duplicate from before the unique
	// index). One such row used to end the pass for the whole table, on every
	// boot; now the others converge and these are left for a person, by id.
	Stuck []string
}

// CountAccountsNotInCurrentLayout reports how many accounts.data rows are not
// yet in the open-plus-sealed layout: rows sealed whole under "enc", and legacy
// plaintext. Zero once the rewrap pass has converged the table.
//
// One SQL predicate, without opening a single row — the reason the sealed key
// is written even when there is nothing to seal. It asks what the reader asks:
// a "sealed" holding something other than an envelope is a legacy row whose
// owner used the name, with its secrets still in the open, and must not count
// as converged.
func (s *PortfolioStore) CountAccountsNotInCurrentLayout(ctx context.Context) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM accounts WHERE NOT (data ? $1 AND starts_with(data ->> $1, $2))`,
		sealedDataKey, storecrypto.EnvelopePrefix).Scan(&n); err != nil {
		return 0, fmt.Errorf("failed to count accounts by data layout: %w", err)
	}
	return n, nil
}

// VerifyAccountDataReadable reads every accounts.data row and reports the first
// one it cannot open, without writing anything.
//
// Run with a current-key-only encryptor, it answers the question a rewrap's
// counters cannot: is every row now readable WITHOUT the stale keys, so they
// can be dropped from the configuration? That question needs its own pass
// because a rewrap can report success and still leave a row behind — an earlier
// version skipped rows with empty data as "nothing to seal", and the dev
// stand's gate.io account, an encrypted empty map, stayed under the retired key.
func (s *PortfolioStore) VerifyAccountDataReadable(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, data FROM accounts ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("failed to list accounts for verification: %w", err)
	}
	defer rows.Close()

	var checked int
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return checked, fmt.Errorf("failed to scan account for verification: %w", err)
		}
		if _, err := s.unmarshalAccountData(id, raw); err != nil {
			return checked, fmt.Errorf("account %s is not readable: %w", id, err)
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		return checked, fmt.Errorf("failed to read accounts for verification: %w", err)
	}
	return checked, nil
}

// RewrapAccountData re-encrypts every accounts.data row under the CURRENT master
// key, reading each one through whatever configured key still opens it.
//
// This is what makes a master key rotation survivable. The encryptor writes with
// the first key and reads with any of them, so a rotation leaves the instance
// working but half its rows sealed under a key the operator intends to retire;
// this pass finishes the job. It also converges the legacy plaintext rows
// ADR-005 left readable, which until now were only re-sealed if something
// happened to update them.
//
// Idempotent by construction: re-sealing a row already under the current key
// just gives it a fresh nonce, so the pass can be repeated or interrupted.
//
// The same pass converges the LAYOUT: a row sealed whole under "enc" is written
// back with its identity in the open (personal-gskb).
//
// Each write is conditional on the row still holding what the pass read, so an
// account updated meanwhile keeps its update (see RewrapResult.Overtaken).
//
// Refuses to run in plaintext mode: without an encryptor there is nothing to
// rewrap to, and silently doing nothing would look like success.
func (s *PortfolioStore) RewrapAccountData(ctx context.Context) (RewrapResult, error) {
	var res RewrapResult
	if s.encryptor == nil {
		return res, fmt.Errorf("%w: rewrap needs a master key; the store is in plaintext mode", store.ErrInvalidArgument)
	}

	rows, err := s.pool.Query(ctx, `SELECT id, data FROM accounts ORDER BY id`)
	if err != nil {
		return res, fmt.Errorf("failed to list accounts for rewrap: %w", err)
	}

	type pending struct {
		id   string
		raw  []byte
		data map[string]string
	}
	var todo []pending

	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return res, fmt.Errorf("failed to scan account for rewrap: %w", err)
		}
		res.Scanned++

		data, err := s.unmarshalAccountData(id, raw)
		if err != nil {
			// Stop rather than skip. A row no configured key can open is the
			// one thing an operator has to know about before the old key is
			// discarded, and a pass that reports success having silently left
			// it behind is worse than no pass at all.
			rows.Close()
			return res, fmt.Errorf("account %s cannot be read with the configured keys: %w", id, err)
		}
		todo = append(todo, pending{id: id, raw: raw, data: data})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, fmt.Errorf("failed to read accounts for rewrap: %w", err)
	}
	rows.Close()

	if s.rewrapRead != nil {
		s.rewrapRead()
	}
	for _, p := range todo {
		sealed, err := s.marshalAccountData(p.id, p.data)
		if errors.Is(err, store.ErrInvalidArgument) {
			res.Stuck = append(res.Stuck, fmt.Sprintf("%s: %v", p.id, err))
			continue
		}
		if err != nil {
			return res, fmt.Errorf("failed to seal account %s: %w", p.id, err)
		}
		tag, err := s.pool.Exec(ctx,
			`UPDATE accounts SET data = $2 WHERE id = $1 AND data = $3::jsonb`, p.id, sealed, p.raw)
		if taken := s.brokerAccountTaken(ctx, err, &entity.Account{ID: p.id, Data: p.data}); taken != nil {
			res.Stuck = append(res.Stuck, fmt.Sprintf("%s: %v", p.id, taken))
			continue
		}
		if err != nil {
			return res, fmt.Errorf("failed to write account %s: %w", p.id, err)
		}
		if tag.RowsAffected() == 0 {
			res.Overtaken++
			continue
		}
		res.Rewritten++
	}

	return res, nil
}

// accountReadError tags a failure to read stored account data with its class.
// The class is what a list may log: the error text can quote decrypted bytes.
type accountReadError struct {
	failure entity.AccountReadFailure
	err     error
}

func (e *accountReadError) Error() string { return e.err.Error() }
func (e *accountReadError) Unwrap() error { return e.err }

func readFailure(f entity.AccountReadFailure, err error) error {
	return &accountReadError{failure: f, err: err}
}

// unreadableAccountError is a row whose open columns scanned but whose data or
// capabilities did not. A read by id returns it as an error; a list leaves the
// row out (skipAndLogUnreadable), because one bad row failing a query over every
// user's accounts stops the sweep and the price registry for all of them.
type unreadableAccountError struct {
	account entity.UnreadableAccount
	err     error
}

func (e *unreadableAccountError) Error() string { return e.err.Error() }
func (e *unreadableAccountError) Unwrap() []error {
	return []error{store.ErrUnreadable, e.err}
}

// UnreadableAccount names the row for store.UnreadableAccountOf.
func (e *unreadableAccountError) UnreadableAccount() *entity.UnreadableAccount {
	a := e.account
	return &a
}

// skipAndLogUnreadable reports whether a list should leave out the row
// scanAccount failed with, and if so logs it by id and class only.
func (s *PortfolioStore) skipAndLogUnreadable(err error) bool {
	var u *unreadableAccountError
	if !errors.As(err, &u) {
		return false
	}
	s.log.Warn("account left out of a list: its stored data cannot be read",
		slog.String("account_id", u.account.ID), slog.String("failure", string(u.account.Failure)))
	return true
}

// scanAccount reads one account row in accountColumns order. A row that scans
// but whose data or capabilities cannot be read fails with
// *unreadableAccountError.
func (s *PortfolioStore) scanAccount(row interface{ Scan(dest ...any) error }) (*entity.Account, error) {
	var a entity.Account
	var description *string
	var typeStr string
	var dataJSON, capabilitiesJSON, systemScopesJSON []byte
	var portfolioID *string

	err := row.Scan(
		&a.ID,
		&a.UserID,
		&a.Name,
		&description,
		&typeStr,
		&dataJSON,
		&capabilitiesJSON,
		&systemScopesJSON,
		&portfolioID,
		&a.CreatedAt,
		&a.UpdatedAt,
		&a.DisabledAt,
	)
	if err != nil {
		return nil, err
	}

	if description != nil {
		a.Description = *description
	}
	if portfolioID != nil {
		a.PortfolioID = *portfolioID
	}
	a.Type = stringToAccountType(typeStr)
	unreadable := func(err error) error {
		// Every read failure is tagged; corrupt only guards a future untagged
		// one from reaching the log as an empty class.
		failure := entity.ReadFailureCorrupt
		var re *accountReadError
		if errors.As(err, &re) {
			failure = re.failure
		}
		return &unreadableAccountError{
			account: entity.UnreadableAccount{ID: a.ID, UserID: a.UserID, Name: a.Name, Type: a.Type, PortfolioID: a.PortfolioID, Failure: failure},
			err:     err,
		}
	}
	if a.Data, err = s.unmarshalAccountData(a.ID, dataJSON); err != nil {
		return nil, unreadable(err)
	}
	if err := json.Unmarshal(capabilitiesJSON, &a.Capabilities); err != nil {
		return nil, unreadable(readFailure(entity.ReadFailureCorrupt, fmt.Errorf("failed to unmarshal capabilities: %w", err)))
	}
	if err := json.Unmarshal(systemScopesJSON, &a.SystemScopes); err != nil {
		return nil, unreadable(readFailure(entity.ReadFailureCorrupt, fmt.Errorf("failed to unmarshal system_scopes: %w", err)))
	}

	return &a, nil
}

// marshalCapabilities encodes a capability list as a JSON array, mapping nil to [].
func marshalCapabilities(caps []entity.AccountCapability) ([]byte, error) {
	if caps == nil {
		caps = []entity.AccountCapability{}
	}
	return json.Marshal(caps)
}

func (s *PortfolioStore) CreateAccount(ctx context.Context, a *entity.Account) (*entity.Account, error) {
	if a == nil {
		return nil, fmt.Errorf("%w: account is required", store.ErrInvalidArgument)
	}
	if a.Name == "" {
		return nil, fmt.Errorf("%w: account name is required", store.ErrInvalidArgument)
	}
	if a.UserID == "" {
		return nil, fmt.Errorf("%w: user_id is required", store.ErrInvalidArgument)
	}
	if a.Type == entity.AccountTypeUnspecified {
		return nil, fmt.Errorf("%w: account type is required", store.ErrInvalidArgument)
	}
	if err := a.ValidateCapabilities(); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	a.ID = id.String()

	dataJSON, err := s.marshalAccountData(a.ID, a.Data)
	if err != nil {
		return nil, err
	}
	capabilitiesJSON, err := marshalCapabilities(a.Capabilities)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal capabilities: %w", err)
	}
	systemScopesJSON, err := marshalCapabilities(a.SystemScopes)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal system_scopes: %w", err)
	}

	// On an instance with one user that user is its operator, whatever their role:
	// recorded here, while there is nobody else to choose, and never replaced by
	// a later account. See UnattendedOperator.
	query := `
		WITH sole_user AS (
			INSERT INTO unattended_operator (user_id, chosen_at)
			SELECT $2::uuid, NOW()
			WHERE NOT EXISTS (SELECT 1 FROM users WHERE id <> $2::uuid)
			ON CONFLICT DO NOTHING
		)
		INSERT INTO accounts (id, user_id, name, description, type, data, capabilities, system_scopes, portfolio_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), NOW())
		RETURNING created_at, updated_at`

	err = s.pool.QueryRow(ctx, query,
		a.ID,
		a.UserID,
		a.Name,
		nullableString(a.Description),
		accountTypeToString(a.Type),
		dataJSON,
		capabilitiesJSON,
		systemScopesJSON,
		nullableString(a.PortfolioID),
	).Scan(&a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		if taken := s.brokerAccountTaken(ctx, err, a); taken != nil {
			return nil, taken
		}
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create account: %w", err)
	}

	return a, nil
}

func (s *PortfolioStore) GetAccount(ctx context.Context, id string) (*entity.Account, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: account ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM accounts
		WHERE id = $1`, accountColumns)

	a, err := s.scanAccount(s.pool.QueryRow(ctx, query, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: account with ID %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("failed to get account: %w", err)
	}

	return a, nil
}

// UpdateAccount writes the masked fields of the account. A move to another
// portfolio carries the holdings stamped with the portfolio it leaves, in the
// same transaction as the row.
//
// Sync and import stamp the account's portfolio on every holding they write,
// and valuation reads COALESCE(h.portfolio_id, a.portfolio_id), so a stamped
// holding does not follow its account by itself: left behind, one account's
// money is counted in two portfolios. A holding stamped with any other
// portfolio was put there by its owner and stays; an unstamped one already
// follows the account. Both writes land or neither does — a half move is the
// same split. A racing sync or import: see HoldingWriter.LockAccountPortfolio.
func (s *PortfolioStore) UpdateAccount(ctx context.Context, a *entity.Account, fields []string) (*entity.Account, error) {
	if a == nil || a.ID == "" {
		return nil, fmt.Errorf("%w: account with ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(a.ID) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}

	// Capability invariants span type, capabilities, and system_scopes; on a
	// partial update they must hold for the merged state, not just the patch.
	if slices.ContainsFunc(fields, func(f string) bool {
		return f == "type" || f == "capabilities" || f == "system_scopes"
	}) {
		merged, err := s.GetAccount(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, field := range fields {
			switch field {
			case "type":
				merged.Type = a.Type
			case "capabilities":
				merged.Capabilities = a.Capabilities
			case "system_scopes":
				merged.SystemScopes = a.SystemScopes
			}
		}
		if err := merged.ValidateCapabilities(); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
		}
	}

	setClauses := []string{"updated_at = NOW()"}
	args := []any{a.ID}
	argIdx := 2

	for _, field := range fields {
		switch field {
		case "name":
			setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
			args = append(args, a.Name)
			argIdx++
		case "description":
			setClauses = append(setClauses, fmt.Sprintf("description = $%d", argIdx))
			args = append(args, nullableString(a.Description))
			argIdx++
		case "type":
			setClauses = append(setClauses, fmt.Sprintf("type = $%d", argIdx))
			args = append(args, accountTypeToString(a.Type))
			argIdx++
		case "data":
			if a.Data == nil {
				continue // Not provided — preserve existing credentials
			}
			dataJSON, err := s.marshalAccountData(a.ID, a.Data)
			if err != nil {
				return nil, err
			}
			setClauses = append(setClauses, fmt.Sprintf("data = $%d", argIdx))
			args = append(args, dataJSON)
			argIdx++
		case "capabilities":
			capabilitiesJSON, err := marshalCapabilities(a.Capabilities)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal capabilities: %w", err)
			}
			setClauses = append(setClauses, fmt.Sprintf("capabilities = $%d", argIdx))
			args = append(args, capabilitiesJSON)
			argIdx++
		case "system_scopes":
			systemScopesJSON, err := marshalCapabilities(a.SystemScopes)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal system_scopes: %w", err)
			}
			setClauses = append(setClauses, fmt.Sprintf("system_scopes = $%d", argIdx))
			args = append(args, systemScopesJSON)
			argIdx++
		case "portfolio_id":
			setClauses = append(setClauses, fmt.Sprintf("portfolio_id = $%d", argIdx))
			args = append(args, nullableString(a.PortfolioID))
			argIdx++
		case "disabled":
			// Only whether DisabledAt is set is read; the time is the server's.
			// COALESCE keeps the first stand-down when one is repeated, so
			// "disabled since" does not move every time somebody saves.
			if a.Disabled() {
				setClauses = append(setClauses, "disabled_at = COALESCE(disabled_at, NOW())")
			} else {
				setClauses = append(setClauses, "disabled_at = NULL")
			}
		}
	}

	query := fmt.Sprintf(`
		UPDATE accounts
		SET %s
		WHERE id = $1`,
		strings.Join(setClauses, ", "))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	if slices.Contains(fields, "portfolio_id") {
		if err := lockAccountOwner(ctx, tx, a.ID); err != nil {
			return nil, err
		}
	}

	// Read under the row lock: a concurrent move must not change the portfolio
	// being left between this read and the holdings selected by it. NO KEY:
	// no stronger than the UPDATE below takes; see HoldingWriter.LockAccountPortfolio.
	var left *string
	if slices.Contains(fields, "portfolio_id") {
		err := tx.QueryRow(ctx, "SELECT portfolio_id FROM accounts WHERE id = $1 FOR NO KEY UPDATE", a.ID).Scan(&left)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: account with ID %s", store.ErrNotFound, a.ID)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read account portfolio: %w", err)
		}
	}

	result, err := tx.Exec(ctx, query, args...)
	if err != nil {
		// The lookup naming the holder goes through the pool: give the
		// aborted transaction's connection back first, or a pool of N under N
		// such refusals waits on itself.
		_ = tx.Rollback(ctx)
		if taken := s.brokerAccountTaken(ctx, err, a); taken != nil {
			return nil, taken
		}
		return nil, fmt.Errorf("failed to update account: %w", err)
	}

	if result.RowsAffected() == 0 {
		return nil, fmt.Errorf("%w: account with ID %s", store.ErrNotFound, a.ID)
	}

	if left != nil && *left != a.PortfolioID {
		if _, err := tx.Exec(ctx, `
			UPDATE holdings
			SET portfolio_id = $2, updated_at = NOW()
			WHERE account_id = $1 AND portfolio_id = $3`,
			a.ID, nullableString(a.PortfolioID), *left); err != nil {
			return nil, fmt.Errorf("failed to move holdings with the account: %w", err)
		}
	}
	if slices.Contains(fields, "portfolio_id") {
		if err := refuseSplitAccount(ctx, tx, a.ID); err != nil {
			return nil, err
		}
	}
	if s.moveWritten != nil {
		s.moveWritten()
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	return s.GetAccount(ctx, a.ID)
}

func (s *PortfolioStore) DeleteAccount(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: account ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}

	result, err := s.pool.Exec(ctx, "DELETE FROM accounts WHERE id = $1", id)
	if err != nil {
		if cerr := constraintErrorf(err, "cannot delete account due to existing dependencies"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to delete account: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: account with ID %s", store.ErrNotFound, id)
	}

	return nil
}

// DeleteAccountWithHoldings removes the account together with its holdings, in
// one transaction — a half-deleted account whose positions outlived it would
// leave orphaned value in every total.
//
// Ledger events are deliberately not touched: they are the record of what
// happened, not a snapshot that can be rebuilt. An account still carrying them
// hits the foreign key and the whole thing rolls back, which is the intended
// answer rather than a bug.
func (s *PortfolioStore) DeleteAccountWithHoldings(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: account ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	// The account row before its holdings, the order a sync or import write
	// takes them (HoldingWriter.LockAccountPortfolio); the reverse deadlocks
	// with a sync that updates a holding this delete has already locked.
	if _, err := tx.Exec(ctx, "SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE", id); err != nil {
		return fmt.Errorf("lock account: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM holdings WHERE account_id = $1", id); err != nil {
		return fmt.Errorf("delete holdings: %w", err)
	}

	result, err := tx.Exec(ctx, "DELETE FROM accounts WHERE id = $1", id)
	if err != nil {
		if cerr := constraintErrorf(err, "cannot delete account due to existing dependencies"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to delete account: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: account with ID %s", store.ErrNotFound, id)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *PortfolioStore) ListAccounts(ctx context.Context, opts portfolio.ListAccountsOpts) ([]*entity.Account, string, error) {
	limit := pageLimit(opts.PageSize)

	args := []any{}
	argIdx := 1
	whereClauses := []string{}

	if opts.UserID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("user_id = $%d", argIdx))
		args = append(args, opts.UserID)
		argIdx++
	}

	if opts.PortfolioID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("portfolio_id = $%d", argIdx))
		args = append(args, opts.PortfolioID)
		argIdx++
	}

	if opts.Type != entity.AccountTypeUnspecified {
		whereClauses = append(whereClauses, fmt.Sprintf("type = $%d", argIdx))
		args = append(args, accountTypeToString(opts.Type))
		argIdx++
	}

	if opts.PageToken != "" {
		after, err := parseIDPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("id > $%d", argIdx))
		args = append(args, after)
	}

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	// No SQL LIMIT: a row left out must not cost the page a slot, or a page of
	// them comes back empty and the callers' "empty page ends it" guard stops
	// the walk early.
	// shortcut: reads the rest of the filter after the page fills; refetch by
	// keyset instead if one owner's account count grows large (personal-f762).
	query := fmt.Sprintf(`
		SELECT %s
		FROM accounts
		%s
		ORDER BY id`,
		accountColumns, whereClause)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list accounts: %w", err)
	}
	defer rows.Close()

	// One readable row past the page says whether there is a next one.
	accounts := make([]*entity.Account, 0, limit)
	for len(accounts) <= limit && rows.Next() {
		a, err := s.scanAccount(rows)
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to scan account: %w", err)
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate accounts: %w", err)
	}

	var nextPageToken string
	if len(accounts) > limit {
		lastItem := accounts[limit-1]
		accounts = accounts[:limit]
		nextPageToken = idPageToken(lastItem.ID)
	}

	return accounts, nextPageToken, nil
}

// sweepableAccounts is the FROM and WHERE the sweep's selection and its count
// both run. They are one set described twice, and describing it twice is how
// the two can disagree — so the description has one home. The columns and the
// ordering stay with each query, because those differ on purpose.
//
// Placeholders: $1, $2 the always-sweepable types, $3 the broker type, $4 the
// staleness cutoff, $5 now.
//
// WHICH ACCOUNTS BELONG HERE. Wallet and exchange always: a provider can read
// them whole from an address or a key. Manual never: those positions come from
// a human and no provider can refresh them. Broker only once it holds
// positions, and that qualifier is the whole of personal-c1nz.
//
// A broker credential is not one account, it is the key to several: the account
// that carries the token has no positions of its own and fans out to the
// accounts it discovers (see syncBrokerAccounts). Admitting it here would give
// it a permanent seat — it writes no holdings, so it stays NULL-fresh, sorts
// first every hour, and never complains, which is the one shape deferral does
// not catch. That is personal-2sfn's starvation with the failure removed.
//
// So the line drawn is between refreshing and discovering. The sweep refreshes
// positions it can already see; discovering an account at a broker creates rows
// and spends a credential, and stays a deliberate act — the sync button, which
// this same change puts on broker accounts. `h.synced_at IS NOT NULL` is how
// that reads in SQL, because accounts.data is sealed as a whole (ADR-005) and
// no query can ask whether broker_account_id is set.
//
// A disabled account never, whatever its type: its owner stood it down, and
// a sweep that went on syncing it would make the flag mean nothing.
const sweepableAccounts = `
		FROM accounts a
		LEFT JOIN (
			SELECT account_id, max(updated_at) AS synced_at
			FROM holdings
			GROUP BY account_id
		) h ON h.account_id = a.id
		LEFT JOIN account_sync_attempts s ON s.account_id = a.id
		WHERE (a.type IN ($1, $2) OR (a.type = $3 AND h.synced_at IS NOT NULL))
		  AND a.disabled_at IS NULL
		  AND (GREATEST(h.synced_at, a.answered_at) IS NULL OR GREATEST(h.synced_at, a.answered_at) < $4)
		  AND (s.next_attempt_at IS NULL OR s.next_attempt_at <= $5)`

// sweepableTypes are the type arguments sweepableAccounts expects, in order.
func sweepableTypes() (wallet, exchange, broker string) {
	return accountTypeToString(entity.AccountTypeWallet),
		accountTypeToString(entity.AccountTypeExchange),
		accountTypeToString(entity.AccountTypeBroker)
}

// ListStaleSyncTargets returns syncable accounts whose balances are older than
// `olderThan`, the ones least recently confirmed first, capped at `limit`.
//
// Freshness is read off the account's own rows rather than a column on the
// account: `holdings.updated_at` is written by the sync that produced them, so
// it cannot claim a sync that did not land. An account with no holdings at all
// sorts first — never synced is the stalest state there is, not a fresh one.
//
// Freshness is the later of that and accounts.answered_at. An account that has
// never held anything has no holding to date it, so without answered_at its
// truthful "nothing here" left it NULL-fresh: due on every fire, ahead of
// everyone, and never stood down because it never complained.
//
// Which accounts are eligible at all is sweepableAccounts.
//
// An account standing down is skipped whatever its staleness. Staleness alone
// decided this for a year, and because a sync that writes nothing does not move
// holdings.updated_at, an account whose source answered but returned nothing
// stayed the stalest and was picked again every hour — four of them held both
// slots of every run for two days while every other wallet waited. Deferral is
// the pair to the ordering, not a replacement for it: an account with nothing
// owed still competes on staleness alone.
func (s *PortfolioStore) ListStaleSyncTargets(ctx context.Context, olderThan, now time.Time, limit int) ([]*entity.Account, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("%w: limit must be positive", store.ErrInvalidArgument)
	}

	// No SQL LIMIT, for the reason ListAccounts gives: here an unreadable row
	// never syncs, stays the stalest, and would hold a slot of every run.
	// shortcut: reads every due account; page by staleness instead if the due
	// set grows large (personal-f762).
	query := fmt.Sprintf(`
		SELECT %s%s
		ORDER BY GREATEST(h.synced_at, a.answered_at) ASC NULLS FIRST, a.id`, prefixedAccountColumns("a"), sweepableAccounts)

	wallet, exchange, broker := sweepableTypes()
	rows, err := s.pool.Query(ctx, query,
		wallet, exchange, broker,
		olderThan, now)
	if err != nil {
		return nil, fmt.Errorf("failed to list stale sync targets: %w", err)
	}
	defer rows.Close()

	accounts := make([]*entity.Account, 0, limit)
	for len(accounts) < limit && rows.Next() {
		a, err := s.scanAccount(rows)
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to scan stale sync target: %w", err)
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate stale sync targets: %w", err)
	}
	return accounts, nil
}

// maxChainErrorLen bounds the provider text kept per failing chain.
const maxChainErrorLen = 512

// truncateRunes cuts s to at most n runes, marking the cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// RecordChainFailures extends the run of every chain that failed whole in this
// sync and ends the runs of the chains that answered. A chain the sync did not
// ask about is in neither set and keeps its run: silence from a chain nobody
// asked is not an answer. One transaction: a reader must never see a chain
// cleared while its sibling's run is still being extended from the same sync.
func (s *PortfolioStore) RecordChainFailures(ctx context.Context, accountID string, failed map[string]string, answered []string, at time.Time) ([]*entity.ChainFailure, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin chain failure write: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cleared := make([]string, 0, len(answered))
	for _, chain := range answered {
		if _, stillFailing := failed[chain]; !stillFailing {
			cleared = append(cleared, chain)
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM account_chain_failures WHERE account_id = $1 AND chain = ANY($2::text[])`,
		accountID, cleared); err != nil {
		return nil, fmt.Errorf("failed to clear answering chains: %w", err)
	}

	const upsert = `
		INSERT INTO account_chain_failures (account_id, chain, failing_since, last_failed_at, failures, last_error)
		VALUES ($1, $2, $3::timestamptz, $3::timestamptz, 1, $4)
		ON CONFLICT (account_id, chain) DO UPDATE
		SET last_failed_at = EXCLUDED.last_failed_at,
		    failures       = account_chain_failures.failures + 1,
		    last_error     = EXCLUDED.last_error
		RETURNING failing_since, last_failed_at, failures`
	out := make([]*entity.ChainFailure, 0, len(failed))
	for _, chain := range slices.Sorted(maps.Keys(failed)) {
		// The message is the provider's text, kept for a person to read, not
		// a payload to store whole: a misbehaving endpoint can answer with a
		// page of HTML.
		msg := truncateRunes(failed[chain], maxChainErrorLen)
		f := &entity.ChainFailure{AccountID: accountID, Chain: chain, LastError: msg}
		if err := tx.QueryRow(ctx, upsert, accountID, chain, at, msg).
			Scan(&f.FailingSince, &f.LastFailedAt, &f.Failures); err != nil {
			return nil, fmt.Errorf("failed to record chain failure: %w", err)
		}
		out = append(out, f)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit chain failures: %w", err)
	}
	return out, nil
}

// ListChainFailures returns the account's chains on a run of failures.
func (s *PortfolioStore) ListChainFailures(ctx context.Context, accountID string) ([]*entity.ChainFailure, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT chain, failing_since, last_failed_at, failures, last_error
		FROM account_chain_failures
		WHERE account_id = $1
		ORDER BY failing_since, chain`, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to list chain failures: %w", err)
	}
	defer rows.Close()

	var out []*entity.ChainFailure
	for rows.Next() {
		f := &entity.ChainFailure{AccountID: accountID}
		if err := rows.Scan(&f.Chain, &f.FailingSince, &f.LastFailedAt, &f.Failures, &f.LastError); err != nil {
			return nil, fmt.Errorf("failed to scan chain failure: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate chain failures: %w", err)
	}
	return out, nil
}

// RecordSyncMiss counts a miss and stands the account down, doubling the wait
// per consecutive miss up to cap. It returns the new miss count and the moment
// the sweep may look at this account again.
//
// The arithmetic is in SQL so counting the miss and deciding the wait are one
// statement: read-then-write would let two sweeps racing on the same account
// each read the same count and both write the shorter wait. The POLICY is still
// the caller's — base and cap are passed in, and the sweep is where they are
// documented.
//
// The exponent is clamped before it is used: an account left broken for months
// would otherwise multiply an interval by 2^200 and overflow, turning a very
// long wait into an error.
func (s *PortfolioStore) RecordSyncMiss(ctx context.Context, accountID string, attemptedAt time.Time, base, cap time.Duration) (int, time.Time, error) {
	const query = `
		INSERT INTO account_sync_attempts (account_id, attempted_at, misses, next_attempt_at)
		VALUES ($1, $2::timestamptz, 1,
		        $2::timestamptz + LEAST(make_interval(secs => $3::float8), make_interval(secs => $4::float8)))
		ON CONFLICT (account_id) DO UPDATE
		SET attempted_at    = EXCLUDED.attempted_at,
		    misses          = account_sync_attempts.misses + 1,
		    next_attempt_at = EXCLUDED.attempted_at + LEAST(
		        make_interval(secs => $3::float8 * pow(2, LEAST(account_sync_attempts.misses, 20))),
		        make_interval(secs => $4::float8))
		RETURNING misses, next_attempt_at`

	var (
		misses int
		next   time.Time
	)
	err := s.pool.QueryRow(ctx, query, accountID, attemptedAt, base.Seconds(), cap.Seconds()).
		Scan(&misses, &next)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("failed to record sync miss: %w", err)
	}
	return misses, next, nil
}

// CountDueSyncTargets counts the accounts a sweep would take if it had no
// budget: stale past the cutoff and not standing down. An empty userID counts
// every owner's accounts.
//
// It exists because the run line used to report how many accounts it PICKED as
// though that were how many were due — "due 2" with twelve waiting reads like a
// quiet instance rather than a queue nobody is getting through. The number the
// sweep can act on and the number that need acting on are different facts.
//
// Counted by decoding each row rather than count(*): ListStaleSyncTargets
// skips a row it cannot read, and such a row never syncs, so a SQL count would
// report it as waiting on every run.
// shortcut: reads every due row, as ListStaleSyncTargets does; count in SQL
// once readability is a column a query can ask about (personal-f762).
func (s *PortfolioStore) CountDueSyncTargets(ctx context.Context, userID string, olderThan, now time.Time) (int, error) {
	query := `SELECT ` + prefixedAccountColumns("a") + sweepableAccounts

	wallet, exchange, broker := sweepableTypes()
	args := []any{wallet, exchange, broker, olderThan, now}
	if userID != "" {
		query += " AND a.user_id = $6"
		args = append(args, userID)
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to count due sync targets: %w", err)
	}
	defer rows.Close()

	var n int
	for rows.Next() {
		_, err := s.scanAccount(rows)
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("failed to scan due sync target: %w", err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to count due sync targets: %w", err)
	}
	return n, nil
}

// ListSyncDeferrals returns the accounts currently standing down, soonest first,
// with what the sweep knows about each. Restricted to one owner: a deferral is
// operational detail about somebody's credential, not catalogue.
func (s *PortfolioStore) ListSyncDeferrals(ctx context.Context, userID, accountID string) ([]*entity.SyncDeferral, error) {
	query := `
		SELECT a.id, a.name, h.synced_at, s.attempted_at, s.misses, s.next_attempt_at
		FROM account_sync_attempts s
		JOIN accounts a ON a.id = s.account_id
		LEFT JOIN (
			SELECT account_id, max(updated_at) AS synced_at
			FROM holdings
			GROUP BY account_id
		) h ON h.account_id = a.id
		WHERE a.user_id = $1
		  AND ($2::text = '' OR a.id::text = $2::text)
		ORDER BY s.next_attempt_at, a.id`

	rows, err := s.pool.Query(ctx, query, userID, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to list sync deferrals: %w", err)
	}
	defer rows.Close()

	var out []*entity.SyncDeferral
	for rows.Next() {
		var (
			d        entity.SyncDeferral
			syncedAt *time.Time
		)
		if err := rows.Scan(&d.AccountID, &d.AccountName, &syncedAt, &d.AttemptedAt, &d.Misses, &d.NextAttemptAt); err != nil {
			return nil, fmt.Errorf("failed to scan sync deferral: %w", err)
		}
		d.LastSyncedAt = syncedAt
		out = append(out, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read sync deferrals: %w", err)
	}
	return out, nil
}

// ListSweepDeferrals returns the accounts standing down at `now`, soonest first,
// capped at `limit`, with the exact total beside the capped list.
//
// Unscoped by owner, unlike ListSyncDeferrals, and that is the difference
// between the two: this one answers the sweep, which runs for everybody and has
// to say how big a queue it is holding back. The user-facing twin answers a
// person about their own accounts, and a deferral is operational detail about
// somebody's credential.
//
// `next_attempt_at > now` and not merely the row's existence: the table keeps a
// broken account's miss count after its wait expires, so that the backoff keeps
// doubling instead of restarting at an hour. Such a row is standing down no
// longer — it is due, and already counted as such.
//
// The total comes from the same statement as the sample, so the count cannot
// disagree with the list it summarises.
func (s *PortfolioStore) ListSweepDeferrals(ctx context.Context, now time.Time, limit int) ([]*entity.SyncDeferral, int, error) {
	if limit <= 0 {
		return nil, 0, fmt.Errorf("%w: limit must be positive", store.ErrInvalidArgument)
	}

	const query = `
		SELECT a.id, a.name, h.synced_at, s.misses, s.next_attempt_at, count(*) OVER () AS total
		FROM account_sync_attempts s
		JOIN accounts a ON a.id = s.account_id
		LEFT JOIN (
			SELECT account_id, max(updated_at) AS synced_at
			FROM holdings
			GROUP BY account_id
		) h ON h.account_id = a.id
		WHERE s.next_attempt_at > $1
		ORDER BY s.next_attempt_at, a.id
		LIMIT $2`

	rows, err := s.pool.Query(ctx, query, now, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list sweep deferrals: %w", err)
	}
	defer rows.Close()

	var (
		out   []*entity.SyncDeferral
		total int
	)
	for rows.Next() {
		var (
			d        entity.SyncDeferral
			syncedAt *time.Time
		)
		if err := rows.Scan(&d.AccountID, &d.AccountName, &syncedAt, &d.Misses, &d.NextAttemptAt, &total); err != nil {
			return nil, 0, fmt.Errorf("failed to scan sweep deferral: %w", err)
		}
		d.LastSyncedAt = syncedAt
		out = append(out, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("failed to read sweep deferrals: %w", err)
	}
	return out, total, nil
}

// ClearSyncDeferrals forgives the named accounts and reports how many owed
// anything. Scoped to the owner so one user cannot withdraw another's schedule.
func (s *PortfolioStore) ClearSyncDeferrals(ctx context.Context, userID string, accountIDs []string) (int, error) {
	if len(accountIDs) == 0 {
		return 0, fmt.Errorf("%w: name the accounts to forgive", store.ErrInvalidArgument)
	}

	const query = `
		DELETE FROM account_sync_attempts s
		USING accounts a
		WHERE a.id = s.account_id
		  AND a.user_id = $1
		  AND s.account_id = ANY($2::uuid[])`

	tag, err := s.pool.Exec(ctx, query, userID, accountIDs)
	if err != nil {
		return 0, fmt.Errorf("failed to clear sync deferrals: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// RecordSyncAnswer notes that the account's source answered at `at` and
// forgives whatever the account owes.
//
// The answer is stamped even when it was "nothing here": that is the only
// record of freshness an account with no holdings has, and without it the
// sweep would pick an empty account first on every fire.
//
// It runs on ANY successful sync, including one a person triggered by hand:
// backoff accrued while a credential was broken must not outlive the repair.
// That is the lesson of the price path's own reset — the corruption a fix stops
// producing is not the corruption it removes.
//
// Deleting the row rather than zeroing it keeps "nothing owed" as the absence
// of a record, so the selection query needs no special case for a healthy
// account and the table stays a list of accounts in trouble.
func (s *PortfolioStore) RecordSyncAnswer(ctx context.Context, accountID string, at time.Time) error {
	const query = `
		WITH forgiven AS (
			DELETE FROM account_sync_attempts WHERE account_id = $1
		)
		UPDATE accounts SET answered_at = GREATEST(answered_at, $2::timestamptz)
		WHERE id = $1`
	if _, err := s.pool.Exec(ctx, query, accountID, at); err != nil {
		return fmt.Errorf("failed to record sync answer: %w", err)
	}
	return nil
}

// ClaimAccountSync takes the account's sync lease for ttl, unless a live one is
// held. It returns the holder token, or "" when someone else holds the claim.
//
// One statement, so two callers cannot both see the lease free: the second
// waits on the row the first wrote and re-checks the condition against it. The
// expiry is the database's clock, the one every instance shares.
func (s *PortfolioStore) ClaimAccountSync(ctx context.Context, accountID string, ttl time.Duration) (string, error) {
	const query = `
		INSERT INTO account_sync_claims (account_id, token, claimed_until)
		VALUES ($1, $2, now() + make_interval(secs => $3::float8))
		ON CONFLICT (account_id) DO UPDATE
		SET token = EXCLUDED.token, claimed_until = EXCLUDED.claimed_until
		WHERE account_sync_claims.claimed_until <= now()
		RETURNING token`

	token, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("failed to claim account sync: %w", err)
	}
	var got string
	err = s.pool.QueryRow(ctx, query, accountID, token.String(), ttl.Seconds()).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to claim account sync: %w", err)
	}
	return got, nil
}

// ReleaseAccountSync ends the claim, if token still holds it. A claim that
// expired and was taken over belongs to the new holder and stays.
func (s *PortfolioStore) ReleaseAccountSync(ctx context.Context, accountID, token string) error {
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM account_sync_claims WHERE account_id = $1 AND token = $2`, accountID, token); err != nil {
		return fmt.Errorf("failed to release account sync: %w", err)
	}
	return nil
}

// prefixedAccountColumns qualifies the account column list with a table alias,
// so a join can select it without ambiguity.
func prefixedAccountColumns(alias string) string {
	cols := strings.Split(accountColumns, ", ")
	for i, c := range cols {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ")
}

// ListSystemAccountsByCapability returns accounts whose admin-granted system
// scopes include the given capability, regardless of owner. Used to resolve
// shared provider credentials for user-agnostic operations.
func (s *PortfolioStore) ListSystemAccountsByCapability(ctx context.Context, capability entity.AccountCapability) ([]*entity.Account, error) {
	if capability == "" {
		return nil, fmt.Errorf("%w: capability is required", store.ErrInvalidArgument)
	}
	return s.listAccountsByCapabilityColumn(ctx, "system_scopes", capability, "")
}

// ListUserAccountsByCapability returns the user's own accounts whose
// capabilities include the given capability.
func (s *PortfolioStore) ListUserAccountsByCapability(ctx context.Context, userID string, capability entity.AccountCapability) ([]*entity.Account, error) {
	if capability == "" {
		return nil, fmt.Errorf("%w: capability is required", store.ErrInvalidArgument)
	}
	if userID == "" {
		return nil, fmt.Errorf("%w: user_id is required", store.ErrInvalidArgument)
	}
	return s.listAccountsByCapabilityColumn(ctx, "capabilities", capability, userID)
}

// UnattendedOperator returns the user whose own accounts serve work with no
// user in context. An empty id means nobody: with a time when that was the
// choice, with a zero time when no choice was ever made.
func (s *PortfolioStore) UnattendedOperator(ctx context.Context) (string, time.Time, error) {
	var userID string
	var chosenAt time.Time
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(user_id::text, ''), chosen_at FROM unattended_operator`).
		Scan(&userID, &chosenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to read unattended operator: %w", err)
	}
	return userID, chosenAt, nil
}

// SetUnattendedOperator records the choice; an empty userID chooses nobody.
func (s *PortfolioStore) SetUnattendedOperator(ctx context.Context, userID string) (time.Time, error) {
	if userID != "" && !isValidUUID(userID) {
		return time.Time{}, fmt.Errorf("%w: invalid user ID format", store.ErrInvalidArgument)
	}
	var chosenAt time.Time
	err := s.pool.QueryRow(ctx, `
		INSERT INTO unattended_operator (user_id, chosen_at)
		VALUES ($1, NOW())
		ON CONFLICT (singleton) DO UPDATE SET user_id = EXCLUDED.user_id, chosen_at = EXCLUDED.chosen_at
		RETURNING chosen_at`, nullableString(userID)).Scan(&chosenAt)
	if err != nil {
		if constraintErrorf(err, "") != nil {
			return time.Time{}, fmt.Errorf("%w: user %s", store.ErrNotFound, userID)
		}
		return time.Time{}, fmt.Errorf("failed to set unattended operator: %w", err)
	}
	return chosenAt, nil
}

// ListCapabilityOwners returns the ids of users holding at least one enabled
// account with the capability that this instance can read. Unattended work asks
// it only to say, when nobody is chosen, that there are keys it does not use.
//
// shortcut: decodes every capable row to read its owner; count in SQL once
// readability is a column a query can ask about (personal-f762).
func (s *PortfolioStore) ListCapabilityOwners(ctx context.Context, capability entity.AccountCapability) ([]string, error) {
	if capability == "" {
		return nil, fmt.Errorf("%w: capability is required", store.ErrInvalidArgument)
	}
	capJSON, err := json.Marshal([]entity.AccountCapability{capability})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal capability: %w", err)
	}

	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM accounts
		WHERE capabilities @> $1 AND user_id IS NOT NULL AND disabled_at IS NULL
		ORDER BY user_id, id`, accountColumns), capJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to list capability owners: %w", err)
	}
	defer rows.Close()

	owners := []string{}
	for rows.Next() {
		a, err := s.scanAccount(rows)
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to scan capability owner: %w", err)
		}
		// Ordered by owner, so an owner's accounts are adjacent.
		if len(owners) > 0 && owners[len(owners)-1] == a.UserID {
			continue
		}
		owners = append(owners, a.UserID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate capability owners: %w", err)
	}
	return owners, nil
}

// listAccountsByCapabilityColumn queries accounts whose jsonb capability
// column contains the capability, optionally scoped to one user.
func (s *PortfolioStore) listAccountsByCapabilityColumn(ctx context.Context, column string, capability entity.AccountCapability, userID string) ([]*entity.Account, error) {
	capJSON, err := json.Marshal([]entity.AccountCapability{capability})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal capability: %w", err)
	}

	args := []any{capJSON}
	where := fmt.Sprintf("%s @> $1", column)
	if userID != "" {
		where += " AND user_id = $2"
		args = append(args, userID)
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM accounts
		WHERE %s
		ORDER BY id`, accountColumns, where)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list accounts by capability: %w", err)
	}
	defer rows.Close()

	accounts := []*entity.Account{}
	for rows.Next() {
		a, err := s.scanAccount(rows)
		if s.skipAndLogUnreadable(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to scan account: %w", err)
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate accounts by capability: %w", err)
	}

	return accounts, nil
}

// ListUnreadableAccounts returns the user's accounts the lists leave out.
func (s *PortfolioStore) ListUnreadableAccounts(ctx context.Context, userID string) ([]*entity.UnreadableAccount, error) {
	if userID == "" {
		return nil, fmt.Errorf("%w: user_id is required", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM accounts
		WHERE user_id = $1
		ORDER BY id`, accountColumns), userID)
	if err != nil {
		return nil, fmt.Errorf("failed to list accounts for readability: %w", err)
	}
	defer rows.Close()

	var out []*entity.UnreadableAccount
	for rows.Next() {
		_, err := s.scanAccount(rows)
		var u *unreadableAccountError
		if errors.As(err, &u) {
			out = append(out, &u.account)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to scan account: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate accounts for readability: %w", err)
	}
	return out, nil
}

// --- Holding methods ---

// holdingExecutor is the slice of pgx that both a pool and a transaction
// satisfy, so one holding write works the same standing alone or inside a
// sync's snapshot transaction.
type holdingExecutor interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// holdingTx is the transactional face of the holdings writes: it runs the same
// statements as the store, against one transaction rather than the pool.
type holdingTx struct {
	tx  pgx.Tx
	log *slog.Logger
}

var _ portfolio.HoldingWriter = (*holdingTx)(nil)

// LockAccountPortfolio: FOR NO KEY UPDATE, see HoldingWriter.LockAccountPortfolio.
func (t *holdingTx) LockAccountPortfolio(ctx context.Context, accountID string) (string, error) {
	var portfolioID *string
	err := t.tx.QueryRow(ctx, "SELECT portfolio_id FROM accounts WHERE id = $1 FOR NO KEY UPDATE", accountID).Scan(&portfolioID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: account with ID %s", store.ErrNotFound, accountID)
	}
	if err != nil {
		return "", fmt.Errorf("failed to lock account portfolio: %w", err)
	}
	if portfolioID == nil {
		return "", nil
	}
	return *portfolioID, nil
}

func (t *holdingTx) AccountType(ctx context.Context, accountID string) (entity.AccountType, error) {
	var accountType string
	err := t.tx.QueryRow(ctx, "SELECT type FROM accounts WHERE id = $1", accountID).Scan(&accountType)
	if errors.Is(err, pgx.ErrNoRows) {
		return entity.AccountTypeUnspecified, fmt.Errorf("%w: account with ID %s", store.ErrNotFound, accountID)
	}
	if err != nil {
		return entity.AccountTypeUnspecified, fmt.Errorf("failed to read account type: %w", err)
	}
	return stringToAccountType(accountType), nil
}

func (t *holdingTx) AccountHoldings(ctx context.Context, accountID string) ([]*entity.Holding, error) {
	var all []*entity.Holding
	opts := portfolio.ListHoldingsOpts{AccountID: accountID, PageSize: maxPageSize}
	for {
		page, next, err := listHoldings(ctx, t.tx, opts, nil)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		opts.PageToken = next
	}
}

func (t *holdingTx) CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error) {
	return createHolding(ctx, t.tx, h)
}

// UpdateHolding returns the row as written rather than re-read: inside a
// transaction the read would see only the uncommitted state anyway, and the
// sync that uses this path discards the result.
func (t *holdingTx) UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error) {
	if err := updateHolding(ctx, t.tx, h, fields); err != nil {
		return nil, err
	}
	if slices.Contains(fields, "amount") {
		if err := t.joinSplitPosition(ctx, h.ID); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func (t *holdingTx) DeleteHolding(ctx context.Context, id string) error {
	return deleteHolding(ctx, t.tx, id)
}

// InHoldingsTx runs fn against a transactional holdings writer. A sync rewrites
// a snapshot of an account's positions, and it is a long enough operation to be
// interrupted in the middle: prod 2026-07-25 logged SyncAccount dying at the
// caller's 10s deadline with assets already created and holdings half written,
// which reads as a complete portfolio that is quietly wrong. Either the whole
// set lands or the account keeps the snapshot it had.
func (s *PortfolioStore) InHoldingsTx(ctx context.Context, fn func(portfolio.HoldingWriter) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	if err := fn(&holdingTx{tx: tx, log: s.log}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *PortfolioStore) CreateHolding(ctx context.Context, h *entity.Holding) (*entity.Holding, error) {
	if h == nil || h.PortfolioID == "" || !isValidUUID(h.AccountID) {
		return createHolding(ctx, s.pool, h)
	}
	var created *entity.Holding
	err := s.placeHolding(ctx, h.AccountID, func(tx pgx.Tx) (err error) {
		created, err = createHolding(ctx, tx, h)
		return err
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// placeHolding runs a write that says in which portfolio a position of the account
// lies, or how large it is, and refuses it if it splits an account somebody else
// may see. A sync and an import are not refused: see joinSplitPosition.
func (s *PortfolioStore) placeHolding(ctx context.Context, accountID string, write func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockAccountOwner(ctx, tx, accountID); err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		return refuseSplitAccount(ctx, tx, accountID)
	})
}

func createHolding(ctx context.Context, q holdingExecutor, h *entity.Holding) (*entity.Holding, error) {
	if h == nil {
		return nil, fmt.Errorf("%w: holding is required", store.ErrInvalidArgument)
	}
	if h.AssetID == "" {
		return nil, fmt.Errorf("%w: asset_id is required", store.ErrInvalidArgument)
	}
	if h.AccountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", store.ErrInvalidArgument)
	}
	if !h.Source().Valid() {
		return nil, fmt.Errorf("%w: unknown provenance source %q", store.ErrInvalidArgument, h.Source())
	}
	// Unknown ("") is allowed and is the default; a misspelled state is not.
	// The column is a vocabulary, and a typo in it would read as a fifth
	// liquidity class that nothing aggregates.
	if !h.Liquidity.Valid() {
		return nil, fmt.Errorf("%w: unknown liquidity %q", store.ErrInvalidArgument, h.Liquidity)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	h.ID = id.String()

	var portfolioID *string
	if h.PortfolioID != "" {
		portfolioID = &h.PortfolioID
	}
	var importID *string
	if h.ImportID != "" {
		importID = &h.ImportID
	}

	// user_id is the account's owner, taken here so no caller can name another
	// one; a missing account leaves it NULL and the insert is refused.
	query := `
		INSERT INTO holdings (id, amount, decimals, asset_id, account_id, user_id, portfolio_id, chain, liquidity, excluded, excluded_source, source, import_id, synced_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, (SELECT user_id FROM accounts WHERE id = $5), $6, $7, $8, $9, $10, $11, $12, $13, NOW(), NOW())
		RETURNING created_at, updated_at`

	err = q.QueryRow(ctx, query,
		h.ID,
		h.Amount,
		h.Decimals,
		h.AssetID,
		h.AccountID,
		portfolioID,
		h.Chain,
		string(h.Liquidity),
		h.Excluded(),
		string(h.ExcludedSource()),
		string(h.Source()),
		importID,
		h.SyncedAt,
	).Scan(&h.CreatedAt, &h.UpdatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create holding: %w", err)
	}

	return h, nil
}

// holdingRowState holds the columns whose rules entity.Holding enforces, so a
// read goes through the same methods as every other writer of them.
type holdingRowState struct {
	excluded       bool
	excludedSource entity.ExclusionSource
	source         entity.ProvenanceSource
}

func (r holdingRowState) applyTo(h *entity.Holding) error {
	h.SetExcluded(r.excluded, r.excludedSource)
	return h.StampSource(r.source)
}

func (s *PortfolioStore) GetHolding(ctx context.Context, id string) (*entity.Holding, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: holding ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid holding ID format", store.ErrInvalidArgument)
	}

	query := `
		SELECT id, amount, decimals, asset_id, account_id, portfolio_id, chain, liquidity, excluded, excluded_source, source, import_id, synced_at, created_at, updated_at
		FROM holdings
		WHERE id = $1`

	var h entity.Holding
	var portfolioID, importID *string
	var row holdingRowState

	err := s.pool.QueryRow(ctx, query, id).Scan(
		&h.ID,
		&h.Amount,
		&h.Decimals,
		&h.AssetID,
		&h.AccountID,
		&portfolioID,
		&h.Chain,
		&h.Liquidity,
		&row.excluded,
		&row.excludedSource,
		&row.source,
		&importID,
		&h.SyncedAt,
		&h.CreatedAt,
		&h.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: holding with ID %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("failed to get holding: %w", err)
	}
	if err := row.applyTo(&h); err != nil {
		return nil, fmt.Errorf("failed to get holding: %w", err)
	}

	if portfolioID != nil {
		h.PortfolioID = *portfolioID
	}
	if importID != nil {
		h.ImportID = *importID
	}

	return &h, nil
}

func (s *PortfolioStore) UpdateHolding(ctx context.Context, h *entity.Holding, fields []string) (*entity.Holding, error) {
	// The amount too: an empty position in another portfolio splits nothing until
	// it is filled.
	mayMove := slices.Contains(fields, "portfolio_id") || slices.Contains(fields, "amount")
	if h == nil || !isValidUUID(h.ID) || !mayMove {
		if err := updateHolding(ctx, s.pool, h, fields); err != nil {
			return nil, err
		}
		return s.GetHolding(ctx, h.ID)
	}
	existing, err := s.GetHolding(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	if err := s.placeHolding(ctx, existing.AccountID, func(tx pgx.Tx) error {
		return updateHolding(ctx, tx, h, fields)
	}); err != nil {
		return nil, err
	}
	return s.GetHolding(ctx, h.ID)
}

func updateHolding(ctx context.Context, q holdingExecutor, h *entity.Holding, fields []string) error {
	if h == nil || h.ID == "" {
		return fmt.Errorf("%w: holding with ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(h.ID) {
		return fmt.Errorf("%w: invalid holding ID format", store.ErrInvalidArgument)
	}

	setClauses := []string{"updated_at = NOW()"}
	args := []any{h.ID}
	argIdx := 2

	for _, field := range fields {
		switch field {
		case "amount":
			setClauses = append(setClauses, fmt.Sprintf("amount = $%d", argIdx))
			args = append(args, h.Amount)
			argIdx++
		case "decimals":
			setClauses = append(setClauses, fmt.Sprintf("decimals = $%d", argIdx))
			args = append(args, h.Decimals)
			argIdx++
		case "portfolio_id":
			var portfolioID *string
			if h.PortfolioID != "" {
				portfolioID = &h.PortfolioID
			}
			setClauses = append(setClauses, fmt.Sprintf("portfolio_id = $%d", argIdx))
			args = append(args, portfolioID)
			argIdx++
		case "excluded":
			setClauses = append(setClauses, fmt.Sprintf("excluded = $%d", argIdx))
			args = append(args, h.Excluded())
			argIdx++
		case "excluded_source":
			setClauses = append(setClauses, fmt.Sprintf("excluded_source = $%d", argIdx))
			args = append(args, string(h.ExcludedSource()))
			argIdx++
		case "chain":
			setClauses = append(setClauses, fmt.Sprintf("chain = $%d", argIdx))
			args = append(args, h.Chain)
			argIdx++
		case "liquidity":
			setClauses = append(setClauses, fmt.Sprintf("liquidity = $%d", argIdx))
			args = append(args, string(h.Liquidity))
			argIdx++
		case "synced_at":
			setClauses = append(setClauses, fmt.Sprintf("synced_at = $%d", argIdx))
			args = append(args, h.SyncedAt)
			argIdx++
		}
	}

	query := fmt.Sprintf(`
		UPDATE holdings
		SET %s
		WHERE id = $1`,
		strings.Join(setClauses, ", "))

	result, err := q.Exec(ctx, query, args...)
	if err != nil {
		// The owner-scoped portfolio key refuses a move into another user's
		// portfolio, or into one deleted meanwhile: a refusal, not a fault.
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to update holding: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: holding with ID %s", store.ErrNotFound, h.ID)
	}

	return nil
}

func (s *PortfolioStore) DeleteHolding(ctx context.Context, id string) error {
	return deleteHolding(ctx, s.pool, id)
}

func deleteHolding(ctx context.Context, q holdingExecutor, id string) error {
	if id == "" {
		return fmt.Errorf("%w: holding ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid holding ID format", store.ErrInvalidArgument)
	}

	result, err := q.Exec(ctx, "DELETE FROM holdings WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("failed to delete holding: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: holding with ID %s", store.ErrNotFound, id)
	}

	return nil
}

func (s *PortfolioStore) ListHoldings(ctx context.Context, opts portfolio.ListHoldingsOpts) ([]*entity.Holding, string, error) {
	var uncounted []string
	if opts.OmitUncounted {
		var err error
		if uncounted, err = s.UncountedPortfolios(ctx, opts.UserID); err != nil {
			return nil, "", err
		}
	}
	return listHoldings(ctx, s.pool, opts, uncounted)
}

// listHoldings reads one page through q, a pool or a transaction. uncounted is
// what opts.OmitUncounted leaves out.
func listHoldings(ctx context.Context, q holdingExecutor, opts portfolio.ListHoldingsOpts, uncounted []string) ([]*entity.Holding, string, error) {
	limit := pageLimit(opts.PageSize)

	args := []any{}
	argIdx := 1
	whereClauses := []string{}

	// Scope by owning portfolio (holding's own or inherited from account).
	// Holdings outside any portfolio fall back to the account owner.
	// Revisit when shared portfolio ownership lands: replace the p.user_id
	// check with a portfolio-visibility predicate.
	if opts.UserID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("(p.user_id = $%d OR (p.id IS NULL AND a.user_id = $%d))", argIdx, argIdx))
		args = append(args, opts.UserID)
		argIdx++
	}

	if opts.In != nil {
		whereClauses = append(whereClauses, fmt.Sprintf(
			"(p.id = ANY($%d::uuid[]) OR (p.id IS NULL AND a.user_id::text = $%d))", argIdx, argIdx+1))
		args = append(args, opts.In.PortfolioIDs, opts.In.WithoutPortfolioOf)
		argIdx += 2
	}

	// Use COALESCE(h.portfolio_id, a.portfolio_id) so holdings with NULL portfolio_id
	// inherit the account's portfolio_id for filtering.
	if opts.PortfolioID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("COALESCE(h.portfolio_id, a.portfolio_id) = $%d", argIdx))
		args = append(args, opts.PortfolioID)
		argIdx++
	}

	if opts.AccountID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("h.account_id = $%d", argIdx))
		args = append(args, opts.AccountID)
		argIdx++
	}

	if opts.AssetID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("h.asset_id = $%d", argIdx))
		args = append(args, opts.AssetID)
		argIdx++
	}

	// The canonical asset's own rows and the rows linked to it, paged like any
	// other filter.
	// The link is a one-level star, so a subquery over underlying_asset_id is
	// the whole group; a member of a member cannot exist.
	if opts.CanonicalAssetID != "" {
		if !isValidUUID(opts.CanonicalAssetID) {
			return nil, "", fmt.Errorf("%w: canonical_asset_id is not an id", store.ErrInvalidArgument)
		}
		whereClauses = append(whereClauses, fmt.Sprintf(
			"(h.asset_id = $%d OR h.asset_id IN (SELECT id FROM assets WHERE underlying_asset_id = $%d))",
			argIdx, argIdx))
		args = append(args, opts.CanonicalAssetID)
		argIdx++
	}

	if opts.HideExcluded {
		whereClauses = append(whereClauses, "h.excluded = false")
	}

	// p is the owning portfolio already joined for user scoping; a holding
	// outside any portfolio has no flag to honour and stays in.
	if opts.OmitExcludedFromTotals {
		whereClauses = append(whereClauses, "(p.id IS NULL OR p.excluded_from_totals = false)")
	}

	if opts.OmitUncounted {
		whereClauses = append(whereClauses, fmt.Sprintf("(p.id IS NULL OR p.id <> ALL($%d::uuid[]))", argIdx))
		args = append(args, uncounted)
		argIdx++
	}

	if opts.PageToken != "" {
		after, err := parseIDPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("h.id > $%d", argIdx))
		args = append(args, after)
		argIdx++
	}

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT h.id, h.amount, h.decimals, h.asset_id, h.account_id, h.portfolio_id, h.chain, h.liquidity, h.excluded, h.excluded_source, h.source, h.import_id, h.synced_at, h.created_at, h.updated_at,
		       COALESCE(a.portfolio_id::text, '')
		FROM holdings h
		LEFT JOIN accounts a ON a.id = h.account_id
		LEFT JOIN portfolios p ON p.id = COALESCE(h.portfolio_id, a.portfolio_id)
		%s
		ORDER BY h.id
		LIMIT $%d`,
		whereClause, argIdx)
	args = append(args, limit+1)

	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list holdings: %w", err)
	}
	defer rows.Close()

	holdings := make([]*entity.Holding, 0, limit)
	for rows.Next() {
		var h entity.Holding
		var portfolioID, importID *string
		var row holdingRowState

		if err := rows.Scan(
			&h.ID,
			&h.Amount,
			&h.Decimals,
			&h.AssetID,
			&h.AccountID,
			&portfolioID,
			&h.Chain,
			&h.Liquidity,
			&row.excluded,
			&row.excludedSource,
			&row.source,
			&importID,
			&h.SyncedAt,
			&h.CreatedAt,
			&h.UpdatedAt,
			&h.AccountPortfolioID,
		); err != nil {
			return nil, "", fmt.Errorf("failed to scan holding: %w", err)
		}
		if err := row.applyTo(&h); err != nil {
			return nil, "", fmt.Errorf("failed to scan holding: %w", err)
		}

		if portfolioID != nil {
			h.PortfolioID = *portfolioID
		}
		if importID != nil {
			h.ImportID = *importID
		}

		holdings = append(holdings, &h)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate holdings: %w", err)
	}

	var nextPageToken string
	if len(holdings) > limit {
		lastItem := holdings[limit-1]
		holdings = holdings[:limit]
		nextPageToken = idPageToken(lastItem.ID)
	}

	return holdings, nextPageToken, nil
}

// UnsolicitedAssets reports, per asset with a non-zero position, whether every
// such position came from sync and no ledger leg outside a sync names the
// asset: such a leg means a person recorded the asset. Asset-wide, since a coin
// bought on an exchange arrives in a wallet by sync.
//
// shortcut: no index leads with holdings.asset_id, so each call scans holdings;
// add one when the table grows.
func (s *PortfolioStore) UnsolicitedAssets(ctx context.Context, assetIDs []string) (map[string]bool, error) {
	if len(assetIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT h.asset_id,
		       bool_and(h.source = $2) AND NOT EXISTS (
		           SELECT 1 FROM ledger_legs l JOIN ledger_events e ON e.id = l.event_id
		           WHERE l.asset_id = h.asset_id AND e.source NOT LIKE 'sync:%')
		FROM holdings h
		WHERE h.asset_id = ANY($1::uuid[]) AND h.amount <> 0
		GROUP BY h.asset_id`, assetIDs, string(entity.SourceSync))
	if err != nil {
		return nil, fmt.Errorf("failed to read holding provenance: %w", err)
	}
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var id string
		var unsolicited bool
		if err := rows.Scan(&id, &unsolicited); err != nil {
			return nil, fmt.Errorf("failed to scan holding provenance: %w", err)
		}
		out[id] = unsolicited
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate holding provenance: %w", err)
	}
	return out, nil
}

// --- Helper functions ---

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func accountTypeToString(t entity.AccountType) string {
	return t.String()
}

func stringToAccountType(s string) entity.AccountType {
	switch s {
	case "wallet":
		return entity.AccountTypeWallet
	case "exchange":
		return entity.AccountTypeExchange
	case "bank":
		return entity.AccountTypeBank
	case "broker":
		return entity.AccountTypeBroker
	case "service":
		return entity.AccountTypeService
	case "manual":
		return entity.AccountTypeManual
	default:
		return entity.AccountTypeUnspecified
	}
}

// nullableTime stores a zero time as NULL: "not known", not the year 1.
func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
