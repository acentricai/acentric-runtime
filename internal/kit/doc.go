// Package kit is Acentric's shared domain kernel.
//
// Architectural Law (enforced by tools/lint):
// kit may ONLY import the Go standard library (excluding database/sql, net/http,
// os/exec) and internal/protocol. It holds domain sentinel errors, at-rest secret
// sealing, cross-cutting substrate ports (BlobStore, EventBus, AuditRecorder,
// UsageRecorder, Observer), and pure shared validation/authz helpers so independent
// modules never need to import one another or the central engine.
package kit
