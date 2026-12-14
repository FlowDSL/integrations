package nodes

import (
	"context"
	"errors"
	"fmt"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/sheets"
)

// newSheets opens the Sheets client for a resolved account (tests point it
// at a fake Sheets API).
var newSheets = func(a connect.Account) (*sheets.Client, error) { return sheets.New(a) }

// sheetTarget reads the spreadsheet and sheet settings. They are settings,
// set when the owner picks the spreadsheet, never packet fields: nothing a
// run carries can point the node at another file.
func sheetTarget(s node.Settings) (sheets.Target, error) {
	id, _ := s.GetString("spreadsheetId")
	tab, _ := s.GetString("sheet")
	if id == "" {
		return sheets.Target{}, node.NewNodeError(node.ErrCodeValidation, `setting "spreadsheetId" is required: pick a spreadsheet`, nil)
	}
	if tab == "" {
		return sheets.Target{}, node.NewNodeError(node.ErrCodeValidation, `setting "sheet" is required: the tab's name`, nil)
	}
	return sheets.Target{SpreadsheetID: id, Sheet: tab}, nil
}

// sheetsClient resolves the account and checks it is a Google spreadsheet
// account.
func sheetsClient(ctx context.Context, d Deps, profileID string) (*sheets.Client, error) {
	a, err := resolve(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	if a.Kind != connect.KindSpreadsheet || a.Provider != connect.Google {
		return nil, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a connected Google Sheets account`, nil)
	}
	c, err := newSheets(a)
	if err != nil {
		return nil, sheetsError(ctx, d, profileID, err)
	}
	return c, nil
}

// sheetsError classifies what only Sheets returns, then the shared cases.
func sheetsError(ctx context.Context, d Deps, profileID string, err error) error {
	var inv *sheets.InvalidError
	var ge *sheets.Error
	switch {
	case errors.Is(err, sheets.ErrNotPicked):
		return node.NewNodeError(node.ErrCodeValidation, "the spreadsheet is not one the owner picked for this account: pick it again", err)
	case errors.As(err, &inv):
		return node.NewNodeError(node.ErrCodeValidation, inv.Error(), err)
	case errors.As(err, &ge) && ge.NotFound():
		return node.NewNodeError(node.ErrCodePermanent, "the spreadsheet or its tab is not there for this app: deleted, renamed, or no longer shared; pick it again", err)
	case errors.As(err, &ge) && ge.Forbidden():
		return node.NewNodeError(node.ErrCodePermanent, "the owner can't do this in the spreadsheet (view only?)", err)
	}
	return classify(ctx, d, profileID, err)
}

// SheetsReadRows is flowdsl/sheets-read-rows: SheetRowsRequested →
// SheetRows. It reads rows of one sheet of a spreadsheet the owner picked.
type SheetsReadRows struct {
	deps    Deps
	account string
	target  sheets.Target
	opts    sheets.ReadOptions
}

func (*SheetsReadRows) NodeID() string      { return "flowdsl/sheets-read-rows" }
func (*SheetsReadRows) OperationID() string { return "sheets_read_rows" }

func (h *SheetsReadRows) Init(s node.Settings) (err error) {
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.target, err = sheetTarget(s); err != nil {
		return err
	}
	h.opts.HeaderRow = boolSetting(s, "headerRow", true)
	if h.opts.MaxRows, err = intSetting(s, "maxRows", 100, 1, sheets.MaxReadRows); err != nil {
		return err
	}
	if h.opts.MaxColumns, err = intSetting(s, "maxColumns", 26, 1, sheets.MaxColumns); err != nil {
		return err
	}
	h.opts.MaxCellChars, err = intSetting(s, "maxCellChars", 1000, 1, sheets.MaxCellChars)
	return err
}

func (h *SheetsReadRows) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.SheetRowsRequested](in, "SheetRowsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if req.FromRow < 0 {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input SheetRowsRequested: fromRow must be 1 or more", nil)
	}
	c, err := sheetsClient(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	o := h.opts
	o.FromRow = req.FromRow
	rows, err := c.ReadRows(ctx, h.target, o)
	if err != nil {
		return node.NodeOutput{}, sheetsError(ctx, h.deps, h.account, err)
	}
	return emit("SheetRows", rows)
}

// SheetsAppendRow is flowdsl/sheets-append-row: SheetRowRequested →
// SheetRowAdded. It adds one row to a sheet of a spreadsheet the owner
// picked; with a key column, never the same key twice.
type SheetsAppendRow struct {
	deps    Deps
	account string
	target  sheets.Target
	opts    sheets.AppendOptions
}

func (*SheetsAppendRow) NodeID() string      { return "flowdsl/sheets-append-row" }
func (*SheetsAppendRow) OperationID() string { return "sheets_append_row" }

func (h *SheetsAppendRow) Init(s node.Settings) (err error) {
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.target, err = sheetTarget(s); err != nil {
		return err
	}
	if col, _ := s.GetString("keyColumn"); col != "" {
		n := sheets.ColumnNumber(col)
		if n < 1 || n > sheets.MaxColumns {
			return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf(`setting "keyColumn" must be a column from A to %s`, sheets.Column(sheets.MaxColumns)), nil)
		}
		h.opts.KeyColumn = n
	}
	return nil
}

func (h *SheetsAppendRow) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.SheetRowRequested](in, "SheetRowRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("SheetRowRequested", map[string]string{"idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	c, err := sheetsClient(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	added, err := c.AppendRow(ctx, h.target, req, h.opts)
	if err != nil {
		return node.NodeOutput{}, sheetsError(ctx, h.deps, h.account, err)
	}
	return emit("SheetRowAdded", added)
}

// CheckAppendRow checks a packet as SheetsAppendRow would, without calling
// Google: values (1 to 100 cells of text, numbers, true/false or null) and,
// with keyColumn set, a key column after the last value. A host's dry run
// calls it, so a test fails where the live run would. The idempotencyKey may
// be missing here: hosts fill it from the step's own key before the live call.
func CheckAppendRow(s node.Settings, p node.Packet) error {
	d := p.Data()
	vals, ok := d["values"].([]any)
	if !ok {
		if d["values"] == nil {
			return node.NewNodeError(node.ErrCodeValidation, "input SheetRowRequested: values is required", nil)
		}
		return node.NewNodeError(node.ErrCodeValidation, "input SheetRowRequested: values must be a list", nil)
	}
	r := packet.SheetRowRequested{Values: vals}
	r.IdempotencyKey, _ = d["idempotencyKey"].(string)
	if r.IdempotencyKey == "" {
		r.IdempotencyKey = "dry-run-key"
	}
	var o sheets.AppendOptions
	if col, _ := s.GetString("keyColumn"); col != "" {
		o.KeyColumn = sheets.ColumnNumber(col)
	}
	if _, err := sheets.RowFor(r, o); err != nil {
		return node.NewNodeError(node.ErrCodeValidation, err.Error(), err)
	}
	return nil
}
