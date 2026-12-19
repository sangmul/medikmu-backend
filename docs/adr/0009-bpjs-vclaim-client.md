# 0009. BPJS card status through a platform VClaim client

Status: accepted (Phase 3 #120)

## Context
`GET /family-members/{id}/bpjs` needs to know whether a card is active. The family module has a `BPJSClient` port, a 24 hour cache
and an `active: null` fallback; only the production client was missing. BPJS VClaim is a partnership API: every call is signed with
a consumer id and secret, and the answer is encrypted and compressed.

## Decision
- One client in `internal/platform/bpjs` (stdlib only: HMAC-SHA256 signature, AES-256-CBC decryption, a small LZString decoder).
  The family module still sees only its one-method port; `cmd/api` adapts it.
- The credentials belong to the **platform** (`BPJS_VCLAIM_URL`, `BPJS_CONS_ID`, `BPJS_SECRET_KEY`, `BPJS_USER_KEY`, all or none,
  https in production), not to each facility. A patient's own card is checked for the patient app, which is not a clinic-level act,
  so a per-facility credential store would add secrets handling for no gain. If BPJS requires clinic-level credentials for this
  call, the port stays and only the construction changes.
- The card number is in the request URL, so transport errors are never wrapped or logged (they would print it); failures become
  `ErrUnavailable` and the family module answers 502 or keeps the stale cache.
- A number BPJS does not know is an inactive card ("Tidak ditemukan"), not an error.

## Consequences
- Without credentials nothing changes: `active: null` and a forced check answers 502.
- The client is tested against a local server that implements the documented signing and encryption, and against vectors made with
  the reference lz-string library. It has **not** been run against BPJS's own environment; do that with the partnership
  credentials before relying on it (the endpoint path `/Peserta/nokartu/{no}/tglSEP/{date}`, the `metaData.code` values and the
  `statusPeserta.kode` meaning are from the public VClaim documentation).
