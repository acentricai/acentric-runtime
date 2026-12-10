package core

import "github.com/acentricai/acentric-runtime/internal/providers"

// Provider contracts, registry, and account service re-exported from internal/providers
// during modular extraction.
type (
	ProviderError        = providers.ProviderError
	ToolSpec             = providers.ToolSpec
	ConversationMessage  = providers.ConversationMessage
	ReasoningChanger     = providers.ReasoningChanger
	ToolsChanger         = providers.ToolsChanger
	GenerateRequest      = providers.GenerateRequest
	SessionLog           = providers.SessionLog
	SessionKeeper        = providers.SessionKeeper
	ProviderCloser       = providers.ProviderCloser
	StopReason           = providers.StopReason
	GenerateResult       = providers.GenerateResult
	NativeCompactor      = providers.NativeCompactor
	SummaryReader        = providers.SummaryReader
	PendingSignInData    = providers.PendingSignInData
	SignInCredential     = providers.SignInCredential
	ModelProvider        = providers.ModelProvider
	SignInReauthProvider = providers.SignInReauthProvider
	CredentialRenewer    = providers.CredentialRenewer
	AccessTokenEnvelope  = providers.AccessTokenEnvelope
	ProviderRegistry     = providers.Registry
	AccountRecord        = providers.AccountRecord
	AccountRefCounter    = providers.AccountRefCounter
	AccountService       = providers.AccountService
	sealedAPIKeyPayload  = providers.SealedAPIKeyPayload
)

const (
	StopEnd           = providers.StopEnd
	StopLength        = providers.StopLength
	StopToolUse       = providers.StopToolUse
	StopPauseTurn     = providers.StopPauseTurn
	StopRefusal       = providers.StopRefusal
	StopContentFilter = providers.StopContentFilter
)

var (
	ActorSessionLog     = providers.ActorSessionLog
	NewProviderRegistry = providers.NewRegistry
	NewAccountService   = providers.NewAccountService
	summaryOf           = providers.SummaryOf
)
