package wfirma

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"wfsync/entity"
)

// fakeWFirmaPDF builds the part of a PDF the confirmation check reads: unencrypted dictionaries.
func fakeWFirmaPDF(pages, images int) []byte {
	var b strings.Builder
	b.WriteString("%PDF-1.7\n<< /Count 1 /Kids [ 5 0 R ] /Type /Pages >>\n")
	b.WriteString(strings.Repeat("<< /Parent 4 0 R /StructParents 0 /Type /Page >>\n", pages))
	b.WriteString(strings.Repeat("<< /Filter /FlateDecode /Subtype /Image /Type /XObject >>\n", images))
	return []byte(b.String())
}

func TestIsTransactionConfirmation(t *testing.T) {
	cases := []struct {
		name          string
		pages, images int
		want          bool
	}{
		{"confirmation: one page, three images", 1, 3, true},
		{"one-page invoice has two images", 1, 2, false},
		{"long invoice has four images", 8, 4, false},
		{"three images on two pages is not a confirmation", 2, 3, false},
		{"no readable structure", 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransactionConfirmation(fakeWFirmaPDF(tc.pages, tc.images)); got != tc.want {
				t.Errorf("isTransactionConfirmation = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDownloadFinalInvoice: a confirmation is refused and leaves no file; DownloadInvoice,
// which every other flow uses, keeps saving whatever wFirma returns.
func TestDownloadFinalInvoice(t *testing.T) {
	cases := []struct {
		name    string
		pdf     []byte
		final   bool
		wantErr error
		wantN   int
	}{
		{"final, confirmation: refused, no file", fakeWFirmaPDF(1, 3), true, entity.ErrInvoiceFileNotReady, 0},
		{"final, invoice: saved", fakeWFirmaPDF(8, 4), true, nil, 1},
		{"best effort, confirmation: saved", fakeWFirmaPDF(1, 3), false, nil, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newLocalCopyClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write(tc.pdf)
			})
			c.filePath = t.TempDir()
			download := c.DownloadInvoice
			if tc.final {
				download = c.DownloadFinalInvoice
			}
			_, _, err := download(context.Background(), "123")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			saved, _ := filepath.Glob(filepath.Join(c.filePath, "*"))
			if len(saved) != tc.wantN {
				t.Errorf("saved %d files, want %d", len(saved), tc.wantN)
			}
			_ = os.RemoveAll(c.filePath)
		})
	}
}

// TestDownloadInvoiceLogsNonPDFBody keeps the reason wFirma gives when it answers a
// download with something other than a PDF: the error alone says only the content type.
func TestDownloadInvoiceLogsNonPDFBody(t *testing.T) {
	const reason = "invoice is not available"
	c, _ := newLocalCopyClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"code":"ERROR","message":"` + reason + `"}}`))
	})
	var logged bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logged, nil))

	_, _, err := c.DownloadInvoice(context.Background(), "123")
	if err == nil || !strings.Contains(err.Error(), "unsupported content type") {
		t.Fatalf("err = %v, want unsupported content type", err)
	}
	if !strings.Contains(logged.String(), reason) {
		t.Errorf("log does not carry the response body: %s", logged.String())
	}
}

// TestKSefFieldsForLog keeps only the fields the readiness decision reads.
func TestKSefFieldsForLog(t *testing.T) {
	got := ksefFieldsForLog(map[string]json.RawMessage{
		"id":                    json.RawMessage(`"123"`),
		"ksef_status":           json.RawMessage(`"processing"`),
		"ksef_reference_number": json.RawMessage(`""`),
	})
	if len(got) != 2 || got["ksef_status"] != "processing" {
		t.Errorf("ksefFieldsForLog = %v", got)
	}
}

// TestIsKSefAuthError ensures the KSeF-authorization detector fires only on the
// authorization error that the draft fallback is meant to recover from, and not on
// unrelated validation errors that happen to mention KSeF or authorization.
func TestIsKSefAuthError(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want bool
	}{
		{
			name: "real ksef authorization error",
			msg:  "Brak autoryzacji w KSeF 2.0. Zautoryzuj się w zakładce PRZYCHODY » KSEF I INTEGRACJE",
			want: true,
		},
		{
			name: "version-agnostic wording",
			msg:  "Brak autoryzacji w KSeF. Zautoryzuj się.",
			want: true,
		},
		{
			name: "ksef without authorization wording",
			msg:  "Faktura odrzucona przez KSeF: błąd struktury",
			want: false,
		},
		{
			name: "authorization without ksef",
			msg:  "Brak autoryzacji do tej operacji",
			want: false,
		},
		{
			name: "ordinary validation error",
			msg:  "nip: This field is required.",
			want: false,
		},
		{
			name: "empty",
			msg:  "",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isKSefAuthError(tc.msg); got != tc.want {
				t.Errorf("isKSefAuthError(%q) = %v, want %v", tc.msg, got, tc.want)
			}
		})
	}
}

// TestClassifyKSefFields verifies the KSeF-readiness gate that decides whether the full
// invoice PDF is downloadable yet or wFirma would still hand back a transaction confirmation.
func TestClassifyKSefFields(t *testing.T) {
	fields := func(m map[string]string) map[string]json.RawMessage {
		out := make(map[string]json.RawMessage, len(m))
		for k, v := range m {
			b, _ := json.Marshal(v)
			out[k] = b
		}
		return out
	}

	cases := []struct {
		name   string
		fields map[string]json.RawMessage
		want   ksefState
	}{
		{
			name:   "non-ksef invoice (no ksef fields)",
			fields: fields(map[string]string{"id": "123", "fullnumber": "FV 1/2026", "total": "100"}),
			want:   ksefNone,
		},
		{
			name:   "ksef reference number assigned",
			fields: fields(map[string]string{"id": "123", "ksef_reference_number": "5273103291-20260715-3D8A71800003-34", "ksef_annotation": ""}),
			want:   ksefNumbered,
		},
		{
			name:   "sent: registration date and annotation DI, no number (PL-854 at 11:19)",
			fields: fields(map[string]string{"id": "123", "ksef_registration_date": "2026-12-09 11:18:40", "ksef_annotation": "DI", "ksef_reference_number": ""}),
			want:   ksefSent,
		},
		{
			name:   "sent: only registration date present",
			fields: fields(map[string]string{"id": "123", "ksef_registration_date": "2026-07-15 08:45:07"}),
			want:   ksefSent,
		},
		{
			name:   "sent: status ok, no number",
			fields: fields(map[string]string{"id": "123", "ksef_status": "ok", "ksef_reference_number": ""}),
			want:   ksefSent,
		},
		{
			name:   "proforma with empty ksef fields",
			fields: fields(map[string]string{"id": "123", "type": "proforma", "ksef_status": "", "ksef_reference_number": "", "ksef_registration_date": ""}),
			want:   ksefNone,
		},
		{
			name:   "draft is never sent to KSeF",
			fields: fields(map[string]string{"id": "123", "type": "normal_draft", "ksef_reference_number": "", "ksef_registration_date": ""}),
			want:   ksefNone,
		},
		{
			name:   "pending: nothing sent yet",
			fields: fields(map[string]string{"id": "123", "type": "normal", "ksef_status": "processing", "ksef_reference_number": "", "ksef_registration_date": ""}),
			want:   ksefPending,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyKSefFields(tc.fields); got != tc.want {
				t.Errorf("classifyKSefFields = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDownloadFinalInvoiceNeedsKSefNumber: without a KSeF number the B2B download answers
// "not ready" at once — no wait budget, no download request — and downloads once numbered.
func TestDownloadFinalInvoiceNeedsKSefNumber(t *testing.T) {
	cases := []struct {
		name          string
		invoice       string
		wantErr       error
		wantDownloads int
	}{
		{"sent, no number: not ready, not downloaded",
			`"type":"normal","ksef_registration_date":"2026-12-09 11:18:40","ksef_annotation":"DI","ksef_reference_number":""`,
			entity.ErrInvoiceFileNotReady, 0},
		{"pending: not ready, not downloaded",
			`"type":"normal","ksef_registration_date":"","ksef_reference_number":""`,
			entity.ErrInvoiceFileNotReady, 0},
		{"numbered: downloaded",
			`"type":"normal","ksef_registration_date":"2026-12-09 11:18:40","ksef_annotation":"","ksef_reference_number":"5273103291-20261209-3D8A71800003-34"`,
			nil, 1},
		{"draft: downloaded",
			`"type":"normal_draft","ksef_registration_date":"","ksef_reference_number":""`,
			nil, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			downloads := 0
			c, _ := newLocalCopyClient(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/invoices/get/") {
					_, _ = io.WriteString(w, `{"status":{"code":"OK"},"invoices":{"0":{"invoice":{"id":"123",`+tc.invoice+`}}}}`)
					return
				}
				mu.Lock()
				downloads++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write(fakeWFirmaPDF(8, 4))
			})
			c.filePath = t.TempDir()
			c.ksefDownloadWait = 30 * time.Second

			start := time.Now()
			_, _, err := c.DownloadFinalInvoice(context.Background(), "123")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Errorf("took %v, want no wait", elapsed)
			}
			mu.Lock()
			defer mu.Unlock()
			if downloads != tc.wantDownloads {
				t.Errorf("download requests = %d, want %d", downloads, tc.wantDownloads)
			}
		})
	}
}

// TestRawJSONString covers wFirma's inconsistent scalar quoting.
func TestRawJSONString(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`"ok"`, "ok"},
		{`"  spaced  "`, "  spaced  "},
		{`123`, "123"},
		{`null`, ""},
		{``, ""},
	}
	for _, tc := range cases {
		if got := rawJSONString(json.RawMessage(tc.in)); got != tc.want {
			t.Errorf("rawJSONString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestExtractInvoiceErrorsNodes covers the response nodes that carry validation errors.
// A node the extractor does not read degrades to "unknown error", which is how an OSS
// rejection on vat_moss_details became undiagnosable — so each node is pinned here.
func TestExtractInvoiceErrorsNodes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "vat_moss_detail error (singular relation)",
			body: `{"invoices":{"0":{"invoice":{"vat_moss_details":{"vat_moss_detail":{"type":"WSTO",
				"errors":{"0":{"error":{"field":"type","message":"Invalid value."}}}}}}}},
				"status":{"code":"ERROR"}}`,
			want: `vat_moss_detail[WSTO]: type: Invalid value.`,
		},
		{
			name: "vat_moss_detail error (indexed form)",
			body: `{"invoices":{"0":{"invoice":{"vat_moss_details":{"0":{"vat_moss_detail":{"type":"WSTO",
				"errors":{"0":{"error":{"field":"type","message":"Invalid value."}}}}}}}}},
				"status":{"code":"ERROR"}}`,
			want: `vat_moss_detail[WSTO]: type: Invalid value.`,
		},
		{
			// The shape wFirma actually returned for order 17104: the errors hang off a
			// vat_moss_detail sibling, while the vat_moss_details node it was given is
			// echoed back clean.
			name: "vat_moss_detail error as a sibling of vat_moss_details",
			body: `{"invoices":{"0":{"invoice":{
				"vat_moss_details":{"vat_moss_detail":{"type":"WSTO","evidence1_type":"A"}},
				"vat_moss_detail":{"errors":{"0":{"error":{"field":"type","message":"Nieprawidłowy kod typu usługi."}}}}}}},
				"status":{"code":"ERROR"}}`,
			want: `vat_moss_detail[]: type: Nieprawidłowy kod typu usługi.`,
		},
		{
			// Nothing typed matches, so the raw sweep has to find it. This is the guard
			// against the next unknown node silently reading as "unknown error".
			name: "error on an unknown node found by the raw sweep",
			body: `{"invoices":{"0":{"invoice":{"some_future_node":{"errors":{"0":{"error":{
				"field":"code","message":"Invalid value."}}}}}}},"status":{"code":"ERROR"}}`,
			want: `some_future_node.errors.0 code: Invalid value.`,
		},
		{
			name: "request-level error outside the invoices node",
			body: `{"errors":{"0":{"error":{"field":"invoice","message":"Rejected."}}},"status":{"code":"ERROR"}}`,
			want: `invoice: Rejected.`,
		},
		{
			name: "errors as a json array",
			body: `{"invoices":{"0":{"invoice":{"errors":[{"error":{"field":"date","message":"Required."}}]}}},
				"status":{"code":"ERROR"}}`,
			want: `date: Required.`,
		},
		{
			name: "no errors anywhere falls back to status message",
			body: `{"invoices":{"0":{"invoice":{"errors":false}}},"status":{"code":"ERROR","message":"NOT FOUND"}}`,
			want: `NOT FOUND`,
		},
		{
			name: "nothing at all",
			body: `{"status":{"code":"ERROR"}}`,
			want: `unknown error`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp InvoiceResponse
			body := []byte(tc.body)
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := extractInvoiceErrors(&resp, body); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
