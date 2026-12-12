package weaviate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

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
	switch {
	case dense && r.hasDistance:
		score = 1 - r.distanceVal
	case dense && r.Additional.Distance != nil:
		score = 1 - *r.Additional.Distance
	case r.hasScore:
		score = r.scoreVal
	case r.Additional.Score != nil:
		score, _ = strconv.ParseFloat(*r.Additional.Score, 64)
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
	if branch.crop != nil {
		return s.searchCropTierRows(ctx, collection, branch, where, order, limit, item, text, extra, display)
	}
	if fan := shardFanoutFrom(ctx); fan != nil {
		return s.searchShardRows(ctx, fan, collection, branch, where, order, limit, item, text, extra, display)
	}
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

func (s *jsonStream) decodeAdditional(row *itemRow) error {
	return s.readObject(true, func(key []byte) error {
		switch string(key) {
		case "score":
			row.scoreVal, row.hasScore = 0, false
			if null, err := s.consumeNull(); null || err != nil {
				return err
			}
			raw, err := s.readStringBytes()
			if err != nil {
				return err
			}
			row.scoreVal, _ = strconv.ParseFloat(bytesAsString(raw), 64)
			row.hasScore = true
		case "distance":
			row.distanceVal, row.hasDistance = 0, false
			if null, err := s.consumeNull(); null || err != nil {
				return err
			}
			raw, err := s.readNumberBytes()
			if err != nil {
				return err
			}
			row.distanceVal, err = strconv.ParseFloat(bytesAsString(raw), 64)
			if err != nil {
				return errors.New(errInvalidJSONSyntax)
			}
			row.hasDistance = true
		default:
			return s.skipValue(0)
		}
		return nil
	})
}

func (s *jsonStream) decodeItemRow(wantItem, wantText bool, lastGenID *string) (itemRow, error) {
	var row itemRow
	err := s.readObject(true, func(key []byte) error {
		switch string(key) {
		case "segmentId":
			return s.readOptionalString(&row.SegmentID)
		case "generationId":
			if null, err := s.consumeNull(); null || err != nil {
				return err
			}
			raw, err := s.readStringBytes()
			if err != nil {
				return err
			}
			// Consecutive rows often share the same generation.
			if string(raw) != *lastGenID {
				*lastGenID = string(raw)
			}
			row.GenerationID = *lastGenID
			return nil
		case "versionId":
			if wantItem {
				return s.readOptionalString(&row.VersionID)
			}
		case itemKind:
			return s.readOptionalString(&row.Kind)
		case modalityProperty:
			return s.readOptionalString(&row.Modality)
		case passageText:
			if wantText {
				return s.readOptionalString(&row.Text)
			}
		case displayPayload:
			if wantText {
				return s.readOptionalString(&row.Display)
			}
		case compactDisplayProperty:
			if wantText {
				return s.readOptionalString(&row.CompactDisplay)
			}
		case "_additional":
			return s.decodeAdditional(&row)
		}
		return s.skipValue(0)
	})
	return row, err
}

func (s *jsonStream) decodeItemRowSlice(wantItem, wantText bool, limit int) ([]itemRow, error) {
	if null, err := s.consumeNull(); null || err != nil {
		return nil, err
	}
	if err := s.expectByte('['); err != nil {
		return nil, err
	}
	rows := []itemRow{}
	var lastGenID string
	err := s.members(']', func() error {
		row, err := s.decodeItemRow(wantItem, wantText, &lastGenID)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			rows = make([]itemRow, 0, min(max(limit, 8), 256))
		}
		rows = append(rows, row)
		return nil
	})
	return rows, err
}

func (s *jsonStream) hasGraphQLErrors() (bool, error) {
	if null, err := s.consumeNull(); null || err != nil {
		return false, err
	}
	if err := s.expectByte('['); err != nil {
		return false, err
	}
	hasErrors := false
	err := s.members(']', func() error {
		hasErrors = true
		return s.skipValue(0)
	})
	return hasErrors, err
}

func decodeItemRows(r io.Reader, collection string, wantItem, wantText bool, limit int) ([]itemRow, error) {
	s := acquireJSONStream(r)
	defer releaseJSONStream(s)

	var rows []itemRow
	var foundCollection, hasErrors bool
	readCollection := func(key []byte) error {
		if string(key) != collection {
			return s.skipValue(0)
		}
		foundCollection = true
		var err error
		rows, err = s.decodeItemRowSlice(wantItem, wantText, limit)
		return err
	}
	readData := func(key []byte) error {
		if string(key) != "Get" {
			return s.skipValue(0)
		}
		return s.readObject(true, readCollection)
	}
	err := s.readObject(false, func(key []byte) error {
		switch string(key) {
		case "errors":
			var err error
			hasErrors, err = s.hasGraphQLErrors()
			return err
		case "data":
			return s.readObject(true, readData)
		default:
			return s.skipValue(0)
		}
	})
	if err != nil {
		return nil, err
	}
	if hasErrors {
		return nil, errors.New("item projection query failed")
	}
	if !foundCollection {
		return nil, errors.New("item projection response missing")
	}
	return rows, nil
}
