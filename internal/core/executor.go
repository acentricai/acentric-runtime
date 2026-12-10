package core

import "github.com/acentricai/acentric-runtime/internal/executors"

// Bundle executor contracts re-exported from internal/executors during modular extraction.
type (
	BundleHost        = executors.BundleHost
	GuardedHost       = executors.GuardedHost
	BundleCallParams  = executors.BundleCallParams
	ExecutorTelemetry = executors.ExecutorTelemetry
	Executor          = executors.Executor
)

var NewGuardedHost = executors.NewGuardedHost
