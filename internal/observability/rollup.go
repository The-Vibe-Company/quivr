// Package observability counts and times plugin calls, searches and
// processing steps as they happen (THE-795). Events are aggregated in memory
// and flushed every few seconds as rollup rows: one row per Organization,
// series, key and time bucket, carrying a count, an error count, a latency
// sum, fixed latency buckets and the last error. Reads never replay history:
// they read at most about a hundred buckets per key from the resolution tier
// that matches the window.
package observability

import (
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Series of the rollup table.
const (
	// SeriesPluginCall is one Contribution invocation; its key is plugin id,
	// plugin version and operation.
	SeriesPluginCall = "plugin_call"
	// SeriesSearch is one public search; its key is mode and profile.
	SeriesSearch = "search"
	// SeriesStep is one processing step; its key is the step name.
	SeriesStep = "step"
	// SeriesSearchQuery counts searches by normalized query text. It is
	// recorded only when the deployment enables record_query_text.
	SeriesSearchQuery = "search_query"
	// SeriesReceived is one document received: a command that reserved a new
	// revision of a Record. Its key is the source namespace (THE-798).
	SeriesReceived = "received"
	// SeriesMatch is one Match committed by an alert; its key is the
	// evaluator plugin id (THE-798).
	SeriesMatch = "match"
	// SeriesConnectorPush counts every declared-route attempt by instance and outcome.
	SeriesConnectorPush = "connector_push"
)

// BoundsMS are the upper bounds, in milliseconds, of the fixed latency
// buckets. A last overflow bucket counts slower events.
var BoundsMS = [...]float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000}

// Buckets is the number of latency buckets of a row, overflow included.
const Buckets = len(BoundsMS) + 1

// bucketOf is the index of the bucket that counts a duration of ms.
func bucketOf(ms float64) int {
	for i, b := range BoundsMS {
		if ms <= b {
			return i
		}
	}
	return len(BoundsMS)
}

// Quantile estimates the q-quantile (0 < q < 1), in milliseconds, of the
// durations counted in buckets, interpolating linearly inside the bucket
// that holds it as Prometheus histogram_quantile does. A quantile in the
// overflow bucket is the last finite bound. ok is false when nothing was
// counted.
func Quantile(q float64, buckets []int64) (ms float64, ok bool) {
	var total int64
	for _, n := range buckets {
		total += n
	}
	if total == 0 {
		return 0, false
	}
	rank := q * float64(total)
	var seen int64
	for i, n := range buckets {
		if n == 0 || float64(seen+n) < rank {
			seen += n
			continue
		}
		if i >= len(BoundsMS) {
			return BoundsMS[len(BoundsMS)-1], true
		}
		lower := 0.0
		if i > 0 {
			lower = BoundsMS[i-1]
		}
		return lower + (BoundsMS[i]-lower)*(rank-float64(seen))/float64(n), true
	}
	return BoundsMS[len(BoundsMS)-1], true
}

// Tier is one resolution of the rollup table and how long its rows are kept.
type Tier struct {
	Resolution, Retention time.Duration
}

// Tiers are the resolutions every plugin call, search and step is written
// at. Each window reads one tier, so a read touches at most about a hundred
// buckets per key whatever the traffic.
var Tiers = []Tier{
	{Resolution: time.Minute, Retention: 2 * time.Hour},
	{Resolution: 15 * time.Minute, Retention: 25 * time.Hour},
	{Resolution: 2 * time.Hour, Retention: 7 * 24 * time.Hour},
}

// QueryTier is the only resolution query text is counted at.
var QueryTier = Tier{Resolution: time.Hour, Retention: 7 * 24 * time.Hour}

// Window is a read window and the tier that serves it.
type Window struct {
	Name string
	Span time.Duration
	Tier Tier
}

// Windows are the read windows, shortest first.
var Windows = []Window{
	{Name: "1h", Span: time.Hour, Tier: Tiers[0]},
	{Name: "24h", Span: 24 * time.Hour, Tier: Tiers[1]},
	{Name: "7d", Span: 7 * 24 * time.Hour, Tier: Tiers[2]},
}

// ParseWindow resolves a window name; empty is 1h.
func ParseWindow(name string) (Window, bool) {
	if name == "" {
		return Windows[0], true
	}
	for _, w := range Windows {
		if w.Name == name {
			return w, true
		}
	}
	return Window{}, false
}

// Row is one rollup bucket.
type Row struct {
	Organization, Series, Key string
	Resolution                time.Duration
	Start                     time.Time
	Count, Errors             int64
	// Items sums a per-event quantity: the result count of searches.
	Items int64
	// OverObjective counts the searches that took longer than their
	// profile's latency objective (THE-828).
	OverObjective int64
	DurationSumMS float64
	Buckets       [Buckets]int64
	LastErrorCode string
	LastErrorAt   time.Time
}

// ID identifies a row: its primary key.
type ID struct {
	Organization, Series, Key string
	Resolution                time.Duration
	Start                     time.Time
}

// ID is the row's primary key.
func (r Row) ID() ID {
	return ID{Organization: r.Organization, Series: r.Series, Key: r.Key, Resolution: r.Resolution, Start: r.Start}
}

// merge adds o, a row of the same bucket, to r. The later error wins.
func (r *Row) merge(o Row) {
	r.Count += o.Count
	r.Errors += o.Errors
	r.Items += o.Items
	r.OverObjective += o.OverObjective
	r.DurationSumMS += o.DurationSumMS
	for i := range r.Buckets {
		r.Buckets[i] += o.Buckets[i]
	}
	if !o.LastErrorAt.IsZero() && !o.LastErrorAt.Before(r.LastErrorAt) {
		r.LastErrorCode, r.LastErrorAt = o.LastErrorCode, o.LastErrorAt
	}
}

// keySeparator joins the parts of a key. Parts come from deployment
// configuration and fixed sets; a separator inside a part is replaced.
const (
	keySeparator     = "|"
	keySeparatorByte = '|'
)

// Key joins key parts.
func Key(parts ...string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		if strings.IndexByte(parts[0], keySeparatorByte) < 0 {
			return parts[0]
		}
	}
	n := len(parts) - 1
	for _, p := range parts {
		n += len(p)
	}
	var b strings.Builder
	b.Grow(n)
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(keySeparatorByte)
		}
		for {
			j := strings.IndexByte(p, keySeparatorByte)
			if j < 0 {
				b.WriteString(p)
				break
			}
			b.WriteString(p[:j])
			b.WriteByte('_')
			p = p[j+1:]
		}
	}
	return b.String()
}

// KeyParts splits a key into n parts; missing parts are empty.
func KeyParts(key string, n int) []string {
	parts := strings.SplitN(key, keySeparator, n)
	for len(parts) < n {
		parts = append(parts, "")
	}
	return parts
}

// maxQueryRunes bounds a recorded query.
const maxQueryRunes = 200

func isASCIISpace(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r')
}

// NormalizeQuery is the recorded form of a query: lowercased, with runs of
// white space collapsed, trimmed and cut to 200 code points.
func NormalizeQuery(q string) string {
	i := 0
	for i < len(q) && isASCIISpace(q[i]) {
		i++
	}
	if i == len(q) {
		return ""
	}

	// Fast path: scan while q[start:end] is already normalized (lowercased,
	// valid UTF-8, single ASCII spaces between words, at most maxQueryRunes).
	// Clean queries return a substring of q with zero allocations.
	start := i
	end := start
	runes := 0
	prevSpace := false
	dirtySpace := false
	needBuild := false
	hasNonASCII := false
	for i < len(q) {
		c := q[i]
		if c < utf8.RuneSelf {
			if isASCIISpace(c) {
				if runes == 0 {
					i++
					start = i
					end = i
					continue
				}
				if prevSpace || c != ' ' {
					dirtySpace = true
				}
				prevSpace = true
				i++
				continue
			}
			if prevSpace && runes+1 >= maxQueryRunes {
				return q[start:end]
			}
			if dirtySpace || ('A' <= c && c <= 'Z') {
				needBuild = true
				break
			}
			if prevSpace {
				runes++
				prevSpace = false
			}
			runes++
			i++
			end = i
			if runes == maxQueryRunes {
				return q[start:end]
			}
			continue
		}

		hasNonASCII = true
		r, width := utf8.DecodeRuneInString(q[i:])
		if r == utf8.RuneError && width == 1 {
			if prevSpace && runes+1 >= maxQueryRunes {
				return q[start:end]
			}
			needBuild = true
			break
		}
		if unicode.IsSpace(r) {
			if runes == 0 {
				i += width
				start = i
				end = i
				continue
			}
			dirtySpace = true
			prevSpace = true
			i += width
			continue
		}
		if prevSpace && runes+1 >= maxQueryRunes {
			return q[start:end]
		}
		if dirtySpace || unicode.ToLower(r) != r {
			needBuild = true
			break
		}
		if prevSpace {
			runes++
			prevSpace = false
		}
		runes++
		i += width
		end = i
		if runes == maxQueryRunes {
			return q[start:end]
		}
	}
	if !needBuild {
		return q[start:end]
	}

	var b strings.Builder
	capHint := maxQueryRunes
	if hasNonASCII {
		capHint = maxQueryRunes * utf8.UTFMax
	}
	b.Grow(min(len(q)-start, capHint))
	b.WriteString(q[start:end])
	needSpace := prevSpace && runes > 0
	for i < len(q) {
		c := q[i]
		if c < utf8.RuneSelf {
			if isASCIISpace(c) {
				if runes > 0 {
					needSpace = true
				}
				i++
				continue
			}
			if needSpace {
				if runes+1 >= maxQueryRunes {
					break
				}
				b.WriteByte(' ')
				runes++
				needSpace = false
			}
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
			runes++
			i++
			if runes == maxQueryRunes {
				break
			}
			continue
		}
		r, width := utf8.DecodeRuneInString(q[i:])
		i += width
		if unicode.IsSpace(r) {
			if runes > 0 {
				needSpace = true
			}
			continue
		}
		if needSpace {
			if runes+1 >= maxQueryRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			needSpace = false
		}
		b.WriteRune(unicode.ToLower(r))
		runes++
		if runes == maxQueryRunes {
			break
		}
	}
	return b.String()
}

// durationMS converts d to milliseconds, never negative.
func durationMS(d time.Duration) float64 {
	return math.Max(0, float64(d)/float64(time.Millisecond))
}
