package config

import (
	"errors"
	"testing"
)

func TestParseLLMDataPolicy(t *testing.T) {
	tests := []struct {
		in      string
		want    LLMDataPolicy
		wantErr bool
	}{
		{"allow_external_llm", PolicyAllowExternalLLM, false},
		{"deny_external_llm", PolicyDenyExternalLLM, false},
		{"mask_sensitive_data", PolicyMaskSensitiveData, false},
		{" deny_external_llm ", PolicyDenyExternalLLM, false},
		{"invalid_option", "", true},
		{"", "", true},
	}
	for _, tt := range tests {
		got, err := ParseLLMDataPolicy(tt.in)
		if tt.wantErr {
			if !errors.Is(err, ErrInvalidPolicyValue) {
				t.Errorf("%q: err = %v, want ErrInvalidPolicyValue", tt.in, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%q: got %q,%v want %q", tt.in, got, err, tt.want)
		}
	}
}

// AC-058 (policy semantics; enforcement at the LLM call is CARD-011's job):
// deny_external_llm must report that external LLM calls are not allowed.
func TestLLMDataPolicy_DenyExternalBlocksLLMCall(t *testing.T) {
	if PolicyDenyExternalLLM.AllowsExternalLLM() {
		t.Errorf("deny_external_llm must not allow external LLM calls")
	}
	if !PolicyAllowExternalLLM.AllowsExternalLLM() {
		t.Errorf("allow_external_llm must allow external LLM calls")
	}
	if !PolicyMaskSensitiveData.AllowsExternalLLM() {
		t.Errorf("mask_sensitive_data still calls the LLM (with masking)")
	}
}

func TestExclusionRules_Validate(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		wantErr  bool
	}{
		{"defaults ok", DefaultExclusionRules().Patterns, false},
		{"override ok", []string{"vendor/", "!vendor/"}, false},
		{"unclosed bracket", []string{"src/[a-z"}, true},
		{"empty pattern", []string{"  "}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ExclusionRules{Patterns: tt.patterns}.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, ErrInvalidExclusionPattern) {
				t.Fatalf("err = %v, want ErrInvalidExclusionPattern", err)
			}
		})
	}
}

// AC-005: default rules skip files under node_modules/.
func TestConfigureExclusionRules_SkipsNodeModules(t *testing.T) {
	r := DefaultExclusionRules()
	if !r.Excluded("node_modules/left-pad/index.js") {
		t.Errorf("expected node_modules file to be excluded")
	}
	if r.Excluded("src/main.go") {
		t.Errorf("source file must not be excluded by defaults")
	}
}

// AC-007: an explicit "!vendor/" override re-includes vendor files.
func TestConfigureExclusionRules_VendorOverrideEnablesVendorDir(t *testing.T) {
	r := ExclusionRules{Patterns: []string{"node_modules/", "vendor/", "!vendor/"}}
	if r.Excluded("vendor/github.com/x/y.go") {
		t.Errorf("vendor override should re-include vendor files")
	}
	if !r.Excluded("node_modules/x.js") {
		t.Errorf("node_modules should still be excluded")
	}
}
