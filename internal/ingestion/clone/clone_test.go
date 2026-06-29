package clone

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestValidateRepoURL_HTTPSOnly: plaintext http is rejected so a credential
// (carried out of band in the AUTHORIZATION header) never travels unencrypted.
func TestValidateRepoURL_HTTPSOnly(t *testing.T) {
	if err := validateRepoURL("https://github.com/acme/repo.git"); err != nil {
		t.Errorf("https url rejected: %v", err)
	}
	if err := validateRepoURL("http://github.com/acme/repo.git"); err == nil {
		t.Error("expected http scheme to be rejected")
	}
}

// TestRedact_StripsTokenAndAuthHeader: an error must leak neither the bare token
// nor its base64 AUTHORIZATION-header form (a re-encoded git echo of the -c
// value).
func TestRedact_StripsTokenAndAuthHeader(t *testing.T) {
	const tok = "supersecret"
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	err := redact(errors.New("fatal: rejected http.extraHeader=AUTHORIZATION: basic "+auth+" tok="+tok), tok)
	if strings.Contains(err.Error(), tok) {
		t.Errorf("redact leaked bare token: %v", err)
	}
	if strings.Contains(err.Error(), auth) {
		t.Errorf("redact leaked base64 auth header: %v", err)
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
