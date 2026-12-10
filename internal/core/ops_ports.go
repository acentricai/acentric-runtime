package core

import (
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
)

// Shared cross-cutting ops & settings contracts re-exported during modular extraction.
type (
	AuditRecorder         = kit.AuditRecorder
	UsageRecorder         = kit.UsageRecorder
	UsageFilter           = kit.UsageFilter
	UsageCallRecord       = kit.UsageCallRecord
	MachineBinaryProvider = kit.MachineBinaryProvider

	AuditEventRecord    = ops.AuditEventRecord
	UpdateStateRecord   = ops.UpdateStateRecord
	ServerSettingRecord = ops.ServerSettingRecord
	ReleaseFeed         = ops.ReleaseFeed
	UpdaterBridge       = ops.UpdaterBridge
	RetentionPolicy     = ops.RetentionPolicy
	RetentionResult     = ops.RetentionResult
	OpsService          = ops.OpsService
	SettingsService     = ops.SettingsService
)

var (
	NewOpsService      = ops.NewOpsService
	NewSettingsService = ops.NewSettingsService
	EstimateModelCost  = ops.EstimateModelCost
)
