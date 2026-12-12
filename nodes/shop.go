package nodes

import (
	"context"
	"errors"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// ShopOrderLookup is flowdsl/shop-order-lookup: OrderLookupRequested →
// OrderLookup. The buyer check is shop.Lookup: an order whose email is not
// the asker's never leaves the node.
type ShopOrderLookup struct {
	deps      Deps
	account   string
	maxOrders int
}

func (*ShopOrderLookup) NodeID() string      { return "flowdsl/shop-order-lookup" }
func (*ShopOrderLookup) OperationID() string { return "shop_order_lookup" }

func (h *ShopOrderLookup) Init(s node.Settings) (err error) {
	if h.maxOrders, err = intSetting(s, "maxOrders", 3, 1, shop.MaxOrders); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *ShopOrderLookup) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.OrderLookupRequested](in, "OrderLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if shop.NormalizeEmail(req.Email) == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input OrderLookupRequested: email is not an email address", nil)
	}
	a, err := resolve(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	s, err := shop.Open(ctx, a)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	out, err := shop.Lookup(ctx, s, req, h.maxOrders)
	if err != nil {
		if errors.Is(err, shop.ErrWriteAccess) {
			// Not something a retry fixes: the owner gives read-only access.
			if h.deps.Credentials != nil {
				_ = h.deps.Credentials.Invalid(ctx, h.account, err)
			}
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "the shop access can change the shop; connect it again with read-only access", err)
		}
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("OrderLookup", out)
}
