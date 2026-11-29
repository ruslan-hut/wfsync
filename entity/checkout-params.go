package entity

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"wfsync/lib/validate"

	"github.com/biter777/countries"
	"github.com/stripe/stripe-go/v76"
)

type Source string

const (
	SourceApi      Source = "api"
	SourceStripe   Source = "stripe"
	SourceOpenCart Source = "opencart"
)

type CheckoutParams struct {
	ClientDetails *ClientDetails `json:"client_details" bson:"client_details" validate:"required"`
	LineItems     []*LineItem    `json:"line_items" bson:"line_items" validate:"required,min=1,dive"`
	Total         int64          `json:"total" bson:"total" validate:"required,min=1"`
	Shipping      int64          `json:"shipping,omitempty" bson:"shipping,omitempty"`
	TaxTitle      string         `json:"tax_title" bson:"tax_title"`
	TaxValue      int64          `json:"tax_value" bson:"tax_value"`
	SubTotal      int64          `json:"sub_total,omitempty" bson:"sub_total,omitempty"`
	Currency      string         `json:"currency" bson:"currency" validate:"required,oneof=PLN EUR USD"`
	CurrencyValue float64        `json:"currency_value,omitempty" bson:"currency_value,omitempty"`
	OrderId       string         `json:"order_id" bson:"order_id" validate:"required,min=1,max=32"`
	// ExternalId is the value stamped into the wFirma invoice id_external field and used
	// as the order-level dedup key. It defaults to OrderId when empty (OpenCart, whose
	// order id is globally unique and matches all existing invoices). Systems with a
	// separate id namespace set it explicitly to a globally-unique value so their order
	// ids cannot collide with OpenCart's — e.g. the B2B portal sets it to the order UID.
	ExternalId    string         `json:"external_id,omitempty" bson:"external_id,omitempty"`
	SuccessUrl    string         `json:"success_url" bson:"success_url" validate:"required,url"`
	Created       time.Time      `json:"created" bson:"created"`
	Closed        time.Time      `json:"closed,omitempty" bson:"closed"`
	Modified      time.Time      `json:"modified,omitempty" bson:"modified"`
	Status        string         `json:"status" bson:"status"`
	SessionId     string         `json:"session_id,omitempty" bson:"session_id,omitempty"`
	PaymentId     string         `json:"payment_id,omitempty" bson:"payment_id,omitempty"`
	EventId       string         `json:"event_id,omitempty" bson:"event_id,omitempty"`
	InvoiceId     string         `json:"invoice_id,omitempty" bson:"invoice_id,omitempty"`
	InvoiceFile   string         `json:"invoice_file,omitempty" bson:"invoice_file,omitempty"`
	ProformaId    string         `json:"proforma_id,omitempty" bson:"proforma_id,omitempty"`
	ProformaFile  string         `json:"proforma_file,omitempty" bson:"proforma_file,omitempty"`
	Paid          bool           `json:"paid,omitempty" bson:"paid"`
	Source        Source         `json:"source,omitempty" bson:"source"`
	CustomerGroup int            `json:"customer_group,omitempty" bson:"customer_group,omitempty"`
	Payload       interface{}    `json:"payload,omitempty" bson:"payload,omitempty"`
	// AmountPaid is what Stripe actually captured (PaymentIntent.amount_received), set on
	// the capture paths. It can differ from Total after a partial capture or when the
	// hold link carried a total edited outside OpenCart; zero means unknown.
	AmountPaid int64 `json:"amount_paid,omitempty" bson:"amount_paid,omitempty"`
}

func (c *CheckoutParams) Bind(_ *http.Request) error {
	if c.Created.IsZero() {
		c.Created = time.Now()
	}
	if c.Shipping > 0 {
		c.LineItems = append(c.LineItems, ShippingLineItem("", c.Shipping))
	}
	// Auto-detect B2B: when a TaxId is provided and no customer group is set,
	// treat the order as B2B so that EU VAT rules (WDT) apply correctly.
	if c.ClientDetails != nil && c.ClientDetails.TaxId != "" && c.CustomerGroup == 0 {
		c.CustomerGroup = -1
	}
	return validate.Struct(c)
}

// ExternalRef returns the value to use as the wFirma invoice id_external and as the
// order-level dedup key: the explicit ExternalId when set, otherwise OrderId. Keeping the
// two decoupled lets the invoice still show the human OrderId in its description while
// dedup runs against a globally-unique key.
func (c *CheckoutParams) ExternalRef() string {
	if c.ExternalId != "" {
		return c.ExternalId
	}
	return c.OrderId
}

func (c *CheckoutParams) ItemsTotal() int64 {
	var total int64
	for _, item := range c.LineItems {
		total += item.Qty * item.Price
	}
	return total
}

func (c *CheckoutParams) ValidateTotal() error {
	total := c.ItemsTotal()
	if c.Total == total {
		return nil
	}
	return fmt.Errorf("total amount %d does not match sum of line items %d", c.Total, total)
}

func (c *CheckoutParams) Validate() error {
	if len(c.LineItems) == 0 {
		return fmt.Errorf("no line items")
	}
	if c.ClientDetails == nil {
		return fmt.Errorf("no client details")
	}
	//err := c.ValidateTotal()
	//if err != nil {
	//	return err
	//}
	return nil
}

func (c *CheckoutParams) AddShipping(title string, amount int64) {
	c.Shipping = amount
	c.LineItems = append(c.LineItems, ShippingLineItem(title, amount))
}

func (c *CheckoutParams) RecalcWithDiscount() {
	if len(c.LineItems) == 0 {
		return
	}
	itemsTotal := c.ItemsTotal()
	if c.Total == itemsTotal || itemsTotal == 0 {
		return
	}
	k := float64(c.Total-c.Shipping) / float64(itemsTotal-c.Shipping)
	for _, item := range c.LineItems {
		if item.Shipping {
			continue
		}
		item.Price = int64(math.Round(float64(item.Price) * k))
	}
	c.FitRoundingResidual()
}

// FitRoundingResidual makes the line items sum to Total to the cent when the gap is
// what per-unit rounding leaves behind: OpenCart and Stripe carry line totals that a
// unit price in whole cents times the quantity cannot always reproduce (2 × 39.8374 is
// 79.67, but 2 × 39.84 is 79.68).
//
// wFirma prices brutto lines as count × price with no recalculation, so the residual is
// absorbed in whole cents: a line whose quantity fits the remaining gap shifts its unit
// price by one cent, otherwise it is split into n units at price ± 0.01 and the rest at
// the original price. Corrections start from the last product line; shipping stays as
// is. A gap larger than one cent per product unit is not a rounding residual and is left
// for RecalcWithDiscount (or the caller) to handle. Reports whether the totals now match.
func (c *CheckoutParams) FitRoundingResidual() bool {
	diff := c.Total - c.ItemsTotal()
	if diff == 0 {
		return true
	}
	var units int64
	for _, item := range c.LineItems {
		if !item.Shipping {
			units += item.Qty
		}
	}
	if absInt64(diff) > units {
		return false
	}
	step := int64(1)
	if diff < 0 {
		step = -1
	}
	for i := len(c.LineItems) - 1; i >= 0 && diff != 0; i-- {
		item := c.LineItems[i]
		if item.Shipping || item.Price+step < 1 {
			continue
		}
		n := min(absInt64(diff), item.Qty)
		if n == item.Qty {
			item.Price += step
		} else {
			part := *item
			part.Qty = n
			part.Price += step
			item.Qty -= n
			c.LineItems = slices.Insert(c.LineItems, i+1, &part)
		}
		diff -= step * n
	}
	return diff == 0
}

// TaxRate calculates the VAT rate percentage from available order data.
//
// Two discount patterns exist in OpenCart and they require different formulas:
//   - Pre-tax discounts (coupons): tax is on (SubTotal - coupon), so the correct
//     taxable base is Total - Shipping - TaxValue. ("from-total" method)
//   - Post-tax discounts (B2B volume): tax is on SubTotal, discount is subtracted
//     from the gross amount. ("from-subtotal" method)
//
// Since VAT rates are always whole numbers, we compute both and pick the result
// whose fractional part is closest to zero.
func (c *CheckoutParams) TaxRate() int {
	if c.TaxValue == 0 {
		return 0
	}

	// Method 1: derive net from Total — correct for pre-tax discounts (coupons).
	var rateFromTotal float64
	if net := float64(c.Total) - float64(c.Shipping) - float64(c.TaxValue); net > 0 {
		rateFromTotal = float64(c.TaxValue) * 100 / net
	}

	// Method 2: use SubTotal from order_total — correct for post-tax discounts
	// (B2B volume) where OpenCart's OrderPRO module inflates per-product tax.
	if c.SubTotal > 0 {
		rateFromSubTotal := float64(c.TaxValue) * 100 / float64(c.SubTotal)
		if fracPart(rateFromSubTotal) < fracPart(rateFromTotal) {
			return int(math.Round(rateFromSubTotal))
		}
	}

	if rateFromTotal <= 0 {
		return 0
	}
	return int(math.Round(rateFromTotal))
}

// fracPart returns the distance from f to its nearest integer.
func fracPart(f float64) float64 {
	return math.Abs(f - math.Round(f))
}

type LineItem struct {
	Name     string `json:"name" validate:"required"`
	Qty      int64  `json:"qty" validate:"required,min=1"`
	Price    int64  `json:"price" validate:"required,min=1"`
	Sku      string `json:"sku,omitempty" bson:"sku"`
	Shipping bool   `json:"shipping,omitempty" bson:"shipping"`
}

func ShippingLineItem(title string, amount int64) *LineItem {
	if title == "" {
		title = "Zwrot kosztów transportu towarów"
	} else {
		title = fmt.Sprintf("Zwrot kosztów transportu towarów (%s)", title)
	}
	return &LineItem{
		Name:     title,
		Qty:      1,
		Price:    amount,
		Shipping: true,
	}
}

type ClientDetails struct {
	Name    string `json:"name" bson:"name" validate:"required"`
	Email   string `json:"email" bson:"email" validate:"required,email"`
	Phone   string `json:"phone" bson:"phone"`
	Country string `json:"country" bson:"country"`
	ZipCode string `json:"zip_code" bson:"zip_code"`
	City    string `json:"city" bson:"city"`
	Street  string `json:"street" bson:"street"`
	TaxId   string `json:"tax_id" bson:"tax_id"`
}

func (c *ClientDetails) CountryCode() string {
	if c.Country == "" {
		return ""
	}
	if len(c.Country) == 2 {
		return strings.ToUpper(c.Country)
	}
	country := countries.ByName(c.Country)
	code := country.Alpha2()
	if len(code) == 2 {
		return code
	}
	// Fallback: try the part before comma (e.g. "France, Metropolitan" → "France").
	if i := strings.IndexByte(c.Country, ','); i > 0 {
		country = countries.ByName(strings.TrimSpace(c.Country[:i]))
		code = country.Alpha2()
		if len(code) == 2 {
			return code
		}
	}
	// Fallback: extract country code from the EU VAT number prefix (e.g. "FR04952161859" → "FR").
	if len(c.TaxId) >= 2 {
		prefix := strings.ToUpper(c.TaxId[:2])
		if prefix[0] >= 'A' && prefix[0] <= 'Z' && prefix[1] >= 'A' && prefix[1] <= 'Z' {
			if countries.ByName(prefix).IsValid() {
				return prefix
			}
		}
	}
	return ""
}

func (c *ClientDetails) NormalizeZipCode() string {
	// Проверка на формат 00-000
	match, _ := regexp.MatchString(`^\d{2}-\d{3}$`, c.ZipCode)
	if match {
		return c.ZipCode
	}

	// Достаем только цифры
	var digits strings.Builder
	for _, r := range c.ZipCode {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}

	code := digits.String()

	// Дополняем/обрезаем до 5 символов
	if len(code) < 5 {
		code = strings.Repeat("0", 5-len(code)) + code
	} else if len(code) > 5 {
		code = code[:5]
	}

	// Преобразуем к виду 00-000
	return code[:2] + "-" + code[2:]
}

// ParseTaxId extracts a tax ID from a JSON-formatted string based on the given field ID and assigns it to the ClientDetails.
// found reports whether the field key was present: OpenCart stores an unfilled NIP field as an empty
// string, so found with an empty TaxId is a regular order without NIP, not a parsing problem.
// Returns an error if the provided raw data is invalid JSON.
// Supports flat and nested formats:
//
//	flat:   {"2":"DE362155758"}
//	nested: {"account":{"2":"Lu36712803"}}
func (c *ClientDetails) ParseTaxId(fieldId, raw string) (found bool, err error) {
	if fieldId == "" || raw == "" {
		return false, nil
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return false, err
	}
	// flat: field ID is a top-level key with a string value
	if val, ok := data[fieldId]; ok {
		var s string
		if json.Unmarshal(val, &s) == nil {
			c.TaxId = s
			return true, nil
		}
	}
	// nested: field ID is inside a nested object (e.g. {"account":{"2":"..."}})
	for _, val := range data {
		var nested map[string]string
		if json.Unmarshal(val, &nested) == nil {
			if s, ok := nested[fieldId]; ok {
				c.TaxId = s
				return true, nil
			}
		}
	}
	return false, nil
}

func NewFromCheckoutSession(sess *stripe.CheckoutSession) *CheckoutParams {
	params := &CheckoutParams{
		SessionId: sess.ID,
		Status:    string(sess.Status),
		Created:   time.Now(),
		Currency:  string(sess.Currency),
		Total:     sess.AmountTotal,
		Paid:      sess.PaymentStatus == stripe.CheckoutSessionPaymentStatusPaid,
		Payload:   sess,
		Source:    SourceStripe,
	}
	if sess.Customer != nil {
		client := &ClientDetails{
			Name:  sess.Customer.Name,
			Email: sess.Customer.Email,
			Phone: sess.Customer.Phone,
		}
		if sess.Customer.Address != nil {
			client.Country = sess.Customer.Address.Country
			client.ZipCode = sess.Customer.Address.PostalCode
			client.City = sess.Customer.Address.City
			client.Street = fmt.Sprintf("%s %s", sess.Customer.Address.Line1, sess.Customer.Address.Line2)
		}
		params.ClientDetails = client
	}
	if sess.LineItems != nil {
		for _, item := range sess.LineItems.Data {
			if item.Quantity == 0 {
				continue
			}
			lineItem := &LineItem{
				Name:  item.Description,
				Qty:   item.Quantity,
				Price: item.AmountTotal / item.Quantity,
			}
			params.LineItems = append(params.LineItems, lineItem)
		}
	}
	if sess.ShippingCost != nil && sess.ShippingCost.AmountTotal > 0 {
		params.AddShipping("", sess.ShippingCost.AmountTotal)
	}
	// Unit prices above are truncated from line totals; restore the cents they lost.
	params.FitRoundingResidual()
	if sess.Metadata != nil {
		id, ok := sess.Metadata["order_id"]
		if ok {
			params.OrderId = id
		}
	}
	if params.OrderId == "" {
		params.OrderId = sess.ID
	}
	if sess.PaymentIntent != nil {
		params.PaymentId = sess.PaymentIntent.ID
	}
	return params
}

func NewFromInvoice(inv *stripe.Invoice) *CheckoutParams {
	params := &CheckoutParams{
		SessionId: inv.ID,
		Status:    string(inv.Status),
		Created:   time.Now(),
		Currency:  string(inv.Currency),
		Total:     inv.Total,
		Paid:      inv.Paid,
		Payload:   inv,
		Source:    SourceStripe,
	}
	if inv.Customer != nil {
		client := &ClientDetails{
			Name:  inv.Customer.Name,
			Email: inv.Customer.Email,
			Phone: inv.Customer.Phone,
		}
		if inv.Customer.Address != nil {
			client.Country = inv.Customer.Address.Country
			client.ZipCode = inv.Customer.Address.PostalCode
			client.City = inv.Customer.Address.City
			client.Street = fmt.Sprintf("%s %s", inv.Customer.Address.Line1, inv.Customer.Address.Line2)
		}
		params.ClientDetails = client
	}
	if inv.Lines != nil {
		for _, item := range inv.Lines.Data {
			if item.Quantity == 0 {
				continue
			}
			lineItem := &LineItem{
				Name:  item.Description,
				Qty:   item.Quantity,
				Price: item.Amount / item.Quantity,
			}
			params.LineItems = append(params.LineItems, lineItem)
		}
	}
	if inv.ShippingCost != nil && inv.ShippingCost.AmountTotal > 0 {
		params.AddShipping("", inv.ShippingCost.AmountTotal)
	}
	params.FitRoundingResidual()
	if inv.Metadata != nil {
		id, ok := inv.Metadata["order_id"]
		if ok {
			params.OrderId = id
		}
	}
	if params.OrderId == "" {
		params.OrderId = inv.ID
	}
	return params
}

func absInt64(i int64) int64 {
	if i < 0 {
		return -i
	}
	return i
}
