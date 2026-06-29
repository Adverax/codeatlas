package clone

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestInjectToken_HTTPSOnly: a token is embedded as userinfo on https; plaintext
// http is rejected so a credential never travels unencrypted.
func TestInjectToken_HTTPSOnly(t *testing.T) {
	got, err := injectToken("https://github.com/acme/repo.git", "ghp_tok")
	if err != nil {
		t.Fatalf("injectToken: %v", err)
	}
	if !strings.Contains(got, "x-access-token:ghp_tok@") {
		t.Errorf("token not injected: %q", got)
	}

	if _, err := injectToken("http://github.com/acme/repo.git", "ghp_tok"); err == nil {
		t.Error("expected http scheme to be rejected")
	}
}

// TestRedact_StripsToken: an error mentioning the token-bearing URL is redacted.
func TestRedact_StripsToken(t *testing.T) {
	cloneURL, _ := injectToken("https://github.com/acme/repo.git", "supersecret")
	err := redact(errors.New("fatal: could not read from "+cloneURL), cloneURL)
	if strings.Contains(err.Error(), "supersecret") {
		t.Errorf("redact leaked token: %v", err)
	}
}

// TestClone_RetriesAndRedactsOnFailure: a clone of a non-existent local URL fails
// after the configured attempts, and the token never appears in the error.
func TestClone_RetriesAndRedactsOnFailure(t *testing.T) {
	c := NewGitCloner(Options{Timeout: 2 * time.Second, MaxAttempts: 2, BaseBackoff: time.Millisecond})
	_, err := c.Clone(context.Background(), Spec{
		RepositoryURL: "https://127.0.0.1:1/acme/missing.git",
		Token:         "tok_should_not_leak",
	})
	if err == nil {
		t.Fatal("expected clone failure")
	}
	if strings.Contains(err.Error(), "tok_should_not_leak") {
		t.Errorf("clone error leaked token: %v", err)
	}
	if !strings.Contains(err.Error(), "exhausted 2 attempts") {
		t.Errorf("error = %v, want exhausted-attempts wrap", err)
	}
}

// TestClone_ContextCancelAborts: a cancelled context aborts the clone loop fast.
func TestClone_ContextCancelAborts(t *testing.T) {
	c := NewGitCloner(Options{Timeout: 5 * time.Second, MaxAttempts: 5, BaseBackoff: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Clone(ctx, Spec{RepositoryURL: "https://127.0.0.1:1/x.git"})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
