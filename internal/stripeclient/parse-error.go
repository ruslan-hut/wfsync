package stripeclient

import (
	"errors"
	"fmt"

	"github.com/stripe/stripe-go/v76"
)

func (s *StripeClient) parseErr(err error) error {
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) {
		return fmt.Errorf("stripe error (status %d, code %s): %s",
			stripeErr.HTTPStatusCode,
			stripeErr.Code,
			stripeErr.Msg)
	}
	return err
}

// isUnexpectedState reports Stripe's payment_intent_unexpected_state: the intent is not in
// a state the operation accepts, e.g. capturing one that is already captured.
func isUnexpectedState(err error) bool {
	var stripeErr *stripe.Error
	return errors.As(err, &stripeErr) && stripeErr.Code == stripe.ErrorCodePaymentIntentUnexpectedState
}
