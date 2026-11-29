package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"wfsync/entity"
	"wfsync/internal/config"
	"wfsync/lib/sl"

	_ "github.com/go-sql-driver/mysql" // MySQL driver
)

const (
	totalCodeShipping = "shipping"
	totalCodeSubTotal = "sub_total"
	//totalCodeDiscount = "discount"
	totalCodeTax = "tax"
	//totalCodeTotal    = "total"
)

type MySql struct {
	db         *sql.DB
	loc        *time.Location
	log        *slog.Logger
	prefix     string
	structure  map[string]map[string]Column
	statements map[string]*sql.Stmt
	nipId      string
	mu         sync.Mutex
}

func NewSQLClient(conf *config.Config, log *slog.Logger) (*MySql, error) {
	if !conf.OpenCart.Enabled {
		return nil, fmt.Errorf("opencart client is disabled in configuration")
	}
	connectionURI := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true",
		conf.OpenCart.UserName, conf.OpenCart.Password, conf.OpenCart.HostName, conf.OpenCart.Port, conf.OpenCart.Database)
	db, err := sql.Open("mysql", connectionURI)
	if err != nil {
		return nil, fmt.Errorf("sql connect: %w", err)
	}

	// try to ping three times with a 30-second interval; wait for a database to start
	for i := 0; i < 3; i++ {
		if err = db.Ping(); err == nil {
			break
		}
		if i == 2 {
			return nil, fmt.Errorf("ping database: %w", err)
		}
		time.Sleep(30 * time.Second)
	}

	db.SetMaxOpenConns(10)           // макс. кол-во открытых соединений
	db.SetMaxIdleConns(5)            // макс. кол-во "неактивных" соединений в пуле
	db.SetConnMaxLifetime(time.Hour) // время жизни соединения

	sdb := &MySql{
		db:         db,
		log:        log.With(sl.Module("opencart-db")),
		prefix:     conf.OpenCart.Prefix,
		structure:  make(map[string]map[string]Column),
		statements: make(map[string]*sql.Stmt),
		nipId:      conf.OpenCart.CustomFieldNIP,
	}

	if err = sdb.addColumnIfNotExists("order", "wf_proforma", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_invoice", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_file_proforma", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_file_invoice", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_payment_status", "VARCHAR(32) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_payment_id", "VARCHAR(64) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_payment_amount", "BIGINT NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	if err = sdb.addColumnIfNotExists("order", "wf_payment_session", "VARCHAR(128) NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// wf_payment_time is the UTC moment the payment reached a final state (paid or
	// canceled). Updating the payment columns does not touch date_modified, so this is
	// the only marker an external reader (1C via ocapi) can poll to pick up captures.
	if err = sdb.addColumnIfNotExists("order", "wf_payment_time", "DATETIME NULL DEFAULT NULL"); err != nil {
		return nil, err
	}
	if err = sdb.addIndexIfNotExists("order", "idx_wf_payment_time", "wf_payment_time"); err != nil {
		return nil, err
	}

	loc, err := time.LoadLocation(conf.Location)
	if err != nil {
		return nil, fmt.Errorf("load location: %w", err)
	}
	sdb.loc = loc

	return sdb, nil
}

func (s *MySql) Close() {
	s.closeStmt()
	_ = s.db.Close()
}

func (s *MySql) OrderProducts(orderId int64, currencyValue float64, ignoreTax bool) ([]*entity.LineItem, error) {
	stmt, err := s.stmtSelectOrderProducts()
	if err != nil {
		return nil, err
	}
	rows, err := stmt.Query(orderId)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []*entity.LineItem
	for rows.Next() {
		var product entity.LineItem
		var total float64
		var tax float64
		var price float64
		if err = rows.Scan(
			&product.Name,
			&total,
			&price,
			&tax,
			&product.Qty,
			&product.Sku,
		); err != nil {
			return nil, err
		}
		if ignoreTax {
			tax = 0
		}
		if product.Qty > 0 && price > 0 {
			// standard OpenCart logic
			priceVAT := price + tax
			// OpenCart module 'OrderPRO' contains defected logic of tax calculation, so try to detect variants
			vatCheck := tax / price
			if vatCheck > 0.25 {
				// 'tax' contains row total VAT
				priceVAT = price + tax/float64(product.Qty)
			}
			product.Price = int64(math.Round(priceVAT * currencyValue * 100))
			products = append(products, &product)
		}
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}

	return products, nil
}

func (s *MySql) OrderTotal(orderId int64, code string, currencyValue float64) (string, int64, error) {
	stmt, err := s.stmtSelectOrderTotals()
	if err != nil {
		return "", 0, err
	}
	rows, err := stmt.Query(orderId, code)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()

	var title string
	var value float64
	for rows.Next() {
		if err = rows.Scan(
			&title,
			&value,
		); err != nil {
			return "", 0, err
		}
	}

	if err = rows.Err(); err != nil {
		return "", 0, err
	}

	return title, int64(math.Round(value * currencyValue * 100)), nil
}

func (s *MySql) OrderSearchStatus(statusId int) ([]*entity.CheckoutParams, error) {
	stmt, err := s.stmtSelectOrderStatus()
	if err != nil {
		return nil, err
	}
	rows, err := stmt.Query(statusId)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var orders []*entity.CheckoutParams
	for rows.Next() {

		var order entity.CheckoutParams
		var client entity.ClientDetails
		var customField string
		var firstName, lastName string
		var total float64

		if err = rows.Scan(
			&order.OrderId,
			&order.Created, // replaced by Now()
			&firstName,
			&lastName,
			&client.Email,
			&client.Phone,
			&customField,
			&client.Country,
			&client.ZipCode,
			&client.City,
			&client.Street,
			&order.Currency,
			&order.CurrencyValue,
			&order.InvoiceId,
			&order.InvoiceFile,
			&order.ProformaId,
			&order.ProformaFile,
			&total,
			&order.CustomerGroup,
		); err != nil {
			return nil, err
		}

		// client data
		taxFound, taxErr := client.ParseTaxId(s.nipId, customField)
		s.logTaxId(order.OrderId, customField, client.TaxId, taxFound, taxErr)
		client.Name = firstName + " " + lastName
		order.ClientDetails = &client
		// order summary
		order.Total = int64(math.Round(total * order.CurrencyValue * 100))
		order.Source = entity.SourceOpenCart
		order.Created = time.Now().In(s.loc)

		orders = append(orders, &order)
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}

	// add line items and shipping costs to each order
	for _, order := range orders {
		id, err := strconv.ParseInt(order.OrderId, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid order id: %s", order.OrderId)
		}
		_, err = s.addOrderData(id, order)
		if err != nil {
			return nil, fmt.Errorf("add order data: %w", err)
		}
	}

	return orders, nil
}

func (s *MySql) OrderSearchId(orderId int64) (*entity.CheckoutParams, error) {
	stmt, err := s.stmtSelectOrderId()
	if err != nil {
		return nil, err
	}
	rows, err := stmt.Query(orderId)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var order entity.CheckoutParams
	if rows.Next() {

		var client entity.ClientDetails
		var customField string
		var firstName, lastName string
		var total float64

		if err = rows.Scan(
			&order.OrderId,
			&order.Created,
			&firstName,
			&lastName,
			&client.Email,
			&client.Phone,
			&customField,
			&client.Country,
			&client.ZipCode,
			&client.City,
			&client.Street,
			&order.Currency,
			&order.CurrencyValue,
			&order.InvoiceId,
			&order.InvoiceFile,
			&order.ProformaId,
			&order.ProformaFile,
			&total,
			&order.CustomerGroup,
		); err != nil {
			return nil, err
		}

		// client data
		taxFound, taxErr := client.ParseTaxId(s.nipId, customField)
		s.logTaxId(order.OrderId, customField, client.TaxId, taxFound, taxErr)
		client.Name = firstName + " " + lastName
		order.ClientDetails = &client
		// order summary
		order.Total = int64(math.Round(total * order.CurrencyValue * 100))
		order.Source = entity.SourceOpenCart
		//order.Created = time.Now().In(s.loc)
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}

	return s.addOrderData(orderId, &order)
}

// logTaxId records the outcome of NIP extraction from an order's custom_field.
// It flags the cases the invoice flow would otherwise swallow silently: a blob
// that carried data but yielded no tax id (malformed JSON, or a custom_field_nip
// key that doesn't match the order's structure). OpenCart's empty markers
// ("", "[]", "{}") and a present-but-empty NIP key ({"account":{"2":""}}, the
// unfilled field on a retail order) are not warned about.
func (s *MySql) logTaxId(orderId, customField, taxId string, found bool, err error) {
	if s.log == nil {
		return
	}
	if taxId != "" {
		s.log.Debug("tax id detected in order",
			slog.String("order_id", orderId),
			sl.Secret("tax_id", taxId))
		return
	}
	switch strings.TrimSpace(customField) {
	case "", "[]", "{}":
		return
	}
	if err != nil {
		s.log.Warn("order custom_field is malformed, tax id not parsed",
			slog.String("order_id", orderId),
			slog.String("nip_field", s.nipId),
			slog.String("custom_field", customField),
			sl.Err(err))
		return
	}
	if found {
		s.log.Debug("order has empty tax id field",
			slog.String("order_id", orderId))
		return
	}
	s.log.Warn("order custom_field has data but no tax id extracted",
		slog.String("order_id", orderId),
		slog.String("nip_field", s.nipId),
		slog.String("custom_field", customField))
}

// OrderIdByPaymentRef recovers the numeric OpenCart order id from the Stripe payment
// references stored on the order. It tries the PaymentIntent id first, then the Checkout
// Session id. Returns 0 (no error) when neither matches. Empty inputs are skipped so an
// order with the default empty wf_payment_id is never matched accidentally.
func (s *MySql) OrderIdByPaymentRef(paymentId, sessionId string) (int64, error) {
	lookup := func(stmt *sql.Stmt, value string) (int64, error) {
		if value == "" {
			return 0, nil
		}
		var id int64
		err := stmt.QueryRow(value).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, fmt.Errorf("query: %w", err)
		}
		return id, nil
	}

	stmtPay, err := s.stmtSelectOrderIdByPaymentId()
	if err != nil {
		return 0, err
	}
	if id, err := lookup(stmtPay, paymentId); err != nil || id != 0 {
		return id, err
	}

	stmtSess, err := s.stmtSelectOrderIdBySession()
	if err != nil {
		return 0, err
	}
	return lookup(stmtSess, sessionId)
}

// OrderIdByZohoId resolves the numeric OpenCart order id from the CRM (Zoho) id stored
// in the zoho_id column. Returns 0 (no error) when no order matches. An empty input is
// skipped so orders with the default empty zoho_id are never matched accidentally.
func (s *MySql) OrderIdByZohoId(zohoId string) (int64, error) {
	if zohoId == "" {
		return 0, nil
	}
	stmt, err := s.stmtSelectOrderIdByZohoId()
	if err != nil {
		return 0, err
	}
	var id int64
	err = stmt.QueryRow(zohoId).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query: %w", err)
	}
	return id, nil
}

// OrderSearchByDateRange returns lightweight order summaries for orders within a date range.
// Unlike OrderSearchStatus/OrderSearchId, this skips line items and tax details.
func (s *MySql) OrderSearchByDateRange(from, to string) ([]*entity.OrderSummary, error) {
	stmt, err := s.stmtSelectOrdersByDateRange()
	if err != nil {
		return nil, err
	}
	rows, err := stmt.Query(from, to)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var orders []*entity.OrderSummary
	for rows.Next() {
		var o entity.OrderSummary
		var firstName, lastName string
		var total float64

		if err = rows.Scan(
			&o.OrderId,
			&o.DateAdded,
			&firstName,
			&lastName,
			&o.Email,
			&o.Currency,
			&o.CurrencyValue,
			&total,
			&o.InvoiceId,
			&o.CustomerGroup,
			&o.OrderStatus,
		); err != nil {
			return nil, err
		}

		o.ClientName = firstName + " " + lastName
		o.Total = int64(math.Round(total * o.CurrencyValue * 100))
		orders = append(orders, &o)
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}
	return orders, nil
}

// addOrderData retrieves and calculates tax, line items, and shipping costs for a specific order and updates its details.
func (s *MySql) addOrderData(orderId int64, order *entity.CheckoutParams) (*entity.CheckoutParams, error) {
	var err error
	// before adding line items and shipping costs to each order, get order tax and sub-total
	order.TaxTitle, order.TaxValue, err = s.OrderTotal(orderId, totalCodeTax, order.CurrencyValue)
	if err != nil {
		return nil, fmt.Errorf("get order tax: %w", err)
	}
	_, order.SubTotal, err = s.OrderTotal(orderId, totalCodeSubTotal, order.CurrencyValue)
	if err != nil {
		return nil, fmt.Errorf("get order sub_total: %w", err)
	}

	// add line items and shipping costs to each order
	order.LineItems, err = s.OrderProducts(orderId, order.CurrencyValue, order.TaxValue == 0)
	if err != nil {
		return nil, fmt.Errorf("get order products: %w", err)
	}
	title, value, err := s.OrderTotal(orderId, totalCodeShipping, order.CurrencyValue)
	if err != nil {
		return nil, fmt.Errorf("get order shipping: %w", err)
	}
	if value > 0 {
		order.AddShipping(title, value)
	}
	order.RecalcWithDiscount()

	return order, nil
}

func (s *MySql) ChangeOrderStatus(orderId int64, orderStatusId int, comment string) error {
	stmt, err := s.stmtUpdateOrderStatus()
	if err != nil {
		return err
	}
	dateModified := time.Now().In(s.loc)

	// add order history record
	rec := map[string]interface{}{
		"order_id":        orderId,
		"order_status_id": orderStatusId,
		"notify":          0,
		"comment":         comment,
		"date_added":      dateModified,
	}
	_, err = s.insert("order_history", rec)
	if err != nil {
		return fmt.Errorf("insert order history: %w", err)
	}

	_, err = stmt.Exec(dateModified, orderStatusId, orderId)
	if err != nil {
		return err
	}
	return nil
}

func (s *MySql) ClearStatusHistory(orderId int64, orderStatusId int) error {
	stmt, err := s.stmtDeleteStatusHistory()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(orderId, orderStatusId)
	if err != nil {
		return err
	}
	return nil
}

func (s *MySql) UpdateProforma(orderId int64, proformaId, proformaFile string) error {
	stmt, err := s.stmtUpdateOrderProforma()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(proformaId, proformaFile, orderId)
	if err != nil {
		return err
	}
	return nil
}

func (s *MySql) UpdateInvoice(orderId int64, invoiceId, invoiceFile string) error {
	stmt, err := s.stmtUpdateOrderInvoice()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(invoiceId, invoiceFile, orderId)
	if err != nil {
		return err
	}
	return nil
}

func (s *MySql) UpdatePayment(orderId int64, paymentId, sessionId, status string, amount int64) error {
	stmt, err := s.stmtUpdateOrderPayment()
	if err != nil {
		return err
	}
	_, err = stmt.Exec(status, status, status, paymentId, amount, sessionId, orderId)
	if err != nil {
		return err
	}
	return nil
}

// OrdersMissingPaymentTime returns ids of orders added since the given moment whose
// payment is final (paid/canceled) but carries no wf_payment_time — orders finalized
// before the column existed. Used by the one-off backfill.
func (s *MySql) OrdersMissingPaymentTime(since time.Time, limit int) ([]int64, error) {
	query := fmt.Sprintf(
		`SELECT order_id FROM %sorder
		WHERE wf_payment_status IN ('paid', 'canceled') AND wf_payment_time IS NULL AND date_added >= ?
		ORDER BY order_id LIMIT ?`,
		s.prefix,
	)
	rows, err := s.db.Query(query, since.In(s.loc).Format(time.DateTime), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetPaymentTimeIfEmpty stamps wf_payment_time (stored as UTC) on an order that has none
// yet; an order that already carries a time is left untouched.
func (s *MySql) SetPaymentTimeIfEmpty(orderId int64, at time.Time) error {
	query := fmt.Sprintf(
		`UPDATE %sorder SET wf_payment_time = ? WHERE order_id = ? AND wf_payment_time IS NULL`,
		s.prefix,
	)
	_, err := s.db.Exec(query, at.UTC().Format(time.DateTime), orderId)
	return err
}
