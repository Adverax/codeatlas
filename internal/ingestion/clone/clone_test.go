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

// TestAuthEnv_TokenOffArgvOntoEnv (F-002): the PAT must NOT appear on the git
// command line (where /proc/<pid>/cmdline and ps would expose it) — it travels
// only through the child process environment as an http.extraHeader.
func TestAuthEnv_TokenOffArgvOntoEnv(t *testing.T) {
	const tok = "ghp_secrettoken_must_not_leak"

	// argv carries no credential, regardless of branch.
	for _, branch := range []string{"", "main"} {
		for _, a := range cloneArgs("https://github.com/acme/repo.git", branch, "/tmp/ws") {
			if strings.Contains(a, tok) || strings.Contains(a, "extraHeader") || strings.Contains(a, "AUTHORIZATION") {
				t.Fatalf("clone argv leaked credential material: %q", a)
			}
		}
	}

	// A public clone (empty token) adds no auth env at all.
	if env := authEnv(""); env != nil {
		t.Errorf("authEnv(\"\") = %v, want nil for a public repo", env)
	}

	// The header travels via GIT_CONFIG_* env, base64-encoded.
	want := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	got := map[string]string{}
	for _, e := range authEnv(tok) {
		kv := strings.SplitN(e, "=", 2)
		got[kv[0]] = kv[1]
	}
	if got["GIT_CONFIG_COUNT"] != "1" {
		t.Errorf("GIT_CONFIG_COUNT = %q, want 1", got["GIT_CONFIG_COUNT"])
	}
	if got["GIT_CONFIG_KEY_0"] != "http.extraHeader" {
		t.Errorf("GIT_CONFIG_KEY_0 = %q, want http.extraHeader", got["GIT_CONFIG_KEY_0"])
	}
	if got["GIT_CONFIG_VALUE_0"] != "AUTHORIZATION: basic "+want {
		t.Errorf("GIT_CONFIG_VALUE_0 = %q, want the basic auth header", got["GIT_CONFIG_VALUE_0"])
	}
	// The bare token is never the raw env value (only its base64 header form).
	for _, e := range authEnv(tok) {
		if strings.Contains(e, tok) {
			t.Fatalf("auth env leaked the bare token: %q", e)
		}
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
