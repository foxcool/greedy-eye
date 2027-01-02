package marketdata

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// macroTTL is how long a read is served from memory. These series move at most
// once a day and a widget polls far more often, so an hour-scale TTL turns the
// upstream into a once-per-few-hours call whatever the page traffic.
const macroTTL = 3 * time.Hour

// MacroReader reads the latest print of a series from one publisher.
type MacroReader interface {
	Latest(ctx context.Context, series string) (entity.MacroObservation, error)
}

// MacroSource resolves, for a caller, the publishers it may read, keyed by
// provider slug ("fred", "cbr"). A keyed publisher with no usable account is
// simply absent: the series then reports itself unavailable instead of the
// whole call failing.
type MacroSource interface {
	MacroReadersFor(ctx context.Context, userID string) (map[string]MacroReader, error)
}

type macroSeriesDef struct {
	id, provider, ref, missingReason string
}

// macroSeries is the set of series this service exposes: our id, the
// publisher's provider slug, and the id that publisher knows it by.
//
// The publisher ids live here rather than in the adapters so that adding a
// series is one line next to its siblings; the adapters stay generic readers.
var macroSeries = []macroSeriesDef{
	// DFF is the effective federal funds rate, published daily; the monthly
	// FEDFUNDS would lag the figure a rates widget is expected to show.
	{"fed_funds", "fred", "DFF", "no FRED API key: add a provider account with provider \"fred\""},
	{"cbr_key_rate", "cbr", "key_rate", "Bank of Russia reader is not configured"},
}

// macroReadTimeout bounds a shared read (see readCache); it covers a rate-limit
// wait plus the adapters' own HTTP timeout.
const macroReadTimeout = time.Minute

// WithMacroSource returns a new Handler reading macro series through src.
func (h *Handler) WithMacroSource(src MacroSource) *Handler {
	copied := h.clone()
	copied.macroSource = src
	return copied
}

// GetMacroRates returns the requested macro series, each with the publisher's
// own observation date and the time this instance read it.
//
// Only successful reads are cached. Remembering a failure as an answer would keep
// a series dark for hours after the cause is gone; it is remembered for the retry
// pause alone, so that an outage does not cost a request and a wait per call.
// When a re-read fails and an older read is known, that read is served with its
// own read_at and refresh_failed set: the publisher's date already tells how old
// it is.
func (h *Handler) GetMacroRates(ctx context.Context, req *connect.Request[apiv1.GetMacroRatesRequest]) (*connect.Response[apiv1.GetMacroRatesResponse], error) {
	wanted, err := wantedMacroSeries(req.Msg.GetSeries())
	if err != nil {
		return nil, err
	}

	var readers map[string]MacroReader
	if h.macroSource != nil {
		if readers, err = h.macroSource.MacroReadersFor(ctx, callerOf(ctx)); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("resolve macro readers: %w", err))
		}
	}

	out := make([]*apiv1.MacroSeries, 0, len(wanted))
	for _, s := range wanted {
		item := &apiv1.MacroSeries{Series: s.id, Source: s.provider}
		reader, ok := readers[s.provider]
		if !ok {
			// Checked before the cache: a caller who cannot read this
			// publisher should not be shown what another caller's key fetched.
			unavailable(item, s.missingReason)
			out = append(out, item)
			continue
		}

		entry, known, fresh := h.macro.get(s.id)
		if !fresh {
			read, err := h.macro.read(ctx, s.id, callerOf(ctx), func(ctx context.Context) (entity.MacroObservation, error) {
				return reader.Latest(ctx, s.ref)
			})
			switch {
			case err == nil:
				entry = read
			case known:
				h.warnRead("macro series refresh failed, serving last read", err, "series", s.id)
				item.RefreshFailed = true
			default:
				h.warnRead("macro series read failed", err, "series", s.id)
				unavailable(item, "the publisher could not be read right now")
				out = append(out, item)
				continue
			}
		}

		item.Available = true
		item.Value = entry.value.Value.String()
		item.ObservationDate = entry.value.Date.Format(time.DateOnly)
		item.ReadAt = timestamppb.New(entry.readAt)
		out = append(out, item)
	}
	return connect.NewResponse(&apiv1.GetMacroRatesResponse{Series: out}), nil
}

// WithRetryPause sets how long a source that failed is not asked again, by
// GetMacroRates and GetYieldRates. Zero asks it on every call.
//
// Not a clone, unlike the other options: the caches are shared by all of them.
func (h *Handler) WithRetryPause(pause time.Duration) *Handler {
	h.macro.pause = pause
	if y := h.yields; y != nil {
		y.cache.pause, y.bonds.pause, y.terms.pause = pause, pause, pause
	}
	return h
}

// callerOf is the user whose accounts a read may use; "" is unattended work.
func callerOf(ctx context.Context) string {
	if user, ok := middleware.UserFromContext(ctx); ok {
		return user.ID
	}
	return ""
}

// warnRead logs a failed read. One not made because of the pause is not logged:
// the failure that began it was. Nor is one that a shutdown cut short.
func (h *Handler) warnRead(msg string, err error, args ...any) {
	if !errors.Is(err, errPaused) && h.reads.ctx.Err() == nil {
		h.log.Warn(msg, append(args, "error", err)...)
	}
}

func unavailable(item *apiv1.MacroSeries, reason string) {
	item.Available = false
	item.UnavailableReason = &reason
}

// wantedMacroSeries resolves requested ids to known series, in the order
// asked, once each. Empty means all.
func wantedMacroSeries(ids []string) ([]macroSeriesDef, error) {
	if len(ids) == 0 {
		return macroSeries, nil
	}
	var out []macroSeriesDef
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var found bool
		for _, s := range macroSeries {
			if s.id == id {
				out, found = append(out, s), true
				break
			}
		}
		if !found {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown macro series: "+id))
		}
	}
	return out, nil
}
