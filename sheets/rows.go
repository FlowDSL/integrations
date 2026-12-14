package sheets

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/flowdsl/integrations/packet"
)

// ReadOptions bound one read.
type ReadOptions struct {
	// HeaderRow: row 1 holds the column names; it is returned apart, and
	// reading starts at row 2 unless FromRow says otherwise.
	HeaderRow bool
	// FromRow is the first row to read (1-based). Zero: row 2 with a header
	// row, else row 1.
	FromRow int
	// MaxRows is the most rows returned, 1 to MaxReadRows.
	MaxRows int
	// MaxColumns is the most columns read from A, 1 to MaxColumns.
	MaxColumns int
	// MaxCellChars cuts each cell's text, 1 to MaxCellChars.
	MaxCellChars int
}

// ReadRows reads rows of one sheet of a picked spreadsheet, as the sheet
// shows them (FORMATTED_VALUE: never formulas). One request (values:batchGet).
// Rows with no text in any cell are left out; More and NextRow tell whether
// the sheet goes on after the last row returned.
func (c *Client) ReadRows(ctx context.Context, t Target, o ReadOptions) (packet.SheetRows, error) {
	if err := c.check(t); err != nil {
		return packet.SheetRows{}, err
	}
	if o.MaxRows < 1 || o.MaxRows > MaxReadRows {
		return packet.SheetRows{}, &InvalidError{Reason: fmt.Sprintf("rows to read must be 1 to %d", MaxReadRows)}
	}
	if o.MaxColumns < 1 || o.MaxColumns > MaxColumns {
		return packet.SheetRows{}, &InvalidError{Reason: fmt.Sprintf("columns to read must be 1 to %d", MaxColumns)}
	}
	if o.MaxCellChars < 1 || o.MaxCellChars > MaxCellChars {
		return packet.SheetRows{}, &InvalidError{Reason: fmt.Sprintf("characters per cell must be 1 to %d", MaxCellChars)}
	}
	from := o.FromRow
	if from == 0 {
		from = 1
		if o.HeaderRow {
			from = 2
		}
	}
	if from < 1 || from > math.MaxInt32-MaxReadRows-1 {
		return packet.SheetRows{}, &InvalidError{Reason: "fromRow must be 1 or more"}
	}
	last := Column(o.MaxColumns)
	// One row more than asked, to know whether the sheet goes on.
	data := a1(t.Sheet, fmt.Sprintf("A%d:%s%d", from, last, from+o.MaxRows))
	q := url.Values{
		"majorDimension":    {"ROWS"},
		"valueRenderOption": {"FORMATTED_VALUE"},
	}
	if o.HeaderRow {
		q.Add("ranges", a1(t.Sheet, "A1:"+last+"1"))
	}
	q.Add("ranges", data)
	var resp struct {
		ValueRanges []struct {
			Range  string     `json:"range"`
			Values [][]string `json:"values"`
		} `json:"valueRanges"`
	}
	if err := c.call(ctx, http.MethodGet, []string{"spreadsheets", t.SpreadsheetID, "values"}, ":batchGet", q, nil, &resp); err != nil {
		return packet.SheetRows{}, err
	}
	want := 1
	if o.HeaderRow {
		want = 2
	}
	if len(resp.ValueRanges) != want {
		return packet.SheetRows{}, fmt.Errorf("sheets: values.batchGet answered %d ranges, want %d", len(resp.ValueRanges), want)
	}
	out := packet.SheetRows{SpreadsheetID: t.SpreadsheetID, Sheet: t.Sheet, Rows: []packet.SheetRow{}}
	cut := func(cells []string) []string {
		res := make([]string, 0, len(cells))
		for i, s := range cells {
			if i >= o.MaxColumns {
				break
			}
			if utf8.RuneCountInString(s) > o.MaxCellChars {
				s = string([]rune(s)[:o.MaxCellChars])
				out.CellsCut++
			}
			res = append(res, s)
		}
		for len(res) > 0 && res[len(res)-1] == "" {
			res = res[:len(res)-1]
		}
		return res
	}
	if o.HeaderRow {
		if hv := resp.ValueRanges[0].Values; len(hv) > 0 {
			out.Headers = cut(hv[0])
		}
	}
	// Google leaves out empty rows at the end of a range, but keeps empty
	// rows between others as [] so row numbers stay countable.
	rows := resp.ValueRanges[want-1].Values
	start := from
	if r, ok := firstRow(resp.ValueRanges[want-1].Range); ok {
		start = r
	}
	for i, cells := range rows {
		if i == o.MaxRows {
			out.More = true
			out.NextRow = start + i
			break
		}
		vals := cut(cells)
		if len(vals) == 0 {
			continue
		}
		out.Rows = append(out.Rows, packet.SheetRow{Row: start + i, Values: vals})
	}
	return out, nil
}

var rowRE = regexp.MustCompile(`![A-Z]+(\d+)`)

// firstRow is the first row number of an A1 range Google answered with,
// e.g. 'Sheet 1'!A2:C11 → 2. The sheet name may hold "!", so the last one
// is used.
func firstRow(r string) (int, bool) {
	m := rowRE.FindAllStringSubmatch(r, -1)
	if len(m) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(m[len(m)-1][1])
	return n, err == nil && n > 0
}

// AppendOptions say where the key goes.
type AppendOptions struct {
	// KeyColumn is the column (1-based) that holds each row's idempotency
	// key. Zero: no key column, so no check for a row already added.
	KeyColumn int
}

// AppendRow adds one row after the sheet's table (values.append,
// INSERT_ROWS, RAW). With a key column, the column is read first (one
// read) and a row whose key is already there is not added again.
func (c *Client) AppendRow(ctx context.Context, t Target, r packet.SheetRowRequested, o AppendOptions) (packet.SheetRowAdded, error) {
	if err := c.check(t); err != nil {
		return packet.SheetRowAdded{}, err
	}
	row, err := RowFor(r, o)
	if err != nil {
		return packet.SheetRowAdded{}, err
	}
	out := packet.SheetRowAdded{SpreadsheetID: t.SpreadsheetID, Sheet: t.Sheet}
	if o.KeyColumn != 0 {
		col := Column(o.KeyColumn)
		var keys struct {
			Values [][]string `json:"values"`
		}
		q := url.Values{"majorDimension": {"COLUMNS"}, "valueRenderOption": {"FORMATTED_VALUE"}}
		if err := c.call(ctx, http.MethodGet, []string{"spreadsheets", t.SpreadsheetID, "values", a1(t.Sheet, col+":"+col)}, "", q, nil, &keys); err != nil {
			return packet.SheetRowAdded{}, err
		}
		if len(keys.Values) > 0 {
			for i, k := range keys.Values[0] {
				if k == r.IdempotencyKey {
					out.Row, out.AlreadyAdded = i+1, true
					return out, nil
				}
			}
		}
	}
	q := url.Values{
		"valueInputOption": {"RAW"},
		"insertDataOption": {"INSERT_ROWS"},
	}
	body := map[string]any{"majorDimension": "ROWS", "values": [][]any{row}}
	var resp struct {
		Updates struct {
			UpdatedRange string `json:"updatedRange"`
			UpdatedRows  int    `json:"updatedRows"`
		} `json:"updates"`
	}
	if err := c.call(ctx, http.MethodPost, []string{"spreadsheets", t.SpreadsheetID, "values", a1(t.Sheet, "A1")}, ":append", q, body, &resp); err != nil {
		return packet.SheetRowAdded{}, err
	}
	if resp.Updates.UpdatedRows > 1 {
		return out, fmt.Errorf("sheets: values.append changed %d rows, want 1", resp.Updates.UpdatedRows)
	}
	if r, ok := firstRow(resp.Updates.UpdatedRange); ok {
		out.Row = r
	}
	return out, nil
}

// RowFor checks a row as AppendRow would, before any request, and returns
// the cells it writes: the values from column A (null as an empty cell),
// then, with a key column, the key in that column. A host's dry run calls it
// so a test fails where the live run would.
func RowFor(r packet.SheetRowRequested, o AppendOptions) ([]any, error) {
	if len(r.Values) == 0 || len(r.Values) > MaxAppendValues {
		return nil, &InvalidError{Reason: fmt.Sprintf("a row has 1 to %d values", MaxAppendValues)}
	}
	n := len(r.Values)
	if o.KeyColumn != 0 {
		if o.KeyColumn < 1 || o.KeyColumn > MaxColumns {
			return nil, &InvalidError{Reason: fmt.Sprintf("key column must be A to %s", Column(MaxColumns))}
		}
		if o.KeyColumn <= len(r.Values) {
			return nil, &InvalidError{Reason: fmt.Sprintf("key column %s would overwrite value %d: put it after the last value", Column(o.KeyColumn), o.KeyColumn)}
		}
		if r.IdempotencyKey == "" {
			return nil, &InvalidError{Reason: "idempotencyKey is required with a key column"}
		}
		n = o.KeyColumn
	}
	row := make([]any, n)
	for i, v := range r.Values {
		switch x := v.(type) {
		case nil:
			row[i] = ""
		case string:
			if utf8.RuneCountInString(x) > MaxAppendChars {
				return nil, &InvalidError{Reason: fmt.Sprintf("value %d is longer than %d characters", i+1, MaxAppendChars)}
			}
			if !utf8.ValidString(x) {
				return nil, &InvalidError{Reason: fmt.Sprintf("value %d is not valid UTF-8", i+1)}
			}
			row[i] = x
		case bool:
			row[i] = x
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return nil, &InvalidError{Reason: fmt.Sprintf("value %d is not a finite number", i+1)}
			}
			row[i] = x
		case int:
			row[i] = x
		case int64:
			row[i] = x
		default:
			return nil, &InvalidError{Reason: fmt.Sprintf("value %d must be text, a number, true/false or null", i+1)}
		}
	}
	for i := len(r.Values); i < n; i++ {
		row[i] = ""
	}
	if o.KeyColumn != 0 {
		row[o.KeyColumn-1] = r.IdempotencyKey
	}
	return row, nil
}
