package weaviate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const itemKind = "itemKind"
const segmentKind = "segment"
const passageText = "passageText"
const maxItemPassages = 2400

const (
	// Bound text-based passage selection to the top items that can reach the
	// caller, plus modest headroom for candidates replacing entries rejected
	// during hydration. Tail items only need one valid segment for fusion and fallback.
	maxPassageSelectionItems    = retrieval.MaxLimit
	maxPassageSelectionHeadroom = 10
	minTopKPassageScan          = 256
	maxTopKPassageScan          = 512
	passagesPerTopItem          = 16
	maxTailPassageScan          = 512
	passagesPerTailItem         = 4
	missingPassageConcurrency   = 8
	minDensePassageScan         = 64
	minHybridGroupingScan       = 40
	maxDensePassageScan         = maxItemPassages

	// Minimum lexical information density for a substantive passage. Shorter
	// boilerplate fragments (headers, footers, page markers) rank below
	// substantive passages when both match (or neither matches) the query.
	minSubstantiveTerms = 8
	minSubstantiveRunes = 40

	// Within-item passage BM25 parameters. Flooring substantive passage length
	// keeps short notices from exploiting BM25 length normalization against
	// richer paragraphs.
	passageBM25K1       = 1.2
	passageBM25B        = 0.4
	passageBM25MinTerms = 24.0
)

const maxCachedItemProperties = 1024

// Role order and nil values are part of the serialized field identity.
type itemPropertyKey struct {
	name, sourcePointer, fieldType, analyzer string
	partRole, partKeyPrefix, valuePointer    string
	roles                                    [2]string
	roleCount, boost                         int
	hasRoles, hasBoost                       bool
}

var itemProperties = struct {
	sync.RWMutex
	names map[itemPropertyKey]string
}{names: make(map[itemPropertyKey]string)}

func itemProperty(f corpus.Field) string {
	// Valid configurations have at most two distinct roles. Keep the
	// original hash for historical fields that don't fit the cache key.
	if len(f.Roles) > 2 {
		return hashItemProperty(f)
	}
	key := itemPropertyKey{
		name: f.Name, sourcePointer: f.SourcePointer, fieldType: f.Type, analyzer: f.Analyzer,
		partRole: f.PartRole, partKeyPrefix: f.PartKeyPrefix, valuePointer: f.ValuePointer,
		roleCount: len(f.Roles), hasRoles: f.Roles != nil, hasBoost: f.Boost != nil,
	}
	copy(key.roles[:], f.Roles)
	if f.Boost != nil {
		key.boost = *f.Boost
	}
	itemProperties.RLock()
	name, ok := itemProperties.names[key]
	itemProperties.RUnlock()
	if ok {
		return name
	}
	name = hashItemProperty(f)
	itemProperties.Lock()
	if len(itemProperties.names) < maxCachedItemProperties {
		itemProperties.names[key] = name
	}
	itemProperties.Unlock()
	return name
}

func hashItemProperty(f corpus.Field) string {
	b, _ := json.Marshal(f)
	return "k_" + content.Hash(b)[:32]
}

// analyzedProperty stores the field's keyword copy written by its analyzer.
func analyzedProperty(f corpus.Field, a keywords.Analyzer) string {
	return itemProperty(f) + "_" + a.Property
}

// fieldAnalyzers lists the distinct analyzers fields name, in field order.
func fieldAnalyzers(fields []corpus.Field) []keywords.Analyzer {
	var out []keywords.Analyzer
	seen := map[string]bool{}
	for _, f := range fields {
		if a, ok := keywords.Lookup(f.Analyzer); ok && !seen[a.Name] {
			seen[a.Name] = true
			out = append(out, a)
		}
	}
	return out
}

func (s *Store) hasProperties(collection string, names []string) bool {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if s.metadataProperties == nil {
		return false
	}
	prefix := collection + "/"
	for _, name := range names {
		if !s.metadataProperties[prefix+name] {
			return false
		}
	}
	return true
}

func (s *Store) ensurePropertiesLazy(ctx context.Context, collection string, names []string, build func() []map[string]any) error {
	if s.hasProperties(collection, names) {
		return nil
	}
	return s.ensureProperties(ctx, collection, build())
}

func (s *Store) ensureItemSchema(ctx context.Context, g content.Generation) error {
	if err := s.ensureModalitySchema(ctx, g); err != nil {
		return err
	}
	if !g.ItemKeywordsProjected {
		return nil
	}
	itemFields := content.ItemFields(g.Fields)
	names := make([]string, 0, 4+len(itemFields)*2)
	names = append(names, itemKind, "recordId", embeddingRevision, passageText, catalogAcceptedAt, catalogIndexed)
	fieldProps := make([]string, len(itemFields))
	for i, f := range itemFields {
		prop := itemProperty(f)
		fieldProps[i] = prop
		names = append(names, prop)
		if a, ok := keywords.Lookup(f.Analyzer); ok {
			names = append(names, prop+"_"+a.Property)
		}
	}
	if s.hasProperties(g.Collection, names) {
		return nil
	}
	props := make([]map[string]any, 0, len(names))
	props = append(props, catalogProperties()...)
	props = append(props,
		filterable(itemKind),
		filterable("recordId"),
		embeddingRevisionProperty(),
		map[string]any{"name": passageText, "dataType": []string{"text"}, "indexSearchable": false, "indexFilterable": false},
	)
	for i, f := range itemFields {
		prop := fieldProps[i]
		props = append(props, searchable(prop))
		if a, ok := keywords.Lookup(f.Analyzer); ok {
			props = append(props, searchable(prop+"_"+a.Property))
		}
	}
	return s.ensureProperties(ctx, g.Collection, props)
}

func (s *Store) missingProperties(collection string, props []map[string]any) []map[string]any {
	if s.metadataProperties == nil {
		s.metadataProperties = map[string]bool{}
	}
	prefix := collection + "/"
	var missing []map[string]any
	for _, p := range props {
		if !s.metadataProperties[prefix+p["name"].(string)] {
			missing = append(missing, p)
		}
	}
	return missing
}

func (s *Store) collectionSchemaLock(collection string) *semaphore.Weighted {
	if s.schemaSync == nil {
		s.schemaSync = map[string]*semaphore.Weighted{}
	}
	sem := s.schemaSync[collection]
	if sem == nil {
		sem = semaphore.NewWeighted(1)
		s.schemaSync[collection] = sem
	}
	return sem
}

type projectionPropertyNames struct {
	Properties []struct {
		Name string `json:"name"`
	} `json:"properties"`
}

// Reconcile additive schemas once per process, including concurrent creation.
func (s *Store) ensureProperties(ctx context.Context, collection string, props []map[string]any) error {
	s.metadataMu.Lock()
	missing := s.missingProperties(collection, props)
	if len(missing) == 0 {
		s.metadataMu.Unlock()
		return nil
	}
	sem := s.collectionSchemaLock(collection)
	s.metadataMu.Unlock()

	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer sem.Release(1)

	s.metadataMu.Lock()
	missing = s.missingProperties(collection, props)
	s.metadataMu.Unlock()
	if len(missing) == 0 {
		return nil
	}

	var schema projectionPropertyNames
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); err != nil {
		return err
	}
	present := make(map[string]bool, len(schema.Properties))
	for _, p := range schema.Properties {
		present[p.Name] = true
	}
	prefix := collection + "/"
	s.noteDisplaySchema(collection, present[displayPayload], present[compactDisplayProperty])
	for _, p := range missing {
		name := p["name"].(string)
		if !present[name] {
			if _, err := s.call(ctx, "POST", "/v1/schema/"+collection+"/properties", p, nil); err != nil {
				schema.Properties = nil
				if _, readErr := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); readErr != nil {
					return readErr
				}
				found := false
				for _, p := range schema.Properties {
					if p.Name == name {
						found = true
					}
				}
				if !found {
					return err
				}
			}
		}
		s.metadataMu.Lock()
		s.metadataProperties[prefix+name] = true
		s.metadataMu.Unlock()
	}
	return nil
}

type itemRow struct {
	SegmentID      string `json:"segmentId"`
	GenerationID   string `json:"generationId"`
	VersionID      string `json:"versionId"`
	Text           string `json:"passageText"`
	Display        string `json:"displayPayload"`
	CompactDisplay string `json:"compactDisplayPayload"`
	// Kind and Modality are read only by version-pinned passage scans that
	// filter object kinds and modalities in Go (see searchPinnedPassages).
	Kind            string `json:"itemKind"`
	Modality        string `json:"modality"`
	passageTextRead bool
	Additional      struct {
		Score    *string  `json:"score"`
		Distance *float64 `json:"distance"`
	} `json:"_additional"`
	scoreVal    float64
	distanceVal float64
	hasScore    bool
	hasDistance bool
}

func (r itemRow) candidate(dense bool) content.Candidate {
	score := 0.0
	if dense {
		if r.hasDistance {
			score = 1 - r.distanceVal
		} else if r.Additional.Distance != nil {
			score = 1 - *r.Additional.Distance
		} else if r.hasScore {
			score = r.scoreVal
		} else if r.Additional.Score != nil {
			score, _ = strconv.ParseFloat(*r.Additional.Score, 64)
		}
	} else {
		if r.hasScore {
			score = r.scoreVal
		} else if r.Additional.Score != nil {
			score, _ = strconv.ParseFloat(*r.Additional.Score, 64)
		}
	}
	return content.Candidate{SegmentID: r.SegmentID, GenerationID: r.GenerationID, VersionID: r.VersionID, Score: score}
}

var queryBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4<<10)
		return &b
	},
}

const maxPooledQueryCap = 64 << 10

func buildSearchRowsRequestBody(ctx context.Context, collection string, branch searchBranch, where filter, order searchOrder, limit int, item, text bool, extra []string, display ...string) []byte {
	bufPtr := queryBufPool.Get().(*[]byte)
	qb := (*bufPtr)[:0]
	est := len("{Get{(") + len(collection) + branch.encodedLen() + order.encodedLen() + where.encodedLen() + 128
	if cap(qb) < est {
		qb = make([]byte, 0, est)
	}
	qb = append(qb, "{Get{"...)
	qb = append(qb, collection...)
	qb = append(qb, '(')
	if tenant := tenantFrom(ctx); tenant != "" {
		qb = append(qb, "tenant:"...)
		qb = appendJSONString(qb, tenant)
		qb = append(qb, ',')
	}
	qb = branch.appendGraphQL(qb)
	qb = order.appendGraphQL(qb)
	if where.operator != 0 {
		qb = append(qb, "where:"...)
		qb = where.appendGraphQL(qb)
		qb = append(qb, ',')
	}
	qb = append(qb, "limit:"...)
	qb = strconv.AppendInt(qb, int64(limit), 10)
	qb = append(qb, "){segmentId generationId"...)
	if item {
		qb = append(qb, " versionId"...)
	}
	if text {
		qb = append(qb, ' ')
		qb = append(qb, passageText...)
	}
	for _, field := range extra {
		qb = append(qb, ' ')
		qb = append(qb, field...)
	}
	for _, field := range display {
		qb = append(qb, ' ')
		qb = append(qb, field...)
	}
	qb = append(qb, " _additional{score distance}}}}"...)

	body := make([]byte, 0, len(qb)+len(`{"query":""}`)+32)
	body = append(body, `{"query":`...)
	body = appendJSONString(body, bytesAsString(qb))
	body = append(body, '}')

	if cap(qb) <= maxPooledQueryCap {
		*bufPtr = qb[:0]
		queryBufPool.Put(bufPtr)
	}
	return body
}

func (s *Store) searchRows(ctx context.Context, collection string, branch searchBranch, where filter, order searchOrder, limit int, item, text bool, display ...string) ([]itemRow, error) {
	return s.searchRowFields(ctx, collection, branch, where, order, limit, item, text, nil, display)
}

// searchRowFields is searchRows with extra short filter properties (object
// kind, modality) that do not imply a passage text read.
func (s *Store) searchRowFields(ctx context.Context, collection string, branch searchBranch, where filter, order searchOrder, limit int, item, text bool, extra, display []string) ([]itemRow, error) {
	text = text || len(display) > 0
	responseLimit := 2 << 20
	if text {
		// The bounded window can carry more text than a 128-row page.
		responseLimit = 16 << 20
	}
	if s.grpc != nil {
		fields := make([]string, 0, 4+len(extra)+len(display))
		fields = append(fields, "segmentId", "generationId")
		if item {
			fields = append(fields, "versionId")
		}
		if text {
			fields = append(fields, passageText)
		}
		fields = append(fields, extra...)
		fields = append(fields, display...)
		rows, err := s.grpcSearchRows(ctx, collection, branch, where, order, limit, fields, responseLimit, true)
		return markPassageTextRead(rows, text), err
	}
	if _, err := keywordOperator(branch.match); err != nil {
		return nil, err
	}
	body := buildSearchRowsRequestBody(ctx, collection, branch, where, order, limit, item, text, extra, display...)
	client := s.Client
	if _, bounded := ctx.Deadline(); bounded && client.Timeout != 0 {
		// Search queries are already bounded by their caller. Keep the shared
		// transport and leave the client used for projection writes alone.
		c := *client
		c.Timeout = 0
		client = &c
	}
	req, err := http.NewRequestWithContext(ctx, "POST", s.Endpoint+"/v1/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, s.safeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("projection connection unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, errors.New("projection request failed")
	}
	limited := &io.LimitedReader{R: res.Body, N: int64(responseLimit)}
	rows, err := decodeItemRows(limited, collection, item, text, limit)
	if err != nil && limited.N == 0 {
		return nil, errResponseLimit
	}
	if err != nil {
		return nil, s.safeError(err)
	}
	return markPassageTextRead(rows, text), nil
}

// Streaming typed GraphQL response decoder backed by pooled read buffers.

const (
	itemStreamBufSize    = 32 << 10
	maxStreamScratchCap  = 64 << 10
	maxStreamNesting     = 1024
	errInvalidJSONSyntax = "invalid projection JSON response"
)

type jsonStream struct {
	r       io.Reader
	buf     []byte
	pos     int
	end     int
	eof     bool
	err     error
	scratch []byte
}

var itemStreamPool = sync.Pool{
	New: func() any {
		return &jsonStream{
			buf:     make([]byte, itemStreamBufSize),
			scratch: make([]byte, 0, 256),
		}
	},
}

func acquireJSONStream(r io.Reader) *jsonStream {
	s := itemStreamPool.Get().(*jsonStream)
	s.r = r
	s.pos = 0
	s.end = 0
	s.eof = false
	s.err = nil
	s.scratch = s.scratch[:0]
	return s
}

func releaseJSONStream(s *jsonStream) {
	s.r = nil
	s.err = nil
	s.pos = 0
	s.end = 0
	s.eof = false
	if cap(s.scratch) > maxStreamScratchCap {
		s.scratch = make([]byte, 0, 256)
	} else {
		s.scratch = s.scratch[:0]
	}
	itemStreamPool.Put(s)
}

func (s *jsonStream) fill() bool {
	if s.eof || s.err != nil {
		return false
	}
	s.pos = 0
	s.end = 0
	for {
		n, err := s.r.Read(s.buf)
		if n > 0 {
			s.end = n
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				s.err = err
			}
			return true
		}
		if err == io.EOF {
			s.eof = true
			return false
		}
		if err != nil {
			s.err = err
			return false
		}
	}
}

func (s *jsonStream) eofErr() error {
	if s.err != nil {
		return s.err
	}
	return io.ErrUnexpectedEOF
}

func (s *jsonStream) peek() (byte, error) {
	for {
		for s.pos < s.end {
			c := s.buf[s.pos]
			if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
				return c, nil
			}
			s.pos++
		}
		if !s.fill() {
			return 0, s.eofErr()
		}
	}
}

func (s *jsonStream) nextByte() (byte, error) {
	if s.pos >= s.end {
		if !s.fill() {
			return 0, s.eofErr()
		}
	}
	b := s.buf[s.pos]
	s.pos++
	return b, nil
}

func (s *jsonStream) expectByte(want byte) error {
	c, err := s.peek()
	if err != nil {
		return err
	}
	if c != want {
		return errors.New(errInvalidJSONSyntax)
	}
	s.pos++
	return nil
}

func (s *jsonStream) expectLiteral(lit string) error {
	for i := 0; i < len(lit); i++ {
		b, err := s.nextByte()
		if err != nil {
			return err
		}
		if b != lit[i] {
			return errors.New(errInvalidJSONSyntax)
		}
	}
	return nil
}

func parseHex4(s *jsonStream) (rune, error) {
	var r rune
	for range 4 {
		b, err := s.nextByte()
		if err != nil {
			return 0, err
		}
		var d rune
		switch {
		case b >= '0' && b <= '9':
			d = rune(b - '0')
		case b >= 'a' && b <= 'f':
			d = rune(b-'a') + 10
		case b >= 'A' && b <= 'F':
			d = rune(b-'A') + 10
		default:
			return 0, errors.New(errInvalidJSONSyntax)
		}
		r = (r << 4) | d
	}
	return r, nil
}

func (s *jsonStream) readStringBytes() ([]byte, error) {
	if err := s.expectByte('"'); err != nil {
		return nil, err
	}
	// Fast path: unescaped string contained completely inside the current buffer.
	start := s.pos
	buf := s.buf[:s.end]
	for i := start; i < len(buf); i++ {
		c := buf[i]
		if c == '"' {
			s.pos = i + 1
			return buf[start:i], nil
		}
		if c == '\\' || c < 0x20 {
			s.scratch = append(s.scratch[:0], buf[start:i]...)
			s.pos = i
			return s.readStringSlow()
		}
	}
	s.scratch = append(s.scratch[:0], buf[start:]...)
	s.pos = s.end
	return s.readStringSlow()
}

func (s *jsonStream) readStringSlow() ([]byte, error) {
	for {
		for s.pos < s.end {
			start := s.pos
			buf := s.buf[:s.end]
			i := start
			for i < len(buf) {
				c := buf[i]
				if c == '"' || c == '\\' || c < 0x20 {
					break
				}
				i++
			}
			if i > start {
				s.scratch = append(s.scratch, buf[start:i]...)
			}
			s.pos = i
			if i >= len(buf) {
				break
			}
			c := buf[i]
			if c == '"' {
				s.pos = i + 1
				return s.scratch, nil
			}
			if c < 0x20 {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			// Handle escape sequence.
			s.pos = i + 1
			esc, err := s.nextByte()
			if err != nil {
				return nil, err
			}
			switch esc {
			case '"', '\\', '/':
				s.scratch = append(s.scratch, esc)
			case 'b':
				s.scratch = append(s.scratch, '\b')
			case 'f':
				s.scratch = append(s.scratch, '\f')
			case 'n':
				s.scratch = append(s.scratch, '\n')
			case 'r':
				s.scratch = append(s.scratch, '\r')
			case 't':
				s.scratch = append(s.scratch, '\t')
			case 'u':
				r1, err := parseHex4(s)
				if err != nil {
					return nil, err
				}
				for {
					if r1 < 0xD800 || r1 > 0xDFFF {
						s.scratch = utf8.AppendRune(s.scratch, r1)
						break
					}
					if r1 >= 0xDC00 {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						break
					}
					b1, err := s.nextByte()
					if err != nil {
						return nil, err
					}
					if b1 != '\\' {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						if b1 == '"' {
							return s.scratch, nil
						}
						if b1 < 0x20 {
							return nil, errors.New(errInvalidJSONSyntax)
						}
						s.scratch = append(s.scratch, b1)
						break
					}
					b2, err := s.nextByte()
					if err != nil {
						return nil, err
					}
					if b2 != 'u' {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						if err := s.appendSimpleEscape(b2); err != nil {
							return nil, err
						}
						break
					}
					r2, err := parseHex4(s)
					if err != nil {
						return nil, err
					}
					if r2 >= 0xDC00 && r2 <= 0xDFFF {
						s.scratch = utf8.AppendRune(s.scratch, utf16.DecodeRune(r1, r2))
						break
					}
					// r1 was an unpaired high surrogate; emit U+FFFD and re-dispatch r2
					// so a subsequent high surrogate can still pair with a following low surrogate.
					s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
					r1 = r2
				}
			default:
				return nil, errors.New(errInvalidJSONSyntax)
			}
		}
		if !s.fill() {
			return nil, s.eofErr()
		}
	}
}

func (s *jsonStream) appendSimpleEscape(esc byte) error {
	switch esc {
	case '"', '\\', '/':
		s.scratch = append(s.scratch, esc)
	case 'b':
		s.scratch = append(s.scratch, '\b')
	case 'f':
		s.scratch = append(s.scratch, '\f')
	case 'n':
		s.scratch = append(s.scratch, '\n')
	case 'r':
		s.scratch = append(s.scratch, '\r')
	case 't':
		s.scratch = append(s.scratch, '\t')
	default:
		return errors.New(errInvalidJSONSyntax)
	}
	return nil
}

func (s *jsonStream) skipString() error {
	if err := s.expectByte('"'); err != nil {
		return err
	}
	for {
		buf := s.buf[:s.end]
		for i := s.pos; i < len(buf); i++ {
			c := buf[i]
			if c == '"' {
				s.pos = i + 1
				return nil
			}
			if c < 0x20 {
				return errors.New(errInvalidJSONSyntax)
			}
			if c == '\\' {
				s.pos = i + 1
				esc, err := s.nextByte()
				if err != nil {
					return err
				}
				switch esc {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				case 'u':
					if _, err := parseHex4(s); err != nil {
						return err
					}
				default:
					return errors.New(errInvalidJSONSyntax)
				}
				buf = s.buf[:s.end]
				i = s.pos - 1
			}
		}
		if !s.fill() {
			return s.eofErr()
		}
	}
}

func isNumberChar(c byte) bool {
	return (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

// validJSONNumber reports whether b conforms strictly to RFC 8259 Section 6:
// number = [ "-" ] ( "0" / ( [1-9] *[0-9] ) ) [ "." 1*[0-9] ] [ ( "e" / "E" ) [ "+" / "-" ] 1*[0-9] ]
func validJSONNumber(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	i := 0
	if b[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && b[i] == '.' {
		i++
		if i == n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i == n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i == n
}

func (s *jsonStream) readNumberBytes() ([]byte, error) {
	c, err := s.peek()
	if err != nil {
		return nil, err
	}
	if (c < '0' || c > '9') && c != '-' {
		return nil, errors.New(errInvalidJSONSyntax)
	}
	start := s.pos
	buf := s.buf[:s.end]
	i := start
	for i < len(buf) && isNumberChar(buf[i]) {
		i++
	}
	if i < len(buf) {
		s.pos = i
		raw := buf[start:i]
		if !validJSONNumber(raw) {
			return nil, errors.New(errInvalidJSONSyntax)
		}
		return raw, nil
	}
	s.scratch = append(s.scratch[:0], buf[start:]...)
	s.pos = s.end
	for {
		if !s.fill() {
			if s.err != nil {
				return nil, s.err
			}
			if !validJSONNumber(s.scratch) {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			return s.scratch, nil
		}
		buf = s.buf[:s.end]
		i = 0
		for i < len(buf) && isNumberChar(buf[i]) {
			i++
		}
		s.scratch = append(s.scratch, buf[:i]...)
		s.pos = i
		if i < len(buf) {
			if !validJSONNumber(s.scratch) {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			return s.scratch, nil
		}
	}
}

func (s *jsonStream) skipValue(depth int) error {
	if depth > maxStreamNesting {
		return errors.New(errInvalidJSONSyntax)
	}
	c, err := s.peek()
	if err != nil {
		return err
	}
	switch c {
	case '"':
		return s.skipString()
	case '{':
		s.pos++
		next, err := s.peek()
		if err != nil {
			return err
		}
		if next == '}' {
			s.pos++
			return nil
		}
		for {
			if err := s.skipString(); err != nil {
				return err
			}
			if err := s.expectByte(':'); err != nil {
				return err
			}
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
			sep, err := s.peek()
			if err != nil {
				return err
			}
			s.pos++
			if sep == '}' {
				return nil
			}
			if sep != ',' {
				return errors.New(errInvalidJSONSyntax)
			}
		}
	case '[':
		s.pos++
		next, err := s.peek()
		if err != nil {
			return err
		}
		if next == ']' {
			s.pos++
			return nil
		}
		for {
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
			sep, err := s.peek()
			if err != nil {
				return err
			}
			s.pos++
			if sep == ']' {
				return nil
			}
			if sep != ',' {
				return errors.New(errInvalidJSONSyntax)
			}
		}
	case 't':
		return s.expectLiteral("true")
	case 'f':
		return s.expectLiteral("false")
	case 'n':
		return s.expectLiteral("null")
	default:
		if c == '-' || (c >= '0' && c <= '9') {
			_, err := s.readNumberBytes()
			return err
		}
		return errors.New(errInvalidJSONSyntax)
	}
}

// bytesAsString creates a non-escaping string view for immediate read-only use
// (such as strconv.ParseFloat). Callers must never retain the returned string.
func bytesAsString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

func (s *jsonStream) readOptionalString() (string, bool, error) {
	c, err := s.peek()
	if err != nil {
		return "", false, err
	}
	if c == 'n' {
		return "", false, s.expectLiteral("null")
	}
	b, err := s.readStringBytes()
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

func (s *jsonStream) decodeAdditional(row *itemRow) error {
	c, err := s.peek()
	if err != nil {
		return err
	}
	if c == 'n' {
		return s.expectLiteral("null")
	}
	if err := s.expectByte('{'); err != nil {
		return err
	}
	next, err := s.peek()
	if err != nil {
		return err
	}
	if next == '}' {
		s.pos++
		return nil
	}
	for {
		key, err := s.readStringBytes()
		if err != nil {
			return err
		}
		if err := s.expectByte(':'); err != nil {
			return err
		}
		switch string(key) {
		case "score":
			vc, err := s.peek()
			if err != nil {
				return err
			}
			if vc == 'n' {
				if err := s.expectLiteral("null"); err != nil {
					return err
				}
				row.scoreVal = 0
				row.hasScore = false
				row.Additional.Score = nil
			} else {
				raw, err := s.readStringBytes()
				if err != nil {
					return err
				}
				row.scoreVal, _ = strconv.ParseFloat(bytesAsString(raw), 64)
				row.hasScore = true
				row.Additional.Score = nil
			}
		case "distance":
			vc, err := s.peek()
			if err != nil {
				return err
			}
			if vc == 'n' {
				if err := s.expectLiteral("null"); err != nil {
					return err
				}
				row.distanceVal = 0
				row.hasDistance = false
				row.Additional.Distance = nil
			} else {
				raw, err := s.readNumberBytes()
				if err != nil {
					return err
				}
				val, err := strconv.ParseFloat(bytesAsString(raw), 64)
				if err != nil {
					return errors.New(errInvalidJSONSyntax)
				}
				row.distanceVal = val
				row.hasDistance = true
				row.Additional.Distance = nil
			}
		default:
			if err := s.skipValue(0); err != nil {
				return err
			}
		}
		sep, err := s.peek()
		if err != nil {
			return err
		}
		s.pos++
		if sep == '}' {
			return nil
		}
		if sep != ',' {
			return errors.New(errInvalidJSONSyntax)
		}
	}
}

func (s *jsonStream) decodeItemRow(wantItem, wantText bool, lastGenID *string) (itemRow, error) {
	var row itemRow
	c, err := s.peek()
	if err != nil {
		return row, err
	}
	if c == 'n' {
		return row, s.expectLiteral("null")
	}
	if err := s.expectByte('{'); err != nil {
		return row, err
	}
	next, err := s.peek()
	if err != nil {
		return row, err
	}
	if next == '}' {
		s.pos++
		return row, nil
	}
	for {
		key, err := s.readStringBytes()
		if err != nil {
			return row, err
		}
		if err := s.expectByte(':'); err != nil {
			return row, err
		}
		field := string(key)
		switch field {
		case "segmentId":
			val, ok, err := s.readOptionalString()
			if err != nil {
				return row, err
			}
			if ok {
				row.SegmentID = val
			}
		case "generationId":
			vc, err := s.peek()
			if err != nil {
				return row, err
			}
			if vc == 'n' {
				if err := s.expectLiteral("null"); err != nil {
					return row, err
				}
			} else {
				raw, err := s.readStringBytes()
				if err != nil {
					return row, err
				}
				if *lastGenID != "" && string(raw) == *lastGenID {
					row.GenerationID = *lastGenID
				} else {
					val := string(raw)
					*lastGenID = val
					row.GenerationID = val
				}
			}
		case "versionId":
			if wantItem {
				val, ok, err := s.readOptionalString()
				if err != nil {
					return row, err
				}
				if ok {
					row.VersionID = val
				}
			} else {
				if err := s.skipValue(0); err != nil {
					return row, err
				}
			}
		case itemKind, modalityProperty:
			// Present only when a pinned passage scan requests them.
			val, ok, err := s.readOptionalString()
			if err != nil {
				return row, err
			}
			if ok {
				if field == itemKind {
					row.Kind = val
				} else {
					row.Modality = val
				}
			}
		case passageText, displayPayload, compactDisplayProperty:
			if wantText {
				val, ok, err := s.readOptionalString()
				if err != nil {
					return row, err
				}
				if ok {
					switch field {
					case passageText:
						row.Text = val
					case displayPayload:
						row.Display = val
					case compactDisplayProperty:
						row.CompactDisplay = val
					}
				}
			} else {
				if err := s.skipValue(0); err != nil {
					return row, err
				}
			}
		case "_additional":
			if err := s.decodeAdditional(&row); err != nil {
				return row, err
			}
		default:
			if err := s.skipValue(0); err != nil {
				return row, err
			}
		}
		sep, err := s.peek()
		if err != nil {
			return row, err
		}
		s.pos++
		if sep == '}' {
			return row, nil
		}
		if sep != ',' {
			return row, errors.New(errInvalidJSONSyntax)
		}
	}
}

func (s *jsonStream) decodeItemRowSlice(wantItem, wantText bool, limit int) ([]itemRow, error) {
	c, err := s.peek()
	if err != nil {
		return nil, err
	}
	if c == 'n' {
		return nil, s.expectLiteral("null")
	}
	if err := s.expectByte('['); err != nil {
		return nil, err
	}
	next, err := s.peek()
	if err != nil {
		return nil, err
	}
	if next == ']' {
		s.pos++
		return []itemRow{}, nil
	}
	initCap := min(max(limit, 8), 256)
	rows := make([]itemRow, 0, initCap)
	var lastGenID string
	for {
		row, err := s.decodeItemRow(wantItem, wantText, &lastGenID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
		sep, err := s.peek()
		if err != nil {
			return nil, err
		}
		s.pos++
		if sep == ']' {
			return rows, nil
		}
		if sep != ',' {
			return nil, errors.New(errInvalidJSONSyntax)
		}
	}
}

func decodeItemRows(r io.Reader, collection string, wantItem, wantText bool, limit int) ([]itemRow, error) {
	s := acquireJSONStream(r)
	defer releaseJSONStream(s)

	if err := s.expectByte('{'); err != nil {
		return nil, err
	}
	next, err := s.peek()
	if err != nil {
		return nil, err
	}
	var rows []itemRow
	var foundCollection bool
	var hasErrors bool
	if next == '}' {
		s.pos++
	} else {
		for {
			key, err := s.readStringBytes()
			if err != nil {
				return nil, err
			}
			if err := s.expectByte(':'); err != nil {
				return nil, err
			}
			switch string(key) {
			case "errors":
				vc, err := s.peek()
				if err != nil {
					return nil, err
				}
				if vc == 'n' {
					if err := s.expectLiteral("null"); err != nil {
						return nil, err
					}
					hasErrors = false
				} else {
					if err := s.expectByte('['); err != nil {
						return nil, err
					}
					enext, err := s.peek()
					if err != nil {
						return nil, err
					}
					if enext == ']' {
						s.pos++
						hasErrors = false
					} else {
						hasErrors = true
						for {
							if err := s.skipValue(0); err != nil {
								return nil, err
							}
							sep, err := s.peek()
							if err != nil {
								return nil, err
							}
							s.pos++
							if sep == ']' {
								break
							}
							if sep != ',' {
								return nil, errors.New(errInvalidJSONSyntax)
							}
						}
					}
				}
			case "data":
				vc, err := s.peek()
				if err != nil {
					return nil, err
				}
				if vc == 'n' {
					if err := s.expectLiteral("null"); err != nil {
						return nil, err
					}
				} else {
					if err := s.expectByte('{'); err != nil {
						return nil, err
					}
					dnext, err := s.peek()
					if err != nil {
						return nil, err
					}
					if dnext == '}' {
						s.pos++
					} else {
						for {
							dkey, err := s.readStringBytes()
							if err != nil {
								return nil, err
							}
							if err := s.expectByte(':'); err != nil {
								return nil, err
							}
							if string(dkey) == "Get" {
								gc, err := s.peek()
								if err != nil {
									return nil, err
								}
								if gc == 'n' {
									if err := s.expectLiteral("null"); err != nil {
										return nil, err
									}
								} else {
									if err := s.expectByte('{'); err != nil {
										return nil, err
									}
									gnext, err := s.peek()
									if err != nil {
										return nil, err
									}
									if gnext == '}' {
										s.pos++
									} else {
										for {
											gkey, err := s.readStringBytes()
											if err != nil {
												return nil, err
											}
											if err := s.expectByte(':'); err != nil {
												return nil, err
											}
											if string(gkey) == collection {
												foundCollection = true
												rows, err = s.decodeItemRowSlice(wantItem, wantText, limit)
												if err != nil {
													return nil, err
												}
											} else {
												if err := s.skipValue(0); err != nil {
													return nil, err
												}
											}
											gsep, err := s.peek()
											if err != nil {
												return nil, err
											}
											s.pos++
											if gsep == '}' {
												break
											}
											if gsep != ',' {
												return nil, errors.New(errInvalidJSONSyntax)
											}
										}
									}
								}
							} else {
								if err := s.skipValue(0); err != nil {
									return nil, err
								}
							}
							dsep, err := s.peek()
							if err != nil {
								return nil, err
							}
							s.pos++
							if dsep == '}' {
								break
							}
							if dsep != ',' {
								return nil, errors.New(errInvalidJSONSyntax)
							}
						}
					}
				}
			default:
				if err := s.skipValue(0); err != nil {
					return nil, err
				}
			}
			sep, err := s.peek()
			if err != nil {
				return nil, err
			}
			s.pos++
			if sep == '}' {
				break
			}
			if sep != ',' {
				return nil, errors.New(errInvalidJSONSyntax)
			}
		}
	}
	if hasErrors {
		return nil, errors.New("item projection query failed")
	}
	if !foundCollection {
		return nil, errors.New("item projection response missing")
	}
	return rows, nil
}

func identityConditions(q retrieval.Request) []filter {
	var out []filter
	for _, field := range []struct {
		name   string
		values []string
	}{{"recordId", q.RecordIDs}, {"versionId", q.VersionIDs}} {
		if len(field.values) > 0 {
			out = append(out, containsAny(field.name, field.values))
		}
	}
	return out
}

func (s *Store) itemWhere(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (filter, error) {
	where, _, err := s.itemWhereMatched(ctx, routes, scope, q, kind)
	return where, err
}

func (s *Store) itemWhereMatched(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (filter, bool, error) {
	parts, matched, err := s.itemWhereParts(ctx, routes, scope, q, kind)
	if err != nil || !matched {
		return filter{}, matched, err
	}
	return parts.exact(), true, nil
}

// passageWhereMatched returns the passage filter and its version-pinned form.
func (s *Store) passageWhereMatched(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) (passageFilter, bool, error) {
	parts, matched, err := s.itemWhereParts(ctx, routes, scope, q, "passage")
	if err != nil || !matched {
		return passageFilter{}, matched, err
	}
	return passageFilter{exact: parts.exact(), pinned: parts.pinned(), modalities: slices.Clone(q.Modalities), pinnable: true}, true, nil
}

// itemWhereParts keeps the clauses of an item filter apart so a scan pinned
// to a few Versions or Segments can drop the corpus-wide object kind and
// modality clauses and apply them in Go instead.
type itemWhereParts struct {
	organization, kinds, routes, namespace, modality, region filter
	identity                                                 []filter
}

func (w itemWhereParts) exact() filter {
	all := make([]filter, 0, 6+len(w.identity))
	all = append(all, w.organization, w.kinds, w.routes, w.namespace, w.modality, w.region)
	return and(append(all, w.identity...)...)
}

// pinned omits the object kind and modality clauses. Each matches nearly
// every passage of a large shard, so Weaviate would load two corpus-sized
// bitmaps to intersect them with a few small versionId posting lists. The
// organization, route, visibility, owner, metadata, namespace, region and
// identity clauses all stay on the server.
func (w itemWhereParts) pinned() filter {
	all := make([]filter, 0, 4+len(w.identity))
	all = append(all, w.organization, w.routes, w.namespace, w.region)
	return and(append(all, w.identity...)...)
}

func (s *Store) itemWhereParts(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, kind string) (itemWhereParts, bool, error) {
	clauses := make([]filter, 0, len(routes))
	for _, r := range routes {
		if !className.MatchString(r.Generation.Collection) || r.Generation.ID == "" {
			return itemWhereParts{}, false, errors.New("invalid projection route")
		}
		typed, missing, err := corpus.ResolveFilters(q.Metadata, r.Generation.Fields)
		if err != nil {
			return itemWhereParts{}, false, err
		}
		if len(missing) > 0 {
			continue
		}
		if len(typed) > 0 && !r.Generation.MetadataProjected {
			return itemWhereParts{}, false, retrieval.ErrMetadataFilterUnavailable
		}
		if len(typed) > 0 {
			if err = s.ensureMetadata(ctx, r.Generation); err != nil {
				return itemWhereParts{}, false, err
			}
		}
		values := make([]filter, 0, 4+len(typed))
		values = append(values, routeVisibility(ctx, r.CorpusID))
		if tenantFrom(ctx) == "" {
			values = append(values, equal("corpusId", r.CorpusID), equal("generationId", r.Generation.ID))
		}
		if kind != "item" {
			values = append(values, projectionOwnerFilter(r.Generation, q.EvaluationPlugin))
		}
		for _, f := range typed {
			values = append(values, metadataConditionFor(r.Generation, f))
		}
		clauses = append(clauses, and(values...))
	}
	if len(clauses) == 0 {
		return itemWhereParts{}, false, nil
	}
	var parts itemWhereParts
	if kind == "item" {
		parts.kinds = equal(itemKind, "item")
	} else if kind == "passage" {
		parts.kinds = or(equal(itemKind, "passage"), equal(itemKind, segmentKind))
	}
	// When kind == "vector", omit the itemKind OR filter: item anchors have no
	// vectors, and nearVector already restricts to objects carrying the named vector.
	if tenantFrom(ctx) == "" {
		parts.organization = equal("organization", scope.Organization)
	}
	parts.routes = or(clauses...)
	if len(q.SourceNamespaces) > 0 {
		parts.namespace = containsAny(sourceNamespaceProperty, q.SourceNamespaces)
	}
	// Item anchors list their segments' modalities; segment and vector
	// objects carry their own.
	property := modalityProperty
	if kind == "item" {
		property = modalitiesProperty
	}
	var err error
	if parts.modality, err = s.modalityFilter(ctx, routes, q.Modalities, property); err != nil {
		return itemWhereParts{}, false, err
	}
	if parts.region, err = s.regionFilter(ctx, routes, q.RegionLabels, q.ExcludeRegionLabels, kind); err != nil {
		return itemWhereParts{}, false, err
	}
	parts.identity = identityConditions(q)
	return parts, true, nil
}

type candidateID struct {
	generationID string
	id           string
}

func candidateKey(c content.Candidate, grouped bool) candidateID {
	if grouped {
		return candidateID{generationID: c.GenerationID, id: c.VersionID}
	}
	return candidateID{generationID: c.GenerationID, id: c.SegmentID}
}

func rowCandidateKey(r itemRow, grouped bool) candidateID {
	if grouped {
		return candidateID{generationID: r.GenerationID, id: r.VersionID}
	}
	return candidateID{generationID: r.GenerationID, id: r.SegmentID}
}

func keepBest(pool map[candidateID]content.Candidate, c content.Candidate, grouped bool) {
	key := candidateKey(c, grouped)
	prev, ok := pool[key]
	if !ok || c.Score > prev.Score || (c.Score == prev.Score && c.SegmentID < prev.SegmentID) {
		pool[key] = c
	}
}

func ordered(pool map[candidateID]content.Candidate) []content.Candidate {
	out := make([]content.Candidate, 0, len(pool))
	for _, c := range pool {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].SegmentID != out[j].SegmentID {
			return out[i].SegmentID < out[j].SegmentID
		}
		if out[i].GenerationID != out[j].GenerationID {
			return out[i].GenerationID < out[j].GenerationID
		}
		return out[i].VersionID < out[j].VersionID
	})
	return out
}

// passageTerms compiles the distinct query terms once per analyzer. Passage
// selection scores each passage with minimum information density and within-item
// BM25 tie-breaking, taking the best score under any single analyzer.
type passageTerms struct {
	analyzer     keywords.Analyzer
	terms        map[string]struct{}
	orderedTerms []string
}

func itemPassageTerms(query string, analyzers []keywords.Analyzer) []passageTerms {
	compile := func(list []keywords.Analyzer) []passageTerms {
		var out []passageTerms
		for _, a := range list {
			terms := map[string]struct{}{}
			for word := range strings.FieldsSeq(a.Analyze(query)) {
				terms[word] = struct{}{}
			}
			if len(terms) > 0 {
				ordered := make([]string, 0, len(terms))
				for word := range terms {
					ordered = append(ordered, word)
				}
				sort.Strings(ordered)
				out = append(out, passageTerms{analyzer: a, terms: terms, orderedTerms: ordered})
			}
		}
		return out
	}
	if len(analyzers) == 0 {
		return compile([]keywords.Analyzer{keywords.Folded})
	}
	if out := compile(analyzers); len(out) > 0 {
		return out
	}
	// If configured analyzers drop every query token (for example, a query of
	// stopwords under a stemming analyzer), fall back to language-neutral folding
	// so passage selection still scores matches and information density.
	return compile([]keywords.Analyzer{keywords.Folded})
}

type passageScore struct {
	hasMatch    bool
	substantive bool
	coverage    int
	bm25        float64
	uniqueTerms int
	uniqueRunes int
}

func (s *passageScore) countUnique(word string, seen map[string]struct{}) {
	if _, ok := seen[word]; !ok {
		seen[word] = struct{}{}
		s.uniqueTerms++
		s.uniqueRunes += utf8.RuneCountInString(word)
	}
}

func (s *passageScore) finishDensity() {
	s.substantive = s.uniqueTerms >= minSubstantiveTerms && s.uniqueRunes >= minSubstantiveRunes
}

func betterPassage(a, b passageScore, segA, segB string) bool {
	if a.hasMatch != b.hasMatch {
		return a.hasMatch
	}
	if a.substantive != b.substantive {
		return a.substantive
	}
	if a.hasMatch {
		if a.coverage != b.coverage {
			return a.coverage > b.coverage
		}
		if a.bm25 != b.bm25 {
			return a.bm25 > b.bm25
		}
	} else {
		if a.uniqueTerms != b.uniqueTerms {
			return a.uniqueTerms > b.uniqueTerms
		}
		if a.uniqueRunes != b.uniqueRunes {
			return a.uniqueRunes > b.uniqueRunes
		}
	}
	return segA < segB
}

func pickBestPassage(group []itemRow, query []passageTerms) itemRow {
	n := len(group)
	scores := make([]passageScore, n)
	seen := map[string]struct{}{}
	folded := slices.IndexFunc(query, func(q passageTerms) bool { return q.analyzer.Name == keywords.Folded.Name })
	substantiveCount := 0
	if folded < 0 {
		for i, row := range group {
			clear(seen)
			for word := range strings.FieldsSeq(keywords.Folded.Analyze(row.Text)) {
				scores[i].countUnique(word, seen)
			}
			scores[i].finishDensity()
			if scores[i].substantive {
				substantiveCount++
			}
		}
	}

	tfs := make([]map[string]int, n)
	dls := make([]float64, n)
	df := map[string]int{}
	var idfs []float64
	adjust := func(q passageTerms, measureDensity bool) {
		clear(df)
		totalDL, substantiveDL := 0.0, 0.0
		for i, row := range group {
			count := 0
			terms := tfs[i]
			clear(terms)
			if measureDensity {
				clear(seen)
			}
			for word := range strings.FieldsSeq(q.analyzer.Analyze(row.Text)) {
				count++
				if measureDensity {
					scores[i].countUnique(word, seen)
				}
				if _, ok := q.terms[word]; ok {
					if terms == nil {
						terms = map[string]int{}
					}
					terms[word]++
				}
			}
			if measureDensity {
				scores[i].finishDensity()
				if scores[i].substantive {
					substantiveCount++
				}
			}
			for word := range terms {
				df[word]++
			}
			dl := float64(count)
			if scores[i].substantive {
				dl = max(dl, passageBM25MinTerms)
				substantiveDL += dl
			}
			tfs[i], dls[i] = terms, dl
			totalDL += dl
		}
		avgdl := max(totalDL/float64(n), 1.0)
		if substantiveCount > 0 {
			avgdl = max(substantiveDL/float64(substantiveCount), passageBM25MinTerms)
		}
		idfs = slices.Grow(idfs[:0], len(q.orderedTerms))
		for _, term := range q.orderedTerms {
			docs := float64(df[term])
			idfs = append(idfs, math.Log(1+(float64(n)-docs+0.5)/(docs+0.5)))
		}
		for i := range group {
			cov := len(tfs[i])
			if cov == 0 || cov < scores[i].coverage {
				continue
			}
			norm := 1 - passageBM25B + passageBM25B*(dls[i]/avgdl)
			bm25 := 0.0
			for j, term := range q.orderedTerms {
				freq := tfs[i][term]
				if freq == 0 {
					continue
				}
				tfNorm := (float64(freq) * (passageBM25K1 + 1)) / (float64(freq) + passageBM25K1*norm)
				bm25 += idfs[j] * tfNorm
			}
			if cov > scores[i].coverage || (cov == scores[i].coverage && bm25 > scores[i].bm25) {
				scores[i].hasMatch = true
				scores[i].coverage = cov
				scores[i].bm25 = bm25
			}
		}
	}
	if folded >= 0 {
		adjust(query[folded], true)
	}
	for i, q := range query {
		if i != folded {
			adjust(q, false)
		}
	}
	bestIdx := 0
	for i := 1; i < n; i++ {
		if betterPassage(scores[i], scores[bestIdx], group[i].SegmentID, group[bestIdx].SegmentID) {
			bestIdx = i
		}
	}
	return group[bestIdx]
}

var passageOrder = searchOrder{field: "segmentId"}

func passageSelectionLimit(q retrieval.Request, limit int) int {
	if q.Limit > 0 {
		// Keep modest headroom above q.Limit (including at retrieval.MaxLimit)
		// for candidates replacing entries filtered during hydration.
		headroom := min(q.Limit, maxPassageSelectionHeadroom)
		return min(limit, min(q.Limit, maxPassageSelectionItems)+headroom)
	}
	return min(limit, maxPassageSelectionItems)
}

func topPassageScanLimit(itemCount int) int {
	if itemCount <= 0 {
		return 0
	}
	ceiling := max(maxTopKPassageScan, min(maxItemPassages, itemCount*passagesPerTailItem))
	return min(ceiling, max(minTopKPassageScan, itemCount*passagesPerTopItem))
}

func tailPassageScanLimit(itemCount int) int {
	if itemCount <= 0 {
		return 0
	}
	ceiling := max(maxTailPassageScan, min(maxItemPassages, itemCount*2))
	return min(ceiling, max(itemCount, itemCount*passagesPerTailItem))
}

func versionFilter(items []content.Candidate) filter {
	seen := make(map[string]struct{}, len(items))
	ids := make([]string, 0, len(items))
	for _, c := range items {
		if _, ok := seen[c.VersionID]; ok {
			continue
		}
		seen[c.VersionID] = struct{}{}
		ids = append(ids, c.VersionID)
	}
	if len(ids) == 0 {
		return filter{}
	}
	return containsAny("versionId", ids)
}

// passageFilter is the passage filter of a search. exact is the full filter.
// pinned is the same filter without the object kind and modality clauses; it
// is valid only together with a versionId or segmentId pin, and
// searchPinnedPassages applies the dropped clauses in Go.
type passageFilter struct {
	exact      filter
	pinned     filter
	modalities []string
	pinnable   bool
}

// exactPassageFilter wraps a filter that must reach the server unchanged.
func exactPassageFilter(where filter) passageFilter {
	return passageFilter{exact: where}
}

// keepsPassage applies the clauses that pinned drops: the object is a passage
// or unified segment (not an item anchor, vector object or kindless legacy
// object) of a requested modality. The kind and modality properties use field
// tokenization, which matches the whole trimmed value, and an absent value
// never matches.
func (w passageFilter) keepsPassage(row itemRow) bool {
	switch strings.TrimSpace(row.Kind) {
	case "passage", segmentKind:
	default:
		return false
	}
	if len(w.modalities) == 0 {
		return true
	}
	modality := strings.TrimSpace(row.Modality)
	if modality == "" {
		return false
	}
	for _, m := range w.modalities {
		if strings.TrimSpace(m) == modality {
			return true
		}
	}
	return false
}

// pinnedPassageFields lists the properties keepsPassage reads. The modality
// property is requested only with a modality filter: modalityFilter has then
// reconciled it on every route, and an unknown property fails the query.
func (w passageFilter) pinnedPassageFields() []string {
	if len(w.modalities) > 0 {
		return []string{itemKind, modalityProperty}
	}
	return []string{itemKind}
}

// searchPinnedPassages returns the rows that searchRows would return for
// and(w.exact, pin) with the same order and limit, while sending only
// and(w.pinned, pin) to the server. pin must select by versionId or segmentId
// so the server touches small posting lists instead of corpus-sized kind and
// modality bitmaps. extraRows bounds the non-passage objects the window may
// hold, normally one item anchor per pinned Version.
//
// Parity: when the wider window is not full it holds every matching object,
// so filtering it in Go and cutting it at limit gives the exact window. When
// it is full, the filtered prefix is exact as long as it still reaches limit.
// Otherwise vector objects or other modalities crowded the window, and the
// exact query runs instead, so no passage can be lost to the extra rows.
func (s *Store) searchPinnedPassages(ctx context.Context, collection string, w passageFilter, pin filter, order searchOrder, limit, extraRows int, text bool, display ...string) ([]itemRow, error) {
	if !w.pinnable || pin.operator == 0 || limit <= 0 {
		return s.searchRows(ctx, collection, searchBranch{}, and(w.exact, pin), order, limit, true, text, display...)
	}
	window := limit + max(0, extraRows)
	if len(w.modalities) > 0 && !text {
		// Segments of other modalities share the Version posting lists. A
		// metadata row is small, so double the window rather than fall back.
		window += limit
	}
	rows, err := s.searchRowFields(ctx, collection, searchBranch{}, and(w.pinned, pin), order, window, true, text, w.pinnedPassageFields(), display)
	if err == nil {
		complete := len(rows) < window
		kept := slices.DeleteFunc(rows, func(row itemRow) bool { return !w.keepsPassage(row) })
		if complete || len(kept) >= limit {
			return kept[:min(len(kept), limit)], nil
		}
	} else if text || !errors.Is(err, errResponseLimit) || ctx.Err() != nil {
		// Item anchors carry no text, so a text window over its byte budget
		// would be over it exactly too; callers own that recovery.
		return nil, err
	}
	// The wider window crowded out passages or its extra metadata rows broke
	// the byte budget: run the exact query.
	return s.searchRows(ctx, collection, searchBranch{}, and(w.exact, pin), order, limit, true, text, display...)
}

func groupPassageRows(rows []itemRow) (map[candidateID]itemRow, map[candidateID][]itemRow) {
	best := make(map[candidateID]itemRow, len(rows))
	ambiguous := map[candidateID][]itemRow{}
	addPassageRows(best, ambiguous, rows)
	return best, ambiguous
}

func addPassageRows(best map[candidateID]itemRow, ambiguous map[candidateID][]itemRow, rows []itemRow) {
	seenSegments := make(map[candidateID]struct{}, len(rows)+len(best))
	for _, row := range best {
		seenSegments[rowCandidateKey(row, false)] = struct{}{}
	}
	for _, group := range ambiguous {
		for _, row := range group {
			seenSegments[rowCandidateKey(row, false)] = struct{}{}
		}
	}
	for _, row := range rows {
		if row.SegmentID == "" {
			continue
		}
		segment := rowCandidateKey(row, false)
		if _, dup := seenSegments[segment]; dup {
			continue
		}
		seenSegments[segment] = struct{}{}
		key := rowCandidateKey(row, true)
		first, seen := best[key]
		if !seen {
			best[key] = row
		} else {
			if len(ambiguous[key]) == 0 {
				ambiguous[key] = append(ambiguous[key], first)
			}
			ambiguous[key] = append(ambiguous[key], row)
		}
	}
}

func missingCandidates(items []content.Candidate, present map[candidateID]itemRow) []content.Candidate {
	var missing []content.Candidate
	for _, c := range items {
		if _, ok := present[candidateKey(c, true)]; !ok {
			missing = append(missing, c)
		}
	}
	return missing
}

// recoverMissingPassages guarantees that a high-passage item filling a shared
// segmentId-ordered scan window cannot starve other ranked versions.
func (s *Store) recoverMissingPassages(ctx context.Context, collection string, passageWhere passageFilter, missing []content.Candidate, perVersionLimit int) ([]itemRow, error) {
	seen := make(map[string]struct{}, len(missing))
	versions := make([]string, 0, len(missing))
	for _, c := range missing {
		if c.VersionID == "" {
			continue
		}
		if _, ok := seen[c.VersionID]; ok {
			continue
		}
		seen[c.VersionID] = struct{}{}
		versions = append(versions, c.VersionID)
	}
	if len(versions) == 0 {
		return nil, nil
	}
	results := make([][]itemRow, len(versions))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(missingPassageConcurrency)
	for i, ver := range versions {
		goRecover(gctx, group, "recover_missing_passages", func() error {
			// One item anchor shares the Version's posting list.
			rows, err := s.searchPinnedPassages(gctx, collection, passageWhere, equal("versionId", ver), passageOrder, perVersionLimit, 1, false)
			results[i] = rows
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var out []itemRow
	for _, rows := range results {
		out = append(out, rows...)
	}
	return out, nil
}

// Choose a representative only where text affects the answer. Ungrouped
// candidates all keep their segment IDs. With relative-score fusion a dense
// match supplies the representative and the sparse score is independent of it.
func (s *Store) resolveAmbiguousPassages(ctx context.Context, collection string, where passageFilter, best map[candidateID]itemRow, ambiguous map[candidateID][]itemRow, query []passageTerms) (bool, error) {
	if len(ambiguous) == 0 {
		return false, nil
	}
	// Pin the text read to the canonical rows in the metadata window.
	// The same segment ID can appear in more than one generation.
	var rows []itemRow
	for _, group := range ambiguous {
		rows = append(rows, group...)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].GenerationID == rows[j].GenerationID {
			return rows[i].SegmentID < rows[j].SegmentID
		}
		return rows[i].GenerationID < rows[j].GenerationID
	})
	var idFilter filter
	if tenantFrom(ctx) != "" {
		segIDs := make([]string, 0, len(rows))
		seen := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			if _, ok := seen[row.SegmentID]; !ok {
				seen[row.SegmentID] = struct{}{}
				segIDs = append(segIDs, row.SegmentID)
			}
		}
		idFilter = containsAny("segmentId", segIDs)
	} else {
		var clauses []filter
		for i := 0; i < len(rows); {
			genID := rows[i].GenerationID
			var segIDs []string
			for i < len(rows) && rows[i].GenerationID == genID {
				if len(segIDs) == 0 || segIDs[len(segIDs)-1] != rows[i].SegmentID {
					segIDs = append(segIDs, rows[i].SegmentID)
				}
				i++
			}
			clauses = append(clauses, and(equal("generationId", genID), containsAny("segmentId", segIDs)))
		}
		if len(clauses) == 1 {
			idFilter = clauses[0]
		} else {
			idFilter = or(clauses...)
		}
	}
	// Reserve room for the seed and replacement of a segment during a swap.
	// Item anchors carry no segmentId, so the pinned window needs no extra rows.
	textRows, err := s.searchPinnedPassageText(ctx, collection, where, idFilter, passageOrder, 2*len(rows), 0)
	if errors.Is(err, errResponseLimit) {
		// Retain the canonical first passage already captured per item in the
		// metadata window for byte-limit recovery.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	byItem := make(map[candidateID][]itemRow, len(ambiguous))
	seenSegments := make(map[candidateID]struct{}, len(textRows))
	for _, row := range textRows {
		if row.SegmentID == "" {
			continue
		}
		segment := rowCandidateKey(row, false)
		if _, dup := seenSegments[segment]; dup {
			continue
		}
		seenSegments[segment] = struct{}{}
		key := rowCandidateKey(row, true)
		if len(ambiguous[key]) == 0 {
			continue
		}
		byItem[key] = append(byItem[key], row)
	}
	for key, group := range byItem {
		best[key] = pickBestPassage(group, query)
	}
	return false, nil
}

type itemPartition struct {
	routes    []retrieval.Route
	fields    []corpus.Field
	analyzers []keywords.Analyzer
}

// itemSearch consolidates sparse copies and max passage scores BEFORE fusion.
// Alpha is applied once to one sparse/dense score per item, irrespective of
// the number of passages, analyzers, or Corpus configuration partitions.
func (s *Store) itemSearch(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, displayRows map[displayRowID]itemRow) ([]content.Candidate, error) {
	collection := routes[0].Generation.Collection
	grouped := q.GroupBy == "record"
	limit := q.K
	if limit == 0 {
		limit = retrieval.CandidateLimit
	}
	var orderedPartitions []*itemPartition
	if len(routes) == 1 {
		r := routes[0]
		if err := s.ensureItemSchema(ctx, r.Generation); err != nil {
			return nil, err
		}
		fields := content.ItemFields(r.Generation.Fields)
		orderedPartitions = []*itemPartition{{
			routes:    routes,
			fields:    fields,
			analyzers: fieldAnalyzers(fields),
		}}
	} else {
		partitions := map[string]*itemPartition{}
		var partitionKeys []string
		for _, r := range routes {
			if r.Generation.Collection != collection {
				return nil, errors.New("invalid projection route")
			}
			if err := s.ensureItemSchema(ctx, r.Generation); err != nil {
				return nil, err
			}
			fields := content.ItemFields(r.Generation.Fields)
			b, _ := json.Marshal(fields)
			key := string(b)
			if partitions[key] == nil {
				partitions[key] = &itemPartition{fields: fields, analyzers: fieldAnalyzers(fields)}
				partitionKeys = append(partitionKeys, key)
			}
			partitions[key].routes = append(partitions[key].routes, r)
		}
		sort.Strings(partitionKeys)
		orderedPartitions = make([]*itemPartition, len(partitionKeys))
		for i, key := range partitionKeys {
			orderedPartitions[i] = partitions[key]
		}
	}
	alpha, fusion := 0.5, retrieval.FusionRelativeScore
	if q.Hybrid != nil {
		alpha, fusion = q.Hybrid.Alpha, q.Hybrid.Fusion
	}
	var sparse, dense map[candidateID]content.Candidate
	var sparseDisplayRows map[displayRowID]itemRow
	legs, legCtx := errgroup.WithContext(ctx)
	denseDone := make(chan struct{})
	if q.Mode != "lexical" {
		goRecover(legCtx, legs, "item_dense", func() error {
			defer close(denseDone)
			var err error
			dense, err = s.itemDense(legCtx, collection, routes, scope, q, limit, grouped, displayRows)
			return err
		})
	}
	if q.Mode != "semantic" {
		goRecover(legCtx, legs, "item_sparse", func() error {
			sparse = make(map[candidateID]content.Candidate, limit)
			sparseDisplayRows = make(map[displayRowID]itemRow)
			var densePassages func() map[candidateID]content.Candidate
			if q.Mode != "lexical" && alpha > 0 && fusion != retrieval.FusionRanked {
				densePassages = func() map[candidateID]content.Candidate {
					select {
					case <-denseDone:
						return dense
					case <-legCtx.Done():
						return nil
					}
				}
			}
			for _, part := range orderedPartitions {
				if err := s.itemSparse(legCtx, collection, part, scope, q, limit, grouped, sparse, densePassages, sparseDisplayRows); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := legs.Wait(); err != nil {
		return nil, err
	}
	maps.Copy(displayRows, sparseDisplayRows)
	if q.Mode == "lexical" {
		return ordered(sparse), nil
	}
	if q.Mode == "semantic" {
		return ordered(dense), nil
	}
	return fuseItems(sparse, dense, alpha, fusion, grouped), nil
}

func (s *Store) itemSparse(ctx context.Context, collection string, p *itemPartition, scope corpus.Scope, q retrieval.Request, limit int, grouped bool, sparse map[candidateID]content.Candidate, densePassages func() map[candidateID]content.Candidate, displayRows map[displayRowID]itemRow) error {
	where, matched, err := s.itemWhereMatched(ctx, p.routes, scope, q, "item")
	if err != nil || !matched {
		return err
	}
	requests := itemBM25(p, q.Query, q.KeywordMatch)
	query := itemPassageTerms(q.Query, p.analyzers)
	items := make(map[candidateID]content.Candidate, limit)
	stopTarget := limit
	if grouped {
		stopTarget = min(limit, max(passageSelectionLimit(q, limit), q.Limit))
	}
	// An ownerless item may not yet have passages from the selected
	// ingestion owner. Allow one refill at twice the candidate depth.
	for round, depth := 0, limit; round < 2; round, depth = round+1, min(maxItemPassages, depth*2) {
		results := make([][]itemRow, len(requests))
		copies, copyCtx := errgroup.WithContext(ctx)
		for i, branch := range requests {
			goRecover(copyCtx, copies, "item_bm25", func() error {
				rows, err := s.searchRows(copyCtx, collection, branch, where, searchOrder{}, depth, true, false)
				results[i] = rows
				return err
			})
		}
		if err := copies.Wait(); err != nil {
			return err
		}
		more := false
		for _, rows := range results {
			more = more || len(rows) == depth
			for _, row := range rows {
				keepBest(items, row.candidate(false), true)
			}
		}
		if len(items) == 0 {
			break
		}
		passageWhere, passageMatched, err := s.passageWhereMatched(ctx, p.routes, scope, q)
		if err != nil || !passageMatched {
			return err
		}
		ranked := ordered(items)
		if len(ranked) > depth {
			ranked = ranked[:depth]
		}
		var rows []itemRow
		var exhausted bool
		if !grouped {
			scanLimit := min(maxItemPassages, max(limit, topPassageScanLimit(len(ranked))))
			rows, err = s.searchPinnedPassages(ctx, collection, passageWhere, versionFilter(ranked), passageOrder, scanLimit, len(ranked), false)
			if err != nil {
				return err
			}
			exhausted = len(rows) == scanLimit
			if exhausted {
				present, _ := groupPassageRows(rows)
				bounded := ranked[:min(len(ranked), passageSelectionLimit(q, limit))]
				if missing := missingCandidates(bounded, present); len(missing) > 0 {
					recovered, err := s.recoverMissingPassages(ctx, collection, passageWhere, missing, passagesPerTopItem)
					if err != nil {
						return err
					}
					rows = append(rows, recovered...)
				}
			}
		} else {
			rows, exhausted, err = s.selectSparseGroupedPassages(ctx, collection, passageWhere, ranked, query, passageSelectionLimit(q, limit), stopTarget, densePassages, q, displayRows)
			if err != nil {
				return err
			}
		}
		chosen := make(map[candidateID]struct{}, len(rows))
		for _, row := range rows {
			if row.SegmentID == "" {
				continue
			}
			item, ok := items[rowCandidateKey(row, true)]
			if !ok {
				continue
			}
			c := row.candidate(false)
			c.Score = item.Score
			id := candidateKey(c, grouped)
			chosen[id] = struct{}{}
			// On equal scores keep the passage chosen before the refill.
			if prev, ok := sparse[id]; !ok || c.Score > prev.Score {
				sparse[id] = c
				row.rememberDisplay(displayRows)
			}
		}
		if len(chosen) >= stopTarget || !more || depth >= maxItemPassages || exhausted {
			break
		}
	}
	return nil
}

func (s *Store) selectSparseGroupedPassages(ctx context.Context, collection string, passageWhere passageFilter, ranked []content.Candidate, query []passageTerms, selectK, minTotal int, densePassages func() map[candidateID]content.Candidate, q retrieval.Request, displayRows map[displayRowID]itemRow) ([]itemRow, bool, error) {
	topCount := min(len(ranked), selectK)
	top := ranked[:topCount]
	tail := ranked[topCount:]

	var denseMap map[candidateID]content.Candidate
	if densePassages != nil {
		// Waiting for the dense leg lets allDense skip the sparse top-passage
		// scan on compact indexes, reducing measured hybrid RPCs from 5.56 to
		// 4.00 and p95 latency by 34% to 40%.
		denseMap = densePassages()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	// A dense representative can supply every top item without a passage
	// scan. For partial coverage, retain the full Version filter: removing
	// just some Versions could move the old shared scan's cutoff within a
	// high-passage Version, changing its representative.
	allDense := len(top) > 0
	for _, c := range top {
		if _, ok := denseMap[candidateKey(c, true)]; !ok {
			allDense = false
			break
		}
	}

	var topRows []itemRow
	var inline bool
	topLimit := topPassageScanLimit(len(top))
	if len(top) > 0 && !allDense {
		topPin := versionFilter(top)
		topRows, inline = s.smallSparsePassageWindow(ctx, collection, passageWhere, topPin, len(top), topLimit)
		if !inline && len(top) > maxInlineSparseVersions && s.grpc != nil && topLimit <= maxTopKPassageScan && slices.Equal(q.Modalities, []string{"image"}) &&
			!slices.Contains(s.cachedDisplayFields(collection), compactDisplayProperty) {
			topRows, inline = s.photoSparsePassageWindow(ctx, collection, and(passageWhere.exact, topPin), topLimit)
		}
		if !inline {
			var err error
			topRows, err = s.searchPinnedPassages(ctx, collection, passageWhere, topPin, passageOrder, topLimit, len(top), false)
			if err != nil {
				return nil, false, err
			}
		}
	}
	best, ambiguous := groupPassageRows(topRows)
	for _, c := range top {
		key := candidateKey(c, true)
		if d, ok := denseMap[key]; ok {
			delete(ambiguous, key)
			if _, present := best[key]; !present {
				best[key] = itemRow{SegmentID: d.SegmentID, GenerationID: d.GenerationID, VersionID: d.VersionID}
			}
		}
	}
	if inline {
		for key, group := range ambiguous {
			best[key] = pickBestPassage(group, query)
		}
		clear(ambiguous)
		if q.IncludeLead {
			for _, row := range topRows {
				row.rememberDisplay(displayRows)
			}
		}
	}

	// If a high-passage version filled the shared segmentId-ordered scan cap,
	// recover omitted top-ranked versions individually so none are starved.
	if topLimit > 0 && len(topRows) == topLimit {
		if missingTop := missingCandidates(top, best); len(missingTop) > 0 {
			recovered, err := s.recoverMissingPassages(ctx, collection, passageWhere, missingTop, passagesPerTopItem)
			if err != nil {
				return nil, false, err
			}
			addPassageRows(best, ambiguous, recovered)
			for key := range denseMap {
				delete(ambiguous, key)
			}
		}
	}

	topCovered := 0
	for _, c := range top {
		if _, ok := best[candidateKey(c, true)]; ok {
			topCovered++
		}
	}

	var tailNeed []content.Candidate
	for _, c := range tail {
		key := candidateKey(c, true)
		if denseMap != nil {
			if d, ok := denseMap[key]; ok {
				best[key] = itemRow{SegmentID: d.SegmentID, GenerationID: d.GenerationID, VersionID: d.VersionID}
				continue
			}
		}
		tailNeed = append(tailNeed, c)
	}

	var exhausted bool
	// Skip tail passage scans once topCovered already satisfies selectK and
	// the caller's requested candidate count (minTotal). Tail items that also
	// matched dense were already populated from denseMap above.
	needTail := len(tailNeed) > 0 && (topCovered < selectK || len(best) < minTotal)
	if needTail {
		tailLimit := tailPassageScanLimit(len(tailNeed))
		tailPin := versionFilter(tailNeed)
		fetchTail := func(tailCtx context.Context, perMissing int) (map[candidateID]itemRow, map[candidateID][]itemRow, error) {
			tailRows, err := s.searchPinnedPassages(tailCtx, collection, passageWhere, tailPin, passageOrder, tailLimit, len(tailNeed), false)
			if err != nil {
				return nil, nil, err
			}
			tailBest, tailAmbiguous := groupPassageRows(tailRows)
			if len(tailRows) == tailLimit {
				if missingTail := missingCandidates(tailNeed, tailBest); len(missingTail) > 0 {
					recovered, err := s.recoverMissingPassages(tailCtx, collection, passageWhere, missingTail, perMissing)
					if err != nil {
						return nil, nil, err
					}
					addPassageRows(tailBest, tailAmbiguous, recovered)
				}
			}
			return tailBest, tailAmbiguous, nil
		}
		if topCovered >= selectK {
			var tailBest map[candidateID]itemRow
			var textExhausted bool
			group, gctx := errgroup.WithContext(ctx)
			goRecover(gctx, group, "resolve_ambiguous_passages", func() error {
				var err error
				textExhausted, err = s.resolveAmbiguousPassages(gctx, collection, passageWhere, best, ambiguous, query)
				return err
			})
			goRecover(gctx, group, "fetch_tail_passages", func() error {
				var err error
				tailBest, _, err = fetchTail(gctx, 1)
				return err
			})
			if err := group.Wait(); err != nil {
				return nil, false, err
			}
			exhausted = textExhausted
			for key, row := range tailBest {
				if _, ok := best[key]; !ok {
					best[key] = row
				}
			}
		} else {
			tailBest, tailAmbiguous, err := fetchTail(ctx, passagesPerTopItem)
			if err != nil {
				return nil, false, err
			}
			for _, c := range tail {
				key := candidateKey(c, true)
				if _, already := best[key]; already {
					if topCovered < selectK {
						topCovered++
					}
					continue
				}
				row, ok := tailBest[key]
				if !ok {
					continue
				}
				best[key] = row
				if topCovered < selectK {
					if g := tailAmbiguous[key]; len(g) > 0 {
						ambiguous[key] = g
					}
					topCovered++
				}
			}
			textExhausted, err := s.resolveAmbiguousPassages(ctx, collection, passageWhere, best, ambiguous, query)
			if err != nil {
				return nil, false, err
			}
			exhausted = textExhausted
		}
	} else {
		textExhausted, err := s.resolveAmbiguousPassages(ctx, collection, passageWhere, best, ambiguous, query)
		if err != nil {
			return nil, false, err
		}
		exhausted = textExhausted
	}

	selected := make([]itemRow, 0, len(best))
	for _, row := range best {
		selected = append(selected, row)
	}
	return selected, exhausted, nil
}

// Read text with the ordered image window when the version count exceeds
// smallSparsePassageWindow and the collection cannot use the compact display
// read. Image modality alone cannot prove that existing passages have identical
// text, so run the same scorer. A full window or duplicate segment IDs require
// the existing metadata scan and pinned text read.
func (s *Store) photoSparsePassageWindow(ctx context.Context, collection string, where filter, limit int) ([]itemRow, bool) {
	rows, err := s.searchRows(ctx, collection, searchBranch{}, where, passageOrder, limit, true, true)
	if err != nil || len(rows) >= limit {
		return nil, false
	}
	seen := make(map[candidateID]struct{}, len(rows))
	for _, row := range rows {
		key := rowCandidateKey(row, false)
		if _, dup := seen[key]; dup {
			return nil, false
		}
		seen[key] = struct{}{}
	}
	return rows, true
}

func itemBM25(p *itemPartition, query string, match *retrieval.KeywordMatch) []searchBranch {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	analyzedQuery := make(map[string]string, len(p.analyzers))
	for _, a := range p.analyzers {
		if text := a.Analyze(query); strings.TrimSpace(text) != "" {
			analyzedQuery[a.Name] = text
		}
	}
	// Only include fields on the raw branch when they have no registered
	// analyzer or their analyzer dropped every query token (for example, an
	// all-stopword query), matching itemPassageTerms and preventing raw
	// stopword matches from masking analyzed stemming.
	var rawProps []string
	for _, f := range p.fields {
		if _, ok := keywords.Lookup(f.Analyzer); !ok || analyzedQuery[f.Analyzer] == "" {
			rawProps = append(rawProps, itemProperty(f)+"^"+strconv.Itoa(f.EffectiveBoost()))
		}
	}
	var branches []searchBranch
	if len(rawProps) > 0 {
		branches = append(branches, searchBranch{mode: "lexical", query: query, properties: rawProps, match: match})
	}
	for _, a := range p.analyzers {
		text := analyzedQuery[a.Name]
		if text == "" {
			continue
		}
		var props []string
		for _, f := range p.fields {
			if f.Analyzer != a.Name {
				continue
			}
			props = append(props, analyzedProperty(f, a)+"^"+strconv.Itoa(f.EffectiveBoost()))
		}
		if len(props) > 0 {
			branches = append(branches, searchBranch{mode: "lexical", query: text, properties: props, match: match})
		}
	}
	return branches
}

func (s *Store) itemDense(ctx context.Context, collection string, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, limit int, grouped bool, displayRows map[displayRowID]itemRow) (map[candidateID]content.Candidate, error) {
	where, matched, err := s.itemWhereMatched(ctx, routes, scope, q, "vector")
	if err != nil || !matched {
		return nil, err
	}
	target := ""
	for _, r := range routes {
		space := q.Space
		if space == "" {
			space = r.Generation.SpaceID
		}
		name := s.VectorName(r.Generation, space)
		if target != "" && target != name {
			return nil, errors.New("routes store different vectors")
		}
		target = name
		if err := s.ensureVectors(ctx, r.Generation); err != nil {
			return nil, err
		}
	}
	vector, err := q.QueryVector(ctx)
	if err != nil {
		return nil, err
	}
	branch := searchBranch{mode: "semantic", vector: vector, target: target}
	dense := make(map[candidateID]content.Candidate, limit)
	maxDepth := limit
	startDepth := limit
	if grouped {
		maxDepth = min(maxItemPassages, max(limit, min(maxDensePassageScan, max(minDensePassageScan, limit*4))))
		startDepth = min(maxDepth, limit*2)
	}
	fetched := max(startDepth, min(maxDepth, minDensePassageScan))
	// The shared legacy collection can hold one Version in several generations.
	if grouped && s.grpc != nil && len(routes) == 1 {
		smallSemantic := q.Mode == "semantic" && limit < minDensePassageScan/2
		// Hybrid needs the original passage ladder. Relative score uses the
		// range of that window, and a lower-ranked dense group can still
		// contribute through a sparse match in ranked fusion. Keep the
		// wider initial read for short windows to preserve the ANN prefix.
		shortHybridGrouping := q.Mode == "hybrid" && startDepth >= minHybridGroupingScan && startDepth < fetched
		if smallSemantic || shortHybridGrouping || startDepth == fetched {
			depth := fetched
			if shortHybridGrouping {
				depth = startDepth
			}
			checkPassageTies := smallSemantic || (q.Mode == "hybrid" && depth >= minHybridGroupingScan)
			// searchCollection keeps only the top K of a semantic answer;
			// fusion and an unbounded K consume the whole grouped pool.
			wholePool := q.Mode != "semantic" || q.K <= 0
			byVersion, err := s.itemDenseGrouped(ctx, collection, branch, where, limit, depth, maxDepth, smallSemantic, checkPassageTies, wholePool, displayRows)
			if !errors.Is(err, errGroupByUnavailable) {
				return byVersion, err
			}
			if smallSemantic {
				startDepth = fetched
			}
		}
	}
	// The passages of a depth are the best first of a deeper request, so one
	// request of firstDepth answers the first depths of the doubling ladder
	// from its prefix: the same candidates as a request per depth, in one
	// round trip. A deeper request is made only when the ladder passes a
	// full answer.
	var rows []itemRow
	// Removing the full-corpus ACL bitmap can move the query from a flat
	// scan to HNSW. A wider limit raises dynamic ef. Group on segment ID
	// so Weaviate returns only the top hits from that wider search.
	const unfilteredPassageScan = 48
	visibilityFilters, _ := ctx.Value(routeVisibilityKey{}).(map[string]filter)
	unfiltered := !grouped && len(visibilityFilters) > 0 && s.grpc != nil && where.operator == 0 && fetched < unfilteredPassageScan
	if unfiltered && q.Mode == "hybrid" {
		// Widen HNSW's search while still feeding the original K-passage
		// prefix to fusion so its normalization window stays the same.
		fetched = unfilteredPassageScan
	}
	if unfiltered && q.Mode == "semantic" {
		fetched = unfilteredPassageScan
		bySegment := branch
		bySegment.groupBy = "segmentId"
		bySegment.groupCount = min(fetched, limit+2)
		rows, err = s.searchRankedPassages(ctx, collection, bySegment, where, fetched)
		cappedTie := err == nil && bySegment.groupCount < fetched &&
			len(rows) == bySegment.groupCount && groupCapCouldHideTie(rows, limit)
		if errors.Is(err, errGroupByUnavailable) || cappedTie {
			rows, err = s.searchRankedPassages(ctx, collection, branch, where, fetched)
		}
		startDepth = fetched
	} else {
		rows, err = s.searchRankedPassages(ctx, collection, branch, where, fetched)
	}
	if err != nil {
		return nil, err
	}
	next := 0
	for depth := startDepth; ; depth = min(maxDepth, depth*2) {
		if depth > fetched && len(rows) == fetched {
			if rows, err = s.searchRankedPassages(ctx, collection, branch, where, depth); err != nil {
				return nil, err
			}
			fetched = depth
		}
		end := min(depth, len(rows))
		for _, r := range rows[next:end] {
			if r.SegmentID != "" {
				keepBest(dense, r.candidate(true), grouped)
				r.rememberDisplay(displayRows)
			}
		}
		next = end
		if !grouped || len(dense) >= limit || len(rows) < depth || depth >= maxDepth {
			return dense, nil
		}
	}
}

// Weaviate applies the passage depth before grouping. Relative score fusion
// keeps every group in the returned passage window to retain its score range.
func (s *Store) itemDenseGrouped(ctx context.Context, collection string, branch searchBranch, where filter, limit, depth, maxDepth int, capped, checkPassageTies, wholePool bool, displayRows map[displayRowID]itemRow) (map[candidateID]content.Candidate, error) {
	branch.groupBy = "versionId"
	if checkPassageTies {
		// A runner-up lets us detect ties hidden by one passage per group.
		branch.groupSize = 2
	}
	initialDepth := depth
	// A short group reply can represent a full page of passages; continue
	// the ladder until enough versions are found or the budget is exhausted.
	for ; ; depth = min(maxDepth, depth*2) {
		branch.groupCount = depth
		if capped {
			branch.groupCount = limit + 2
		}
		rows, err := s.searchRankedPassages(ctx, collection, branch, where, depth)
		if err != nil {
			return nil, err
		}
		if capped && len(rows) == branch.groupCount && groupCapCouldHideTie(rows, limit) {
			return nil, errGroupByUnavailable
		}
		// A serving tenant uses one shard. Its first full hybrid window
		// shares the raw ANN depth, so a worse leader proves the entire
		// interior tie is visible. Fusion consumes the whole pool, so
		// keep the fallback at the lowest score. Short and expanded
		// windows can use different raw depths. Across shards, groups
		// and raw passages are merged under different limits.
		boundaryOnly := !capped && checkPassageTies && tenantFrom(ctx) != "" &&
			depth == initialDepth && depth >= minDensePassageScan && len(rows) >= limit
		if boundaryOnly && worstGroupScoreCount(rows) > 1 {
			return nil, errGroupByUnavailable
		}
		dense := make(map[candidateID]content.Candidate, len(rows))
		for _, row := range rows {
			candidate := row.candidate(true)
			key := candidateKey(candidate, true)
			if _, duplicate := dense[key]; duplicate {
				return nil, errGroupByUnavailable
			}
			dense[key] = candidate
		}
		if !capped && !boundaryOnly && groupTieCouldCrossCutoff(rows, limit, wholePool) {
			// Preserve the original tie handling for the fusion pool.
			return nil, errGroupByUnavailable
		}
		for _, row := range rows {
			row.rememberDisplay(displayRows)
		}
		if len(dense) >= limit || len(dense) == 0 || depth >= maxDepth {
			return dense, nil
		}
	}
}

// Weaviate keeps the groups with the best minimum distances. An omitted
// group can at best tie the worst retained score. When K ranks strictly
// better than that score, Go can order any ties among the returned groups.
func groupCapCouldHideTie(rows []itemRow, limit int) bool {
	return len(rows)-worstGroupScoreCount(rows) < limit
}

// groupTieCouldCrossCutoff reports a tie between returned group leaders that
// the raw passage window could resolve differently from the grouped reply.
// Go orders the returned groups deterministically (ordered), so a tie only
// matters where a group could fall on either side of a cutoff:
//   - at the worst retained score, where the passage depth or group cap
//     decides which tied groups are kept. That matters when the caller uses
//     the whole pool (fusion, or no K cut), or when the tie reaches into
//     the top limit;
//   - across the top-limit boundary (ranks limit and limit+1), where a merge
//     across shards can place the raw window's cutoff, and where the final
//     K cut orders equal scores by segment ID across partitions.
//
// Any other tie scores strictly better than the worst retained leader, so
// every raw read of the same depth holds both tied groups and the same
// leaders, and the tie order comes from Go. Coarse quantized (RQ-8)
// distances make such interior ties common in deep windows, where each one
// used to rerun the whole read ungrouped at the same depth.
func groupTieCouldCrossCutoff(rows []itemRow, limit int, wholePool bool) bool {
	if len(rows) < 2 {
		return false
	}
	if worst := worstGroupScoreCount(rows); worst > 1 && (wholePool || len(rows)-worst < limit) {
		return true
	}
	if limit <= 0 || len(rows) <= limit {
		return false
	}
	scores := make([]float64, len(rows))
	for i, row := range rows {
		// Matches row.candidate(true), which ranks the groups.
		scores[i] = row.candidate(true).Score
	}
	slices.SortFunc(scores, func(a, b float64) int { return cmp.Compare(b, a) })
	return scores[limit-1] == scores[limit]
}

func worstGroupScoreCount(rows []itemRow) int {
	worst := math.Inf(1)
	ties := 0
	for _, row := range rows {
		// Native grouping requires a distance for every returned leader.
		score := 1 - row.distanceVal
		if score < worst {
			worst, ties = score, 0
		}
		if score == worst {
			ties++
		}
	}
	return ties
}

func fuseItems(sparse, dense map[candidateID]content.Candidate, alpha float64, fusion string, grouped bool) []content.Candidate {
	out := make(map[candidateID]content.Candidate, max(len(sparse), len(dense)))
	for _, leg := range []struct {
		pool   map[candidateID]content.Candidate
		weight float64
		dense  bool
	}{{sparse, 1 - alpha, false}, {dense, alpha, true}} {
		rows := ordered(leg.pool)
		if len(rows) == 0 || leg.weight == 0 {
			continue
		}
		lo, hi := rows[len(rows)-1].Score, rows[0].Score
		for i, c := range rows {
			score := 1.0
			if fusion == retrieval.FusionRanked {
				score = 1 / float64(60+i+1)
			} else if hi != lo {
				score = (c.Score - lo) / (hi - lo)
			}
			key := candidateKey(c, grouped)
			prev, ok := out[key]
			if ok {
				if leg.dense {
					c.Score = prev.Score
				} else {
					c = prev
				}
			} else {
				c.Score = 0
			}
			c.Score += leg.weight * score
			out[key] = c
		}
	}
	return ordered(out)
}

// Search queries routes in partitions that one index request can rank
// together: by recipe (item keywords or passages) and, for a vector search,
// by the named vector that stores the space, which differs between
// generations built with different index settings.
func (s *Store) searchCollection(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	out, displayRows, err := s.rankCollection(ctx, routes, scope, q)
	if err != nil {
		return nil, err
	}
	s.attachCollectionDisplay(ctx, routes, scope, q, out, displayRows)
	return out, nil
}

// attachCollectionDisplay loads display payloads for the final candidate
// window of an item-keyword generation, reusing rows ranking returned.
func (s *Store) attachCollectionDisplay(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, out []content.Candidate, displayRows map[displayRowID]itemRow) {
	if len(out) == 0 {
		return
	}
	for _, route := range routes {
		g := route.Generation
		if g.ItemKeywordsProjected {
			s.loadCandidateDisplay(ctx, g.Collection, scope.Organization, out, displayRows, q.IncludeLead)
			return
		}
	}
}

// rankCollection ranks routes of one collection, without display payloads,
// and returns the rows ranking read that can carry them.
func (s *Store) rankCollection(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, map[displayRowID]itemRow, error) {
	if len(routes) == 0 {
		return nil, nil, errors.New("projection route missing")
	}
	type partition struct {
		item   bool
		routes []retrieval.Route
	}
	partitions := map[string]*partition{}
	var keys []string
	for _, r := range routes {
		// Partitions are merged, so every route must share one collection.
		if r.Generation.Collection != routes[0].Generation.Collection {
			return nil, nil, errors.New("invalid projection route")
		}
		item := r.Generation.ItemKeywordsProjected && q.Field != retrieval.FieldLexical
		key := strconv.FormatBool(item)
		if q.Mode != "lexical" {
			space := q.Space
			if space == "" {
				space = r.Generation.SpaceID
			}
			key += "/" + s.VectorName(r.Generation, space)
		}
		if partitions[key] == nil {
			partitions[key] = &partition{item: item}
			keys = append(keys, key)
		}
		partitions[key].routes = append(partitions[key].routes, r)
	}
	sort.Strings(keys)
	var out []content.Candidate
	displayRows := make(map[displayRowID]itemRow)
	// Each partition's BM25 and hybrid scores are normalized over its own
	// candidates (item and passage BM25 also score different populations).
	// Reciprocal ranks put mixed partitions on a common scale without
	// reapplying hybrid alpha. Semantic scores are 1 minus the distance in
	// one space, comparable as they are.
	mixedRanks := len(keys) > 1 && q.Mode != "semantic"
	for _, key := range keys {
		p := partitions[key]
		var rows []content.Candidate
		var err error
		if p.item {
			rows, err = s.itemSearch(ctx, p.routes, scope, q, displayRows)
		} else {
			if len(q.RecordIDs) > 0 {
				for _, r := range p.routes {
					if !r.Generation.ItemKeywordsProjected {
						return nil, nil, retrieval.ErrMetadataFilterUnavailable
					}
				}
			}
			rows, err = s.searchLegacy(ctx, p.routes, scope, q)
		}
		if err != nil {
			return nil, nil, err
		}
		if mixedRanks {
			rows = retrieval.NormalizeCandidateRanks(rows)
		}
		out = append(out, rows...)
	}
	slices.SortStableFunc(out, compareRanked)
	if q.K > 0 && len(out) > q.K {
		out = out[:q.K]
	}
	return out, displayRows, nil
}

// compareRanked is the final order of a collection's candidates: higher score
// first, then segment id. Equal candidates keep their order (stable sorts),
// so sub-tenant merges use it to rank exactly as one tenant would.
func compareRanked(a, b content.Candidate) int {
	if a.Score != b.Score {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0 // NaN stays unordered, as it always was.
	}
	return strings.Compare(a.SegmentID, b.SegmentID)
}
