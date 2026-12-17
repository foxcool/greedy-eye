package entity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RuleStatus represents the lifecycle state of a rule.
type RuleStatus int32

const (
	RuleStatusUnknown  RuleStatus = 0
	RuleStatusActive   RuleStatus = 1
	RuleStatusPaused   RuleStatus = 2
	RuleStatusDisabled RuleStatus = 3
	RuleStatusError    RuleStatus = 4
)

// ExecutionStatus represents the lifecycle state of a rule execution.
type ExecutionStatus int32

const (
	ExecutionStatusUnknown    ExecutionStatus = 0
	ExecutionStatusPending    ExecutionStatus = 1
	ExecutionStatusInProgress ExecutionStatus = 2
	ExecutionStatusCompleted  ExecutionStatus = 3
	ExecutionStatusFailed     ExecutionStatus = 4
	ExecutionStatusCancelled  ExecutionStatus = 5
)

// RuleSchedule defines when a rule should be executed.
type RuleSchedule struct {
	CronExpression string
	Timezone       string
	OneTime        bool
	ExecuteAfter   *time.Time
}

// Rule defines a business rule applied to a portfolio (DCA, rebalancing, stop-loss, etc.).
type Rule struct {
	ID            string
	Name          string
	Description   string
	RuleType      string // e.g. "dca", "rebalancing", "stop_loss", "withdrawal"
	PortfolioID   string
	UserID        string
	Status        RuleStatus
	Configuration json.RawMessage // Rule-type-specific config
	Schedule      *RuleSchedule
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// RuleExecution represents a single run of a rule.
type RuleExecution struct {
	ID                    string
	RuleID                string
	PortfolioID           string
	UserID                string
	StartedAt             time.Time
	CompletedAt           *time.Time
	Status                ExecutionStatus
	ErrorMessage          string
	CreatedTransactionIDs []string
	AffectedHoldingIDs    []string
	TransactionsCreated   int32
	ExecutionSummary      json.RawMessage
}

// CanonicalRuleConfiguration returns a rule configuration with every id in
// the one spelling Postgres prints a uuid in, and the asset ids it names.
//
// A configuration is free-form JSON per rule type with no foreign key, so ids
// are found by shape: any string, value or object key, that is a UUID in any
// case, braced, urn:uuid: or without hyphens is rewritten. Readers that
// match ids as text (MergeAssets) or compare them (engines) then see one
// spelling. Anything else is kept as sent.
//
// A value under a key named asset_id or ending in _asset_id is an asset
// reference: it must be a UUID, and the store refuses one naming no asset.
func CanonicalRuleConfiguration(raw json.RawMessage) (json.RawMessage, []string, error) {
	if len(raw) == 0 {
		return raw, nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // a number is kept as written, not rounded through float64
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("configuration is not JSON: %w", err)
	}
	if dec.More() {
		return nil, nil, errors.New("configuration is not a single JSON value")
	}
	var assets []string
	doc, err := canonicalIDs(doc, &assets)
	if err != nil {
		return nil, nil, err
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, fmt.Errorf("encode configuration: %w", err)
	}
	slices.Sort(assets)
	return out, slices.Compact(assets), nil
}

func canonicalIDs(v any, assets *[]string) (any, error) {
	switch v := v.(type) {
	case string:
		return canonicalID(v), nil
	case []any:
		for i := range v {
			c, err := canonicalIDs(v[i], assets)
			if err != nil {
				return nil, err
			}
			v[i] = c
		}
		return v, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			if isAssetKey(k) && e != nil {
				s, _ := e.(string)
				id, err := parseID(s)
				if err != nil {
					return nil, fmt.Errorf("configuration: %s must be an asset id, got %v", k, e)
				}
				*assets = append(*assets, id.String())
			}
			c, err := canonicalIDs(e, assets)
			if err != nil {
				return nil, err
			}
			ck := canonicalID(k)
			if _, dup := out[ck]; dup {
				return nil, fmt.Errorf("configuration: key %q names an id another key already names", k)
			}
			out[ck] = c
		}
		return out, nil
	}
	return v, nil
}

func canonicalID(s string) string {
	if id, err := parseID(s); err == nil {
		return id.String()
	}
	return s
}

// parseID is uuid.Parse without its loose spelling: at 38 characters it takes
// any two around the id, so "(<id>)" in free text would read as an id.
func parseID(s string) (uuid.UUID, error) {
	if len(s) == 38 && (s[0] != '{' || s[37] != '}') {
		return uuid.UUID{}, fmt.Errorf("%q is not a UUID", s)
	}
	return uuid.Parse(s)
}

func isAssetKey(k string) bool {
	return k == "asset_id" || strings.HasSuffix(k, "_asset_id")
}
