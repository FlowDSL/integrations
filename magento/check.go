package magento

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/oauth"
)

// ErrNothingAllowed means the store allowed none of the reads: the keys are
// wrong or were reset, or the Integration has no resources ticked. Magento
// doesn't tell the two apart. It matches connect.ErrNeedsReconnect.
var ErrNothingAllowed = fmt.Errorf("magento: the store allowed none of the reads; check the four keys and the Integration's resources: %w", connect.ErrNeedsReconnect)

// StoreView is one store view (Store/Api/Data/StoreInterface).
type StoreView struct {
	ID        int    `json:"id"`
	Code      string `json:"code"`
	Name      string `json:"name"`
	WebsiteID int    `json:"website_id"`
}

type mStoreView struct {
	ID        json.Number `json:"id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	WebsiteID json.Number `json:"website_id"`
}

// StoreViews lists the store's views (Stores > All Stores).
func (c *Client) StoreViews(ctx context.Context) ([]StoreView, error) {
	var raw []mStoreView
	if err := c.get(ctx, "/store/storeViews", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]StoreView, 0, len(raw))
	for _, v := range raw {
		id, _ := v.ID.Int64()
		ws, _ := v.WebsiteID.Int64()
		if id == 0 && v.Code == "admin" {
			continue
		}
		out = append(out, StoreView{ID: int(id), Code: v.Code, Name: v.Name, WebsiteID: int(ws)})
	}
	return out, nil
}

// storeCode maps a store id to its code, from one StoreViews call per
// client. Without access to stores it is empty.
func (c *Client) storeCode(ctx context.Context, id int) string {
	c.storesOnce.Do(func() {
		c.stores = map[int]StoreView{}
		views, err := c.StoreViews(ctx)
		if err != nil {
			return
		}
		for _, v := range views {
			c.stores[v.ID] = v
		}
	})
	return c.stores[id].Code
}

// Resources are the Magento ACL resources the connector reads with, from
// the routes' webapi.xml in magento/magento2 (2.4-develop) and
// magento/inventory (read 2026-12-11). Each is a GET.
const (
	ResStores    = "Magento_Backend::store"             // GET /V1/store/storeViews
	ResOrders    = "Magento_Sales::actions_view"        // GET /V1/orders
	ResShipments = "Magento_Sales::shipment"            // GET /V1/shipments (the same resource allows adding shipments)
	ResProducts  = "Magento_Catalog::products"          // GET /V1/products
	ResStock     = "Magento_Catalog::catalog_inventory" // GET /V1/stockItems/lowStock
	ResSources   = "Magento_InventoryApi::source"       // GET /V1/inventory/source-items
	ResCustomers = "Magento_Customer::customer"         // GET /V1/customers/search
)

// ACL is the Magento counterpart of an OAuth scope table: the resources
// each shop node reads with, written into the manifests as x-scopes.magento.
// Base is what Check reads first (store views). Two are optional and the
// node works without them: Magento_Sales::shipment (no tracking then) and
// Magento_Catalog::products (no product names then). A store without
// inventory by source needs Magento_Catalog::catalog_inventory and
// Magento_Catalog::products for low stock instead of
// Magento_InventoryApi::source.
var ACL = oauth.ScopeTable{
	Kinds: []string{connect.KindShop},
	Base:  []string{ResStores},
	Nodes: map[string][]string{
		"flowdsl/shop-order-lookup": {ResOrders, ResShipments},
		"flowdsl/shop-low-stock":    {ResSources, ResProducts},
		"flowdsl/shop-customer":     {ResCustomers},
	},
}

// Access is what an Integration may read, found by Check.
type Access struct {
	StoreViews []StoreView `json:"storeViews,omitempty"`
	// Resources are the resources a read was allowed on, sorted.
	Resources []string `json:"resources"`
	// Capabilities follow from Resources (Capabilities).
	Capabilities []string `json:"capabilities"`
	// Inventory is "sources", "single" or "" (no stock access).
	Inventory string `json:"inventory,omitempty"`
}

// Capabilities returns the shop-account capabilities a set of allowed
// resources gives:
//   - orders: orders (tracking also needs shipments, but is optional);
//   - stock: inventory by source, or the single stock with products;
//   - customers: customers.
func Capabilities(resources []string) []string {
	has := map[string]bool{}
	for _, r := range resources {
		has[r] = true
	}
	var caps []string
	if has[ResOrders] {
		caps = append(caps, connect.CapOrders)
	}
	if has[ResSources] || has[ResStock] && has[ResProducts] {
		caps = append(caps, connect.CapStock)
	}
	if has[ResCustomers] {
		caps = append(caps, connect.CapCustomers)
	}
	return caps
}

// Check signs in and tries one small read per resource, so a host can show
// the owner what the Integration allows before saving it. Wrong or revoked
// keys are connect.ErrNeedsReconnect; a store that is not a reachable
// Magento 2 store is an error. A resource the Integration may not use is
// simply left out.
func (c *Client) Check(ctx context.Context) (Access, error) {
	var a Access
	probes := []struct {
		res, path string
		q         search
	}{
		{ResOrders, "/orders", search{pageSize: 1}},
		{ResShipments, "/shipments", search{pageSize: 1}},
		{ResProducts, "/products", search{pageSize: 1}},
		{ResSources, "/inventory/source-items", search{pageSize: 1}},
		{ResCustomers, "/customers/search", search{pageSize: 1}},
	}
	views, err := c.StoreViews(ctx)
	switch {
	case err == nil:
		a.StoreViews = views
		a.Resources = append(a.Resources, ResStores)
	case !errors.Is(err, ErrNotAllowed):
		return a, err
	}
	notFound := map[string]bool{}
	for _, p := range probes {
		var sink json.RawMessage
		err := c.get(ctx, p.path, p.q.values(), &sink)
		var me *Error
		switch {
		case err == nil:
			a.Resources = append(a.Resources, p.res)
		case errors.Is(err, ErrNotAllowed):
		case errors.As(err, &me) && me.NotFound():
			notFound[p.res] = true
		default:
			return a, err
		}
	}
	if notFound[ResSources] {
		var sink json.RawMessage
		err := c.get(ctx, "/stockItems/lowStock/", map[string][]string{"scopeId": {"0"}, "qty": {"0"}, "pageSize": {"1"}, "currentPage": {"1"}}, &sink)
		switch {
		case err == nil:
			a.Resources = append(a.Resources, ResStock)
		case !errors.Is(err, ErrNotAllowed):
			return a, err
		}
	}
	if len(a.Resources) == 0 {
		// Magento answers a request whose keys don't check out as a guest's:
		// "isn't authorized" for every resource, the same as an Integration
		// with nothing ticked.
		return a, ErrNothingAllowed
	}
	sort.Strings(a.Resources)
	a.Capabilities = Capabilities(a.Resources)
	for _, r := range a.Resources {
		switch r {
		case ResSources:
			a.Inventory = "sources"
		case ResStock:
			if a.Inventory == "" {
				a.Inventory = "single"
			}
		}
	}
	return a, nil
}
