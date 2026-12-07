// Package core holds Acentric's domain engine and actor harness logic.
//
// Architectural Law (enforced by tools/lint):
// core may ONLY import the Go standard library (excluding database/sql, net/http,
// os/exec) and internal/protocol. Every external substrate (storage, blobs, pub/sub,
// model providers, workerd executor, machines) is accessed through interfaces defined
// here so single-node SQLite and multi-node Postgres/S3 deployments share one engine.
package core

import "context"

// BlobStore persists content-addressed binary payloads (attachments, screenshots, bundles).
// Default implementation: local filesystem. Scaled implementation: S3/R2.
type BlobStore interface {
	Put(ctx context.Context, data []byte) (digest string, err error)
	Get(ctx context.Context, digest string) ([]byte, error)
	Delete(ctx context.Context, digest string) error
}

// EventBus fans out live runtime events (actor messages, status updates) to subscribers.
// Default implementation: in-memory. Scaled implementation: Postgres LISTEN/NOTIFY or Redis.
type EventBus interface {
	Publish(ctx context.Context, topic string, payload []byte) error
	Subscribe(ctx context.Context, topic string) (<-chan []byte, func(), error)
}
