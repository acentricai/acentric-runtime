# Protocol & Wire Invariants

Defines the foundational HTTP `/v1` wire conventions and security invariants shared across every endpoint in `acentric-server`.

## Health & Metadata

- `[PROTO-001]` `GET /v1/health` requires no authentication and returns `200 OK` with `Content-Type: application/json; charset=utf-8` and JSON body `{ "ok": true, "version": "<string>", "channel": "<string>" }`.

## Error Envelope

- `[PROTO-002]` Any unmatched route or API error returns a JSON body matching `{ "error": { "code": "<ErrorCode>", "message": "<string>", "details"?: <object>, "requestId": "<string>" } }`, `requestId` being the answer's `X-Request-Id` (`[SRV-038]`). Unmatched paths return HTTP `404` with `error.code == "not_found"`.

## Secret Redaction Invariant

- `[PROTO-003]` Values wrapped in `protocol.Secret` never leak their raw contents when formatted (`fmt.Stringer`, `fmt.GoStringer`), structured-logged (`slog.LogValuer`), text-marshaled, or JSON-marshaled — all paths emit `[REDACTED]`. Raw access requires an explicit `.Expose()` call.
