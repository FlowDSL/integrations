package magento

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// StockLine is one product (and, with inventory by source, one source) at
// or below the asked quantity.
type StockLine struct {
	SKU      string  `json:"sku"`
	Name     string  `json:"name,omitempty"`
	Quantity float64 `json:"quantity"`
	Source   string  `json:"source,omitempty"`
	InStock  bool    `json:"inStock"`
	// Level is the product's own "notify for quantity below" level, when
	// the store keeps one for it (single stock, not the store default);
	// 0 otherwise.
	Level      float64           `json:"level,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// StockLevels is LowStock's answer. Inventory is "sources" (Magento's
// inventory by source) or "single".
type StockLevels struct {
	CheckedAt time.Time   `json:"checkedAt"`
	AtOrBelow float64     `json:"atOrBelow"`
	Inventory string      `json:"inventory"`
	Items     []StockLine `json:"items"`
	Truncated bool        `json:"truncated"`
}

// StockOptions limit LowStock: at most MaxItems lines, only SKUs when given,
// and the product attributes to copy (e.g. a supplier).
type StockOptions struct {
	SKUs       []string
	MaxItems   int
	Attributes []string
}

// SourceItemInterface (magento/inventory, InventoryApi): sku, source_code,
// quantity, status (1 in stock).
type mSourceItem struct {
	SKU        string      `json:"sku"`
	SourceCode string      `json:"source_code"`
	Quantity   json.Number `json:"quantity"`
	Status     json.Number `json:"status"`
}

// StockItemInterface (CatalogInventory): product_id, qty, is_in_stock. It
// has no sku; names and skus come from the products.
type mStockItem struct {
	ProductID               json.Number `json:"product_id"`
	Qty                     json.Number `json:"qty"`
	IsInStock               bool        `json:"is_in_stock"`
	NotifyStockQty          json.Number `json:"notify_stock_qty"`
	UseConfigNotifyStockQty bool        `json:"use_config_notify_stock_qty"`
}

type mProduct struct {
	ID               json.Number  `json:"id"`
	SKU              string       `json:"sku"`
	Name             string       `json:"name"`
	CustomAttributes []mAttribute `json:"custom_attributes"`
}

type mAttribute struct {
	Code  string `json:"attribute_code"`
	Value any    `json:"value"`
}

// StockAtOrBelow returns products at or below atOrBelow, lowest first. It is for
// the store owner's own flows (low-stock alerts), not for customers; it
// becomes the provider side of the shared owner reads once those land.
//
// Stores with Magento's inventory by source (the default since 2.3) are
// read from /V1/inventory/source-items, one line per product and source.
// When that route is absent (the inventory modules are off), the single
// stock is read from /V1/stockItems/lowStock. Names and the requested
// attributes come from /V1/products; without access to products, items
// come with their sku only.
func (c *Client) StockAtOrBelow(ctx context.Context, atOrBelow float64, opt StockOptions) (StockLevels, error) {
	max := opt.MaxItems
	if max <= 0 || max > MaxPageSize {
		max = 100
	}
	out := StockLevels{CheckedAt: c.now().UTC(), AtOrBelow: atOrBelow, Items: []StockLine{}}
	threshold := strconv.FormatFloat(atOrBelow, 'f', -1, 64)
	for _, s := range opt.SKUs {
		if strings.ContainsAny(s, ",%") {
			return out, fmt.Errorf("magento: sku %q has a comma or %%", s)
		}
	}

	groups := [][]filter{{{"quantity", threshold, "lteq"}}}
	if len(opt.SKUs) > 0 {
		groups = append(groups, []filter{{"sku", strings.Join(opt.SKUs, ","), "in"}})
	}
	var src mList[mSourceItem]
	err := c.get(ctx, "/inventory/source-items", search{groups: groups, sort: "quantity", pageSize: max}.values(), &src)
	var me *Error
	switch {
	case err == nil:
		out.Inventory = "sources"
		for _, it := range src.Items {
			st, _ := it.Status.Int64()
			out.Items = append(out.Items, StockLine{SKU: it.SKU, Quantity: num(it.Quantity), Source: it.SourceCode, InStock: st == 1})
		}
		out.Truncated = src.TotalCount > len(src.Items)
	case errors.As(err, &me) && me.NotFound():
		out.Inventory = "single"
		if err := c.singleStock(ctx, opt, threshold, max, &out); err != nil {
			return out, err
		}
	default:
		return out, err
	}
	if err := c.names(ctx, &out, opt.Attributes); err != nil && !errors.Is(err, ErrNotAllowed) {
		return out, err
	}
	return out, nil
}

func (c *Client) singleStock(ctx context.Context, opt StockOptions, threshold string, max int, out *StockLevels) error {
	var low mList[mStockItem]
	q := url.Values{}
	q.Set("scopeId", "0")
	q.Set("qty", threshold)
	q.Set("currentPage", "1")
	q.Set("pageSize", strconv.Itoa(MaxPageSize))
	if err := c.get(ctx, "/stockItems/lowStock/", q, &low); err != nil {
		return err
	}
	ids := make([]string, 0, len(low.Items))
	byID := map[string]mStockItem{}
	for _, it := range low.Items {
		ids = append(ids, it.ProductID.String())
		byID[it.ProductID.String()] = it
	}
	if len(ids) == 0 {
		return nil
	}
	var prods mList[mProduct]
	if err := c.get(ctx, "/products", search{groups: [][]filter{{{"entity_id", strings.Join(ids, ","), "in"}}}, pageSize: MaxPageSize}.values(), &prods); err != nil {
		if errors.Is(err, ErrNotAllowed) {
			return fmt.Errorf("magento: without inventory by source, low stock needs Catalog > Products too: %w", err)
		}
		return err
	}
	want := map[string]bool{}
	for _, s := range opt.SKUs {
		want[s] = true
	}
	for _, p := range prods.Items {
		it, ok := byID[p.ID.String()]
		if !ok || len(want) > 0 && !want[p.SKU] {
			continue
		}
		line := StockLine{SKU: p.SKU, Quantity: num(it.Qty), InStock: it.IsInStock}
		if !it.UseConfigNotifyStockQty {
			line.Level = num(it.NotifyStockQty)
		}
		out.Items = append(out.Items, line)
	}
	sort.SliceStable(out.Items, func(i, j int) bool { return out.Items[i].Quantity < out.Items[j].Quantity })
	if len(out.Items) > max {
		out.Items, out.Truncated = out.Items[:max], true
	}
	if low.TotalCount > len(low.Items) {
		out.Truncated = true
	}
	return nil
}

// names fills product names and the requested attributes.
func (c *Client) names(ctx context.Context, out *StockLevels, attrs []string) error {
	skus := map[string]bool{}
	var list []string
	for _, it := range out.Items {
		if !skus[it.SKU] && !strings.ContainsAny(it.SKU, ",%") {
			skus[it.SKU] = true
			list = append(list, it.SKU)
		}
	}
	if len(list) == 0 {
		return nil
	}
	var prods mList[mProduct]
	if err := c.get(ctx, "/products", search{groups: [][]filter{{{"sku", strings.Join(list, ","), "in"}}}, pageSize: MaxPageSize}.values(), &prods); err != nil {
		return err
	}
	bySKU := map[string]mProduct{}
	for _, p := range prods.Items {
		bySKU[p.SKU] = p
	}
	for i := range out.Items {
		p, ok := bySKU[out.Items[i].SKU]
		if !ok {
			continue
		}
		out.Items[i].Name = p.Name
		for _, code := range attrs {
			for _, a := range p.CustomAttributes {
				if a.Code == code && a.Value != nil {
					if out.Items[i].Attributes == nil {
						out.Items[i].Attributes = map[string]string{}
					}
					v := fmt.Sprint(a.Value)
					if len(v) > 500 {
						v = v[:500]
					}
					out.Items[i].Attributes[code] = v
				}
			}
		}
	}
	return nil
}
