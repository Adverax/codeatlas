package generation

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fixedPolicy is a PolicyProvider returning a constant policy.
type fixedPolicy struct {
	p   DataPolicy
	err error
}

func (f fixedPolicy) LLMDataPolicy(context.Context, string) (DataPolicy, error) {
	return f.p, f.err
}

// TestGenerate_DenyPolicyShortCircuits covers ADR-0017/AC-058: under
// deny_external_llm the LLM is never called and a PolicyDeniedError is returned.
func TestGenerate_DenyPolicyShortCircuits(t *testing.T) {
	p := &fakeProvider{content: `{"facts":[{"statement":"x","citations":[1]}]}`}
	g := newGen(t, p, fixedPolicy{p: PolicyDeny})
	_, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	var denied *PolicyDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("want *PolicyDeniedError, got %v", err)
	}
	if p.callCount() != 0 {
		t.Fatalf("deny policy must short-circuit before any EXT-002 call; calls=%d", p.callCount())
	}
}

// TestGenerate_MaskPolicyRedactsBeforeSend covers ADR-0017 mask_sensitive_data:
// no raw secret value appears in the EXT-002 payload.
func TestGenerate_MaskPolicyRedactsBeforeSend(t *testing.T) {
	secret := "AKIAIOSFODNN7EXAMPLE"
	p := &fakeProvider{content: `{"facts":[{"statement":"uses an AWS client","citations":[1]}]}`}
	g := newGen(t, p, fixedPolicy{p: PolicyMask})

	in := inputWith(chunk("c1", "internal/aws/client.go",
		"const Key = \""+secret+"\"", 1, 5, "Key"))
	_, err := g.Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if p.callCount() != 1 {
		t.Fatalf("mask policy should still call the LLM once; calls=%d", p.callCount())
	}
	for _, m := range p.lastReq.Messages {
		if strings.Contains(m.Content, secret) {
			t.Fatalf("secret value reached the EXT-002 payload (NFR-005 breach): %q", m.Content)
		}
	}
	// Sanity: the redaction placeholder is present, proving the chunk was sent (masked).
	var sawRedaction bool
	for _, m := range p.lastReq.Messages {
		if strings.Contains(m.Content, "[REDACTED:") {
			sawRedaction = true
		}
	}
	if !sawRedaction {
		t.Fatalf("expected a redaction marker in the masked payload")
	}
}

// TestGenerate_AllowPolicySendsRaw: under allow, the prompt is sent unmodified.
func TestGenerate_AllowPolicySendsRaw(t *testing.T) {
	p := &fakeProvider{content: `{"facts":[{"statement":"x","citations":[1]}]}`}
	g := newGen(t, p, fixedPolicy{p: PolicyAllow})
	_, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "unique_marker_xyz", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var found bool
	for _, m := range p.lastReq.Messages {
		if strings.Contains(m.Content, "unique_marker_xyz") {
			found = true
		}
	}
	if !found {
		t.Fatalf("allow policy should send the chunk content unmodified")
	}
}

// TestGenerate_PolicyErrorFailsClosed: a policy read error is propagated (the app
// adapter maps an unknown policy to deny; here a raw error surfaces).
func TestGenerate_PolicyErrorSurfaces(t *testing.T) {
	p := &fakeProvider{content: `{}`}
	g := newGen(t, p, fixedPolicy{err: errors.New("db down")})
	_, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err == nil {
		t.Fatalf("expected policy resolution error to surface")
	}
	if p.callCount() != 0 {
		t.Fatalf("must not call EXT-002 when the policy cannot be resolved")
	}
}
