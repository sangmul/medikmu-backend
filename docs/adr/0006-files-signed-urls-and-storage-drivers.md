# ADR 0006: Files through signed URLs, with a local driver for development

- Status: accepted
- Date: 2026-12-05
- Relates to: [0003](0003-deploy-single-vps.md), `docs/security-compliance.md`

## Context
Registration documents, logos, lab PDFs and chat attachments need file storage. Bytes should not pass through the API,
and no permanent public URL may exist for medical files. The issue asked for MinIO in docker compose, but MinIO's images
can no longer be pulled anonymously, and the production provider and region (UU PDP data residency) are undecided.

## Decision
- A `files` module issues short-lived (5 minute) signed URLs; clients PUT and GET straight to the storage service.
  The database keeps metadata only. Object keys are random (`f/<random>`), never names.
- The storage is behind `objstore.Store` with two drivers: **s3** (any S3-compatible service, AWS Signature V4 implemented
  with the standard library, checked against the published AWS example signature) and **local** (a directory served by the
  API at `/api/v1/_storage/...` with HMAC-signed URLs). `local` is refused in production.
- The upload is bound to the declared content type and SHA-256 (signed headers), so storage rejects other bytes; `complete`
  re-checks size, type and magic bytes and deletes the object on mismatch.
- Access is by purpose (uploader, facility members for logos and photos, facility admins for permits) and, for files attached
  to records, through an `Authorizer` that the parent module registers. Everything not visible is a 404.
- Downloads of medical purposes write an `audit_logs` row and fail closed.

## Consequences
- Development needs no extra container. Production needs an S3-compatible bucket and its credentials (still to be chosen).
- The S3 driver is covered by unit tests (signature vector, fake server) but has not run against a real service in CI:
  do a manual upload/download smoke test against the chosen provider before launch.
- Not built yet: image dimension checks and resizing, antivirus (`quarantined` status is reserved as the hook), CDN.
