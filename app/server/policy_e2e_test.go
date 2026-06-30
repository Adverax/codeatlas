package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	pmconfig "github.com/adverax/codeatlas/internal/projectmanagement/config"
	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/generation"
	"github.com/adverax/codeatlas/internal/retrieval/query"
)

// fakeLLMPolicyStore is an in-memory CTX-001 read port: it returns a STORED policy
// value (the same enum CARD-003 persists) so the test exercises the real
// storage -> policyAdapter -> generator enforcement chain, not a stubbed
// generation.PolicyProvider.
type fakeLLMPolicyStore struct {
	policy pmconfig.LLMDataPolicy
	err    error
}

func (f fakeLLMPolicyStore) GetLLMDataPolicy(context.Context, string) (pmconfig.LLMDataPolicy, error) {
	return f.policy, f.err
}

// recordingLLMProvider is a fake EXT-002 provider that records every call and the
// last request payload, so the test can assert what (if anything) was sent.
type recordingLLMProvider struct {
	calls   int
	lastReq generation.CompletionRequest
}

func (p *recordingLLMProvider) Complete(_ context.Context, req generation.CompletionRequest) (generation.CompletionResponse, error) {
	p.calls++
	p.lastReq = req
	return generation.CompletionResponse{
		Content: `{"facts":[{"statement":"uses an AWS client","citations":[1]}]}`,
		Model:   "fake-model",
	}, nil
}

// e2eGenerateInput builds a GenerateInput whose single chunk embeds a real secret,
// so the mask path has something to redact and the allow path has something to leak.
func e2eGenerateInput(secret string) query.GenerateInput {
	return query.GenerateInput{
		ProjectID:  "proj-1",
		QuestionID: "q-1",
		Question:   "Where is the AWS client configured?",
		Context: assembly.AssembledContext{Chunks: []assembly.ContextChunk{{
			ChunkID: "c1", FilePath: "internal/aws/client.go", StartLine: 1, EndLine: 5,
			SymbolName: "Key", SnapshotID: "snap-1", CommitHash: "abc123",
			Content: "const Key = \"" + secret + "\"",
		}}},
	}
}

// newE2EGenerator wires the REAL policyAdapter over a fake store into a real
// generation.Generator with a recording provider — the production storage ->
// enforcement chain end to end (only the DB and the LLM are faked).
func newE2EGenerator(t *testing.T, store llmPolicyReader, p generation.Provider) *generation.Generator {
	t.Helper()
	g, err := generation.New(
		p,
		policyAdapter{repo: store}, // <- the storage->enforcement link under test
		nil,                        // shared platform masker (ADR-0017)
		nil,                        // no-op telemetry
		generation.Options{Model: "fake-model"},
	)
	if err != nil {
		t.Fatalf("generation.New: %v", err)
	}
	return g
}

// TestLLMDataPolicy_StoredPolicyDrivesEnforcement is the end-to-end proof that the
// per-project policy STORED by CTX-001 (CARD-003) is loaded through the production
// policyAdapter and enforced by the generator (CARD-007) before any EXT-002 call
// (FR-020, ADR-0017). It covers all three stored enum values:
//
//   - allow_external_llm  -> the assembled prompt is sent raw (secret reaches EXT-002);
//   - deny_external_llm   -> PolicyDeniedError, zero EXT-002 calls (AC-058);
//   - mask_sensitive_data -> the prompt is sent with the secret redacted (NFR-005).
func TestLLMDataPolicy_StoredPolicyDrivesEnforcement(t *testing.T) {
	const secret = "AKIAIOSFODNN7EXAMPLE"

	t.Run("allow_external_llm sends the prompt raw", func(t *testing.T) {
		p := &recordingLLMProvider{}
		g := newE2EGenerator(t, fakeLLMPolicyStore{policy: pmconfig.PolicyAllowExternalLLM}, p)

		if _, err := g.Generate(context.Background(), e2eGenerateInput(secret)); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if p.calls != 1 {
			t.Fatalf("allow policy must call EXT-002 exactly once; calls=%d", p.calls)
		}
		if !payloadContains(p.lastReq, secret) {
			t.Fatalf("allow policy must send the chunk content unmodified (raw secret expected in payload)")
		}
	})

	t.Run("deny_external_llm blocks the call with no data sent", func(t *testing.T) {
		p := &recordingLLMProvider{}
		g := newE2EGenerator(t, fakeLLMPolicyStore{policy: pmconfig.PolicyDenyExternalLLM}, p)

		_, err := g.Generate(context.Background(), e2eGenerateInput(secret))
		var denied *generation.PolicyDeniedError
		if !errors.As(err, &denied) {
			t.Fatalf("deny policy must return *PolicyDeniedError, got %v", err)
		}
		if p.calls != 0 {
			t.Fatalf("deny policy must short-circuit before any EXT-002 call; calls=%d", p.calls)
		}
	})

	t.Run("mask_sensitive_data redacts the prompt before send", func(t *testing.T) {
		p := &recordingLLMProvider{}
		g := newE2EGenerator(t, fakeLLMPolicyStore{policy: pmconfig.PolicyMaskSensitiveData}, p)

		if _, err := g.Generate(context.Background(), e2eGenerateInput(secret)); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if p.calls != 1 {
			t.Fatalf("mask policy must still call EXT-002 once; calls=%d", p.calls)
		}
		if payloadContains(p.lastReq, secret) {
			t.Fatalf("mask policy leaked the raw secret to EXT-002 (NFR-005 breach)")
		}
		// The prompt must still be sent (masked), and its Facts/Reasoning/Assumptions
		// structure preserved: the system instruction and the numbered SOURCE CHUNKS
		// section must survive masking.
		if !payloadContains(p.lastReq, "SOURCE CHUNKS") {
			t.Fatalf("mask policy must preserve the prompt structure (SOURCE CHUNKS section missing)")
		}
	})
}

// TestLLMDataPolicy_StoreErrorFailsClosed proves the storage link fails closed: a
// read error from CTX-001 must NOT result in data reaching EXT-002.
func TestLLMDataPolicy_StoreErrorFailsClosed(t *testing.T) {
	p := &recordingLLMProvider{}
	g := newE2EGenerator(t, fakeLLMPolicyStore{err: errors.New("db unavailable")}, p)

	if _, err := g.Generate(context.Background(), e2eGenerateInput("AKIAIOSFODNN7EXAMPLE")); err == nil {
		t.Fatalf("expected an error when the policy cannot be read")
	}
	if p.calls != 0 {
		t.Fatalf("a policy read failure must not reach EXT-002; calls=%d", p.calls)
	}
}

// TestPolicyAdapter_MapsStoredEnumToGenerationPolicy is a direct check of the
// CTX-001 -> generation enum mapping the adapter performs, including the
// fail-closed default for an unknown stored value.
func TestPolicyAdapter_MapsStoredEnumToGenerationPolicy(t *testing.T) {
	tests := []struct {
		stored pmconfig.LLMDataPolicy
		want   generation.DataPolicy
	}{
		{pmconfig.PolicyAllowExternalLLM, generation.PolicyAllow},
		{pmconfig.PolicyMaskSensitiveData, generation.PolicyMask},
		{pmconfig.PolicyDenyExternalLLM, generation.PolicyDeny},
		{pmconfig.LLMDataPolicy("garbage_value"), generation.PolicyDeny}, // fail closed
	}
	for _, tt := range tests {
		a := policyAdapter{repo: fakeLLMPolicyStore{policy: tt.stored}}
		got, err := a.LLMDataPolicy(context.Background(), "proj-1")
		if err != nil {
			t.Fatalf("stored=%q: unexpected error %v", tt.stored, err)
		}
		if got != tt.want {
			t.Fatalf("stored=%q: mapped to %q, want %q", tt.stored, got, tt.want)
		}
	}
}

// payloadContains reports whether any message in the request carries substr.
func payloadContains(req generation.CompletionRequest, substr string) bool {
	for _, m := range req.Messages {
		if strings.Contains(m.Content, substr) {
			return true
		}
	}
	return false
}
