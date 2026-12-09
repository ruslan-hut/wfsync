# wFirma KSeF Download — Transaction Confirmation vs. Full Invoice

## Symptom

For some invoices, `DownloadInvoice` (`internal/wfirma/invoice.go`, endpoint
`invoices/download/{id}` with `page=invoice`) returns a **QR-code summary form** instead of
the real invoice:

- seller / buyer data, `Kwota należności ogółem`, **two QR codes**
  (`Sprawdź fakturę w KSeF` / `Zweryfikuj wystawcę faktury`),
- **no line items, no invoice number, no KSeF number**.

Downloading the same invoice manually from the wFirma web cabinet a little later yields the
full standard invoice (with `Numer w KSeF …` and `Data przetworzenia w KSeF …`).

## Cause

The QR-only form is wFirma's KSeF **"Potwierdzenie transakcji"** (transaction confirmation).
Per wFirma's own help pages: *when an invoice has been sent to KSeF but has not yet been
processed, the full invoice cannot be printed — only a transaction confirmation is available.*
The full invoice PDF becomes downloadable only **after** KSeF processing assigns the KSeF
number.

Our download runs right after invoice creation (capture flow / OpenCart invoice handler),
while the invoice is still being processed by KSeF, so wFirma hands back the confirmation.
The manual web download worked only because it happened after processing completed.

This is **not** controlled by any `invoices/download` parameter (the endpoint's parameters —
`page`, `address`, `leaflet`, `duplicate`, `payment_cashbox_documents`,
`warehouse_documents` — do not select confirmation vs. invoice), and it is **unrelated** to
the "Zezwól na wybór typu dokumentu przy drukowaniu faktury offline" account setting.

## Fix

Before downloading, `DownloadInvoice` polls `invoices/get/{id}` and waits until the invoice
is sent to KSeF (a KSeF number or registration date is assigned, or `ksef_status` is `ok`),
then downloads.

Behavior:

- **Bounded**: waits up to `wfirma.ksef_download_wait_seconds` (default `30`), polling every
  3 seconds. `0` disables the gate and restores the legacy immediate download.
- **Fail-open / best-effort**: any ambiguity — a non-KSeF invoice, an unreadable state, or
  the wait budget being exhausted — results in downloading anyway. The gate can never do
  worse than the legacy behavior; it only ever delays a download we can positively tell is
  still pending in KSeF.
- Respects context cancellation.

KSeF field names in the `invoices/get` response are matched loosely (any key containing
`ksef`) to stay robust to wFirma's exact response shape. A debug log (`invoice not yet
processed by KSeF; waiting before download`) is emitted when the gate waits, which can be
used to confirm detection against live responses.

The gate goes on once the invoice is **sent** (`ksef_registration_date` set,
`ksef_annotation` `DI`, or `ksef_status` ok): it does not wait for the KSeF number, which
takes minutes. These flows keep whatever file they get.

## The B2B portal: KSeF number first

`POST /v1/b2b/invoice` must hand the portal the full invoice. On production every full
invoice was downloaded with `ksef_reference_number` set; with only
`ksef_registration_date` and `ksef_annotation: DI` wFirma returned the confirmation
(e.g. PL-854, faktura 627243156: 11:19 DI → confirmation, 11:25 number → invoice).

`DownloadFinalInvoice` therefore reads `invoices/get/{id}` once and, without a KSeF
number, downloads nothing: the request answers `503` with `Retry-After` and
`invoice file not ready` (the contract comex retries on). There is no wait budget here.
Proformas and drafts (`*_draft`, never sent to KSeF) and invoices without KSeF fields are
downloaded at once. A confirmation that still comes back is caught on the file — exactly
one page and three images (on 88 stored files this separated all 26 confirmations from 62
invoices) — deleted, and answered the same way.

The portal asks again every 90 s. A repeat for an invoice the local copy
(`wfirma_invoice`) already holds — every part, totals matching the order — skips
registration entirely (contractor sync, VIES, `invoices/find`) and goes straight to the
KSeF check (`RegisteredInvoice`). Anything less goes through `RegisterInvoice`, which
consults wFirma, resumes a part-way split and flags duplicates.

Log lines: `KSeF state before download` carries `state` (`none`, `pending`, `sent`,
`numbered`) and `ready` (= numbered); `no KSeF number yet, invoice file not downloaded`
marks a fast 503.

## Alternative (non-code) remedy

Uploading a **Type 2 (offline) KSeF certificate** for the API user makes wFirma render the
full invoice (with QR codes) even before KSeF processing completes, so early downloads get
the proper document without waiting.

## Config

```yaml
wfirma:
  ksef_download_wait_seconds: 30   # default; 0 disables the gate
```

## Code

- `internal/wfirma/invoice.go` — `waitForKSefProcessed`, `ksefReadiness`,
  `classifyKSefFields`, `DownloadFinalInvoice`, `RegisteredInvoice`
- `internal/config/config.go` — `WfirmaConfig.KSefDownloadWaitSeconds`
- `internal/wfirma/invoice_test.go` — `TestClassifyKSefFields`, `TestDownloadFinalInvoiceNeedsKSefNumber`
- `internal/wfirma/invoice-guard_test.go` — `TestRegisteredInvoice`
- `impl/core/b2b-invoice_test.go` — `TestB2BCreateInvoiceRepeat`

See also: [wFirma KSeF Draft Fallback](wfirma-ksef-draft-fallback.md).
