package database

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"wfsync/entity"
)

func TestLogTaxId(t *testing.T) {
	tests := []struct {
		name        string
		customField string
		wantTaxId   string
		wantWarn    string
	}{
		{name: "nested empty nip", customField: `{"account":{"2":""}}`},
		{name: "flat empty nip", customField: `{"2":""}`},
		{name: "opencart empty marker", customField: `[]`},
		{name: "nested filled nip", customField: `{"account":{"2":"Lu36712803"}}`, wantTaxId: "Lu36712803"},
		{name: "flat filled nip", customField: `{"2":"DE362155758"}`, wantTaxId: "DE362155758"},
		{name: "nip key missing", customField: `{"account":{"5":"x"}}`, wantWarn: "no tax id extracted"},
		{name: "malformed json", customField: `{"account":`, wantWarn: "malformed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			s := &MySql{
				log:   slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
				nipId: "2",
			}
			var client entity.ClientDetails
			found, err := client.ParseTaxId(s.nipId, tt.customField)
			s.logTaxId("1", tt.customField, client.TaxId, found, err)

			if client.TaxId != tt.wantTaxId {
				t.Errorf("tax id = %q, want %q", client.TaxId, tt.wantTaxId)
			}
			out := buf.String()
			hasWarn := strings.Contains(out, "level=WARN")
			if tt.wantWarn == "" && hasWarn {
				t.Errorf("unexpected WARN: %s", out)
			}
			if tt.wantWarn != "" && (!hasWarn || !strings.Contains(out, tt.wantWarn)) {
				t.Errorf("want WARN containing %q, got: %s", tt.wantWarn, out)
			}
		})
	}
}
