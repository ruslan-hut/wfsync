package stripeclient

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"wfsync/entity"

	"github.com/stripe/stripe-go/v76"
	"github.com/stripe/stripe-go/v76/client"
)

// fakeStripeAPI answers capture and retrieve of one PaymentIntent with canned bodies.
func fakeStripeAPI(t *testing.T, captureStatus int, captureBody, getBody string) *client.API {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/capture") {
			w.WriteHeader(captureStatus)
			_, _ = io.WriteString(w, captureBody)
			return
		}
		_, _ = io.WriteString(w, getBody)
	}))
	t.Cleanup(srv.Close)
	backend := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(srv.URL),
		HTTPClient:        srv.Client(),
		MaxNetworkRetries: stripe.Int64(0),
		LeveledLogger:     &stripe.LeveledLogger{Level: stripe.LevelNull},
	})
	sc := &client.API{}
	sc.Init("sk_test_fake", &stripe.Backends{API: backend, Connect: backend, Uploads: backend})
	return sc
}

const alreadyCaptured = `{"error":{"code":"payment_intent_unexpected_state","message":"This PaymentIntent could not be captured because it has already been captured.","type":"invalid_request_error"}}`

func TestCaptureAmountAlreadyCaptured(t *testing.T) {
	cases := []struct {
		name          string
		captureStatus int
		captureBody   string
		getBody       string
		wantErr       bool
		wantPaid      bool
	}{
		{"captured now", 200,
			`{"id":"pi_1","object":"payment_intent","status":"succeeded","amount":5000,"amount_received":5000}`,
			``, false, true},
		{"automatic intent already captured: success", 400, alreadyCaptured,
			`{"id":"pi_1","object":"payment_intent","status":"succeeded","capture_method":"automatic","amount":5000,"amount_received":5000}`,
			false, true},
		{"unexpected state, intent canceled: error", 400,
			`{"error":{"code":"payment_intent_unexpected_state","message":"This PaymentIntent could not be captured because it has a status of canceled.","type":"invalid_request_error"}}`,
			`{"id":"pi_1","object":"payment_intent","status":"canceled","amount":5000}`,
			true, false},
		{"other error: error", 400,
			`{"error":{"code":"amount_too_large","message":"too large","type":"invalid_request_error"}}`,
			`{"id":"pi_1","object":"payment_intent","status":"succeeded","amount":5000,"amount_received":5000}`,
			true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := &entity.CheckoutParams{OrderId: "18100", SessionId: "cs_1", PaymentId: "pi_1", Total: 5000, Currency: "PLN"}
			s := &StripeClient{
				sc:  fakeStripeAPI(t, tc.captureStatus, tc.captureBody, tc.getBody),
				db:  &memDb{p: map[string]*entity.CheckoutParams{"cs_1": params}},
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			pm, got, err := s.CaptureAmount("cs_1", 0)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got == nil || got.Paid != tc.wantPaid {
				t.Errorf("params paid = %v, want %v", got != nil && got.Paid, tc.wantPaid)
			}
			if !tc.wantErr && (pm == nil || pm.Id != "pi_1" || pm.Amount != 5000) {
				t.Errorf("payment = %+v, want pi_1 for 5000", pm)
			}
		})
	}
}
