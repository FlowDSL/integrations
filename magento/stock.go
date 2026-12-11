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

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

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
	ProductID json.Number `json:"product_id"`
	Qty       json.Number `json:"qty"`
	IsInStock bool        `json:"is_in_stock"`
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

// LowStock returns products at or below req.AtOrBelow.
//
// Stores with Magento's inventory by source (the default since 2.3) are
// read from /V1/inventory/source-items, one line per product and source.
// When that route is absent (the inventory modules are off), the single
// stock is read from /V1/stockItems/lowStock. Names and the requested
// attributes come from /V1/products; without access to products, items
// come with their sku only.
func (c *Client) LowStock(ctx context.Context, req packet.StockRequested, opt shop.StockOptions) (packet.StockLevels, error) {
	max := opt.MaxItems
	if max <= 0 || max > MaxPageSize {
		max = 100
	}
	out := packet.StockLevels{CheckedAt: c.now().UTC(), AtOrBelow: req.AtOrBelow, Items: []packet.StockItem{}}
	threshold := strconv.FormatFloat(req.AtOrBelow, 'f', -1, 64)
	for _, s := range req.SKUs {
		if strings.ContainsAny(s, ",%") {
			return out, fmt.Errorf("magento: sku %q has a comma or %%", s)
		}
	}

	groups := [][]filter{{{"quantity", threshold, "lteq"}}}
	if len(req.SKUs) > 0 {
		groups = append(groups, []filter{{"sku", strings.Join(req.SKUs, ","), "in"}})
	}
	var src mList[mSourceItem]
	err := c.get(ctx, "/inventory/source-items", search{groups: groups, sort: "quantity", pageSize: max}.values(), &src)
	var me *Error
	switch {
	case err == nil:
		out.Inventory = "sources"
		for _, it := range src.Items {
			st, _ := it.Status.Int64()
			out.Items = append(out.Items, packet.StockItem{SKU: it.SKU, Quantity: num(it.Quantity), Source: it.SourceCode, InStock: st == 1})
		}
		out.Truncated = src.TotalCount > len(src.Items)
	case errors.As(err, &me) && me.NotFound():
		out.Inventory = "single"
		if err := c.singleStock(ctx, req, threshold, max, &out); err != nil {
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

func (c *Client) singleStock(ctx context.Context, req packet.StockRequested, threshold string, max int, out *packet.StockLevels) error {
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
	for _, s := range req.SKUs {
		want[s] = true
	}
	for _, p := range prods.Items {
		it, ok := byID[p.ID.String()]
		if !ok || len(want) > 0 && !want[p.SKU] {
			continue
		}
		out.Items = append(out.Items, packet.StockItem{SKU: p.SKU, Quantity: num(it.Qty), InStock: it.IsInStock})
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
func (c *Client) names(ctx context.Context, out *packet.StockLevels, attrs []string) error {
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
