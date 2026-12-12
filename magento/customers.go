package magento

import (
	"context"
	"encoding/json"
	"strings"

	"time"

	"github.com/flowdsl/integrations/shop"
)

// Customer is a customer record without address, phone or date of birth.
type Customer struct {
	ID        string     `json:"id"`
	FirstName string     `json:"firstName,omitempty"`
	LastName  string     `json:"lastName,omitempty"`
	GroupID   string     `json:"groupId,omitempty"`
	StoreCode string     `json:"storeCode,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	CompanyID string     `json:"companyId,omitempty"`
}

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

// Customer returns the customer with that email, or nil. Magento keeps customer
// accounts per website where a store shares none; when two websites have
// a customer with the email, the first is returned.
func (c *Client) Customer(ctx context.Context, email string) (*Customer, error) {
	email = shop.NormalizeEmail(email)
	if email == "" || strings.ContainsAny(email, ",%") {
		return nil, shop.ErrBadEmail
	}
	var list mList[mCustomer]
	if err := c.get(ctx, "/customers/search", search{groups: [][]filter{{{"email", email, "eq"}}}, pageSize: 5}.values(), &list); err != nil {
		return nil, err
	}
	for _, m := range list.Items {
		if shop.NormalizeEmail(m.Email) != email {
			continue
		}
		cu := &Customer{ID: m.ID.String(), FirstName: m.Firstname, LastName: m.Lastname, GroupID: m.GroupID.String()}
		cu.CreatedAt = parseTime(m.CreatedAt)
		if id, err := m.StoreID.Int64(); err == nil {
			cu.StoreCode = c.storeCode(ctx, int(id))
		}
		if ca := m.ExtensionAttributes.CompanyAttributes; ca != nil && ca.CompanyID.String() != "" && ca.CompanyID.String() != "0" {
			cu.CompanyID = ca.CompanyID.String()
		}
		return cu, nil
	}
	return nil, nil
}
