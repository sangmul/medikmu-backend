# ADR 0007: Server-generated PDFs with a small standard-library writer

Status: accepted (Phase 2, #25). Date: 2026-12-18.

## Context
The web prints five documents with browser print CSS. The mobile app and audit need identical, authenticated server PDFs
(prescription, lab report, lab requisition, patient summary, ECG). CLAUDE.md asks us to ask before adding a dependency, and the
issue lists two options: headless Chromium (`chromedp`: high fidelity, a heavy runtime in the image and a new attack surface that
renders patient data) or a pure Go PDF library (light, manual layout).

## Decision
`internal/platform/pdf` is a small writer built on the standard library only: A4, standard Helvetica fonts in WinAnsi, wrapped text,
tables with a repeated header, a footer with page numbers, a diagonal watermark, Flate-compressed streams, Info metadata with a
`TemplateVersion`. No dependency was added, so nothing needed approval. Each document is code in `internal/printing/service`,
versioned by a template string (`rx-1`, `lab-result-1`, ...) stamped in the PDF metadata and written to the audit row.

The `internal/printing` module owns the roles, the audit row (`pdf.<kind>`, ids and template version only) and the routes. It reads the
data through a port (`domain.Source`) that `cmd/api` adapts from the owning services, so each owner's role and facility rules still
apply and a row of another facility is 404.

## Consequences
- Text outside WinAnsi (for example Turkish letters or non-Latin scripts) prints as `?`. Latin-1 diacritics, `µ`, `x10^3/uL`, en and em
  dashes render. A Unicode font (embedded TrueType) is the upgrade path if names need it; the callers do not change.
- No images: no 12-lead trace, no logo and no QR yet. The QR waits for the documents agent (`/documents/verify/{code}`, Phase 4), as the
  issue says; the ECG page states that a trace file is stored.
- Layout is manual, so the documents are plainer than the web print pages. A library or Chromium can replace the writer later behind the
  same `pdf.File` result.
- PDFs are regenerated on demand and never stored or cached (`Cache-Control: no-store`), as proposed in the issue.
