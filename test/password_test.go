package test

import (
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestHashedPasswordLogsIn(t *testing.T) {
	t.Parallel()
	const chosen = " päss word "
	hashed := harness.Run(t, chosen+"\n", "hash-password")
	if hashed.Code != 0 || strings.Contains(hashed.Stdout+hashed.Stderr, chosen) {
		t.Fatalf("exit code %d, stdout %q, stderr %q", hashed.Code, hashed.Stdout, hashed.Stderr)
	}
	config := harness.NewConfig(t)
	config.WriteFile(t, "admin.hash", hashed.Stdout)
	node := harness.Start(t, config)

	response, err := node.Client(harness.WithPassword(harness.AdminUser, chosen)).GetStatusWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("status answered %s", response.Status())
	}
}

func TestUnusablePasswordsAreRefused(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"nothing":   "",
		"empty":     "\n",
		"too long":  strings.Repeat("x", 73) + "\n",
		"two lines": "one\ntwo\n",
	} {
		result := harness.Run(t, input, "hash-password")
		if result.Code != 1 || result.Stdout != "" || result.Stderr == "" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", name, result.Code, result.Stdout, result.Stderr)
		}
	}
}
