package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

type renewingStubProvider struct {
	stubProvider
	renewCalls atomic.Int32
	onRenew    func(ctx context.Context, raw []byte) (providers.SignInCredential, error)
}

func (p *renewingStubProvider) Describe() protocol.Provider {
	d := p.stubProvider.Describe()
	d.ID = "oauth-stub"
	d.RenewBefore = 60_000
	d.Models[0].Input = []protocol.InputKind{protocol.InputText, protocol.InputImage, protocol.InputFile}
	return d
}

func (p *renewingStubProvider) RenewAccount(ctx context.Context, raw []byte) (providers.SignInCredential, error) {
	p.renewCalls.Add(1)
	return p.onRenew(ctx, raw)
}

func TestParseAndHydrateContentPartsSecurityAndFallback(t *testing.T) {
	ctx := context.Background()
	store := newMemEngineStore()
	blobs := newMemBlobs()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x33}, 32))
	reg := providers.NewRegistry()
	prov := &renewingStubProvider{}
	reg.Register(prov)

	actors := NewActorService(store, blobs, newMemBus(), sealer, &stubExecutor{}, reg, nil)
	h := NewHarness(store, blobs, newMemBus(), sealer, &stubExecutor{}, reg, actors, nil, nil, nil, nil, nil, HarnessOptions{})

	// Put a secret blob belonging to actor B / an agent bundle (NOT linked to act_a).
	foreignDigest, _ := blobs.Put(ctx, []byte("secret-bundle-source-code"))
	ownedDigest, _ := actors.PutActorBlob(ctx, "act_a", "image/png", []byte("png-bytes"))

	// 1. Non-ContentPart JSON array with a "type" field must NOT be silently dropped.
	rawEvents := json.RawMessage(`[{"type":"event","id":1},{"type":"metric","v":2}]`)
	txt, parts, err := h.parseContentParts(ctx, "act_a", rawEvents)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 0 || !strings.Contains(txt, `"event"`) {
		t.Fatalf("parseContentParts dropped non-ContentPart array: txt=%q parts=%+v", txt, parts)
	}

	// 2. Caller-supplied unlinked Blob digest is stripped in parseContentParts.
	rawAttempt, _ := json.Marshal([]protocol.ContentPart{
		{Type: "image", Blob: foreignDigest, MediaType: "image/png"},
		{Type: "image", Blob: ownedDigest, MediaType: "image/png"},
	})
	_, parsed, err := h.parseContentParts(ctx, "act_a", rawAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 || parsed[0].Blob != "" || parsed[1].Blob != ownedDigest {
		t.Fatalf("parseContentParts blob isolation failed: %+v", parsed)
	}

	// 3. Defense-in-depth: hydratePartsForProvider refuses to read unlinked blobs even if pre-stored.
	hydrated := h.hydratePartsForProvider(ctx, "act_a", []protocol.ContentPart{
		{Type: "image", Blob: foreignDigest, MediaType: "image/png"},
		{Type: "image", Blob: ownedDigest, MediaType: "image/png"},
	}, prov, "stub-default")
	if hydrated[0].Data != "" {
		t.Fatalf("hydratePartsForProvider leaked unlinked blob data: %q", hydrated[0].Data)
	}
	if hydrated[1].Data != base64.StdEncoding.EncodeToString([]byte("png-bytes")) {
		t.Fatalf("hydratePartsForProvider failed to hydrate owned blob: %+v", hydrated[1])
	}

	// 4. SDK MediaSource format ({ type: 'image'|'file', source: { type: 'base64'|'url'|'blob', ... } }) unpacks & persists cleanly.
	b64 := base64.StdEncoding.EncodeToString([]byte("sdk-image-bytes"))
	rawSDK := json.RawMessage(`[` +
		`{"type":"text","text":"caption"},` +
		`{"type":"image","source":{"type":"base64","mediaType":"image/png","data":"` + b64 + `"}},` +
		`{"type":"file","filename":"doc.pdf","source":{"type":"url","url":"https://example.com/doc.pdf"}},` +
		`{"type":"image","source":{"type":"blob","digest":"` + foreignDigest + `","mediaType":"image/png"}},` +
		`{"type":"image","source":{"type":"blob","digest":"` + ownedDigest + `","mediaType":"image/png"}}` +
		`]`)
	sdkText, sdkParts, err := h.parseContentParts(ctx, "act_a", rawSDK)
	if err != nil {
		t.Fatal(err)
	}
	if len(sdkParts) != 5 {
		t.Fatalf("expected 5 SDK parts, got %+v", sdkParts)
	}
	if sdkParts[1].Blob == "" || sdkParts[1].MediaType != "image/png" {
		t.Fatalf("SDK base64 image source not persisted: %+v (text=%q)", sdkParts[1], sdkText)
	}
	if sdkParts[2].URL != "https://example.com/doc.pdf" || sdkParts[2].Filename != "doc.pdf" {
		t.Fatalf("SDK url file source not unpacked: %+v", sdkParts[2])
	}
	if sdkParts[3].Blob != "" || sdkParts[4].Blob != ownedDigest {
		t.Fatalf("SDK blob source isolation failed: foreign=%+v owned=%+v", sdkParts[3], sdkParts[4])
	}
}

func TestOAuthRenewalCoalescingAndStaleOverwriteProtection(t *testing.T) {
	ctx := context.Background()
	store := newMemEngineStore()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x44}, 32))
	reg := providers.NewRegistry()

	now := time.Unix(1700000000, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	prov := &renewingStubProvider{
		onRenew: func(_ context.Context, _ []byte) (providers.SignInCredential, error) {
			close(started)
			<-release
			freshEnv, _ := json.Marshal(providers.AccessTokenEnvelope{
				AccessToken: "fresh-token",
				ExpiresAt:   now.Add(time.Hour).UnixMilli(),
			})
			return providers.SignInCredential{Payload: freshEnv}, nil
		},
	}
	reg.Register(prov)

	oldEnv, _ := json.Marshal(providers.AccessTokenEnvelope{
		AccessToken: "expiring-token",
		ExpiresAt:   now.Add(10 * time.Second).UnixMilli(),
	})
	sealedOld, _ := sealer.Seal(oldEnv)
	store.accounts["acc_oauth"] = providers.AccountRecord{
		ID:               "acc_oauth",
		Provider:         "oauth-stub",
		Credential:       protocol.CredentialAccessToken,
		SealedCredential: sealedOld,
		Default:          true,
	}

	h := NewHarness(store, newMemBlobs(), newMemBus(), sealer, &stubExecutor{}, reg, nil, nil, nil, nil, nil, func() time.Time { return now }, HarnessOptions{})
	actor := &ActorRecord{ID: "act_1", Model: protocol.ActorModel{Provider: "oauth-stub", ID: "stub-default"}}

	// Two concurrent actors sharing acc_oauth must coalesce into ONE RenewAccount call.
	var wg sync.WaitGroup
	creds := make([]resolvedCredential, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			creds[idx], errs[idx] = h.resolveActorProviderCredential(ctx, actor)
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("resolveActorProviderCredential errs = (%v, %v)", errs[0], errs[1])
	}
	if prov.renewCalls.Load() != 1 {
		t.Fatalf("renewCalls = %d, want 1 (coalesced)", prov.renewCalls.Load())
	}
	if creds[0].Secret.Expose() != "fresh-token" || creds[1].Secret.Expose() != "fresh-token" {
		t.Fatalf("resolved secrets = (%q, %q), want fresh-token", creds[0].Secret.Expose(), creds[1].Secret.Expose())
	}

	// Malformed access-token credential must fail closed instead of leaking raw JSON.
	badSealed, _ := sealer.Seal([]byte(`{"refresh_token":"top-secret-refresh"}`))
	store.accounts["acc_bad"] = providers.AccountRecord{
		ID:               "acc_bad",
		Provider:         "oauth-stub",
		Credential:       protocol.CredentialAccessToken,
		SealedCredential: badSealed,
	}
	if _, err := h.resolveActorProviderCredential(ctx, &ActorRecord{
		ID:       "act_bad",
		Model:    protocol.ActorModel{Provider: "oauth-stub", ID: "stub-default"},
		Accounts: map[string]string{"oauth-stub": "acc_bad"},
	}); err == nil {
		t.Fatal("expected error for access-token account with empty AccessToken, got nil")
	}
}

func TestGenerateWithRetryCapsHugeRetryAfter(t *testing.T) {
	// 1. Overflowing/huge RetryAfterMs is capped at MaxRetryAfter instead of overflowing time.Duration.
	p := &failOnceProvider{retryAfterMs: 1 << 60}
	h := NewHarness(newMemEngineStore(), newMemBlobs(), newMemBus(), nil, nil, providers.NewRegistry(), nil, nil, nil, nil, nil, nil, HarnessOptions{
		MaxRetries:     2,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		MaxRetryAfter:  20 * time.Millisecond,
	})
	start := time.Now()
	if _, err := h.generateWithRetry(context.Background(), p, providers.GenerateRequest{}); err != nil {
		t.Fatalf("generateWithRetry: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("generateWithRetry slept %v, expected <= MaxRetryAfter (20ms)", elapsed)
	}

	// 2. Normal server-supplied RetryAfterMs > MaxBackoff is honored up to MaxRetryAfter ([HAR-028]).
	p2 := &failOnceProvider{retryAfterMs: 60}
	h2 := NewHarness(newMemEngineStore(), newMemBlobs(), newMemBus(), nil, nil, providers.NewRegistry(), nil, nil, nil, nil, nil, nil, HarnessOptions{
		MaxRetries:     2,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		MaxRetryAfter:  500 * time.Millisecond,
	})
	start2 := time.Now()
	if _, err := h2.generateWithRetry(context.Background(), p2, providers.GenerateRequest{}); err != nil {
		t.Fatalf("generateWithRetry(normal RetryAfterMs): %v", err)
	}
	if elapsed := time.Since(start2); elapsed < 45*time.Millisecond {
		t.Fatalf("generateWithRetry slept %v, expected >= 45ms for RetryAfterMs=60", elapsed)
	}
}

type failOnceProvider struct {
	stubProvider
	retryAfterMs int64
	calls        int
}

func (f *failOnceProvider) Generate(_ context.Context, _ providers.GenerateRequest) (providers.GenerateResult, error) {
	f.calls++
	if f.calls == 1 {
		return providers.GenerateResult{}, &providers.ProviderError{
			Kind:         protocol.FailureRateLimit,
			Retryable:    true,
			RetryAfterMs: f.retryAfterMs,
			Message:      "rate limited",
		}
	}
	return providers.GenerateResult{StopReason: providers.StopEnd}, nil
}

func TestCompactionUTF8SummaryInSplitFoldingProjectorAndScaffold(t *testing.T) {
	// 1. summaryIn must not panic on overlapping prefix/suffix short text.
	short := summaryPrefix[:len(summaryPrefix)-1] + summarySuffix // single shared newline
	if _, ok := summaryIn(sentEntry{item: storedItem{Role: itemSummary}, msg: providers.ConversationMessage{Text: short}}, &stubProvider{}); !ok {
		t.Fatal("expected summaryIn to handle short itemSummary without panicking")
	}

	// 2. UTF-8 truncation & chunking never produce invalid UTF-8.
	multi := strings.Repeat("こんにちは🚀", 100)
	if h := truncateUTF8Head(multi, 17); !utf8.ValidString(h) || len(h) > 17 {
		t.Fatalf("truncateUTF8Head invalid UTF-8 or too long: len=%d valid=%v", len(h), utf8.ValidString(h))
	}
	if tail := truncateUTF8Tail(multi, 17); !utf8.ValidString(tail) || len(tail) > 17 {
		t.Fatalf("truncateUTF8Tail invalid UTF-8 or too long: len=%d valid=%v", len(tail), utf8.ValidString(tail))
	}
	chunks := chunkUTF8(multi, 19)
	if strings.Join(chunks, "") != multi {
		t.Fatal("chunkUTF8 did not reconstruct original string")
	}
	for i, c := range chunks {
		if !utf8.ValidString(c) {
			t.Fatalf("chunk %d is invalid UTF-8", i)
		}
	}

	// 3. splitForSummary folds an existing summary inside lead entries instead of accumulating summaries.
	opaqueData, _ := json.Marshal(protocol.AssistantMessage{Provider: "openai", Content: []map[string]any{{"type": "compaction"}}})
	prevSum := summaryItem("first summary")
	var prevText struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(prevSum.Data, &prevText)
	entries := []sentEntry{
		{seq: 0, item: storedItem{Role: itemAssistant, Data: opaqueData}, msg: providers.ConversationMessage{Role: "assistant"}},
		{seq: 0, item: prevSum, msg: providers.ConversationMessage{Role: "user", Text: prevText.Text}},
		{seq: 10, item: storedItem{Role: itemInput}, msg: providers.ConversationMessage{Role: "user", Text: strings.Repeat("hello ", 100)}},
		{seq: 11, item: storedItem{Role: itemInput}, msg: providers.ConversationMessage{Role: "user", Text: strings.Repeat("recent ", 20)}},
	}
	sp, ok := splitForSummary(entries, 10, 12, &stubProvider{})
	if !ok || !sp.hasPrevious || sp.previous != "first summary" || len(sp.lead) != 1 || sp.lead[0].Role != itemAssistant {
		t.Fatalf("splitForSummary failed to extract prior summary cleanly: %+v (ok=%v)", sp, ok)
	}

	// 4. projector avoids tc_1 collisions and drops orphaned tool results.
	p := projector{
		h:            &Harness{},
		ctx:          context.Background(),
		target:       &stubProvider{},
		idMap:        map[string]string{},
		foreignCalls: map[string]bool{},
		keptCalls:    map[string]bool{"tc_1": true},
	}
	if mapped := p.mapCallID("bad/call:id"); mapped == "tc_1" {
		t.Fatalf("mapCallID collided with existing tc_1: got %q", mapped)
	}
	orphanToolData, _ := json.Marshal(map[string]any{"toolCallId": "missing_call", "toolName": "x", "text": "res"})
	p.add(5, storedItem{Role: itemTool, Data: orphanToolData})
	if len(p.entries) != 0 {
		t.Fatalf("projector emitted orphaned tool_result: %+v", p.entries)
	}

	// 5. compactNow returns nil (compacted=false) when only the post-compaction notice exists after AtSeq.
	ctx := context.Background()
	store := newMemEngineStore()
	reg := providers.NewRegistry()
	prov := &stubProvider{}
	reg.Register(prov)
	actors := NewActorService(store, newMemBlobs(), newMemBus(), nil, &stubExecutor{}, reg, nil)
	h := NewHarness(store, newMemBlobs(), newMemBus(), nil, &stubExecutor{}, reg, actors, nil, nil, nil, nil, nil, HarnessOptions{})
	_ = store.CreateCompaction(ctx, CompactionRecord{ID: "cmp_1", ActorID: "act_1", AtSeq: 1, KeepFromSeq: 2, Kind: protocol.CompactionSummary})
	_, _ = store.AppendMessage(ctx, "act_1", "input", []byte(`{"text":"old"}`), 100)
	_, _ = store.AppendMessage(ctx, "act_1", "notice", []byte(`{"text":"post-compaction notice"}`), 200)
	view, err := h.projectHistory(ctx, "act_1", prov, "acc_1", "stub-default", 0)
	if err != nil {
		t.Fatalf("projectHistory: %v", err)
	}
	if view.hasNewSinceLatest {
		t.Fatalf("expected hasNewSinceLatest=false when only post-compaction notice at AtSeq+1 exists")
	}

	// 6. BuildScaffold includes tools CLI when HasToolsCLI=true even if HasMCP=false, and omits empty cwd backticks.
	s := BuildScaffold(ScaffoldParams{HasBash: true, HasToolsCLI: true})
	if !strings.Contains(s, "`tools` CLI") {
		t.Fatalf("BuildScaffold missing tools CLI for HasToolsCLI=true: %s", s)
	}
	if strings.Contains(s, "Working directory ``") {
		t.Fatalf("BuildScaffold rendered empty Working directory backticks: %s", s)
	}
}

func TestPCMContextEstimate(t *testing.T) {
	clip := protocol.ContentPart{Type: "audio", MediaType: "audio/pcm", SampleRate: 8000, Data: base64.StdEncoding.EncodeToString(make([]byte, 8000*2*60))}
	if n := estimateMessageTokens(providers.ConversationMessage{Role: "user", Parts: []protocol.ContentPart{clip}}); n != 600 {
		t.Fatalf("estimated %d context tokens for one minute of PCM", n)
	}
}
