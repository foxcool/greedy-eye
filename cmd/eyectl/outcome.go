package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Some writes answer with success and put what failed inside the answer: a sync
// that read no chain, an import whose every row was refused. An assistant reads
// that; a script reads the exit code, so the terminal looks for it.

// doneFields count what a write did, or found already as asked. When one is above
// zero next to a failure, the write is done in part.
var doneFields = []string{
	"assets_upserted", "holdings_upserted", "holdings_zeroed", "accounts_created", "ledger_events_created", // sync
	"prices_fetched",
	"created", "updated", "deleted", "skipped", "assets_created", // imports
	"changed", "unchanged_count", // classification
}

// partialError is a write that is done in part.
type partialError struct{ error }

// committed looks into the answer to a committed write for what failed. notes is
// what did not happen and is no failure.
func committed(tool, answer string) (notes []string, err error) {
	var out map[string]any
	if err := json.Unmarshal([]byte(answer), &out); err != nil {
		return nil, fmt.Errorf("%s answered with something other than a JSON object, so whether it worked is unknown", tool)
	}

	failures := texts(out["errors"])
	items := itemFailures(out["items"])
	failures = append(failures, items...)
	if n := count(out["failed"]); n > 0 && len(items) == 0 {
		failures = append(failures, fmt.Sprintf("%.0f item(s) failed", n))
	}
	if n := count(out["positions_skipped"]); n > 0 {
		failures = append(failures, fmt.Sprintf("%.0f position(s) the source reported could not be read (positions_skipped)", n))
	}
	if out["deletions_suppressed"] == true {
		failures = append(failures, "nothing absent from the snapshot was closed (deletions_suppressed)")
	}
	idle, notes := idleSources(out["idle_sources"])
	failures = append(failures, idle...)

	partial := slices.ContainsFunc(doneFields, func(f string) bool { return count(out[f]) > 0 })
	// The transfer history is apart: the balances are complete without it.
	history := texts(out["ledger_errors"])
	partial = partial || len(failures) == 0
	for _, e := range history {
		failures = append(failures, "history: "+e)
	}

	switch {
	case len(failures) == 0:
		return notes, nil
	case partial:
		return notes, partialError{errors.New(tool + " is done only in part:\n  " + strings.Join(failures, "\n  "))}
	default:
		return notes, errors.New(tool + " failed:\n  " + strings.Join(failures, "\n  "))
	}
}

// itemFailures names the items of a batch that carry an error, by their place
// in the batch and what the answer calls them.
func itemFailures(v any) []string {
	var out []string
	items, _ := v.([]any)
	for i, v := range items {
		item, _ := v.(map[string]any)
		msg, failed := item["error"].(string)
		if !failed {
			continue
		}
		name := fmt.Sprintf("item %d", i+1)
		for _, key := range []string{"symbol", "event_id"} {
			if s, _ := item[key].(string); s != "" {
				name += " (" + s + ")"
			}
		}
		out = append(out, name+": "+msg)
	}
	return out
}

// idleSources names the price sources that were not asked though there was
// something to ask. A deferred one is in notes: its assets had no price there
// lately and wait for their turn, which is the schedule at work.
func idleSources(v any) (failures, notes []string) {
	sources, _ := v.(map[string]any)
	for _, id := range slices.Sorted(maps.Keys(sources)) {
		reason, _ := sources[id].(string)
		switch reason {
		case "nothing_due", "covered": // no need to ask
		case "all_deferred":
			notes = append(notes, fmt.Sprintf("source %s was not asked: %s, its assets wait for their next turn "+
				"(eyectl get-sweep-schedule)", id, reason))
		default:
			failures = append(failures, fmt.Sprintf("source %s was not asked: %s", id, reason))
		}
	}
	return failures, notes
}

func texts(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

// count is a JSON number, and zero for anything else: some answers use the name
// of a counter for a flag or an object.
func count(v any) float64 {
	n, _ := v.(float64)
	return n
}
