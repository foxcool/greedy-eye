// Package marks owns which portfolios count in a person's own figures: the
// setting that stores it and what a valid one is. The settings service refuses
// an invalid one at the write, and the portfolio service reads and changes it.
package marks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// SettingKey names the per-user setting that holds the marks:
//
//	{"portfolios": {"<id>": {"in_total": true, "in_runway": false, "basis": "own"}}}
//
// A portfolio that is not in it has the marks its basis gives.
const SettingKey = "portfolio_marks.v1"

// Mark says where one portfolio counts for one person.
type Mark struct {
	InTotal  bool `json:"in_total"`
	InRunway bool `json:"in_runway"`
	// Basis is by what right the portfolio was the person's to mark, and what a
	// client that knows no marks had said of it. A mark holds while the basis is
	// the same: access given anew starts unmarked, and excluded_from_totals changed
	// since is obeyed. A change of the flag also deletes the mark, or changing it
	// back would revive one; an earlier version of the server does not delete it.
	Basis string `json:"basis"`
}

// Counted says whether the portfolio counts anywhere.
func (m Mark) Counted() bool { return m.InTotal || m.InRunway }

// Marks is a person's marks by portfolio id.
type Marks map[string]Mark

// Own is where a portfolio of the person's own counts: as marked, and one with no
// mark that holds everywhere, unless it is excluded from totals.
func (m Marks) Own(portfolioID string, excluded bool) Mark {
	basis := "own:excluded=" + strconv.FormatBool(excluded)
	if mark, ok := m[portfolioID]; ok && mark.Basis == basis {
		return mark
	}
	return Mark{InTotal: !excluded, InRunway: !excluded, Basis: basis}
}

type settingValue struct {
	Portfolios Marks `json:"portfolios"`
}

// Parse reads the stored setting. A field it does not know is an error: a
// misspelt one would read as a portfolio left out.
func Parse(raw []byte) (Marks, error) {
	var v *settingValue
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("parse portfolio marks: %w", err)
	}
	if v == nil {
		return nil, errors.New("parse portfolio marks: null is not an object")
	}
	if v.Portfolios == nil {
		v.Portfolios = Marks{}
	}
	return v.Portfolios, nil
}

// Format is the setting that holds the marks.
func (m Marks) Format() (string, error) {
	raw, err := json.Marshal(settingValue{Portfolios: m})
	return string(raw), err
}
