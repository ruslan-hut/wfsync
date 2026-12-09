package core

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"wfsync/entity"
)

// b2bInvoiceService is a stub wFirma for the B2B invoice flow: a local copy that may hold
// the order's faktura, and a download that can say the file is not ready yet.
type b2bInvoiceService struct {
	InvoiceService
	dir         string
	local       *entity.Payment
	localErr    error
	downloadErr error
	registers   int
	downloads   []string
}

func (s *b2bInvoiceService) ExpectedB2BVATRate(_ string, _ bool) int { return 0 }

func (s *b2bInvoiceService) RegisteredInvoice(*entity.CheckoutParams) (*entity.Payment, error) {
	return s.local, s.localErr
}

func (s *b2bInvoiceService) RegisterInvoice(_ context.Context, params *entity.CheckoutParams) (*entity.Payment, error) {
	s.registers++
	return &entity.Payment{Id: "900", OrderId: params.OrderId}, nil
}

func (s *b2bInvoiceService) DownloadFinalInvoice(_ context.Context, id string) (string, *entity.FileMeta, error) {
	s.downloads = append(s.downloads, id)
	if s.downloadErr != nil {
		return "", nil, s.downloadErr
	}
	name := "invoice-" + id + ".pdf"
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte("pdf"), 0o644); err != nil {
		return "", nil, err
	}
	return name, nil, nil
}

// A repeat request for an invoice the local copy holds goes straight to the file and never
// re-runs registration (contractor sync, VIES, invoices/find).
func TestB2BCreateInvoiceRepeat(t *testing.T) {
	split := &entity.Payment{Id: "11"}
	split.Parts = []*entity.Payment{{Id: "11"}, {Id: "12"}}

	cases := []struct {
		name          string
		local         *entity.Payment
		localErr      error
		downloadErr   error
		wantErr       error
		wantRegisters int
		wantDownloads []string
	}{
		{"held locally, no KSeF number yet", &entity.Payment{Id: "627243156"}, nil, entity.ErrInvoiceFileNotReady,
			entity.ErrInvoiceFileNotReady, 0, []string{"627243156"}},
		{"held locally, numbered", &entity.Payment{Id: "627243156"}, nil, nil,
			nil, 0, []string{"627243156"}},
		{"held locally, split", split, nil, nil,
			nil, 0, []string{"11", "12"}},
		{"not held locally: registers", nil, nil, nil,
			nil, 1, []string{"900"}},
		{"local copy unreadable: registers", nil, errors.New("mongo down"), nil,
			nil, 1, []string{"900"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			inv := &b2bInvoiceService{dir: dir, local: tc.local, localErr: tc.localErr, downloadErr: tc.downloadErr}
			c := &Core{inv: inv, filePath: dir, fileUrl: "https://files.test/", log: slog.Default()}

			payment, err := c.B2BCreateInvoice(context.Background(), testB2BOrder())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if inv.registers != tc.wantRegisters {
				t.Errorf("registrations = %d, want %d", inv.registers, tc.wantRegisters)
			}
			if len(inv.downloads) != len(tc.wantDownloads) {
				t.Fatalf("downloads = %v, want %v", inv.downloads, tc.wantDownloads)
			}
			for i := range tc.wantDownloads {
				if inv.downloads[i] != tc.wantDownloads[i] {
					t.Errorf("downloads = %v, want %v", inv.downloads, tc.wantDownloads)
				}
			}
			if err == nil && payment.InvoiceFile == "" {
				t.Error("payment carries no file")
			}
		})
	}
}
