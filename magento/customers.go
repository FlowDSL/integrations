package magento

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// CustomerInterface (Customer/Api/Data): id, email, firstname, lastname,
// group_id, store_id, created_at. company_attributes is an extension
// attribute of Adobe Commerce B2B (not in Open Source).
type mCustomer struct {
	ID                  json.Number `json:"id"`
	Email               string      `json:"email"`
	Firstname           string      `json:"firstname"`
	Lastname            string      `json:"lastname"`
	GroupID             json.Number `json:"group_id"`
	StoreID             json.Number `json:"store_id"`
	CreatedAt           string      `json:"created_at"`
	ExtensionAttributes struct {
		CompanyAttributes *struct {
			CompanyID json.Number `json:"company_id"`
		} `json:"company_attributes"`
	} `json:"extension_attributes"`
}

// Customer returns the customer with that email. Magento keeps customer
// accounts per website where a store shares none; when two websites have
// a customer with the email, the first is returned.
func (c *Client) Customer(ctx context.Context, req packet.CustomerLookupRequested) (packet.CustomerLookup, error) {
	email := strings.TrimSpace(req.Email)
	out := packet.CustomerLookup{Email: email}
	if email == "" || strings.ContainsAny(email, " ,%") || !strings.Contains(email, "@") {
		return out, fmt.Errorf("magento: %q is not an email address", email)
	}
	var list mList[mCustomer]
	if err := c.get(ctx, "/customers/search", search{groups: [][]filter{{{"email", email, "eq"}}}, pageSize: 5}.values(), &list); err != nil {
		return out, err
	}
	for _, m := range list.Items {
		if !shop.SameEmail(m.Email, email) {
			continue
		}
		cu := &packet.ShopCustomer{ID: m.ID.String(), FirstName: m.Firstname, LastName: m.Lastname, GroupID: m.GroupID.String()}
		if t := parseTime(m.CreatedAt); !t.IsZero() {
			cu.CreatedAt = &t
		}
		if id, err := m.StoreID.Int64(); err == nil {
			cu.StoreCode = c.storeCode(ctx, int(id))
		}
		if ca := m.ExtensionAttributes.CompanyAttributes; ca != nil && ca.CompanyID.String() != "" && ca.CompanyID.String() != "0" {
			cu.CompanyID = ca.CompanyID.String()
		}
		out.Found, out.Customer = true, cu
		break
	}
	return out, nil
}
