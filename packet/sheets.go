package packet

// SheetRowsRequested asks flowdsl/sheets-read-rows for the rows of the sheet
// its settings name. The spreadsheet and sheet are settings, never fields
// here, so nothing a run carries can point the node at another file.
type SheetRowsRequested struct {
	// FromRow is the sheet's row number of the first row to read. Zero: the
	// first row after the header row (or row 1 without one).
	FromRow int `json:"fromRow,omitempty"`
}

// SheetRows is what flowdsl/sheets-read-rows read: cell texts as the sheet
// shows them, never formulas.
type SheetRows struct {
	SpreadsheetID string     `json:"spreadsheetId"`
	Sheet         string     `json:"sheet"`
	Headers       []string   `json:"headers,omitempty"`
	Rows          []SheetRow `json:"rows"`
	// More is true when the sheet has rows after the last one returned;
	// NextRow is then the row number to read from next.
	More    bool `json:"more"`
	NextRow int  `json:"nextRow,omitempty"`
	// CellsCut counts the cells whose text was longer than the limit and
	// was cut.
	CellsCut int `json:"cellsCut"`
}

// SheetRow is one row: its row number in the sheet and its cells from
// column A, without the empty cells at its end.
type SheetRow struct {
	Row    int      `json:"row"`
	Values []string `json:"values"`
}

// SheetRowRequested is one row for flowdsl/sheets-append-row to add. Values
// go in columns A, B, C… in order; each is text, a number, true/false or
// null (an empty cell). Text is written as text, never as a formula.
type SheetRowRequested struct {
	Values         []any  `json:"values"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// SheetRowAdded is the row flowdsl/sheets-append-row added, or found
// already added by an earlier try with the same key.
type SheetRowAdded struct {
	SpreadsheetID string `json:"spreadsheetId"`
	Sheet         string `json:"sheet"`
	// Row is the row's number in the sheet when it was added or found.
	// Rows move when people sort or insert, so it is a hint, not an id.
	Row          int  `json:"row"`
	AlreadyAdded bool `json:"alreadyAdded"`
}
