package stripeclient

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"wfsync/entity"
	"wfsync/internal/config"
	"wfsync/lib/sl"

	"github.com/stripe/stripe-go/v76"
	"github.com/stripe/stripe-go/v76/client"
)

type Database interface {
	Save(key string, value interface{}) error
	SaveCheckoutParams(params *entity.CheckoutParams) error
	GetCheckoutParamsForEvent(eventId string) (*entity.CheckoutParams, error)
	GetCheckoutParamsSession(sessionId string) (*entity.CheckoutParams, error)
	GetCheckoutParamsByOrder(orderId string) (*entity.CheckoutParams, error)
}

type StripeClient struct {
	sc            *client.API
	webhookSecret string
	successUrl    string
	db            Database
	log           *slog.Logger
	testMode      bool
}

func New(conf *config.Config, logger *slog.Logger) *StripeClient {
	stripeKey := conf.Stripe.APIKey
	webhookSecret := conf.Stripe.WebhookSecret
	if conf.Stripe.TestMode {
		stripeKey = conf.Stripe.TestKey
		webhookSecret = conf.Stripe.TestWebhookSecret
		logger.With(
			sl.Secret("api_key", stripeKey),
			sl.Secret("webhook_secret", webhookSecret),
		).Info("using test mode for stripe")
	}
	sc := &client.API{}
	sc.Init(stripeKey, nil)
	return &StripeClient{
		sc:            sc,
		webhookSecret: webhookSecret,
		successUrl:    conf.Stripe.SuccessURL,
		testMode:      conf.Stripe.TestMode,
		log:           logger.With(sl.Module("stripe")),
	}
}

func (s *StripeClient) SetDatabase(db Database) {
	s.db = db
}

func (s *StripeClient) VerifySignature(payload []byte, header string, tolerance time.Duration) bool {
	secret := s.webhookSecret
	parts := strings.Split(header, ",")
	var ts, sig string
	for _, p := range parts {
		if strings.HasPrefix(p, "t=") {
			ts = strings.TrimPrefix(p, "t=")
		}
		if strings.HasPrefix(p, "v1=") {
			sig = strings.TrimPrefix(p, "v1=")
		}
	}
	if ts == "" || sig == "" {
		s.log.Warn("missing timestamp or signature in header")
		return false
	}

	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		s.log.With(
			slog.Any("error", err),
		).Warn("failed to parse timestamp")
		return false
	}

	eventTime := time.Unix(tsInt, 0)
	timeSince := time.Since(eventTime)
	if timeSince > tolerance {
		s.log.With(
			slog.Time("timestamp", eventTime),
			slog.Duration("age", timeSince),
			slog.Duration("tolerance", tolerance),
		).Warn("webhook timestamp too old")
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))

	isValid := hmac.Equal([]byte(expected), []byte(sig))
	if !isValid {
		s.log.With(
			sl.Secret("secret", secret),
			slog.Bool("test_mode", s.testMode),
		).Warn("signature mismatch")
	}
	return isValid
}

func (s *StripeClient) HandleEvent(evt *stripe.Event) *entity.CheckoutParams {
	switch evt.Type {
	case stripe.EventTypeCheckoutSessionCompleted:
		return s.handleCheckoutCompleted(evt)
	case stripe.EventTypeInvoiceFinalized:
		return s.handleInvoiceFinalized(evt)
	case stripe.EventTypePaymentIntentAmountCapturableUpdated:
		return s.handleAmountCapturable(evt)
	case stripe.EventTypePaymentIntentSucceeded:
		return s.handlePaymentIntentSucceeded(evt)
	default:
		return nil
	}
}

func (s *StripeClient) handleCheckoutCompleted(evt *stripe.Event) *entity.CheckoutParams {
	invID := evt.GetObjectValue("id")
	log := s.log.With(
		slog.Any("event_type", evt.Type),
		slog.String("event_id", evt.ID),
		slog.String("session_id", invID),
	)

	params, _ := s.db.GetCheckoutParamsForEvent(evt.ID)
	if params != nil && params.OrderId != "" {
		log.With(
			slog.String("order_id", params.OrderId),
		).Info("checkout params found in database")
		return params
	}

	sess, err := s.sc.CheckoutSessions.Get(invID, &stripe.CheckoutSessionParams{
		Expand: []*string{
			stripe.String("line_items"),
			stripe.String("shipping_cost"),
		},
	})
	if err != nil {
		log.With(
			sl.Err(err),
			slog.String("tg_topic", entity.TopicError),
		).Error("get session from stripe")
		return nil
	}
	log = log.With(
		//slog.String("customer_email", sess.CustomerEmail),
		slog.Int64("amount", sess.AmountTotal),
		slog.String("currency", string(sess.Currency)),
		slog.String("tg_topic", entity.TopicPayment),
	)

	s.checkCustomer(sess)

	params = entity.NewFromCheckoutSession(sess)
	params.EventId = evt.ID

	log = log.With(
		slog.String("order_id", params.OrderId),
		slog.String("payment_id", params.PaymentId),
	)
	if params.ClientDetails != nil {
		log = log.With(
			slog.String("client_name", params.ClientDetails.Name),
			slog.String("client_email", params.ClientDetails.Email),
		)
	}

	s.saveCheckoutParams(params)

	log.Info("checkout session complete")

	return params
}

func (s *StripeClient) handleInvoiceFinalized(evt *stripe.Event) *entity.CheckoutParams {
	invID := evt.GetObjectValue("id")
	s.log.With(
		slog.Any("event_type", evt.Type),
		slog.String("invoice_id", invID),
	).Debug("fetching invoice from stripe")

	inv, err := s.sc.Invoices.Get(invID, nil)
	if err != nil {
		s.log.With(
			sl.Err(err),
		).Error("get invoice from stripe")
		return nil
	}
	return entity.NewFromInvoice(inv)
}

func (s *StripeClient) handleAmountCapturable(evt *stripe.Event) *entity.CheckoutParams {
	piID := evt.GetObjectValue("id")
	log := s.log.With(
		slog.Any("event_type", evt.Type),
		slog.String("event_id", evt.ID),
		slog.String("payment_id", piID),
	)

	pi, err := s.sc.PaymentIntents.Get(piID, nil)
	if err != nil {
		log.With(
			sl.Err(err),
		).Error("get payment intent from stripe")
		return nil
	}

	log.With(
		slog.Int64("amount", pi.Amount),
		slog.String("currency", string(pi.Currency)),
		slog.String("status", string(pi.Status)),
	).Debug("payment intent amount capturable")

	if s.db == nil {
		log.Warn("database not configured")
		return nil
	}

	// Deduplication: check if this event was already processed
	existing, _ := s.db.GetCheckoutParamsForEvent(evt.ID)
	if existing != nil && existing.OrderId != "" {
		log.With(slog.String("order_id", existing.OrderId)).Debug("event already processed")
		return existing
	}

	// Find the checkout session that created this PaymentIntent via Stripe API
	iter := s.sc.CheckoutSessions.List(&stripe.CheckoutSessionListParams{
		PaymentIntent: stripe.String(piID),
	})
	var sessionID string
	if iter.Next() {
		sessionID = iter.CheckoutSession().ID
	}
	if err := iter.Err(); err != nil {
		log.With(sl.Err(err)).Error("list checkout sessions for payment intent")
	}

	if sessionID == "" {
		log.Warn("no checkout session found for payment intent")
		return nil
	}

	log.With(slog.String("session_id", sessionID)).Debug("found checkout session")

	// Look up the saved checkout params by session_id
	params, err := s.db.GetCheckoutParamsSession(sessionID)
	if err != nil {
		log.With(sl.Err(err), slog.String("session_id", sessionID)).Error("get checkout params from database")
		return nil
	}

	if params == nil || params.OrderId == "" {
		log.With(slog.String("session_id", sessionID)).Warn("checkout params not found in database")
		return nil
	}

	// Update existing record with payment intent data
	params.PaymentId = pi.ID
	params.EventId = evt.ID
	params.Status = string(pi.Status)
	params.Total = pi.Amount
	params.Modified = time.Now()

	// Save using session_id filter to update the existing record (not insert a new one)
	if err = s.db.SaveCheckoutParams(params); err != nil {
		log.With(sl.Err(err)).Error("update checkout params")
	}

	log.With(
		slog.String("order_id", params.OrderId),
		slog.String("session_id", sessionID),
		slog.Int64("amount", pi.Amount),
	).Info("hold confirmed, payment intent capturable")

	return params
}

// handlePaymentIntentSucceeded reacts to a PaymentIntent reaching the succeeded
// (captured) state. Its main value is capturing captures done OUTSIDE our API — e.g.
// directly in the Stripe Dashboard — which otherwise leave no "capture amount successful"
// trace and are only noticed later by the reconciler. Returning paid params lets the
// shared invoice path (StripeEvent) register the invoice in real time; the order-level
// idempotency guard in processInvoice prevents a duplicate when our own capture API or
// the checkout.session.completed flow already invoiced the order.
func (s *StripeClient) handlePaymentIntentSucceeded(evt *stripe.Event) *entity.CheckoutParams {
	piID := evt.GetObjectValue("id")
	log := s.log.With(
		slog.Any("event_type", evt.Type),
		slog.String("event_id", evt.ID),
		slog.String("payment_id", piID),
	)

	if s.db == nil {
		log.Warn("database not configured")
		return nil
	}

	// Deduplication: skip if this exact event was already processed.
	existing, _ := s.db.GetCheckoutParamsForEvent(evt.ID)
	if existing != nil && existing.OrderId != "" {
		log.With(slog.String("order_id", existing.OrderId)).Debug("event already processed")
		return nil
	}

	pi, err := s.sc.PaymentIntents.Get(piID, nil)
	if err != nil {
		log.With(sl.Err(err)).Error("get payment intent from stripe")
		return nil
	}

	// Resolve the originating checkout session (same approach as handleAmountCapturable)
	// so we can load the saved checkout params by session_id.
	iter := s.sc.CheckoutSessions.List(&stripe.CheckoutSessionListParams{
		PaymentIntent: stripe.String(piID),
	})
	var sessionID string
	if iter.Next() {
		sessionID = iter.CheckoutSession().ID
	}
	if err := iter.Err(); err != nil {
		log.With(sl.Err(err)).Error("list checkout sessions for payment intent")
	}
	if sessionID == "" {
		// No session means this PaymentIntent is not one of ours (e.g. a foreign
		// integration sharing the account) — nothing to invoice.
		log.Debug("no checkout session found for payment intent, ignoring")
		return nil
	}

	params, err := s.db.GetCheckoutParamsSession(sessionID)
	if err != nil {
		log.With(sl.Err(err), slog.String("session_id", sessionID)).Error("get checkout params from database")
		return nil
	}
	if params == nil || params.OrderId == "" {
		log.With(slog.String("session_id", sessionID)).Warn("checkout params not found for succeeded payment intent")
		return nil
	}

	params.PaymentId = pi.ID
	params.EventId = evt.ID
	params.Status = string(pi.Status)
	params.Total = pi.Amount
	params.AmountPaid = pi.AmountReceived
	params.Paid = true
	params.Modified = time.Now()

	if err = s.db.SaveCheckoutParams(params); err != nil {
		log.With(sl.Err(err)).Error("update checkout params")
	}

	// Real-time, timestamped trace of the capture — fires for Dashboard captures too.
	log.With(
		slog.String("order_id", params.OrderId),
		slog.String("session_id", sessionID),
		slog.Int64("amount", pi.Amount),
		slog.String("currency", string(pi.Currency)),
		slog.String("tg_topic", entity.TopicPayment),
	).Info("payment captured")

	return params
}

func (s *StripeClient) checkCustomer(sess *stripe.CheckoutSession) {
	customer := sess.Customer
	if customer == nil {
		customer = &stripe.Customer{
			Email: sess.CustomerEmail,
		}
	}
	if sess.CustomerDetails != nil {
		customer.Name = sess.CustomerDetails.Name
		customer.Email = sess.CustomerDetails.Email
		customer.Phone = sess.CustomerDetails.Phone
		customer.Address = sess.CustomerDetails.Address
		if sess.CustomerEmail == "" {
			sess.CustomerEmail = sess.CustomerDetails.Email
		}
	}
	sess.Customer = customer
}

func (s *StripeClient) HoldAmount(params *entity.CheckoutParams) (*entity.Payment, error) {
	log := s.log.With(
		slog.Int64("total", params.Total),
		slog.String("currency", params.Currency),
		slog.String("order_id", params.OrderId),
	)
	defer func() {
		s.saveCheckoutParams(params)
	}()

	successUrl := params.SuccessUrl
	if successUrl == "" {
		successUrl = s.successUrl
	}
	if successUrl == "" {
		return nil, fmt.Errorf("missing success url")
	}

	csParams := s.sessionParamsFromCheckout(params)
	csParams.PaymentIntentData = &stripe.CheckoutSessionPaymentIntentDataParams{
		CaptureMethod: stripe.String("manual"),
	}

	cs, err := s.sc.CheckoutSessions.New(csParams)
	if err != nil {
		err = s.parseErr(err)
		return nil, fmt.Errorf("stripe response: %w", err)
	}

	params.Payload = cs
	params.SessionId = cs.ID
	params.Status = string(cs.Status)

	payment := &entity.Payment{
		Id:      cs.ID,
		OrderId: params.OrderId,
		Amount:  params.Total,
		Link:    cs.URL,
	}

	// session_id maps this order to its Stripe session, the key linking later
	// hold-confirmed / capture / cancel events back to this order in the logs.
	log.With(slog.String("session_id", cs.ID)).Info("hold link created")
	return payment, nil
}

// CaptureAmount captures a previously held PaymentIntent. On success it marks the
// stored checkout params as paid and persists them (assigning a synthetic event id
// when none exists yet) so the returned params can drive asynchronous invoice
// registration and survive a retry-queue reload by event id.
func (s *StripeClient) CaptureAmount(sessionId string, amount int64) (*entity.Payment, *entity.CheckoutParams, error) {
	log := s.log.With(
		slog.Int64("amount", amount),
		slog.String("session_id", sessionId),
	)

	params, err := s.db.GetCheckoutParamsSession(sessionId)
	if err != nil {
		log.With(
			sl.Err(err),
		).Warn("failed to get checkout params from database")
		return nil, nil, fmt.Errorf("session not found")
	}
	if params == nil {
		return nil, nil, fmt.Errorf("session not found")
	}
	if params.PaymentId == "" {
		return nil, nil, fmt.Errorf("payment id not found")
	}
	if amount == 0 {
		amount = params.Total
	}

	log = log.With(
		slog.String("currency", params.Currency),
		slog.String("order_id", params.OrderId),
		slog.String("payment_id", params.PaymentId),
	)
	if params.ClientDetails != nil {
		log = log.With(slog.String("client_name", params.ClientDetails.Name))
	}

	captureParams := &stripe.PaymentIntentCaptureParams{
		AmountToCapture: stripe.Int64(amount),
	}

	result, err := s.sc.PaymentIntents.Capture(params.PaymentId, captureParams)
	if err != nil && isUnexpectedState(err) {
		// An intent with capture_method automatic was charged on confirmation, so the
		// capture the shop still sends is refused. The money is in: report a capture.
		if pi, getErr := s.sc.PaymentIntents.Get(params.PaymentId, nil); getErr == nil &&
			pi.Status == stripe.PaymentIntentStatusSucceeded {
			log.With(
				slog.String("capture_method", string(pi.CaptureMethod)),
				slog.Int64("amount_received", pi.AmountReceived),
			).Info("payment intent already captured, capture treated as success")
			result, err = pi, nil
		}
	}
	if err != nil {
		err = s.parseErr(err)
		// Return params so callers can log the order being captured (resolved from the
		// session) rather than whatever order_id the request body carried.
		return nil, params, fmt.Errorf("stripe response: %w", err)
	}

	params.PaymentId = result.ID
	params.Total = result.Amount
	params.AmountPaid = result.AmountReceived
	params.Status = string(result.Status)
	params.Paid = true
	if params.EventId == "" {
		params.EventId = "capture_" + result.ID
	}
	s.saveCheckoutParams(params)

	payment := &entity.Payment{
		Id:      result.ID,
		OrderId: params.OrderId,
		Amount:  result.Amount,
	}

	log.Info("capture amount successful")
	return payment, params, nil
}

// ErrPaymentIntentNotFound signals that Stripe has no such PaymentIntent (HTTP 404 /
// resource_missing). It is terminal — the intent will never appear — so callers should
// stop polling rather than treating it as a transient failure.
var ErrPaymentIntentNotFound = errors.New("payment intent not found")

// PaymentIntentStatus fetches a PaymentIntent and returns its live status string and
// the amount captured so far. Used by the reconciler to decide per-hold actions.
// Returns ErrPaymentIntentNotFound when Stripe reports the intent does not exist.
func (s *StripeClient) PaymentIntentStatus(piID string) (status string, amountReceived int64, err error) {
	pi, err := s.sc.PaymentIntents.Get(piID, nil)
	if err != nil {
		var stripeErr *stripe.Error
		if errors.As(err, &stripeErr) &&
			(stripeErr.HTTPStatusCode == 404 || stripeErr.Code == stripe.ErrorCodeResourceMissing) {
			return "", 0, ErrPaymentIntentNotFound
		}
		return "", 0, s.parseErr(err)
	}
	return string(pi.Status), pi.AmountReceived, nil
}

// PaymentStatus returns the live Stripe state for an order, looked up by the stored
// checkout params. It prefers the PaymentIntent, falls back to the CheckoutSession,
// and finally to the locally stored status when Stripe cannot be queried.
func (s *StripeClient) PaymentStatus(orderId string) (*entity.PaymentStatus, error) {
	params, err := s.db.GetCheckoutParamsByOrder(orderId)
	if err != nil {
		return nil, fmt.Errorf("order not found")
	}
	if params == nil {
		return nil, fmt.Errorf("order not found")
	}

	st := &entity.PaymentStatus{
		OrderId:   params.OrderId,
		PaymentId: params.PaymentId,
		SessionId: params.SessionId,
		Status:    params.Status,
		Amount:    params.Total,
		Currency:  params.Currency,
		Paid:      params.Paid,
		InvoiceId: params.InvoiceId,
		Source:    "stored",
	}

	if params.PaymentId != "" {
		pi, err := s.sc.PaymentIntents.Get(params.PaymentId, &stripe.PaymentIntentParams{
			Expand: []*string{stripe.String("latest_charge")},
		})
		if err != nil {
			return nil, fmt.Errorf("stripe response: %w", s.parseErr(err))
		}
		st.Status = string(pi.Status)
		if pi.LatestCharge != nil {
			st.AmountRefunded = pi.LatestCharge.AmountRefunded
		}
		if pi.Status == stripe.PaymentIntentStatusSucceeded {
			st.PaymentStatus = entity.RefundState(pi.AmountReceived, st.AmountRefunded)
		}
		st.Amount = pi.Amount
		st.AmountReceived = pi.AmountReceived
		st.Currency = strings.ToUpper(string(pi.Currency))
		st.Paid = pi.Status == stripe.PaymentIntentStatusSucceeded
		st.Captured = pi.AmountReceived > 0
		st.Source = "payment_intent"
		return st, nil
	}

	if params.SessionId != "" {
		sess, err := s.sc.CheckoutSessions.Get(params.SessionId, nil)
		if err != nil {
			return nil, fmt.Errorf("stripe response: %w", s.parseErr(err))
		}
		st.Status = string(sess.Status)
		st.Amount = sess.AmountTotal
		st.Currency = strings.ToUpper(string(sess.Currency))
		st.Paid = sess.PaymentStatus == stripe.CheckoutSessionPaymentStatusPaid
		st.Source = "checkout_session"
		if sess.PaymentIntent != nil {
			st.PaymentId = sess.PaymentIntent.ID
		}
		return st, nil
	}

	return st, nil
}

// CancelPayment cancels a held PaymentIntent. It also returns the checkout params
// resolved from the session so callers can log the order being canceled (resolved from
// the session) rather than whatever order_id the request carried.
func (s *StripeClient) CancelPayment(sessionId, reason string) (*entity.Payment, *entity.CheckoutParams, error) {
	log := s.log.With(
		slog.String("session_id", sessionId),
	)

	params, err := s.db.GetCheckoutParamsSession(sessionId)
	if err != nil {
		log.With(
			sl.Err(err),
		).Warn("failed to get checkout params from database")
		return nil, nil, fmt.Errorf("session not found")
	}
	if params == nil {
		return nil, nil, fmt.Errorf("session not found")
	}
	if params.PaymentId == "" {
		return nil, params, fmt.Errorf("payment id not found")
	}

	log = log.With(
		slog.Int64("amount", params.Total),
		slog.String("currency", params.Currency),
		slog.String("order_id", params.OrderId),
		slog.String("payment_id", params.PaymentId),
	)
	if params.ClientDetails != nil {
		log = log.With(slog.String("client_name", params.ClientDetails.Name))
	}

	// Stripe supports one of the following reasons: duplicate, fraudulent, requested_by_customer, abandoned
	if reason == "" {
		reason = "requested_by_customer"
	} else {
		if reason != "duplicate" && reason != "fraudulent" && reason != "requested_by_customer" && reason != "abandoned" {
			return nil, params, fmt.Errorf("invalid cancellation reason; must be one of duplicate, fraudulent, requested_by_customer, abandoned")
		}
	}

	cancelParams := &stripe.PaymentIntentCancelParams{
		CancellationReason: stripe.String(reason),
	}

	result, err := s.sc.PaymentIntents.Cancel(params.PaymentId, cancelParams)
	if err != nil {
		err = s.parseErr(err)
		return nil, params, fmt.Errorf("stripe response: %w", err)
	}

	payment := &entity.Payment{
		Id:      result.ID,
		OrderId: params.OrderId,
		Amount:  result.Amount,
	}

	log.Info("payment cancelled")
	return payment, params, nil
}

func (s *StripeClient) PayAmount(params *entity.CheckoutParams) (*entity.Payment, error) {
	log := s.log.With(
		slog.Int64("total", params.Total),
		slog.String("currency", params.Currency),
		slog.String("order_id", params.OrderId),
	)
	defer func() {
		s.saveCheckoutParams(params)
	}()

	successUrl := params.SuccessUrl
	if successUrl == "" {
		successUrl = s.successUrl
	}
	if successUrl == "" {
		return nil, fmt.Errorf("missing success url")
	}

	if params.ClientDetails.Email == "" {
		return nil, fmt.Errorf("missing email address")
	}
	log = log.With(slog.String("email", params.ClientDetails.Email))

	csParams := s.sessionParamsFromCheckout(params)

	cs, err := s.sc.CheckoutSessions.New(csParams)
	if err != nil {
		err = s.parseErr(err)
		return nil, fmt.Errorf("stripe checkout session: %w", err)
	}
	//log = log.With(slog.String("session_id", cs.ID))

	params.Payload = cs
	params.SessionId = cs.ID
	params.Status = string(cs.Status)

	payment := &entity.Payment{
		Id:      cs.ID,
		OrderId: params.OrderId,
		Amount:  params.Total,
		Link:    cs.URL,
	}

	log.Info("payment link created")
	return payment, nil
}

func (s *StripeClient) sessionParamsFromCheckout(pm *entity.CheckoutParams) *stripe.CheckoutSessionParams {
	var lineItems []*stripe.CheckoutSessionLineItemParams
	for _, item := range pm.LineItems {
		lineItems = append(lineItems, &stripe.CheckoutSessionLineItemParams{
			PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
				Currency: stripe.String(pm.Currency),
				ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
					Name: stripe.String(item.Name),
				},
				UnitAmount: stripe.Int64(item.Price),
			},
			Quantity: stripe.Int64(item.Qty),
		})
	}
	return &stripe.CheckoutSessionParams{
		Mode:          stripe.String(string(stripe.CheckoutSessionModePayment)),
		LineItems:     lineItems,
		Metadata:      map[string]string{"order_id": pm.OrderId},
		SuccessURL:    stripe.String(s.successUrl),
		CustomerEmail: stripe.String(strings.TrimSpace(pm.ClientDetails.Email)),
	}
}

func (s *StripeClient) saveCheckoutParams(params *entity.CheckoutParams) {
	if s.testMode {
		if !strings.HasPrefix(params.OrderId, "test_") {
			originalId := params.OrderId
			params.OrderId = "test_" + params.OrderId
			s.log.With(
				slog.String("original_order_id", originalId),
				slog.String("modified_order_id", params.OrderId),
			).Debug("prefixed order ID with test_ in test mode")
		}
	}
	if s.db == nil {
		s.log.Warn("database not configured, skipping save checkout params")
		return
	}
	err := s.db.SaveCheckoutParams(params)
	if err != nil {
		s.log.With(
			sl.Err(err),
		).Error("save checkout params to database")
	}
}
